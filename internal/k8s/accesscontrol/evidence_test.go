// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

package accesscontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/accesscatalog"
	k8saudit "github.com/kognition-ai/kognition/internal/k8s/audit"
	"github.com/kognition-ai/kognition/internal/observability"
	"go.uber.org/zap"
)

const evidenceLedgerNamespace = "kognition-system"

func evidenceScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := admissionv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := k8s.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func clientFor(t *testing.T, cfg *rest.Config) client.Client {
	t.Helper()
	c, err := client.New(cfg, client.Options{Scheme: evidenceScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// recordingConfig returns cfg with every request's HTTP method recorded.
func recordingConfig(cfg *rest.Config) (*rest.Config, func() []string) {
	var mu sync.Mutex
	var methods []string
	copied := rest.CopyConfig(cfg)
	copied.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(request *http.Request) (*http.Response, error) {
			mu.Lock()
			methods = append(methods, request.Method)
			mu.Unlock()
			return next.RoundTrip(request)
		})
	})
	return copied, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), methods...)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// evidenceFixture is projected once: the harness is shared, and the ledger batches
// carry fixed IDs.
var (
	evidenceOnce    sync.Once
	evidenceLedger  *k8saudit.ConfigMapStore
	evidenceEntries int
)

// projectEvidence writes ledger batches for team-a and team-b as the cluster
// administrator and runs the real projector against the real API server.
func projectEvidence(t *testing.T, admin client.Client) (*k8saudit.ConfigMapStore, int) {
	t.Helper()
	evidenceOnce.Do(func() { evidenceLedger, evidenceEntries = buildEvidence(t, admin) })
	if evidenceLedger == nil {
		t.Fatal("the evidence fixture failed to build")
	}
	return evidenceLedger, evidenceEntries
}

func buildEvidence(t *testing.T, admin client.Client) (ledger *k8saudit.ConfigMapStore, entriesA int) {
	t.Helper()
	ctx := context.Background()
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: evidenceLedgerNamespace}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	store, err := k8saudit.NewConfigMapStore(admin, evidenceLedgerNamespace)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)
	for _, namespace := range []string{nsA, nsB} {
		for index := 0; index < 3; index++ {
			entries := []observability.AuditEntry{{
				ID: fmt.Sprintf("%s-%d", namespace, index), Timestamp: base.Add(time.Duration(index) * 10 * time.Minute),
				AgentIdentity: "alice", Workspace: namespace, EventType: observability.AuditAdmissionAttempt,
				SubjectKind: "Agent", SubjectRef: namespace + "/planner", Verb: "attempt_create",
				Details: []byte(`{"phase":"admission","outcome":"attempt"}`),
			}}
			if err := store.AppendBatch(ctx, entries); err != nil {
				t.Fatal(err)
			}
			if namespace == nsA {
				entriesA++
			}
		}
	}
	projector, err := k8saudit.NewProjector(k8saudit.ProjectorConfig{
		Client: admin, Reader: admin, LedgerNamespace: evidenceLedgerNamespace,
		ManagedNamespaces: []string{nsA, nsB}, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}
	report, err := projector.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if report.Namespaces[nsA].Created == 0 || report.Namespaces[nsB].Created == 0 {
		t.Fatalf("the projector created no segments on the real API server: %+v", report)
	}
	return store, entriesA
}

func resource(namespace, group, name, verb string) authorizationv1.ResourceAttributes {
	return authorizationv1.ResourceAttributes{Namespace: namespace, Group: group, Resource: name, Verb: verb}
}

func tokenConfigFor(t *testing.T, namespace, serviceAccount, role string) *rest.Config {
	t.Helper()
	ctx := context.Background()
	if _, err := h.kube.CoreV1().ServiceAccounts(namespace).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: serviceAccount}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.kube.RbacV1().RoleBindings(namespace).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "bind-" + serviceAccount},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: serviceAccount, Namespace: namespace}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	token, err := h.kube.CoreV1().ServiceAccounts(namespace).CreateToken(ctx, serviceAccount, &authenticationv1.TokenRequest{}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("request a token: %v", err)
	}
	cfg := rest.AnonymousClientConfig(h.admin)
	cfg.BearerToken = token.Status.Token
	return cfg
}

