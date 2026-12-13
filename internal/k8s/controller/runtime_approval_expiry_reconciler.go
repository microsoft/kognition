// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/store"
)

// RuntimeApprovalExpiryReconciler ends the decision window of an approval nobody decided.
//
// An approval records Expired only when something acts on it: a late decision, or the invocation
// that retries the call. One that nobody touches stays Pending after its window, which kubectl shows
// as an approval a reviewer can still act on, and compaction, which collects only terminal
// approvals, never removes it. This reconciler writes the expiry at the end of the window, with the
// same function and the same clock-skew margin the store applies to a late decision, and then
// acknowledges it, because the decision evidence of an expiry is the status itself and no invocation
// is waiting to deliver it. An expiry that a late decision already recorded, and that nobody
// acknowledged, is acknowledged the same way.
type RuntimeApprovalExpiryReconciler struct {
	client client.Client
	store  *StoreAdapter
	logger *zap.Logger
}

func NewRuntimeApprovalExpiryReconciler(c client.Client, store *StoreAdapter, logger *zap.Logger) *RuntimeApprovalExpiryReconciler {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &RuntimeApprovalExpiryReconciler{client: c, store: store, logger: logger.Named("runtime-approval-expiry")}
}

// expiryRetry is how soon a pass that lost a race with another writer is repeated.
const expiryRetry = 2 * time.Second

func (r *RuntimeApprovalExpiryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	object := &k8s.RuntimeApproval{}
	if err := r.client.Get(ctx, req.NamespacedName, object); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	approval := runtimeApprovalFromKubernetes(object)
	if approval.Status.DecisionState == "" {
		// A create whose initial status write was interrupted. The lookup finishes it from the
		// immutable spec, so the approval then follows the same path as any other.
		recovered, err := r.store.GetRuntimeApprovalByInvocation(ctx, approval.Spec.Workspace, approval.Spec.InvocationID)
		if err != nil {
			return r.retryOnConflict(err, "recover RuntimeApproval initial status")
		}
		approval = recovered
	}
	switch approval.Status.DecisionState {
	case api.RuntimeApprovalDecisionPending:
		effectiveNow := r.store.runtimeApprovalNow().Add(r.store.runtimeApprovalClockSkew())
		if effectiveNow.Before(approval.Spec.ExpiresAt) {
			return ctrl.Result{RequeueAfter: approval.Spec.ExpiresAt.Sub(effectiveNow) + time.Second}, nil
		}
		expired, err := r.store.ExpireRuntimeApprovalDecision(ctx, approval.Spec.Workspace, approval.Spec.InvocationID, approval.ResourceVersion)
		if err != nil {
			return r.retryOnConflict(err, "expire RuntimeApproval")
		}
		return r.acknowledge(ctx, expired)
	case api.RuntimeApprovalDecisionExpired:
		return r.acknowledge(ctx, approval)
	}
	return ctrl.Result{}, nil
}

// acknowledge marks the evidence of an expiry delivered. It does nothing for any other decision: an
// approval that was decided in the meantime is not this reconciler's.
func (r *RuntimeApprovalExpiryReconciler) acknowledge(ctx context.Context, approval api.RuntimeApproval) (ctrl.Result, error) {
	if approval.Status.DecisionState != api.RuntimeApprovalDecisionExpired || approval.Status.DecisionEvidenceDelivered || approval.Status.DecisionAudit == nil {
		return ctrl.Result{}, nil
	}
	if _, err := r.store.AcknowledgeRuntimeApprovalDecisionAudit(ctx, approval.Spec.Workspace, approval.Spec.InvocationID, approval.ResourceVersion, approval.Status.DecisionAudit.ID); err != nil {
		return r.retryOnConflict(err, "acknowledge RuntimeApproval expiry")
	}
	r.logger.Info("a RuntimeApproval nobody decided expired", zap.String("namespace", approval.Spec.Workspace), zap.String("name", approval.Name))
	return ctrl.Result{}, nil
}

func (r *RuntimeApprovalExpiryReconciler) retryOnConflict(err error, action string) (ctrl.Result, error) {
	if errors.Is(err, store.ErrConflict) {
		return ctrl.Result{RequeueAfter: expiryRetry}, nil
	}
	return ctrl.Result{}, fmt.Errorf("%s: %w", action, err)
}

func (r *RuntimeApprovalExpiryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("runtimeapproval-expiry").
		For(&k8s.RuntimeApproval{}).
		Complete(r)
}
