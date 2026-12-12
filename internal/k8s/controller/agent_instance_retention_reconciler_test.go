// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
)

const retentionTestWindow = 24 * time.Hour

var retentionEpoch = time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

func retentionInstance(name, phase string, annotations map[string]string) *k8s.AgentInstance {
	return &k8s.AgentInstance{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-a", UID: types.UID("uid-" + name), Annotations: annotations},
		Spec:       k8s.AgentInstanceSpec{AgentRef: k8s.LocalObjectReference{Name: "support"}},
		Status:     k8s.AgentInstanceStatus{Phase: phase},
	}
}

func owned(extra map[string]string) map[string]string {
	annotations := map[string]string{actionrules.OwnerAnnotation: "alice@example.com"}
	for key, value := range extra {
		annotations[key] = value
	}
	return annotations
}

func stamped(at time.Time) map[string]string {
	return owned(map[string]string{actionrules.CompletedAtAnnotation: at.Format(time.RFC3339)})
}

type retentionFixture struct {
	client client.Client
	rec    *AgentInstanceRetentionReconciler
	clock  time.Time
}

func newRetentionFixture(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) *retentionFixture {
	t.Helper()
	f := &retentionFixture{clock: retentionEpoch}
	f.client = fake.NewClientBuilder().WithScheme(SetupScheme()).WithObjects(objects...).WithInterceptorFuncs(funcs).Build()
	f.rec = NewAgentInstanceRetentionReconciler(f.client, retentionTestWindow, nil)
	f.rec.now = func() time.Time { return f.clock }
	return f
}

func (f *retentionFixture) reconcile(t *testing.T, name string) ctrl.Result {
	t.Helper()
	result, err := f.rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: name}})
	if err != nil {
		t.Fatalf("reconcile %s: %v", name, err)
	}
	return result
}

func (f *retentionFixture) get(t *testing.T, name string) (*k8s.AgentInstance, bool) {
	t.Helper()
	var instance k8s.AgentInstance
	err := f.client.Get(context.Background(), client.ObjectKey{Namespace: "team-a", Name: name}, &instance)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return &instance, true
}

// A finished invocation is kept for the window and then removed. The window starts when the controller
// first sees the instance finished, which it records in an annotation only it can write, so a restart
// does not start it again and nobody else can move it.
func TestRetentionStartsTheWindowWhenTheInstanceIsFirstSeenFinishedAndDeletesAfterIt(t *testing.T) {
	for _, phase := range []string{"Ready", "Failed"} {
		f := newRetentionFixture(t, interceptor.Funcs{}, retentionInstance("done", phase, owned(nil)))
		result := f.reconcile(t, "done")
		instance, found := f.get(t, "done")
		if !found {
			t.Fatalf("%s: the instance was deleted when its window had only just begun", phase)
		}
		if got := instance.Annotations[actionrules.CompletedAtAnnotation]; got != retentionEpoch.Format(time.RFC3339) {
			t.Errorf("%s: completed-at %q, want the time it was first seen finished", phase, got)
		}
		if result.RequeueAfter != retentionTestWindow {
			t.Errorf("%s: requeue after %s, want the whole window", phase, result.RequeueAfter)
		}

		f.clock = retentionEpoch.Add(retentionTestWindow - time.Minute)
		if result := f.reconcile(t, "done"); result.RequeueAfter != time.Minute {
			t.Errorf("%s: a minute before the end, requeue after %s", phase, result.RequeueAfter)
		}
		if _, found := f.get(t, "done"); !found {
			t.Fatalf("%s: deleted before the window ended", phase)
		}

		f.clock = retentionEpoch.Add(retentionTestWindow)
		f.reconcile(t, "done")
		if _, found := f.get(t, "done"); found {
			t.Errorf("%s: not deleted when the window ended", phase)
		}
	}
}

// Only what the action API created is the platform's to remove. An instance made through the CRD path
// (a replica, an AgentJob's instance, one a person created directly) carries no owner and is never
// touched, and neither is one that has not finished.
func TestRetentionLeavesEverythingButFinishedActionInvocationsAlone(t *testing.T) {
	old := retentionEpoch.Add(-100 * 24 * time.Hour)
	f := newRetentionFixture(t, interceptor.Funcs{},
		retentionInstance("crd-ready", "Ready", map[string]string{"note": "x"}),
		retentionInstance("crd-failed", "Failed", nil),
		retentionInstance("running", "Running", stamped(old)),
		retentionInstance("pending", "Pending", stamped(old)),
		retentionInstance("no-phase", "", stamped(old)),
		retentionInstance("blank-owner", "Ready", map[string]string{actionrules.OwnerAnnotation: ""}),
	)
	for _, name := range []string{"crd-ready", "crd-failed", "running", "pending", "no-phase", "blank-owner"} {
		if result := f.reconcile(t, name); result.RequeueAfter != 0 {
			t.Errorf("%s: requeue after %s, want none", name, result.RequeueAfter)
		}
		instance, found := f.get(t, name)
		if !found {
			t.Errorf("%s was deleted", name)
			continue
		}
		if _, has := instance.Annotations[actionrules.CompletedAtAnnotation]; has && name != "running" && name != "pending" && name != "no-phase" {
			t.Errorf("%s was stamped", name)
		}
	}
}

// An instance that is already being deleted, or is gone, is left to its own deletion.
func TestRetentionIgnoresAnInstanceThatIsGoneOrBeingDeleted(t *testing.T) {
	now := metav1.NewTime(retentionEpoch)
	deleting := retentionInstance("deleting", "Ready", stamped(retentionEpoch.Add(-48*time.Hour)))
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"kognition.dev/test"}
	f := newRetentionFixture(t, interceptor.Funcs{}, deleting)
	f.reconcile(t, "deleting")
	f.reconcile(t, "never-existed")
	if instance, found := f.get(t, "deleting"); !found || instance.DeletionTimestamp == nil {
		t.Errorf("an instance already being deleted was touched: %+v", instance)
	}
}

