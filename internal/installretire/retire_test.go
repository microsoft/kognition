// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package installretire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

const (
	controlNamespace = "kognition-system"
	keySecretName    = "kognition-runtime-auth"
	kubeContext      = "kind-test"
	otherFinalizer   = "example.dev/keep"
)

type auditEntry struct {
	report  Report
	changes int // mutating calls made before this record was written
}

type memoryAudit struct {
	fixture *fixture
	entries []auditEntry
	fail    error
}

func (a *memoryAudit) Write(report *Report) error {
	if a.fail != nil {
		return a.fail
	}
	a.entries = append(a.entries, auditEntry{report: *report, changes: a.fixture.changeCount()})
	return nil
}

type fixture struct {
	t       *testing.T
	core    *kubefake.Clientset
	dyn     *dynamicfake.FakeDynamicClient
	audit   *memoryAudit
	retirer *Retirer

	mu      sync.Mutex
	changes []string
	allowed func(verb, resource, namespace string) bool
}

func (f *fixture) record(action clienttesting.Action) {
	switch action.GetVerb() {
	case "create", "update", "delete", "patch":
	default:
		return
	}
	switch action.GetResource().Resource {
	case "selfsubjectaccessreviews", "selfsubjectreviews":
		return
	}
	name := ""
	switch a := action.(type) {
	case clienttesting.DeleteAction:
		name = a.GetName()
	case interface{ GetObject() runtime.Object }: // create and update actions
		if object, ok := a.GetObject().(metav1.Object); ok {
			name = object.GetNamespace() + "/" + object.GetName()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.changes = append(f.changes, fmt.Sprintf("%s %s %s", action.GetVerb(), action.GetResource().Resource, name))
}

func (f *fixture) changeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.changes)
}

func (f *fixture) forgetChanges() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.changes = nil
}

// changed is the index of the first recorded change with the prefix, or -1.
func (f *fixture) changed(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, change := range f.changes {
		if strings.HasPrefix(change, prefix) {
			return i
		}
	}
	return -1
}

func (f *fixture) assertNothingChanged() {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.changes) != 0 {
		f.t.Fatalf("something was changed: %v", f.changes)
	}
}

var listKinds = map[schema.GroupVersionResource]string{
	tombstonesResource:   "RuntimeApprovalTombstoneList",
	quotaTicketsResource: "RuntimeApprovalQuotaTicketList",
	approvalsResource:    "RuntimeApprovalList",
}

func custom(kind, namespace, name string, finalizers ...string) *unstructured.Unstructured {
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kognition.dev/v1alpha1",
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": namespace},
	}}
	object.SetFinalizers(finalizers)
	return object
}

func keySecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: keySecretName, Namespace: controlNamespace, UID: "secret-uid"},
		Data:       map[string][]byte{runtimeapproval.BindingKeysSecretKey: []byte("[]"), "runtime-control-token": []byte("x")},
	}
}

func keyLease() *coordinationv1.Lease {
	return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
		Name: runtimeapproval.BindingKeysLeaseName, Namespace: controlNamespace, UID: "lease-uid",
		Labels: map[string]string{"app.kubernetes.io/managed-by": "kognition"},
	}}
}

// newFixture is an installation whose workloads have been uninstalled: the key Secret and Lease are left, and
// two tombstones, a quota ticket and a live approval are held by their finalizers.
func newFixture(t *testing.T, objects ...runtime.Object) *fixture {
	t.Helper()
	f := &fixture{t: t, allowed: func(string, string, string) bool { return true }}
	f.core = kubefake.NewSimpleClientset(append([]runtime.Object{keySecret(), keyLease()}, objects...)...)
	f.dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds,
		custom("RuntimeApprovalTombstone", "team-a", "ts-1", k8s.RuntimeApprovalRetentionFinalizer, otherFinalizer),
		custom("RuntimeApprovalTombstone", "team-b", "ts-2", k8s.RuntimeApprovalRetentionFinalizer),
		custom("RuntimeApprovalQuotaTicket", "team-a", "qt-1", k8s.RuntimeApprovalQuotaTicketRetirementFinalizer, otherFinalizer),
		custom("RuntimeApproval", "team-a", "ra-live", k8s.RuntimeApprovalCompactionFinalizer),
	)
	record := func(action clienttesting.Action) (bool, runtime.Object, error) {
		f.record(action)
		return false, nil, nil
	}
	f.core.PrependReactor("*", "*", record)
	f.dyn.PrependReactor("*", "*", record)
	f.core.PrependReactor("create", "selfsubjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		review := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		attributes := review.Spec.ResourceAttributes
		review.Status.Allowed = f.allowed(attributes.Verb, attributes.Resource, attributes.Namespace)
		return true, review, nil
	})
	f.core.PrependReactor("create", "selfsubjectreviews", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &authenticationv1.SelfSubjectReview{Status: authenticationv1.SelfSubjectReviewStatus{UserInfo: authenticationv1.UserInfo{Username: "admin@example.com"}}}, nil
	})
	f.audit = &memoryAudit{fixture: f}
	f.retirer = &Retirer{
		Core: f.core, Dynamic: f.dyn, Cluster: Cluster{Context: kubeContext, Server: "https://example.test"},
		Audit: f.audit, Now: func() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) }, Sleep: func(time.Duration) {},
	}
	return f
}

