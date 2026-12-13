// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
	"github.com/kognition-ai/kognition/internal/store"
)

func pendingApprovalFixture(t *testing.T, c client.Client, invocationID string) (*StoreAdapter, api.RuntimeApproval, time.Time) {
	t.Helper()
	adapter := newRuntimeApprovalTestStore(t, c)
	adapter.ConfigureRuntimeApprovalBindingKeys(kubernetesRuntimeApprovalTestKeys(t))
	_, approval, err := adapter.CreateOrGetRuntimeApproval(context.Background(), kubernetesRuntimeApprovalFixture(t, invocationID, api.RuntimeApprovalDecisionPending), kubernetesRuntimeApprovalPayload, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if approval.Status.DecisionState != api.RuntimeApprovalDecisionPending {
		t.Fatalf("fixture decision = %q, want Pending", approval.Status.DecisionState)
	}
	return adapter, approval, approval.Spec.ExpiresAt
}

func expiryRequest(approval api.RuntimeApproval) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: approval.Name}}
}

func liveApproval(t *testing.T, c client.Client, approval api.RuntimeApproval) *k8s.RuntimeApproval {
	t.Helper()
	live := &k8s.RuntimeApproval{}
	if err := c.Get(context.Background(), expiryRequest(approval).NamespacedName, live); err != nil {
		t.Fatal(err)
	}
	return live
}

// A pending approval nobody decides must not stay Pending forever: kubectl shows it as something a
// reviewer can still act on, and compaction only collects terminal approvals.
func TestRuntimeApprovalExpiryExpiresAnUndecidedApprovalOnceItsWindowPasses(t *testing.T) {
	c := newFakeClient(t)
	adapter, approval, expiresAt := pendingApprovalFixture(t, c, "expire-undecided")
	reconciler := NewRuntimeApprovalExpiryReconciler(c, adapter, nil)

	adapter.now = func() time.Time { return expiresAt.Add(time.Minute) }
	result, err := reconciler.Reconcile(context.Background(), expiryRequest(approval))
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("Reconcile() = %+v, %v", result, err)
	}
	live := liveApproval(t, c, approval)
	if live.Status.DecisionState != api.RuntimeApprovalDecisionExpired || live.Status.ExecutionState != api.RuntimeApprovalExecutionNotStarted {
		t.Fatalf("decision %q execution %q, want Expired and NotStarted", live.Status.DecisionState, live.Status.ExecutionState)
	}
	if live.Status.DecisionAudit == nil || live.Status.DecidedAt == nil {
		t.Fatalf("an expiry must carry its audit evidence: %+v", live.Status)
	}
	if live.Status.DecidedBySubject != "" || live.Status.DecidedByIssuer != "" {
		t.Errorf("an expiry is nobody's decision, but it names %q", live.Status.DecidedBySubject)
	}
	if !live.Status.DecisionEvidenceDelivered {
		t.Error("the expiry was not acknowledged, so compaction can never collect it")
	}
}

func TestRuntimeApprovalExpiryWaitsForTheWindowAndRequeuesForItsEnd(t *testing.T) {
	c := newFakeClient(t)
	adapter, approval, expiresAt := pendingApprovalFixture(t, c, "expire-early")
	reconciler := NewRuntimeApprovalExpiryReconciler(c, adapter, nil)

	// The store treats an approval as expired a clock-skew margin early, so the wait ends then.
	skew := adapter.runtimeApprovalClockSkew()
	adapter.now = func() time.Time { return expiresAt.Add(-skew - 40*time.Second) }
	result, err := reconciler.Reconcile(context.Background(), expiryRequest(approval))
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter < 40*time.Second || result.RequeueAfter > 45*time.Second {
		t.Fatalf("RequeueAfter = %v, want about 40s", result.RequeueAfter)
	}
	if live := liveApproval(t, c, approval); live.Status.DecisionState != api.RuntimeApprovalDecisionPending {
		t.Fatalf("an approval inside its window became %q", live.Status.DecisionState)
	}
}

