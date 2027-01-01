// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package activation

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestUpgradeDrainKeepsOnlyEnrolledWorkloads(test *testing.T) {
	pod := func(namespace, account string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "running", Namespace: namespace}, Spec: corev1.PodSpec{ServiceAccountName: account}}
	}
	workload := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "runtime", Namespace: "tenant"}}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "left-over", Namespace: "tenant"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "controller", Namespace: "control"}},
	}
	for _, scenario := range []struct {
		name    string
		objects []client.Object
		refused string
	}{
		{name: "enrolled workloads", objects: []client.Object{pod("tenant", "default"), workload}},
		{name: "same-named account elsewhere", objects: []client.Object{pod("tenant", "controller")}},
		{name: "controller Pod", objects: []client.Object{pod("control", "controller")}, refused: "controller Pod"},
		{name: "controller grant", objects: []client.Object{pod("tenant", "default"), binding}, refused: "revoke controller RoleBinding"},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			manifest, admin := fixture(test, scenario.objects...)
			err := VerifyDrained(context.Background(), admin, manifest.ForUpgrade())
			if scenario.refused == "" && err != nil || scenario.refused != "" && (err == nil || !strings.Contains(err.Error(), scenario.refused)) {
				test.Fatalf("upgrade drain = %v, want refusal %q", err, scenario.refused)
			}
			if scenario.name == "enrolled workloads" && VerifyDrained(context.Background(), admin, manifest) == nil {
				test.Fatal("the upgrade rule leaked into the strict drain")
			}
		})
	}
}

func upgradeAuthorizationFixture(t *testing.T) (Approval, *corev1.ConfigMap, *corev1.ConfigMap, []client.Object) {
	t.Helper()
	approval, record, claim, objects := freshAuthorizationFixture(t)
	approval.Version, approval.Approver = UpgradeApprovalVersion, "kognition-install/upgrade"
	content, err := json.Marshal(approval)
	if err != nil {
		t.Fatal(err)
	}
	var proof FreshBootstrapEvidence
	if err := json.Unmarshal([]byte(record.Data["fresh-bootstrap.json"]), &proof); err != nil {
		t.Fatal(err)
	}
	proof.Version = UpgradeApprovalVersion
	encoded, err := json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	record.Data = map[string]string{"approval.json": string(content), "upgrade-bootstrap.json": string(encoded)}
	claim.Data["mode"] = "upgrade"
	return approval, record, claim, objects
}

func TestUpgradeAuthorizationIsDistinct(t *testing.T) {
	approval, _, _, _ := upgradeAuthorizationFixture(t)
	now := time.Now().UTC()
	if err := ValidateUpgradeAuthorization(approval, approval.Target, now); err != nil {
		t.Fatal(err)
	}
	if ValidateFreshAuthorization(approval, approval.Target, now) == nil || ValidateApproval(approval, approval.Target, now) == nil {
		t.Fatal("upgrade authorization accepted as fresh or release approval")
	}
	fresh, _, _, _ := freshAuthorizationFixture(t)
	if ValidateUpgradeAuthorization(fresh, fresh.Target, time.Now().UTC()) == nil {
		t.Fatal("fresh authorization accepted as an upgrade authorization")
	}
	for _, scenario := range []string{"gate-report", "expired", "too-long", "changed-target"} {
		t.Run(scenario, func(t *testing.T) {
			approval, _, _, _ := upgradeAuthorizationFixture(t)
			target := approval.Target
			switch scenario {
			case "gate-report":
				approval.Gates = map[string]GateEvidence{"SG-07": {}}
			case "expired":
				approval.ExpiresAt = now.Add(-time.Minute)
			case "too-long":
				approval.ExpiresAt = approval.IssuedAt.Add(ApprovalLifetime + time.Minute)
			case "changed-target":
				target.Replicas++
			}
			if ValidateUpgradeAuthorization(approval, target, time.Now().UTC()) == nil {
				t.Fatal("invalid upgrade authorization accepted")
			}
		})
	}
}

func TestUpgradeBootstrapRequiresAnUpgradeClaim(t *testing.T) {
	for _, scenario := range []string{"ready", "fresh-claim", "unfinished", "plan-drift"} {
		t.Run(scenario, func(t *testing.T) {
			approval, record, claim, objects := upgradeAuthorizationFixture(t)
			switch scenario {
			case "fresh-claim":
				claim.Data["mode"] = "fresh"
			case "unfinished":
				claim.Data["events"] = "claimed\nupgrade:pending\n"
			case "plan-drift":
				claim.Data["planSHA256"] = strings.Repeat("c", 64)
			}
			admin := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(append(objects, claim)...).Build()
			if err := VerifyUpgradeBootstrap(context.Background(), admin, record, approval); (err == nil) != (scenario == "ready") {
				t.Fatalf("upgrade bootstrap proof = %v", err)
			}
		})
	}
}