func execute() Options {
	return Options{ControlNamespace: controlNamespace, KeySecret: keySecretName, Execute: true, Confirm: kubeContext}
}

func planOnly() Options {
	options := execute()
	options.Execute, options.Confirm = false, ""
	return options
}

func (f *fixture) finalizers(resource schema.GroupVersionResource, namespace, name string) []string {
	f.t.Helper()
	object, err := f.dyn.Resource(resource).Namespace(namespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		f.t.Fatalf("get %s %s/%s: %v", resource.Resource, namespace, name, err)
	}
	return object.GetFinalizers()
}

func (f *fixture) secretExists() bool {
	_, err := f.core.CoreV1().Secrets(controlNamespace).Get(context.Background(), keySecretName, metav1.GetOptions{})
	return err == nil
}

func (f *fixture) leaseExists() bool {
	_, err := f.core.CoordinationV1().Leases(controlNamespace).Get(context.Background(), runtimeapproval.BindingKeysLeaseName, metav1.GetOptions{})
	return err == nil
}

func podReferencing(name, phase string, spec corev1.PodSpec) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: controlNamespace}, Spec: spec, Status: corev1.PodStatus{Phase: corev1.PodPhase(phase)}}
}

func secretEnv() []corev1.EnvVar {
	return []corev1.EnvVar{{Name: "KEYS", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: keySecretName}, Key: runtimeapproval.BindingKeysSecretKey}}}}
}

func usingTheSecret() corev1.PodSpec {
	return corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Env: secretEnv()}}}
}

func TestPlanChangesNothingAndReportsWhatWouldHappen(t *testing.T) {
	f := newFixture(t)

	report, err := f.retirer.Run(context.Background(), planOnly())
	if err != nil {
		t.Fatal(err)
	}
	f.assertNothingChanged()
	if len(f.audit.entries) != 0 {
		t.Fatalf("a plan wrote %d audit records", len(f.audit.entries))
	}
	if report.Phase != PhasePlan || report.Executed || report.Actor != "admin@example.com" {
		t.Fatalf("report = %+v", report)
	}
	if report.KeySecret.Action != ActionWillDelete || report.BindingKeysLease.Action != ActionWillDelete {
		t.Fatalf("key Secret %+v, Lease %+v; want both to be deleted", report.KeySecret, report.BindingKeysLease)
	}
	if report.Tombstones.Found != 2 || report.QuotaTickets.Found != 1 || report.ApprovalsHeld != 1 {
		t.Fatalf("found %d tombstones, %d tickets, holding %d approvals; want 2, 1, 1", report.Tombstones.Found, report.QuotaTickets.Found, report.ApprovalsHeld)
	}
	if !f.secretExists() || !f.leaseExists() {
		t.Fatal("a plan deleted the keys")
	}
}

func TestExecuteNeedsTheConfirmationOfTheCluster(t *testing.T) {
	for name, confirm := range map[string]string{"empty": "", "another cluster": "prod-aks", "the namespace instead": controlNamespace} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			options := execute()
			options.Confirm = confirm

			_, err := f.retirer.Run(context.Background(), options)
			if !errors.Is(err, ErrNotConfirmed) || !strings.Contains(err.Error(), kubeContext) {
				t.Fatalf("error = %v, want ErrNotConfirmed naming the context to type", err)
			}
			f.assertNothingChanged()
		})
	}
}

func TestRefusesWhileAWorkloadStillUsesTheKeys(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	cases := map[string]runtime.Object{
		"pod env":                          podReferencing("controller-0", "Running", usingTheSecret()),
		"pod envFrom":                      podReferencing("gateway-0", "Pending", corev1.PodSpec{Containers: []corev1.Container{{Name: "c", EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: keySecretName}}}}}}}),
		"pod volume":                       podReferencing("mounted-0", "Running", corev1.PodSpec{Volumes: []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: keySecretName}}}}}),
		"pod projected volume":             podReferencing("projected-0", "Running", corev1.PodSpec{Volumes: []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: keySecretName}}}}}}}}}),
		"pod init container":               podReferencing("init-0", "Running", corev1.PodSpec{InitContainers: []corev1.Container{{Name: "i", Env: secretEnv()}}}),
		"deployment":                       &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "controller", Namespace: controlNamespace}, Spec: appsv1.DeploymentSpec{Replicas: replicas(2), Template: corev1.PodTemplateSpec{Spec: usingTheSecret()}}},
		"deployment with default replicas": &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "controller", Namespace: controlNamespace}, Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: usingTheSecret()}}},
		"statefulset":                      &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "gateway", Namespace: controlNamespace}, Spec: appsv1.StatefulSetSpec{Replicas: replicas(1), Template: corev1.PodTemplateSpec{Spec: usingTheSecret()}}},
		"daemonset":                        &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "agent", Namespace: controlNamespace}, Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{Spec: usingTheSecret()}}},
		"cronjob":                          &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "sweep", Namespace: controlNamespace}, Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: usingTheSecret()}}}}},
	}
	for name, workload := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, workload)

			report, err := f.retirer.Run(context.Background(), execute())
			if !errors.Is(err, ErrBlocked) {
				t.Fatalf("error = %v, want ErrBlocked", err)
			}
			if len(report.Blockers) != 1 || !strings.Contains(report.Blockers[0], controlNamespace+"/") {
				t.Fatalf("blockers = %v, want the workload named", report.Blockers)
			}
			f.assertNothingChanged()
			if len(f.audit.entries) != 0 || !f.secretExists() {
				t.Fatal("a blocked run recorded intent or deleted the keys")
			}
		})
	}
}