func TestRuntimeApprovalExpiryLeavesADecidedApprovalAlone(t *testing.T) {
	c := newFakeClient(t)
	adapter, approval, expiresAt := pendingApprovalFixture(t, c, "expire-decided")
	if _, _, err := adapter.DecideRuntimeApproval(context.Background(), "team-a", "expire-decided", store.RuntimeApprovalDecision{
		Decision: api.RuntimeApprovalDecisionApproved, ExpectedResourceVersion: approval.ResourceVersion, Issuer: "https://issuer.example", Subject: "operator-1",
	}); err != nil {
		t.Fatal(err)
	}
	adapter.now = func() time.Time { return expiresAt.Add(time.Hour) }
	result, err := NewRuntimeApprovalExpiryReconciler(c, adapter, nil).Reconcile(context.Background(), expiryRequest(approval))
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("Reconcile() = %+v, %v", result, err)
	}
	live := liveApproval(t, c, approval)
	if live.Status.DecisionState != api.RuntimeApprovalDecisionApproved || live.Status.DecisionEvidenceDelivered {
		t.Fatalf("a decided approval was changed: decision %q delivered %v", live.Status.DecisionState, live.Status.DecisionEvidenceDelivered)
	}
}

// A late decision is recorded as Expired by the decision itself, and the invocation that would
// acknowledge it may be gone. Without this the approval is terminal but never collected.
func TestRuntimeApprovalExpiryAcknowledgesAnExpiryThatNobodyAcknowledged(t *testing.T) {
	c := newFakeClient(t)
	adapter, approval, expiresAt := pendingApprovalFixture(t, c, "expire-late-decision")
	adapter.now = func() time.Time { return expiresAt.Add(time.Minute) }
	if _, _, err := adapter.DecideRuntimeApproval(context.Background(), "team-a", "expire-late-decision", store.RuntimeApprovalDecision{
		Decision: api.RuntimeApprovalDecisionApproved, ExpectedResourceVersion: approval.ResourceVersion, Issuer: "https://issuer.example", Subject: "operator-1",
	}); err != nil {
		t.Fatal(err)
	}
	if live := liveApproval(t, c, approval); live.Status.DecisionState != api.RuntimeApprovalDecisionExpired || live.Status.DecisionEvidenceDelivered {
		t.Fatalf("setup: decision %q delivered %v", live.Status.DecisionState, live.Status.DecisionEvidenceDelivered)
	}
	if _, err := NewRuntimeApprovalExpiryReconciler(c, adapter, nil).Reconcile(context.Background(), expiryRequest(approval)); err != nil {
		t.Fatal(err)
	}
	if live := liveApproval(t, c, approval); !live.Status.DecisionEvidenceDelivered || live.Status.DecisionState != api.RuntimeApprovalDecisionExpired {
		t.Fatalf("decision %q delivered %v", live.Status.DecisionState, live.Status.DecisionEvidenceDelivered)
	}
}

// The chart gives the controller get and update on runtimeapprovals/status and deliberately no patch
// (helm-regression-tests.ps1 asserts it). The expiry path must work within that grant, which a fake
// client that accepts every verb cannot show.
type statusPatchForbiddenClient struct{ client.Client }

func (c statusPatchForbiddenClient) Status() client.SubResourceWriter {
	return statusPatchForbiddenWriter{c.Client.Status()}
}

type statusPatchForbiddenWriter struct{ client.SubResourceWriter }

func (statusPatchForbiddenWriter) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	return apierrors.NewForbidden(schema.GroupResource{Group: "kognition.dev", Resource: "runtimeapprovals/status"}, "", errors.New("the controller may not patch status"))
}

func TestRuntimeApprovalExpiryNeedsOnlyTheControllersStatusUpdateGrant(t *testing.T) {
	base := newFakeClient(t)
	adapter, approval, expiresAt := pendingApprovalFixture(t, base, "expire-update-only")
	restricted := statusPatchForbiddenClient{base}
	adapter.client = restricted
	adapter.now = func() time.Time { return expiresAt.Add(time.Minute) }
	if _, err := NewRuntimeApprovalExpiryReconciler(restricted, adapter, nil).Reconcile(context.Background(), expiryRequest(approval)); err != nil {
		t.Fatalf("Reconcile() under the controller's grant: %v", err)
	}
	if live := liveApproval(t, base, approval); live.Status.DecisionState != api.RuntimeApprovalDecisionExpired || !live.Status.DecisionEvidenceDelivered {
		t.Fatalf("decision %q delivered %v", live.Status.DecisionState, live.Status.DecisionEvidenceDelivered)
	}
}

