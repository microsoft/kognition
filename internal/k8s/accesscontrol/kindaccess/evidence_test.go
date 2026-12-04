// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package kindaccess

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	k8saudit "github.com/kognition-ai/kognition/internal/k8s/audit"
	"github.com/kognition-ai/kognition/internal/observability"
)

func evidenceClient(t *testing.T, cfg *rest.Config) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := k8s.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// controllerConfig speaks as the identity the chart configures for the controller,
// the only identity the creation policy admits. The controller itself is not
// running in this tier, so the projector runs here, in process, against the real
// API server, the deployed audit webhook and the real namespace controller.
func controllerConfig(t *testing.T) *rest.Config {
	t.Helper()
	cfg := rest.CopyConfig(s.admin)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: controllerUsername(t), Groups: []string{"system:masters"}}
	return cfg
}

func newEvidenceProjector(t *testing.T, cl client.Client, managed ...string) *k8saudit.Projector {
	t.Helper()
	projector, err := k8saudit.NewProjector(k8saudit.ProjectorConfig{
		Client: cl, Reader: cl, LedgerNamespace: chartNamespace, ManagedNamespaces: managed,
		Window: time.Second, Settle: -1, Logger: zap.NewNop(),
		Now: func() time.Time { return time.Now().Add(10 * time.Minute) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return projector
}

func recordEvidenceMutation(t *testing.T, namespace, name string) {
	t.Helper()
	object := newObject("AutonomyReview", name, map[string]any{
		"agentRef": map[string]any{"name": "agent"}, "actionDescription": "evidence probe",
	})
	object.SetNamespace(namespace)
	adminCreate(t, "autonomyreviews", object)
}

// TC-0413 on a real cluster with the chart installed: the deployed audit webhook
// writes the ledger, the projector seals it into AuditBatch segments, and an
// auditor holding either credential type reads exactly what the ledger holds.
func TestAuditorReadsTheProjectedLedgerWithBothCredentialTypes(t *testing.T) {
	withWebhook(t)
	ctx := testContext(t)
	admin := evidenceClient(t, s.admin)
	controller := evidenceClient(t, controllerConfig(t))
	ledger, err := k8saudit.NewConfigMapStore(admin, chartNamespace)
	if err != nil {
		t.Fatal(err)
	}

	recordEvidenceMutation(t, nsA, fmt.Sprintf("evidence-%d", time.Now().UnixNano()))
	projector := newEvidenceProjector(t, controller, nsA, nsB, chartNamespace)
	report, err := projector.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if report.Namespaces[nsA].Created == 0 {
		t.Fatalf("the projector sealed nothing for %s from the deployed webhook's ledger: %+v", nsA, report.Namespaces[nsA])
	}

	// The projection is not audited, or every pass would feed itself.
	entries, err := ledger.Query(ctx, observability.AuditFilter{Workspace: nsA, Limit: 5000})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, entry := range entries {
		if entry.SubjectKind == "AuditBatch" {
			t.Fatalf("the audit webhook recorded a change to an AuditBatch: %+v", entry)
		}
		want[entry.ID] = true
	}
	if len(want) == 0 {
		t.Fatal("the deployed webhook wrote no ledger entries for the probe mutation")
	}

	for _, cred := range credentials {
		t.Run(string(cred), func(t *testing.T) {
			auditor := s.byRole["kognition-auditor"][cred]
			var methods []string
			var mu sync.Mutex
			cfg := rest.CopyConfig(auditor.cfg)
			cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
				return roundTripper(func(request *http.Request) (*http.Response, error) {
					mu.Lock()
					methods = append(methods, request.Method)
					mu.Unlock()
					return next.RoundTrip(request)
				})
			})
			reader, err := k8saudit.NewSegmentQueryStore(evidenceClient(t, cfg), chartNamespace)
			if err != nil {
				t.Fatal(err)
			}
			got, err := reader.Query(ctx, observability.AuditFilter{Workspace: nsA, Limit: 5000})
			if err != nil {
				t.Fatalf("the auditor could not read %s: %v", nsA, err)
			}
			gotIDs := map[string]bool{}
			for _, entry := range got {
				gotIDs[entry.ID] = true
			}
			for id := range want {
				if !gotIDs[id] {
					t.Errorf("entry %s is in the ledger but not in the auditor's view", id)
				}
			}
			for id := range gotIDs {
				if !want[id] {
					t.Errorf("entry %s is in the auditor's view but not in the ledger", id)
				}
			}
			if _, err := reader.Query(ctx, observability.AuditFilter{Workspace: nsB, Limit: 10}); !apierrors.IsForbidden(err) {
				t.Errorf("another namespace's evidence must be Forbidden, got %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, method := range methods {
				if method != http.MethodGet {
					t.Fatalf("the reader sent a %s", method)
				}
			}
		})
	}

	again, err := projector.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if again.Namespaces[nsA].Created != 0 {
		t.Fatalf("running the projector again created %d segments", again.Namespaces[nsA].Created)
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func TestOnlyTheControllerCreatesAuditBatchesOnTheDeployedPolicy(t *testing.T) {
	withWebhook(t)
	ctx := testContext(t)
	admin := evidenceClient(t, s.admin)
	controller := evidenceClient(t, controllerConfig(t))
	segment := func(sequence int64) *k8s.AuditBatch {
		built, err := k8saudit.BuildSegment(nsA, sequence, fmt.Sprintf("sha256:%064x", sequence), []k8saudit.LedgerBatch{{
			Name: "kognition-audit-policy-probe",
			Entries: []observability.AuditEntry{{
				ID: fmt.Sprintf("policy-probe-%d", sequence), Timestamp: time.Now().UTC(), Workspace: nsA, EventType: observability.AuditAdmissionAttempt,
			}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		return built
	}
	if err := admin.Create(ctx, segment(910001)); !apierrors.IsForbidden(err) {
		t.Fatalf("a cluster administrator who is not the controller must be denied by the policy, got %v", err)
	}
	probe := segment(910002)
	if err := controller.Create(ctx, probe); err != nil {
		t.Fatalf("the controller must be able to create a segment: %v", err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), probe) })
}

// Admission must not stand between a namespace and its termination, and the
// evidence must outlive the namespace in the ledger until retention removes it.
func TestDeletingANamespaceWithSegmentsCompletesAndTheLedgerKeepsItsEvidence(t *testing.T) {
	withWebhook(t)
	ctx := testContext(t)
	admin := evidenceClient(t, s.admin)
	controller := evidenceClient(t, controllerConfig(t))
	ledger, err := k8saudit.NewConfigMapStore(admin, chartNamespace)
	if err != nil {
		t.Fatal(err)
	}
	namespace := fmt.Sprintf("e2e-evidence-%d", time.Now().Unix())
	if _, err := s.kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = s.kube.CoreV1().Namespaces().Delete(context.Background(), namespace, metav1.DeleteOptions{})
	})

	recordEvidenceMutation(t, namespace, "namespace-evidence")
	report, err := newEvidenceProjector(t, controller, namespace).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if report.Namespaces[namespace].Created == 0 {
		t.Fatalf("nothing was projected into %s: %+v", namespace, report)
	}
	var before k8s.AuditBatchList
	if err := admin.List(ctx, &before, client.InNamespace(namespace)); err != nil || len(before.Items) == 0 {
		t.Fatalf("segments in %s = %d, err %v", namespace, len(before.Items), err)
	}

	if err := s.kube.CoreV1().Namespaces().Delete(ctx, namespace, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 3*time.Minute, "the namespace terminates with segments in it", func() (bool, error) {
		_, err := s.kube.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, nil
	})
	entries, err := ledger.Query(ctx, observability.AuditFilter{Workspace: namespace, Limit: 1000})
	if err != nil || len(entries) == 0 {
		t.Fatalf("the ledger must keep the evidence of a deleted namespace: %d entries, err %v", len(entries), err)
	}
}

func TestADeletedSegmentIsRebuiltFromTheLedgerOnARealCluster(t *testing.T) {
	withWebhook(t)
	ctx := testContext(t)
	admin := evidenceClient(t, s.admin)
	controller := evidenceClient(t, controllerConfig(t))
	for index := 0; index < 3; index++ {
		recordEvidenceMutation(t, nsB, fmt.Sprintf("rebuild-%d-%d", time.Now().UnixNano(), index))
		time.Sleep(1100 * time.Millisecond)
	}
	projector := newEvidenceProjector(t, controller, nsA, nsB, chartNamespace)
	if _, err := projector.Run(ctx); err != nil {
		t.Fatal(err)
	}
	var segments k8s.AuditBatchList
	if err := admin.List(ctx, &segments, client.InNamespace(nsB)); err != nil || len(segments.Items) < 2 {
		t.Fatalf("segments in %s = %d, err %v; the test needs a chain to cut", nsB, len(segments.Items), err)
	}
	items := segments.Items
	victim := items[len(items)/2]
	if err := admin.Delete(ctx, &victim); err != nil {
		t.Fatalf("deleting a segment must not be restricted by admission: %v", err)
	}
	report, err := projector.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if report.Namespaces[nsB].Recreated != 1 {
		t.Fatalf("the deleted segment was not rebuilt: %+v", report.Namespaces[nsB])
	}
	var after k8s.AuditBatchList
	if err := admin.List(ctx, &after, client.InNamespace(nsB)); err != nil {
		t.Fatal(err)
	}
	if problems := k8saudit.VerifyChain(nsB, after.Items); len(problems) != 0 {
		t.Fatalf("the chain does not verify after the rebuild: %v", problems)
	}
}