// TC-0413 on a real API server: who can read and write audit evidence, for a
// certificate principal and a token principal alike.
func TestAuditEvidenceIsReadOnlyForAuditorsInTheirOwnNamespace(t *testing.T) {
	admin := clientFor(t, h.admin)
	ledger, entriesA := projectEvidence(t, admin)
	ctx := context.Background()

	want, err := ledger.Query(ctx, observability.AuditFilter{Workspace: nsA, Limit: 1000})
	if err != nil || len(want) != entriesA {
		t.Fatalf("the administrator's read of the ledger returned %d entries (err %v), want %d", len(want), err, entriesA)
	}

	principals := map[string]*rest.Config{
		"certificate": h.users[userFor("kognition-auditor")].cfg,
		"token":       tokenConfigFor(t, nsA, "auditor-token", "kognition-auditor"),
	}
	for kind, cfg := range principals {
		t.Run(kind+" principal", func(t *testing.T) {
			recorded, methods := recordingConfig(cfg)
			reader, err := k8saudit.NewSegmentQueryStore(clientFor(t, recorded), evidenceLedgerNamespace)
			if err != nil {
				t.Fatal(err)
			}
			got, err := reader.Query(ctx, observability.AuditFilter{Workspace: nsA, Limit: 1000})
			if err != nil {
				t.Fatalf("the auditor could not read its namespace: %v", err)
			}
			if len(got) != len(want) {
				t.Fatalf("auditor read %d entries, the ledger holds %d", len(got), len(want))
			}
			for index := range got {
				if got[index].ID != want[index].ID || !got[index].Timestamp.Equal(want[index].Timestamp) {
					t.Fatalf("entry %d differs from the ledger: %+v vs %+v", index, got[index], want[index])
				}
			}
			for _, method := range methods() {
				if method != http.MethodGet {
					t.Fatalf("the reader sent a %s; a reader must only read", method)
				}
			}
			if _, err := reader.Query(ctx, observability.AuditFilter{Workspace: nsB, Limit: 10}); !apierrors.IsForbidden(err) {
				t.Fatalf("reading another namespace's evidence must be Forbidden, got %v", err)
			}
		})
	}

	t.Run("a principal without the role is refused", func(t *testing.T) {
		reader, err := k8saudit.NewSegmentQueryStore(clientFor(t, h.users[unboundUser].cfg), evidenceLedgerNamespace)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reader.Query(ctx, observability.AuditFilter{Workspace: nsA, Limit: 10}); !apierrors.IsForbidden(err) {
			t.Fatalf("an unbound principal must be Forbidden, got %v", err)
		}
	})

	t.Run("the platform administrator reads cluster-wide", func(t *testing.T) {
		reader, err := k8saudit.NewSegmentQueryStore(clientFor(t, h.users[userFor("kognition-platform-admin")].cfg), evidenceLedgerNamespace)
		if err != nil {
			t.Fatal(err)
		}
		for _, namespace := range []string{nsA, nsB} {
			if entries, err := reader.Query(ctx, observability.AuditFilter{Workspace: namespace, Limit: 100}); err != nil || len(entries) != 3 {
				t.Fatalf("%s: %d entries, err %v", namespace, len(entries), err)
			}
		}
	})
}

func TestNoHumanRoleWritesEvidenceOrReadsTheLedger(t *testing.T) {
	admin := clientFor(t, h.admin)
	_, _ = projectEvidence(t, admin)
	ctx := context.Background()
	var segments k8s.AuditBatchList
	if err := admin.List(ctx, &segments, client.InNamespace(nsA)); err != nil || len(segments.Items) == 0 {
		t.Fatalf("segments = %d, err %v", len(segments.Items), err)
	}
	victim := segments.Items[0]

	for _, role := range h.catalog.Roles {
		user := userFor(role.Name)
		for _, verb := range []string{"create", "update", "patch", "delete", "deletecollection"} {
			allowed, err := h.review(ctx, user, resource(nsA, accesscatalog.APIGroup, "auditbatches", verb))
			if err != nil {
				t.Fatal(err)
			}
			if allowed {
				t.Errorf("%s may %s an AuditBatch; no human role may write evidence", role.Name, verb)
			}
		}
		for _, namespace := range []string{evidenceLedgerNamespace, nsA, "control"} {
			for _, verb := range []string{"get", "list", "watch"} {
				allowed, err := h.review(ctx, user, resource(namespace, "", "configmaps", verb))
				if err != nil {
					t.Fatal(err)
				}
				if allowed {
					t.Errorf("%s may %s ConfigMaps in %s; no shipped role may read the ledger", role.Name, verb, namespace)
				}
			}
		}
	}

	// Real requests, as the auditor: refused before any admission or schema check.
	auditor := clientFor(t, h.users[userFor("kognition-auditor")].cfg)
	attempt := victim.DeepCopy()
	attempt.ResourceVersion = ""
	attempt.Name = "kognition-audit-segment-000000099999"
	attempt.Spec.Sequence = 99999
	if err := auditor.Create(ctx, attempt); !apierrors.IsForbidden(err) {
		t.Errorf("auditor create = %v, want Forbidden", err)
	}
	changed := victim.DeepCopy()
	changed.Spec.Entries[0].Verb = "delete"
	if err := auditor.Update(ctx, changed); !apierrors.IsForbidden(err) {
		t.Errorf("auditor update = %v, want Forbidden", err)
	}
	if err := auditor.Delete(ctx, &victim); !apierrors.IsForbidden(err) {
		t.Errorf("auditor delete = %v, want Forbidden", err)
	}
	if err := auditor.Get(ctx, client.ObjectKey{Namespace: evidenceLedgerNamespace, Name: "kognition-audit-x"}, &corev1.ConfigMap{}); !apierrors.IsForbidden(err) {
		t.Errorf("auditor read of a ledger ConfigMap = %v, want Forbidden", err)
	}
}