// A create whose initial status write failed leaves an approval with no decision state at all. The
// reconciler must recover it the way a lookup does; skipping it would leave an abandoned approval
// that never expires and never compacts.
func abandonedApprovalFixture(t *testing.T, invocationID string) (client.Client, *StoreAdapter, api.RuntimeApproval) {
	t.Helper()
	base := newFakeClient(t)
	adapter := newRuntimeApprovalTestStore(t, &runtimeApprovalSuccessfulErrorClient{Client: base, failBefore: true})
	adapter.ConfigureRuntimeApprovalBindingKeys(kubernetesRuntimeApprovalTestKeys(t))
	if _, _, err := adapter.CreateOrGetRuntimeApproval(context.Background(), kubernetesRuntimeApprovalFixture(t, invocationID, api.RuntimeApprovalDecisionPending), kubernetesRuntimeApprovalPayload, time.Minute); err == nil {
		t.Fatal("create with an interrupted status initialization unexpectedly succeeded")
	}
	abandoned := &k8s.RuntimeApproval{}
	if err := base.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: runtimeapproval.CanonicalName("team-a", invocationID)}, abandoned); err != nil {
		t.Fatal(err)
	}
	if abandoned.Status.DecisionState != "" {
		t.Fatalf("setup: the approval was initialized (%q)", abandoned.Status.DecisionState)
	}
	return base, adapter, runtimeApprovalFromKubernetes(abandoned)
}

func TestRuntimeApprovalExpiryExpiresAnApprovalWhoseCreationWasInterrupted(t *testing.T) {
	c, adapter, approval := abandonedApprovalFixture(t, "expire-abandoned")
	adapter.now = func() time.Time { return approval.Spec.ExpiresAt.Add(time.Minute) }
	if _, err := NewRuntimeApprovalExpiryReconciler(c, adapter, nil).Reconcile(context.Background(), expiryRequest(approval)); err != nil {
		t.Fatal(err)
	}
	if live := liveApproval(t, c, approval); live.Status.DecisionState != api.RuntimeApprovalDecisionExpired || !live.Status.DecisionEvidenceDelivered {
		t.Fatalf("decision %q delivered %v", live.Status.DecisionState, live.Status.DecisionEvidenceDelivered)
	}
}

func TestRuntimeApprovalExpiryRecoversTheStatusOfAnInterruptedApprovalInsideItsWindow(t *testing.T) {
	c, adapter, approval := abandonedApprovalFixture(t, "recover-abandoned")
	adapter.now = func() time.Time { return approval.Spec.CreatedAt }
	result, err := NewRuntimeApprovalExpiryReconciler(c, adapter, nil).Reconcile(context.Background(), expiryRequest(approval))
	if err != nil || result.RequeueAfter <= 0 {
		t.Fatalf("Reconcile() = %+v, %v; want a requeue for the end of the window", result, err)
	}
	if live := liveApproval(t, c, approval); live.Status.DecisionState != api.RuntimeApprovalDecisionPending {
		t.Fatalf("decision %q, want the recovered Pending", live.Status.DecisionState)
	}
}

func TestRuntimeApprovalExpiryIgnoresAMissingApproval(t *testing.T) {
	c := newFakeClient(t)
	adapter := newRuntimeApprovalTestStore(t, c)
	result, err := NewRuntimeApprovalExpiryReconciler(c, adapter, nil).Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "ra-gone"}})
	if err != nil || result != (ctrl.Result{}) {
		t.Fatalf("Reconcile() = %+v, %v", result, err)
	}
}

// The point of expiring it: the compaction reconciler then collects it, leaving a tombstone and no
// live object.
func TestAnExpiredUndecidedApprovalIsThenCompacted(t *testing.T) {
	ctx := context.Background()
	c := newFakeClient(t)
	adapter, approval, expiresAt := pendingApprovalFixture(t, c, "expire-then-compact")
	adapter.now = func() time.Time { return expiresAt.Add(time.Minute) }
	if _, err := NewRuntimeApprovalExpiryReconciler(c, adapter, nil).Reconcile(ctx, expiryRequest(approval)); err != nil {
		t.Fatal(err)
	}
	// The first pass adds the compaction finalizer to an object that lacks one; the second compacts.
	compaction := NewRuntimeApprovalCompactionReconciler(c, adapter, nil, DefaultRuntimeApprovalTombstoneRetention)
	for range 2 {
		if _, err := compaction.Reconcile(ctx, expiryRequest(approval)); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Get(ctx, expiryRequest(approval).NamespacedName, &k8s.RuntimeApproval{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the expired approval was not compacted: %v", err)
	}
	tombstone := &k8s.RuntimeApprovalTombstone{}
	if err := c.Get(ctx, expiryRequest(approval).NamespacedName, tombstone); err != nil || tombstone.Spec.DecisionState != api.RuntimeApprovalDecisionExpired {
		t.Fatalf("tombstone = %+v, error %v", tombstone.Spec, err)
	}
}