// The upgrade authorization is backed by a complete upgrade claim here, so only the authorization kind can make
// another activation refuse it.
func TestOtherActivationsRejectUpgradeAuthorizationBeforeGrants(t *testing.T) {
	approval, record, claim, objects := upgradeAuthorizationFixture(t)
	writes := 0
	admin := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(append(objects, record, claim)...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, underlying client.WithWatch, object client.Object, options ...client.CreateOption) error {
			if _, review := object.(*authv1.SubjectAccessReview); review {
				return nil
			}
			writes++
			return underlying.Create(ctx, object, options...)
		},
	}).Build()
	candidate := Candidate{manifest: Manifest{StdioIsolationProfile: "cilium", Namespace: approval.Target.Namespace, Namespaces: approval.Target.Namespaces, Controller: approval.Target.Controller}}
	options := ActivationOptions{Approval: client.ObjectKeyFromObject(record), Endpoint: approval.Target.Endpoint, WritersFrozen: true}
	config := &rest.Config{Host: approval.Target.Endpoint}
	for _, activation := range []struct {
		name, refusal string
		activate      func(context.Context, client.Client, *rest.Config, ActivationOptions) (Audit, error)
	}{
		{"manual", "acceptance report", candidate.Activate},
		{"fresh", "kognition-install/fresh authorization", candidate.ActivateFresh},
	} {
		if _, err := activation.activate(context.Background(), admin, config, options); err == nil || !strings.Contains(err.Error(), activation.refusal) || writes != 0 {
			t.Fatalf("%s activation did not refuse the upgrade authorization itself: error=%v writes=%d", activation.name, err, writes)
		}
	}
}

func retirementFixture(t *testing.T, stage, approvalVersion string) (Candidate, client.Client, client.ObjectKey, client.Object) {
	t.Helper()
	role := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role", "metadata": map[string]interface{}{"name": "controller", "namespace": "tenant"}}}
	controller := &unstructured.Unstructured{}
	controller.SetAPIVersion("apps/v1")
	controller.SetKind("Deployment")
	controller.SetNamespace("control")
	controller.SetName("controller")
	candidate := Candidate{
		manifest:   Manifest{Namespace: "control", Controller: "controller", Deployment: "controller", Guard: "guard", Namespaces: []string{"tenant"}},
		controller: controller, roles: []*unstructured.Unstructured{role}, sha256: strings.Repeat("d", 64), release: "kognition",
	}
	binding := candidate.bindings("journal-uid")[0]
	binding.SetUID("binding-uid")
	target := ActivationTarget{
		ClusterUID: "cluster-uid", Namespace: "control", Controller: "controller", Deployment: "controller", Release: "kognition",
		Namespaces: []string{"tenant"}, ManifestSHA256: candidate.sha256, AuthorityNamespace: "authority", Guard: "guard", Replicas: 1,
		Objects: []ObjectEvidence{{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "control", Name: "controller", UID: "controller-uid"}},
	}
	audit := Audit{
		ApprovalUID: "approval-uid", Approval: Approval{Version: approvalVersion, Target: target}, Stage: stage, ResourceJournalVersion: 1,
		Bindings:  map[string]string{bindingKey(binding): "binding-uid"},
		Resources: []ResourceIntent{{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding", Namespace: "tenant", Name: binding.GetName(), UID: "binding-uid"}},
	}
	encoded, err := json.Marshal(audit)
	if err != nil {
		t.Fatal(err)
	}
	key := installationKey("authority", target)
	objects := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "cluster-uid"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "journal-uid"}, Data: map[string]string{"audit.json": string(encoded)}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "control", Name: "controller", UID: "controller-uid"}, Spec: appsv1.DeploymentSpec{Replicas: ptr.To(int32(1))}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "runtime"}},
		binding,
	}
	admin := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objects...).Build()
	return candidate, admin, key, binding
}