func TestWorkloadsThatCannotUseTheKeysDoNotBlock(t *testing.T) {
	zero, suspended := int32(0), true
	elsewhere := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "other-ns", Namespace: "team-a"}, Spec: usingTheSecret(), Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	f := newFixture(t,
		podReferencing("finished", "Succeeded", usingTheSecret()),
		podReferencing("crashed", "Failed", usingTheSecret()),
		podReferencing("unrelated", "Running", corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Env: []corev1.EnvVar{{Name: "X", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "another-secret"}, Key: "k"}}}}}}}),
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "scaled-down", Namespace: controlNamespace}, Spec: appsv1.DeploymentSpec{Replicas: &zero, Template: corev1.PodTemplateSpec{Spec: usingTheSecret()}}},
		&batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "paused", Namespace: controlNamespace}, Spec: batchv1.CronJobSpec{Suspend: &suspended, JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: usingTheSecret()}}}}},
		elsewhere,
	)

	if _, err := f.retirer.Run(context.Background(), execute()); err != nil {
		t.Fatalf("workloads that cannot read the keys blocked the retirement: %v", err)
	}
}

func TestRefusesAnyWorkloadThatReadsTheKeyRingWhateverSecretItNames(t *testing.T) {
	reader := func(namespace string, env corev1.EnvVar) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "reader-0", Namespace: namespace},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Env: []corev1.EnvVar{env}}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	}
	fromSecret := corev1.EnvVar{Name: runtimeapproval.BindingKeysEnvironmentVariable, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "prod-kognition-runtime-auth"}, Key: runtimeapproval.BindingKeysSecretKey}}}
	for name, workload := range map[string]*corev1.Pod{
		"a Secret with another name, in the control namespace": reader(controlNamespace, fromSecret),
		"the key ring as a literal, in another namespace":      reader("team-a", corev1.EnvVar{Name: runtimeapproval.BindingKeysEnvironmentVariable, Value: "[]"}),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, workload)

			report, err := f.retirer.Run(context.Background(), execute())
			if !errors.Is(err, ErrBlocked) || len(report.Blockers) != 1 || !strings.Contains(report.Blockers[0], "reader-0") {
				t.Fatalf("error = %v, blockers = %v; want the reader named", err, report.Blockers)
			}
			f.assertNothingChanged()
		})
	}
}

func TestRefusesWhenTheKeyRingIsInAnotherSecret(t *testing.T) {
	other := keySecret()
	other.Name, other.UID = "prod-kognition-runtime-auth", "other-uid"
	for name, namedSecretExists := range map[string]bool{"the named Secret is absent": false, "the named Secret exists too": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, other)
			if !namedSecretExists {
				if err := f.core.CoreV1().Secrets(controlNamespace).Delete(context.Background(), keySecretName, metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			f.forgetChanges()

			report, err := f.retirer.Run(context.Background(), execute())
			if !errors.Is(err, ErrBlocked) || !strings.Contains(strings.Join(report.Blockers, "\n"), "prod-kognition-runtime-auth") {
				t.Fatalf("error = %v, blockers = %v; want the other Secret named", err, report.Blockers)
			}
			f.assertNothingChanged()
		})
	}
}

func TestRefusesWhenTheKeyStateLeaseIsInAnotherNamespace(t *testing.T) {
	elsewhere := keyLease()
	elsewhere.Namespace, elsewhere.UID = "other-system", "other-lease"
	f := newFixture(t, elsewhere)

	report, err := f.retirer.Run(context.Background(), execute())
	if !errors.Is(err, ErrBlocked) || !strings.Contains(strings.Join(report.Blockers, "\n"), "other-system") {
		t.Fatalf("error = %v, blockers = %v; want the other namespace named", err, report.Blockers)
	}
	f.assertNothingChanged()
}