// The creation policy is the shipped chart artifact, installed on a real API
// server, which is also the first place its CEL is type-checked.
func TestAuditBatchCreationPolicyAdmitsOnlyTheControllerAndNamesBySequence(t *testing.T) {
	admin := clientFor(t, h.admin)
	_, _ = projectEvidence(t, admin)
	ctx := context.Background()
	policy, binding, controllerUser := renderAuditEvidencePolicy(t)
	if err := admin.Create(ctx, policy); err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, binding); err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "segment-writer", Namespace: nsB},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{accesscatalog.APIGroup}, Resources: []string{"auditbatches"}, Verbs: []string{"create", "get", "list", "delete"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "segment-writer", Namespace: nsB},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "segment-writer"},
		Subjects:   []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: controllerUser}, {Kind: "User", APIGroup: rbacv1.GroupName, Name: "someone-else"}},
	}); err != nil {
		t.Fatal(err)
	}
	controllerConfig := rest.CopyConfig(h.admin)
	controllerConfig.Impersonate = rest.ImpersonationConfig{UserName: controllerUser}
	controller := clientFor(t, controllerConfig)
	otherConfig := rest.CopyConfig(h.admin)
	otherConfig.Impersonate = rest.ImpersonationConfig{UserName: "someone-else"}
	other := clientFor(t, otherConfig)

	segment := func(sequence int64, name string) *k8s.AuditBatch {
		batch := k8saudit.LedgerBatch{Name: "kognition-audit-policy-probe", Entries: []observability.AuditEntry{{
			ID: fmt.Sprintf("probe-%d", sequence), Timestamp: time.Now().UTC(), Workspace: nsB, EventType: observability.AuditAdmissionAttempt,
		}}}
		built, err := k8saudit.BuildSegment(nsB, sequence, "sha256:"+fmt.Sprintf("%064x", sequence), []k8saudit.LedgerBatch{batch})
		if err != nil {
			t.Fatal(err)
		}
		built.Name = name
		return built
	}

	// The policy needs a moment to become active after it is bound.
	var denial error
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		denial = other.Create(ctx, segment(501, k8saudit.SegmentName(501)))
		if apierrors.IsForbidden(denial) && strings.Contains(denial.Error(), "created only by the Kognition controller") {
			break
		}
		if denial == nil {
			_ = admin.Delete(ctx, segment(501, k8saudit.SegmentName(501)))
		}
	}
	if !apierrors.IsForbidden(denial) || !strings.Contains(denial.Error(), "created only by the Kognition controller") {
		t.Fatalf("a principal that holds create but is not the controller must be denied by the policy, got %v", denial)
	}
	if err := controller.Create(ctx, segment(502, k8saudit.SegmentName(502))); err != nil {
		t.Fatalf("the controller must be able to create a segment: %v", err)
	}
	if err := controller.Create(ctx, segment(503, "kognition-audit-segment-000000000999")); err == nil || !strings.Contains(err.Error(), "named by its sequence") {
		t.Fatalf("a segment whose name does not match its sequence must be refused, got %v", err)
	}
	if err := controller.Create(ctx, segment(504, "kognition-audit-segment-504")); err == nil {
		t.Fatal("a segment with a free-form name was accepted")
	}
	// Deletion is deliberately not restricted by admission, so a namespace can terminate.
	created := &k8s.AuditBatch{}
	if err := controller.Get(ctx, client.ObjectKey{Namespace: nsB, Name: k8saudit.SegmentName(502)}, created); err != nil {
		t.Fatal(err)
	}
	if err := other.Delete(ctx, created); err != nil {
		t.Fatalf("admission must not restrict deleting a segment: %v", err)
	}
}