func TestRetireForUpgradeRemovesGrantsAndStopsController(t *testing.T) {
	candidate, admin, key, binding := retirementFixture(t, "active", FreshApprovalVersion)
	ctx := context.Background()
	audit, err := candidate.RetireForUpgrade(ctx, admin, "authority", true)
	if err != nil || audit.Stage != "recovered-inactive" {
		t.Fatalf("retire: %+v %v", audit, err)
	}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(binding), &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
		t.Fatalf("controller grant survived: %v", err)
	}
	deployment := &appsv1.Deployment{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: "control", Name: "controller"}, deployment); err != nil || *deployment.Spec.Replicas != 0 {
		t.Fatalf("controller still running: %v", err)
	}
	if err := admin.Get(ctx, key, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Fatalf("previous journal not archived: %v", err)
	}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: "authority", Name: "activation-history-journal-uid"}, &corev1.ConfigMap{}); err != nil {
		t.Fatalf("previous journal archive missing: %v", err)
	}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: "tenant", Name: "runtime"}, &corev1.Pod{}); err != nil {
		t.Fatalf("workload Pod was touched: %v", err)
	}
}

func TestRetireForUpgradeClearsAnUnfinishedUpgrade(t *testing.T) {
	for _, stage := range []string{"behavior-verification", "starting", "failed-inactive"} {
		t.Run(stage, func(t *testing.T) {
			candidate, admin, _, binding := retirementFixture(t, stage, UpgradeApprovalVersion)
			audit, err := candidate.RetireForUpgrade(context.Background(), admin, "authority", true)
			if err != nil || audit.Stage != "recovered-inactive" {
				t.Fatalf("retire: %+v %v", audit, err)
			}
			if err := admin.Get(context.Background(), client.ObjectKeyFromObject(binding), &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
				t.Fatalf("controller grant survived: %v", err)
			}
		})
	}
}

func TestRetireForUpgradeFinishesAnInterruptedArchive(t *testing.T) {
	for _, version := range []string{FreshApprovalVersion, UpgradeApprovalVersion} {
		t.Run(version, func(t *testing.T) {
			candidate, admin, key, _ := retirementFixture(t, "active", version)
			interrupted := false
			once := interceptor.NewClient(admin.(client.WithWatch), interceptor.Funcs{Delete: func(ctx context.Context, delegate client.WithWatch, object client.Object, options ...client.DeleteOption) error {
				if _, journal := object.(*corev1.ConfigMap); journal && !interrupted {
					interrupted = true
					return errors.New("injected interruption before the journal is removed")
				}
				return delegate.Delete(ctx, object, options...)
			}})
			if _, err := candidate.RetireForUpgrade(context.Background(), once, "authority", true); err == nil || !interrupted {
				t.Fatalf("interruption not reported: %v", err)
			}
			if _, err := candidate.RetireForUpgrade(context.Background(), once, "authority", true); err != nil {
				t.Fatalf("rerun: %v", err)
			}
			if err := admin.Get(context.Background(), key, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
				t.Fatalf("journal not archived: %v", err)
			}
		})
	}
}

// Recover takes its drain rule from the journal's authorization kind, never from the candidate it was given.
func TestRecoverDrainRuleFollowsTheJournaledAuthorization(t *testing.T) {
	for _, scenario := range []struct {
		name, version, stage string
		preparedForUpgrade   bool
	}{
		{name: "fresh", version: FreshApprovalVersion, stage: "recovery-required", preparedForUpgrade: true},
		{name: "manual", version: ApprovalVersion, stage: "recovery-required", preparedForUpgrade: true},
		{name: "upgrade", version: UpgradeApprovalVersion, stage: "recovered-inactive"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			candidate, admin, key, _ := retirementFixture(t, "active", scenario.version)
			candidate.manifest.retainsWorkloads = scenario.preparedForUpgrade
			journal := &corev1.ConfigMap{}
			if err := admin.Get(context.Background(), key, journal); err != nil {
				t.Fatal(err)
			}
			var audit Audit
			if err := json.Unmarshal([]byte(journal.Data["audit.json"]), &audit); err != nil {
				t.Fatal(err)
			}
			approval, err := json.Marshal(audit.Approval)
			if err != nil {
				t.Fatal(err)
			}
			record := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "authority", Name: "approved", UID: "approval-uid"}, Immutable: ptr.To(true), Data: map[string]string{"approval.json": string(approval)}}
			if err := admin.Create(context.Background(), record); err != nil {
				t.Fatal(err)
			}
			reviewed := interceptor.NewClient(admin.(client.WithWatch), interceptor.Funcs{Create: func(ctx context.Context, delegate client.WithWatch, object client.Object, options ...client.CreateOption) error {
				if _, review := object.(*authv1.SubjectAccessReview); review {
					return nil
				}
				return delegate.Create(ctx, object, options...)
			}})
			// The deadline only shortens the wait for a drain that cannot succeed.
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result, err := candidate.Recover(ctx, reviewed, ActivationOptions{Approval: client.ObjectKeyFromObject(record), Replicas: 1, WritersFrozen: true}, true)
			if result.Stage != scenario.stage {
				t.Fatalf("stage = %q, want %q: %v", result.Stage, scenario.stage, err)
			}
			if scenario.preparedForUpgrade && (err == nil || !strings.Contains(err.Error(), "drain workload Pod")) {
				t.Fatalf("recovery kept the upgrade rule for a %s activation: %v", scenario.name, err)
			}
		})
	}
}