func TestDoesNotReleaseAnythingWhenAWorkloadStartsUsingTheKeysAfterTheCheck(t *testing.T) {
	f := newFixture(t)
	f.retirer.Sleep = func(time.Duration) {
		if _, err := f.core.CoreV1().Pods(controlNamespace).Create(context.Background(), podReferencing("restarted-0", "Running", usingTheSecret()), metav1.CreateOptions{}); err != nil {
			t.Error(err)
		}
	}
	options := execute()
	options.Settle = time.Second

	report, err := f.retirer.Run(context.Background(), options)
	if !errors.Is(err, ErrKeysInUse) || !strings.Contains(err.Error(), "restarted-0") {
		t.Fatalf("error = %v, want ErrKeysInUse naming the workload", err)
	}
	if f.changed("update runtimeapprovaltombstones") >= 0 || f.changed("update runtimeapprovalquotatickets") >= 0 || report.Phase != PhaseFailed {
		t.Fatalf("finalizers were released although a workload holds the keys: %v, %+v", f.changes, report)
	}
}

func TestRefusesASecretThatAnExternalSourceManages(t *testing.T) {
	for name, mark := range map[string]func(*corev1.Secret){
		"flux": func(s *corev1.Secret) { s.Labels = map[string]string{"kustomize.toolkit.fluxcd.io/name": "keys"} },
		"argo cd": func(s *corev1.Secret) {
			s.Annotations = map[string]string{"argocd.argoproj.io/tracking-id": "keys:/Secret:x/y"}
		},
		"external secrets": func(s *corev1.Secret) {
			s.Annotations = map[string]string{"reconcile.external-secrets.io/data-hash": "abc"}
		},
		"sealed secrets": func(s *corev1.Secret) { s.Annotations = map[string]string{"sealedsecrets.bitnami.com/managed": "true"} },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			secret := keySecret()
			mark(secret)
			if _, err := f.core.CoreV1().Secrets(controlNamespace).Update(context.Background(), secret, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			f.forgetChanges()

			_, err := f.retirer.Run(context.Background(), execute())
			if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), "external source") {
				t.Fatalf("error = %v, want ErrBlocked naming the external source", err)
			}
			f.assertNothingChanged()
		})
	}
}

// A ticket that was already being deleted when an older controller wrote it carries the legacy finalizer, which
// the controller still honours. Leaving it would keep the namespace and the CRD Terminating after a run that
// reported success.
func TestReleasesTheLegacyQuotaTicketFinalizerToo(t *testing.T) {
	f := newFixture(t)
	legacy := custom("RuntimeApprovalQuotaTicket", "team-b", "qt-legacy", k8s.RuntimeApprovalQuotaTicketLegacyRetirementFinalizer)
	if _, err := f.dyn.Resource(quotaTicketsResource).Namespace("team-b").Create(context.Background(), legacy, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.forgetChanges()

	plan, err := f.retirer.Run(context.Background(), planOnly())
	if err != nil || plan.QuotaTickets.Found != 2 || plan.QuotaTickets.AlreadyReleased != 0 {
		t.Fatalf("plan = %+v, error = %v; a ticket with the legacy finalizer is still held", plan.QuotaTickets, err)
	}
	report, err := f.retirer.Run(context.Background(), execute())
	if err != nil {
		t.Fatal(err)
	}
	if got := f.finalizers(quotaTicketsResource, "team-b", "qt-legacy"); len(got) != 0 {
		t.Fatalf("legacy ticket finalizers = %v, want none", got)
	}
	if len(report.QuotaTickets.Released) != 2 {
		t.Fatalf("released tickets = %v, want both", report.QuotaTickets.Released)
	}
}

func TestRefusesAKeySecretInAnotherNamespaceEvenWhenTheLeaseIsGone(t *testing.T) {
	chartNamed := keySecret()
	chartNamed.Name, chartNamed.Namespace, chartNamed.UID = "prod-kognition-runtime-auth", "prod-system", "chart-uid"
	chartNamed.Labels = map[string]string{"app.kubernetes.io/component": "runtime-auth"}
	sameName := keySecret()
	sameName.Namespace, sameName.UID = "prod-system", "same-name-uid"
	for name, elsewhere := range map[string]*corev1.Secret{"the chart's name and label": chartNamed, "the same name": sameName} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, elsewhere)
			// The installation was cleaned up here: the Secret and the Lease are gone from the namespace named.
			if err := f.core.CoreV1().Secrets(controlNamespace).Delete(context.Background(), keySecretName, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			if err := f.core.CoordinationV1().Leases(controlNamespace).Delete(context.Background(), runtimeapproval.BindingKeysLeaseName, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			f.forgetChanges()

			report, err := f.retirer.Run(context.Background(), execute())
			if !errors.Is(err, ErrBlocked) || !strings.Contains(strings.Join(report.Blockers, "\n"), "prod-system") {
				t.Fatalf("error = %v, blockers = %v; want the other namespace named", err, report.Blockers)
			}
			f.assertNothingChanged()
		})
	}
}

