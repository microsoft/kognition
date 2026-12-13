// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap/zaptest"

	"github.com/kognition-ai/kognition/api/v1alpha1"
)

type failingTrustRecorder struct {
	err   error
	calls int
}

func (f *failingTrustRecorder) RecordAgentInstanceOutcome(context.Context, *v1alpha1.AgentInstance) error {
	f.calls++
	return f.err
}

func deletingInstance(t *testing.T, s *memStore, phase v1alpha1.Phase, deletingFor time.Duration, mutate func(*v1alpha1.AgentInstance)) {
	t.Helper()
	instance := makeInstance("default", "finished", "my-agent", phase)
	instance.ObjectMeta.Finalizers = []string{AgentInstanceFinalizer}
	at := time.Now().UTC().Add(-deletingFor)
	instance.ObjectMeta.DeletionTimestamp = &at
	if mutate != nil {
		mutate(&instance)
	}
	storeInstance(t, s, instance)
}

func reconcileDeleting(t *testing.T, r *AgentInstanceReconciler) Result {
	t.Helper()
	result, err := r.Reconcile(context.Background(), Request{Namespace: "default", Name: "finished", Kind: agentInstanceKind})
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	return result
}

func finalizerHeld(t *testing.T, s *memStore) bool {
	t.Helper()
	return hasFinalizer(getInstance(t, s, "default", "finished").ObjectMeta.Finalizers, AgentInstanceFinalizer)
}

// A finished instance records what it used and how it went in a step after its phase is persisted, and
// that step can still be retrying when the instance is deleted (a person's delete, or the retention
// window of an action API invocation). Removing the finalizer then would lose the settlement and the
// trust outcome, so deletion finishes the accounting first.
func TestAgentInstanceDeletionFinishesTerminalAccountingFirst(t *testing.T) {
	for _, phase := range []v1alpha1.Phase{v1alpha1.PhaseReady, v1alpha1.PhaseFailed} {
		s := newMemStore()
		quota := &recordingInstanceQuota{}
		r := NewAgentInstanceReconcilerWithDispatcher(s, &mockDispatcher{}, zaptest.NewLogger(t))
		r.SetQuotaEnforcer(quota)
		deletingInstance(t, s, phase, time.Second, func(i *v1alpha1.AgentInstance) {
			i.Status.TokenUsage = &v1alpha1.TokenUsage{PromptTokens: 7, CompletionTokens: 9}
		})
		reconcileDeleting(t, r)
		if quota.settles != 1 || quota.actualInput != 7 || quota.actualOutput != 9 {
			t.Errorf("%s: settlements %d (%d in, %d out), want the usage settled once", phase, quota.settles, quota.actualInput, quota.actualOutput)
		}
		if finalizerHeld(t, s) {
			t.Errorf("%s: the finalizer was kept after the accounting succeeded", phase)
		}
	}
}

// While the accounting cannot be completed the finalizer stays, and the reconcile is retried, so the
// usage is not lost; it does not return an error for what it will simply try again.
func TestAgentInstanceDeletionWaitsWhileTerminalAccountingFails(t *testing.T) {
	for name, wire := range map[string]func(r *AgentInstanceReconciler){
		"quota settlement": func(r *AgentInstanceReconciler) {
			r.SetQuotaEnforcer(&recordingInstanceQuota{settleErr: errors.New("ledger down")})
		},
		"trust recording": func(r *AgentInstanceReconciler) {
			r.SetTrustRecorder(&failingTrustRecorder{err: errors.New("store down")})
		},
	} {
		s := newMemStore()
		r := NewAgentInstanceReconcilerWithDispatcher(s, &mockDispatcher{}, zaptest.NewLogger(t))
		wire(r)
		deletingInstance(t, s, v1alpha1.PhaseReady, time.Minute, nil)
		result := reconcileDeleting(t, r)
		if !finalizerHeld(t, s) {
			t.Errorf("%s: the finalizer was removed while the accounting was failing", name)
		}
		if result.RequeueAfter <= 0 {
			t.Errorf("%s: result %+v, want a retry", name, result)
		}
	}
}

// What cannot be completed must not hold a namespace's deletion forever: after a grace period the
// finalizer goes, with a warning, as it did before the accounting was part of deletion.
func TestAgentInstanceDeletionGivesUpOnTerminalAccountingAfterAGracePeriod(t *testing.T) {
	s := newMemStore()
	quota := &recordingInstanceQuota{settleErr: errors.New("ledger gone")}
	r := NewAgentInstanceReconcilerWithDispatcher(s, &mockDispatcher{}, zaptest.NewLogger(t))
	r.SetQuotaEnforcer(quota)
	deletingInstance(t, s, v1alpha1.PhaseReady, terminalAccountingGrace+time.Minute, nil)
	reconcileDeleting(t, r)
	if finalizerHeld(t, s) {
		t.Error("the finalizer is still held after the grace period")
	}
	if quota.settles != 1 {
		t.Errorf("settlements = %d: it must try once more before giving up", quota.settles)
	}
}

// A session that never finished has nothing to settle at this point, and an instance whose usage is
// already marked uncertain keeps its reservation deliberately; deletion must not change either.
func TestAgentInstanceDeletionLeavesUnfinishedAndUncertainInstancesAlone(t *testing.T) {
	for name, test := range map[string]struct {
		phase  v1alpha1.Phase
		mutate func(*v1alpha1.AgentInstance)
	}{
		"running": {v1alpha1.PhaseRunning, nil},
		"pending": {v1alpha1.PhasePending, nil},
		"usage accounting uncertain": {v1alpha1.PhaseFailed, func(i *v1alpha1.AgentInstance) {
			i.Status.Conditions = []v1alpha1.Condition{{Type: "Ready", Status: "False", Reason: "UsageAccountingUncertain"}}
		}},
	} {
		s := newMemStore()
		quota := &recordingInstanceQuota{settleErr: errors.New("must not be asked")}
		r := NewAgentInstanceReconcilerWithDispatcher(s, &mockDispatcher{}, zaptest.NewLogger(t))
		r.SetQuotaEnforcer(quota)
		deletingInstance(t, s, test.phase, time.Second, test.mutate)
		reconcileDeleting(t, r)
		if quota.settles != 0 {
			t.Errorf("%s: %d settlements", name, quota.settles)
		}
		if finalizerHeld(t, s) {
			t.Errorf("%s: the finalizer was kept", name)
		}
	}
}