func TestRetireForUpgradeSucceedsWhenTheJournalIsAlreadyGone(t *testing.T) {
	for _, version := range []string{FreshApprovalVersion, UpgradeApprovalVersion} {
		t.Run(version, func(t *testing.T) {
			candidate, admin, _, _ := retirementFixture(t, "active", version)
			lost := interceptor.NewClient(admin.(client.WithWatch), interceptor.Funcs{Delete: func(ctx context.Context, delegate client.WithWatch, object client.Object, options ...client.DeleteOption) error {
				err := delegate.Delete(ctx, object, options...)
				if _, journal := object.(*corev1.ConfigMap); journal && err == nil {
					return errors.New("injected lost delete response")
				}
				return err
			}})
			if _, err := candidate.RetireForUpgrade(context.Background(), lost, "authority", true); err == nil {
				t.Fatal("lost delete response was not reported")
			}
			audit, err := candidate.RetireForUpgrade(context.Background(), lost, "authority", true)
			if err != nil || audit.Stage != "recovered-inactive" {
				t.Fatalf("rerun: %+v %v", audit, err)
			}
			other := candidate
			other.sha256 = strings.Repeat("e", 64)
			if _, err := other.RetireForUpgrade(context.Background(), admin, "authority", true); !apierrors.IsNotFound(err) {
				t.Fatalf("archive of another manifest accepted: %v", err)
			}
		})
	}
}

// Only the latest activation of the installation counts, so an older retirement cannot vouch for a later one.
func TestRetireForUpgradeIgnoresAnArchiveSupersededByALaterOne(t *testing.T) {
	candidate, admin, _, _ := retirementFixture(t, "active", FreshApprovalVersion)
	ctx := context.Background()
	retired, err := candidate.RetireForUpgrade(ctx, admin, "authority", true)
	if err != nil {
		t.Fatal(err)
	}
	later := retired
	later.Updated = retired.Updated.Add(time.Minute)
	later.Approval.Target.ManifestSHA256 = strings.Repeat("e", 64)
	encoded, err := json.Marshal(later)
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "authority", Name: "activation-history-later"}, Immutable: ptr.To(true), Data: map[string]string{"audit.json": string(encoded), retiredFromActive: "true"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := candidate.RetireForUpgrade(ctx, admin, "authority", true); !apierrors.IsNotFound(err) {
		t.Fatalf("superseded archive accepted: %v", err)
	}
}

func TestRetireForUpgradeRefusesBeforeChanging(t *testing.T) {
	for _, scenario := range []string{"unfrozen", "other-manifest", "failed-activation", "never-active-recovery", "never-active-recovering", "other-release"} {
		t.Run(scenario, func(t *testing.T) {
			stage := map[string]string{"failed-activation": "failed-inactive", "never-active-recovery": "recovery-required", "never-active-recovering": "recovering"}[scenario]
			if stage == "" {
				stage = "active"
			}
			candidate, admin, key, binding := retirementFixture(t, stage, FreshApprovalVersion)
			switch scenario {
			case "other-manifest":
				candidate.sha256 = strings.Repeat("e", 64)
			case "other-release":
				candidate.release = "other"
			}
			_, err := candidate.RetireForUpgrade(context.Background(), admin, "authority", scenario != "unfrozen")
			if err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("retirement accepted: %v", err)
			}
			if err := admin.Get(context.Background(), client.ObjectKeyFromObject(binding), &rbacv1.RoleBinding{}); err != nil {
				t.Fatalf("grant changed: %v", err)
			}
			journal := &corev1.ConfigMap{}
			if err := admin.Get(context.Background(), key, journal); err != nil || !strings.Contains(journal.Data["audit.json"], `"stage":"`+stage+`"`) {
				t.Fatalf("journal changed: %v", err)
			}
		})
	}
}