func TestRefusesAnUnfinishedControllerOfPodsThatCouldStartAWriter(t *testing.T) {
	zero, one := int32(0), int32(1)
	spec := corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Env: []corev1.EnvVar{{Name: runtimeapproval.BindingKeysEnvironmentVariable, Value: "[]"}}}}}
	template := corev1.PodTemplateSpec{Spec: spec}
	job := func(status batchv1.JobStatus, suspended *bool) *batchv1.Job {
		return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: "team-a"}, Spec: batchv1.JobSpec{Template: template, Suspend: suspended}, Status: status}
	}
	yes := true
	blocking := map[string]runtime.Object{
		"an unfinished Job with no active Pod": job(batchv1.JobStatus{}, nil),
		"a standalone ReplicaSet":              &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: "team-a"}, Spec: appsv1.ReplicaSetSpec{Replicas: &one, Template: template}},
		"a ReplicationController":              &corev1.ReplicationController{ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: "team-a"}, Spec: corev1.ReplicationControllerSpec{Replicas: &one, Template: &template}},
	}
	for name, workload := range blocking {
		t.Run("blocks "+name, func(t *testing.T) {
			f := newFixture(t, workload)

			report, err := f.retirer.Run(context.Background(), execute())
			if !errors.Is(err, ErrBlocked) || len(report.Blockers) != 1 || !strings.Contains(report.Blockers[0], "team-a/writer") {
				t.Fatalf("error = %v, blockers = %v; want the workload named", err, report.Blockers)
			}
			f.assertNothingChanged()
		})
	}
	finished := map[string]runtime.Object{
		"a completed Job":             job(batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}, nil),
		"a failed Job":                job(batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}, nil),
		"a suspended Job":             job(batchv1.JobStatus{}, &yes),
		"a ReplicaSet scaled to zero": &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: "team-a"}, Spec: appsv1.ReplicaSetSpec{Replicas: &zero, Template: template}},
		"a ReplicaSet owned by a Deployment (the Deployment is what blocks)": &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: "team-a",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "writer", UID: "d", Controller: &yes}}}, Spec: appsv1.ReplicaSetSpec{Replicas: &one, Template: template}},
	}
	for name, workload := range finished {
		t.Run("does not block "+name, func(t *testing.T) {
			f := newFixture(t, workload)
			if _, err := f.retirer.Run(context.Background(), execute()); err != nil {
				t.Fatalf("%s blocked the retirement: %v", name, err)
			}
		})
	}
}

func TestRefusesAWorkloadThatGetsTheKeyRingThroughEnvFrom(t *testing.T) {
	keyRing := runtimeapproval.BindingKeysEnvironmentVariable
	fromConfigMap := func(prefix string, optional bool) corev1.PodSpec {
		return corev1.PodSpec{Containers: []corev1.Container{{Name: "c", EnvFrom: []corev1.EnvFromSource{{Prefix: prefix, ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "gateway-env"}, Optional: &optional}}}}}}
	}
	fromSecret := corev1.PodSpec{Containers: []corev1.Container{{Name: "c", EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: "gateway-secrets"}}}}}}}
	gateway := func(spec corev1.PodSpec) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "gateway-0", Namespace: controlNamespace}, Spec: spec, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	}
	configMap := func(data map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "gateway-env", Namespace: controlNamespace}, Data: data}
	}
	otherSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "gateway-secrets", Namespace: controlNamespace}, Data: map[string][]byte{keyRing: []byte("[]")}}

	// envFrom adds the prefix to each key: key "RUNTIME_APPROVAL_BINDING_KEYS_JSON" under prefix "KOGNITION_"
	// becomes the variable every Kognition component reads its key ring from.
	prefix, rest := "KOGNITION_", "RUNTIME_APPROVAL_BINDING_KEYS_JSON"
	if prefix+rest != keyRing {
		t.Fatalf("test setup: %q + %q is not %q", prefix, rest, keyRing)
	}
	for name, objects := range map[string][]runtime.Object{
		"a ConfigMap":                     {gateway(fromConfigMap("", false)), configMap(map[string]string{keyRing: "[]"})},
		"a Secret with another name":      {gateway(fromSecret), otherSecret},
		"a ConfigMap, through its prefix": {gateway(fromConfigMap(prefix, false)), configMap(map[string]string{rest: "[]"})},
	} {
		t.Run("blocks "+name, func(t *testing.T) {
			f := newFixture(t, objects...)

			report, err := f.retirer.Run(context.Background(), execute())
			if !errors.Is(err, ErrBlocked) || !strings.Contains(strings.Join(report.Blockers, "\n"), "gateway-0") {
				t.Fatalf("error = %v, blockers = %v; want the gateway named", err, report.Blockers)
			}
			f.assertNothingChanged()
		})
	}
	for name, objects := range map[string][]runtime.Object{
		"a ConfigMap without the key ring":            {gateway(fromConfigMap("", false)), configMap(map[string]string{"LOG_LEVEL": "debug"})},
		"an optional ConfigMap that does not exist":   {gateway(fromConfigMap("", true))},
		"a prefix that makes the name something else": {gateway(fromConfigMap("X_", false)), configMap(map[string]string{keyRing: "[]"})},
	} {
		t.Run("does not block "+name, func(t *testing.T) {
			f := newFixture(t, objects...)
			if _, err := f.retirer.Run(context.Background(), execute()); err != nil {
				t.Fatalf("%s blocked the retirement: %v", name, err)
			}
		})
	}
	t.Run("blocks when a source cannot be inspected", func(t *testing.T) {
		f := newFixture(t, gateway(fromConfigMap("", false)))
		f.core.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "gateway-env", errors.New("denied"))
		})
		f.forgetChanges()

		report, err := f.retirer.Run(context.Background(), execute())
		if !errors.Is(err, ErrBlocked) || !strings.Contains(strings.Join(report.Blockers, "\n"), "gateway-env") {
			t.Fatalf("error = %v, blockers = %v; want the source that could not be read", err, report.Blockers)
		}
		f.assertNothingChanged()
	})
}