func renderAuditEvidencePolicy(t *testing.T) (*admissionv1.ValidatingAdmissionPolicy, *admissionv1.ValidatingAdmissionPolicyBinding, string) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is required to render the shipped policy")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "helm", "template", "access-test", chartPath, "--namespace", "control", "--kube-version", "1.30.3",
		"--set", "mode=kubernetes", "--set", "apiserver.auth.allowUnauthenticated=true", "--set", "networkPolicy.kubeletProbeIngressCIDRs[0]=172.16.0.0/12",
		"--show-only", "templates/controller-state-admission.yaml").CombinedOutput()
	if err != nil {
		t.Fatalf("render the policy: %v: %s", err, output)
	}
	var policy *admissionv1.ValidatingAdmissionPolicy
	var binding *admissionv1.ValidatingAdmissionPolicyBinding
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(output), 4096)
	for {
		var document runtime.RawExtension
		if err := decoder.Decode(&document); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		var meta metav1.TypeMeta
		var named metav1.PartialObjectMetadata
		if len(document.Raw) == 0 || json.Unmarshal(document.Raw, &meta) != nil || json.Unmarshal(document.Raw, &named) != nil || !strings.HasSuffix(named.Name, "-audit-evidence") {
			continue
		}
		switch meta.Kind {
		case "ValidatingAdmissionPolicy":
			policy = &admissionv1.ValidatingAdmissionPolicy{}
			if err := json.Unmarshal(document.Raw, policy); err != nil {
				t.Fatal(err)
			}
		case "ValidatingAdmissionPolicyBinding":
			binding = &admissionv1.ValidatingAdmissionPolicyBinding{}
			if err := json.Unmarshal(document.Raw, binding); err != nil {
				t.Fatal(err)
			}
		}
	}
	if policy == nil || binding == nil {
		t.Fatal("the chart rendered no audit evidence creation policy")
	}
	user := regexp.MustCompile(`system:serviceaccount:control:[a-z0-9-]+`).FindString(policy.Spec.Validations[0].Expression)
	if user == "" {
		t.Fatalf("the policy does not name the controller: %s", policy.Spec.Validations[0].Expression)
	}
	return policy, binding, user
}

// The CRD enforces immutability and shape itself, so no webhook is in the path.
func TestAuditBatchCRDEnforcesImmutabilityAndShape(t *testing.T) {
	admin := clientFor(t, h.admin)
	_, _ = projectEvidence(t, admin)
	ctx := context.Background()
	var segments k8s.AuditBatchList
	if err := admin.List(ctx, &segments, client.InNamespace(nsA)); err != nil || len(segments.Items) == 0 {
		t.Fatalf("segments = %d, err %v", len(segments.Items), err)
	}
	segment := segments.Items[0]

	changed := segment.DeepCopy()
	changed.Spec.Entries[0].Verb = "delete"
	if err := admin.Update(ctx, changed); !apierrors.IsInvalid(err) {
		t.Errorf("even a cluster administrator must not alter a segment's spec, got %v", err)
	}
	// Metadata may change, so the retention and the namespace controller can act.
	labelled := segment.DeepCopy()
	labelled.Labels["note"] = "metadata-is-not-evidence"
	if err := admin.Update(ctx, labelled); err != nil {
		t.Errorf("a metadata update must be allowed, got %v", err)
	}

	bad := segment.DeepCopy()
	bad.ResourceVersion, bad.UID, bad.CreationTimestamp = "", "", metav1.Time{}
	bad.Name, bad.Spec.Sequence, bad.Spec.PreviousDigest = "kognition-audit-segment-000000000777", 777, ""
	if err := admin.Create(ctx, bad); !apierrors.IsInvalid(err) {
		t.Errorf("a segment after the first with no previous digest must be Invalid, got %v", err)
	}
	backwards := segment.DeepCopy()
	backwards.ResourceVersion, backwards.UID, backwards.CreationTimestamp = "", "", metav1.Time{}
	backwards.Name, backwards.Spec.Sequence = "kognition-audit-segment-000000000778", 778
	backwards.Spec.PreviousDigest = segment.Spec.Digest
	backwards.Spec.From, backwards.Spec.To = segment.Spec.To, metav1.NewTime(segment.Spec.To.Add(-time.Hour))
	if err := admin.Create(ctx, backwards); !apierrors.IsInvalid(err) {
		t.Errorf("a segment that ends before it starts must be Invalid, got %v", err)
	}
	if err := admin.Delete(ctx, &segment); err != nil {
		t.Errorf("a segment must be deletable by retention and the namespace controller, got %v", err)
	}
}