// The window is one the platform recorded: an annotation that is in the future (a clock that jumped
// back, a value that should not exist) cannot extend it, and one that does not parse is written again.
func TestRetentionDoesNotTrustAStampInTheFutureOrOneThatDoesNotParse(t *testing.T) {
	f := newRetentionFixture(t, interceptor.Funcs{},
		retentionInstance("future", "Ready", stamped(retentionEpoch.Add(1000*time.Hour))),
		retentionInstance("garbage", "Ready", owned(map[string]string{actionrules.CompletedAtAnnotation: "yesterday-ish"})),
		retentionInstance("empty", "Ready", owned(map[string]string{actionrules.CompletedAtAnnotation: ""})),
	)
	if result := f.reconcile(t, "future"); result.RequeueAfter != retentionTestWindow {
		t.Errorf("a stamp in the future: requeue after %s, want one window from now", result.RequeueAfter)
	}
	if instance, _ := f.get(t, "future"); instance.Annotations[actionrules.CompletedAtAnnotation] != retentionEpoch.Format(time.RFC3339) {
		t.Errorf("a stamp in the future was kept: %q", instance.Annotations[actionrules.CompletedAtAnnotation])
	}
	for _, name := range []string{"garbage", "empty"} {
		f.reconcile(t, name)
		instance, found := f.get(t, name)
		if !found || instance.Annotations[actionrules.CompletedAtAnnotation] != retentionEpoch.Format(time.RFC3339) {
			t.Errorf("%s: the stamp was not written again: %+v", name, instance)
		}
	}
	f.clock = retentionEpoch.Add(retentionTestWindow)
	for _, name := range []string{"future", "garbage", "empty"} {
		f.reconcile(t, name)
		if _, found := f.get(t, name); found {
			t.Errorf("%s: still there a window after it was first seen", name)
		}
	}
}

// What is deleted is the incarnation that was looked at: a delete carries the UID, so an instance that
// was replaced under the same name since is not removed by a stale decision.
func TestRetentionDeletesOnlyTheIncarnationItSaw(t *testing.T) {
	var seen *client.DeleteOptions
	f := newRetentionFixture(t, interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		seen = &client.DeleteOptions{}
		seen.ApplyOptions(opts)
		return c.Delete(ctx, obj, opts...)
	}}, retentionInstance("done", "Ready", stamped(retentionEpoch.Add(-48*time.Hour))))
	f.reconcile(t, "done")
	if seen == nil || seen.Preconditions == nil || seen.Preconditions.UID == nil || *seen.Preconditions.UID != "uid-done" {
		t.Errorf("delete options %+v: no UID precondition", seen)
	}
}

// A write that lands on an instance changed since it was read must fail and retry, not overwrite.
func TestRetentionWritesWithAnOptimisticLockSoItCannotOverwriteAConcurrentChange(t *testing.T) {
	var patched bool
	f := newRetentionFixture(t, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		patched = true
		raw, err := patch.Data(obj)
		if err != nil {
			return err
		}
		if !strings.Contains(string(raw), "resourceVersion") {
			t.Errorf("the patch %s carries no resourceVersion, so it is not optimistic", raw)
		}
		return c.Patch(ctx, obj, patch, opts...)
	}}, retentionInstance("done", "Ready", owned(nil)))
	f.reconcile(t, "done")
	if !patched {
		t.Error("nothing was patched")
	}
}

func TestRetentionReportsWhatItCannotDoAndKeepsTheInstance(t *testing.T) {
	boom := errors.New("api server down")
	for name, funcs := range map[string]interceptor.Funcs{
		"get": {Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return boom
		}},
		"patch": {Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return boom
		}},
		"delete": {Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return boom }},
	} {
		instance := retentionInstance("done", "Ready", stamped(retentionEpoch.Add(-48*time.Hour)))
		if name == "patch" {
			instance = retentionInstance("done", "Ready", owned(nil))
		}
		f := newRetentionFixture(t, funcs, instance)
		if _, err := f.rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "done"}}); !errors.Is(err, boom) {
			t.Errorf("%s: error %v, want the cause so the controller retries", name, err)
		}
	}
	// A delete that finds it already gone is success.
	f := newRetentionFixture(t, interceptor.Funcs{Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
		return apierrors.NewNotFound(k8s.GroupVersion.WithResource("agentinstances").GroupResource(), "done")
	}}, retentionInstance("done", "Ready", stamped(retentionEpoch.Add(-48*time.Hour))))
	f.reconcile(t, "done")
}

func TestAgentInvocationRetentionSetting(t *testing.T) {
	for value, want := range map[string]time.Duration{"": 24 * time.Hour, " 48h ": 48 * time.Hour, "5m": 5 * time.Minute, "720h": 720 * time.Hour} {
		got, err := AgentInvocationRetention(value)
		if err != nil || got != want {
			t.Errorf("%q: %s, %v, want %s", value, got, err, want)
		}
	}
	// A result must outlive the time a client takes to fetch it, so a short window is refused, and so is
	// one that disables retention: the ADR keeps results for a configured window and deletes them.
	for _, value := range []string{"4m59s", "0", "0s", "-1h", "soon", "10"} {
		if _, err := AgentInvocationRetention(value); err == nil {
			t.Errorf("%q was accepted", value)
		}
	}
}