func TestRefusesASecretThatIsNotTheKeySecret(t *testing.T) {
	helmOwned := keySecret()
	helmOwned.Annotations = map[string]string{"meta.helm.sh/release-name": "kognition"}
	owned := keySecret()
	owned.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "owner"}}
	notKeys := keySecret()
	notKeys.Data = map[string][]byte{"unrelated": []byte("x")}
	for name, secret := range map[string]*corev1.Secret{"helm owned": helmOwned, "owned by another object": owned, "has no key ring": notKeys} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if _, err := f.core.CoreV1().Secrets(controlNamespace).Update(context.Background(), secret, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			f.forgetChanges()

			_, err := f.retirer.Run(context.Background(), execute())
			if !errors.Is(err, ErrBlocked) {
				t.Fatalf("error = %v, want ErrBlocked", err)
			}
			f.assertNothingChanged()
		})
	}
}

func TestRefusesALeaseThatKognitionDoesNotOwn(t *testing.T) {
	f := newFixture(t)
	foreign := keyLease()
	foreign.Labels = nil
	if _, err := f.core.CoordinationV1().Leases(controlNamespace).Update(context.Background(), foreign, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.forgetChanges()

	if _, err := f.retirer.Run(context.Background(), execute()); !errors.Is(err, ErrBlocked) {
		t.Fatalf("error = %v, want ErrBlocked", err)
	}
	f.assertNothingChanged()
}

func TestRefusesWhenThePermissionsAreMissing(t *testing.T) {
	for _, denied := range []string{
		"delete secrets", "delete leases", "update runtimeapprovaltombstones", "update runtimeapprovalquotatickets",
		"list deployments", "list pods", "list runtimeapprovaltombstones", "get secrets", "list secrets", "list leases",
		"list jobs", "list replicasets", "list replicationcontrollers", "get configmaps",
	} {
		t.Run(denied, func(t *testing.T) {
			f := newFixture(t)
			f.allowed = func(verb, resource, _ string) bool { return verb+" "+resource != denied }

			report, err := f.retirer.Run(context.Background(), execute())
			if !errors.Is(err, ErrBlocked) || !strings.Contains(strings.Join(report.Blockers, "\n"), denied) {
				t.Fatalf("error = %v, blockers = %v; want ErrBlocked naming %q", err, report.Blockers, denied)
			}
			f.assertNothingChanged()
		})
	}
}

func TestDestroysTheKeysBeforeReleasingAnythingAndLeavesLiveApprovals(t *testing.T) {
	f := newFixture(t)

	report, err := f.retirer.Run(context.Background(), execute())
	if err != nil {
		t.Fatal(err)
	}
	secretDeleted, leaseDeleted := f.changed("delete secrets"), f.changed("delete leases")
	firstRelease := f.changed("update runtimeapprovaltombstones")
	if ticket := f.changed("update runtimeapprovalquotatickets"); ticket >= 0 && (firstRelease < 0 || ticket < firstRelease) {
		firstRelease = ticket
	}
	if secretDeleted < 0 || leaseDeleted < 0 || firstRelease < 0 || secretDeleted > firstRelease || leaseDeleted > firstRelease {
		t.Fatalf("order = %v; the keys must be destroyed before any finalizer is released", f.changes)
	}
	if f.secretExists() || f.leaseExists() {
		t.Fatal("the keys were not destroyed")
	}
	if got := f.finalizers(tombstonesResource, "team-a", "ts-1"); len(got) != 1 || got[0] != otherFinalizer {
		t.Fatalf("ts-1 finalizers = %v, want only the one that is not ours", got)
	}
	if got := f.finalizers(tombstonesResource, "team-b", "ts-2"); len(got) != 0 {
		t.Fatalf("ts-2 finalizers = %v, want none", got)
	}
	if got := f.finalizers(quotaTicketsResource, "team-a", "qt-1"); len(got) != 1 || got[0] != otherFinalizer {
		t.Fatalf("qt-1 finalizers = %v, want only the one that is not ours", got)
	}
	if got := f.finalizers(approvalsResource, "team-a", "ra-live"); len(got) != 1 || got[0] != k8s.RuntimeApprovalCompactionFinalizer {
		t.Fatalf("a live RuntimeApproval was touched: %v", got)
	}
	if f.changed("update runtimeapprovals") >= 0 {
		t.Fatal("a live RuntimeApproval was updated; its decision evidence may not be delivered yet")
	}
	if report.Phase != PhaseCompleted || report.KeySecret.Action != ActionDeleted || report.BindingKeysLease.Action != ActionDeleted ||
		len(report.Tombstones.Released) != 2 || len(report.QuotaTickets.Released) != 1 || report.ApprovalsHeld != 1 {
		t.Fatalf("report = %+v", report)
	}
}

func TestDeletesOnlyTheObjectsThatWereInspected(t *testing.T) {
	f := newFixture(t)
	preconditions := map[string]types.UID{}
	f.core.PrependReactor("delete", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if options := action.(clienttesting.DeleteActionImpl).DeleteOptions; options.Preconditions != nil && options.Preconditions.UID != nil {
			preconditions[action.GetResource().Resource] = *options.Preconditions.UID
		}
		return false, nil, nil
	})

	if _, err := f.retirer.Run(context.Background(), execute()); err != nil {
		t.Fatal(err)
	}
	if preconditions["secrets"] != "secret-uid" || preconditions["leases"] != "lease-uid" {
		t.Fatalf("delete preconditions = %v; a Secret or Lease recreated after the inspection must not be deleted", preconditions)
	}
}

func TestRecordsIntentBeforeChangingAnythingAndTheOutcomeAfter(t *testing.T) {
	f := newFixture(t)

	if _, err := f.retirer.Run(context.Background(), execute()); err != nil {
		t.Fatal(err)
	}
	if len(f.audit.entries) != 2 {
		t.Fatalf("audit records = %d, want intent then outcome", len(f.audit.entries))
	}
	intent, outcome := f.audit.entries[0], f.audit.entries[1]
	if intent.report.Phase != PhaseIntent || intent.changes != 0 {
		t.Fatalf("intent record: phase %s after %d changes; want it written before any change", intent.report.Phase, intent.changes)
	}
	if outcome.report.Phase != PhaseCompleted || outcome.changes == 0 || outcome.report.FinishedAt == "" {
		t.Fatalf("outcome record = %+v after %d changes", outcome.report, outcome.changes)
	}
	if intent.report.Actor != "admin@example.com" || intent.report.Cluster.Context != kubeContext || intent.report.ControlNamespace != controlNamespace {
		t.Fatalf("intent does not say who acted where: %+v", intent.report)
	}
}

func TestChangesNothingWhenTheIntentCannotBeRecorded(t *testing.T) {
	f := newFixture(t)
	f.audit.fail = errors.New("disk full")

	_, err := f.retirer.Run(context.Background(), execute())
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("error = %v, want the audit failure", err)
	}
	f.assertNothingChanged()
}

func TestDoesNotReleaseAnythingWhenTheKeySecretComesBack(t *testing.T) {
	f := newFixture(t)
	// An external secret source puts the Secret back while the command waits.
	f.retirer.Sleep = func(time.Duration) {
		if _, err := f.core.CoreV1().Secrets(controlNamespace).Create(context.Background(), keySecret(), metav1.CreateOptions{}); err != nil {
			t.Error(err)
		}
	}
	options := execute()
	options.Settle = time.Second

	report, err := f.retirer.Run(context.Background(), options)
	if !errors.Is(err, ErrKeysReturned) {
		t.Fatalf("error = %v, want ErrKeysReturned", err)
	}
	if f.changed("update runtimeapprovaltombstones") >= 0 || f.changed("update runtimeapprovalquotatickets") >= 0 {
		t.Fatalf("finalizers were released although the keys came back: %v", f.changes)
	}
	if report.Phase != PhaseFailed || len(report.Tombstones.Released) != 0 {
		t.Fatalf("report = %+v", report)
	}
}

func TestIsSafeToRunAgain(t *testing.T) {
	f := newFixture(t)
	if _, err := f.retirer.Run(context.Background(), execute()); err != nil {
		t.Fatal(err)
	}
	f.forgetChanges()

	report, err := f.retirer.Run(context.Background(), execute())
	if err != nil {
		t.Fatal(err)
	}
	if report.KeySecret.Action != ActionAbsent || report.BindingKeysLease.Action != ActionAbsent ||
		report.Tombstones.Found != 2 || len(report.Tombstones.Released) != 0 || report.Tombstones.AlreadyReleased != 2 {
		t.Fatalf("second run report = %+v", report)
	}
	if f.changed("update") >= 0 || f.changed("delete") >= 0 {
		t.Fatalf("a repeat changed something: %v", f.changes)
	}
}

func TestCompletesWhenTheControlNamespaceIsAlreadyGone(t *testing.T) {
	f := newFixture(t)
	if err := f.core.CoreV1().Secrets(controlNamespace).Delete(context.Background(), keySecretName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := f.core.CoordinationV1().Leases(controlNamespace).Delete(context.Background(), runtimeapproval.BindingKeysLeaseName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	f.core.PrependReactor("create", "events", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "events"}, "x", errors.New("namespace kognition-system is being terminated"))
	})

	report, err := f.retirer.Run(context.Background(), execute())
	if err != nil {
		t.Fatalf("a Terminating control namespace must not stop the release: %v", err)
	}
	if len(report.Tombstones.Released) != 2 || report.Phase != PhaseCompleted {
		t.Fatalf("report = %+v", report)
	}
	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "Event") {
		t.Fatalf("warnings = %v, want the Event that could not be written", report.Warnings)
	}
}

func TestKeepsReleasingAfterOneObjectFailsAndSaysWhich(t *testing.T) {
	f := newFixture(t)
	f.dyn.PrependReactor("update", "runtimeapprovaltombstones", func(action clienttesting.Action) (bool, runtime.Object, error) {
		object := action.(clienttesting.UpdateAction).GetObject().(*unstructured.Unstructured)
		if object.GetName() == "ts-1" {
			return true, nil, errors.New("etcd timeout")
		}
		return false, nil, nil
	})

	report, err := f.retirer.Run(context.Background(), execute())
	if err == nil || !strings.Contains(err.Error(), "team-a/ts-1") {
		t.Fatalf("error = %v, want the object that failed", err)
	}
	if report.Phase != PhaseFailed || len(report.Tombstones.Failed) != 1 || len(report.Tombstones.Released) != 1 || report.Tombstones.Released[0] != "team-b/ts-2" {
		t.Fatalf("report = %+v", report)
	}
	if got := f.finalizers(quotaTicketsResource, "team-a", "qt-1"); len(got) != 1 {
		t.Fatalf("tickets were not released after a tombstone failed: %v", got)
	}
}

func TestRetriesAConflict(t *testing.T) {
	f := newFixture(t)
	conflicts := 0
	f.dyn.PrependReactor("update", "runtimeapprovaltombstones", func(clienttesting.Action) (bool, runtime.Object, error) {
		if conflicts == 0 {
			conflicts++
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "runtimeapprovaltombstones"}, "ts-1", errors.New("the object has been modified"))
		}
		return false, nil, nil
	})

	report, err := f.retirer.Run(context.Background(), execute())
	if err != nil || len(report.Tombstones.Released) != 2 {
		t.Fatalf("report = %+v, error = %v; want both released after one conflict", report, err)
	}
}

func TestPublishesAnEventAboutTheControlNamespaceInDefault(t *testing.T) {
	f := newFixture(t)

	if _, err := f.retirer.Run(context.Background(), execute()); err != nil {
		t.Fatal(err)
	}
	// An Event about a cluster-scoped object lives in "default": the API server rejects one in another
	// namespace whose involved object names none, and the control namespace may be Terminating.
	inControlNamespace, _ := f.core.CoreV1().Events(controlNamespace).List(context.Background(), metav1.ListOptions{})
	if len(inControlNamespace.Items) != 0 {
		t.Fatalf("an Event was written in the control namespace: %+v", inControlNamespace.Items)
	}
	events, err := f.core.CoreV1().Events("default").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(events.Items) != 1 {
		t.Fatalf("events = %v, %v; want exactly one", events, err)
	}
	event := events.Items[0]
	if event.Reason != "RuntimeApprovalsRetired" || !strings.Contains(event.Message, "admin@example.com") {
		t.Fatalf("event = %+v", event)
	}
	if event.InvolvedObject.Kind != "Namespace" || event.InvolvedObject.Name != controlNamespace || event.InvolvedObject.Namespace != "" {
		t.Fatalf("involved object = %+v, want the control Namespace with no namespace of its own", event.InvolvedObject)
	}
}

func TestFileAuditKeepsTheLatestRecordAndNoTemporaryFiles(t *testing.T) {
	directory := t.TempDir()
	audit := FileAudit{Path: filepath.Join(directory, "audit.json")}
	for _, phase := range []Phase{PhaseIntent, PhaseCompleted} {
		if err := audit.Write(&Report{Phase: phase, ControlNamespace: controlNamespace}); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(audit.Path)
	if err != nil {
		t.Fatal(err)
	}
	var stored Report
	if err := json.Unmarshal(raw, &stored); err != nil || stored.Phase != PhaseCompleted {
		t.Fatalf("stored = %+v, %v; want the outcome record", stored, err)
	}
	entries, _ := os.ReadDir(directory)
	if len(entries) != 1 {
		t.Fatalf("directory holds %d files, want only the record", len(entries))
	}
	if err := (FileAudit{Path: filepath.Join(directory, "missing", "audit.json")}).Write(&Report{}); err == nil {
		t.Fatal("writing into a missing directory succeeded")
	}
}
