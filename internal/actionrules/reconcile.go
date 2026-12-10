// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionrules

import (
	"context"
	"errors"
	"strings"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
	"github.com/kognition-ai/kognition/internal/store"
)

// MaxReconciliationEvidenceRef bounds the evidence reference a reconciliation carries.
const MaxReconciliationEvidenceRef = 512

// ReconciliationStore records an operator's reconciliation of an Uncertain execution.
type ReconciliationStore interface {
	ReconcileRuntimeApprovalExecution(ctx context.Context, namespace, invocationID string, expectedResourceVersion int64, disposition, evidenceRef, issuer, subject string) (api.RuntimeApproval, error)
}

// ReconcileRequest names the approval, what the operator concluded, the evidence for it and the
// version they saw.
type ReconcileRequest struct {
	Namespace               string
	Name                    string
	InvocationID            string
	Disposition             string
	EvidenceRef             string
	ExpectedResourceVersion int64
}

// Validate checks the request is well formed. It reads nothing and decides nothing, so an entry
// point can call it before it authenticates the caller.
func (r ReconcileRequest) Validate() *Error {
	if r.Namespace == "" || r.Name == "" || r.InvocationID == "" || r.ExpectedResourceVersion <= 0 || r.Name != runtimeapproval.CanonicalName(r.Namespace, r.InvocationID) {
		return &Error{Kind: KindInvalid, Message: "invalid RuntimeApproval target"}
	}
	if err := runtimeapproval.ValidateReconciliationDisposition(r.Disposition); err != nil {
		return &Error{Kind: KindInvalid, Message: "invalid reconciliation disposition"}
	}
	if length := len(r.EvidenceRef); length < 1 || length > MaxReconciliationEvidenceRef {
		return &Error{Kind: KindInvalid, Message: "invalid reconciliation evidence reference"}
	}
	return nil
}

// ApprovalReconciler reconciles an approval for a Caller. It is the one reconciliation function
// that every channel calls, as ApprovalDecider is for decisions.
type ApprovalReconciler struct {
	reviewer  Reviewer
	store     ReconciliationStore
	forbidden map[string]struct{}
}

// NewApprovalReconciler builds the reconciler. forbiddenSubjects can never reconcile an approval.
func NewApprovalReconciler(reviewer Reviewer, reconciliations ReconciliationStore, forbiddenSubjects ...string) *ApprovalReconciler {
	forbidden := make(map[string]struct{}, len(forbiddenSubjects))
	for _, subject := range forbiddenSubjects {
		if subject = strings.TrimSpace(subject); subject != "" {
			forbidden[subject] = struct{}{}
		}
	}
	return &ApprovalReconciler{reviewer: reviewer, store: reconciliations, forbidden: forbidden}
}

// Reconcile validates the request, refuses a forbidden subject, asks the cluster whether the
// caller holds `reconcile` on the approval's `reconcile` subresource, and records the
// reconciliation with the token-review issuer and the caller's username. Nothing is written
// unless every check passed.
func (r *ApprovalReconciler) Reconcile(ctx context.Context, caller Caller, request ReconcileRequest) (api.RuntimeApproval, *Error) {
	if refusal := request.Validate(); refusal != nil {
		return api.RuntimeApproval{}, refusal
	}
	if caller.Username == "" {
		return api.RuntimeApproval{}, &Error{Kind: KindUnauthenticated, Message: "invalid credentials"}
	}
	if _, forbidden := r.forbidden[caller.Username]; forbidden {
		return api.RuntimeApproval{}, &Error{Kind: KindForbidden, Message: "forbidden"}
	}
	if r.reviewer == nil {
		return api.RuntimeApproval{}, &Error{Kind: KindUnavailable, Message: "authorization unavailable"}
	}
	allowed, err := r.reviewer.Allowed(ctx, caller, Access{
		Namespace: request.Namespace, Group: apiGroup, Resource: "runtimeapprovals", Subresource: "reconcile", Verb: "reconcile", Name: request.Name,
	})
	if err != nil {
		return api.RuntimeApproval{}, &Error{Kind: KindUnavailable, Message: "authorization unavailable"}
	}
	if !allowed {
		return api.RuntimeApproval{}, &Error{Kind: KindForbidden, Message: "forbidden"}
	}
	approval, err := r.store.ReconcileRuntimeApprovalExecution(ctx, request.Namespace, request.InvocationID, request.ExpectedResourceVersion, request.Disposition, request.EvidenceRef, TokenReviewIssuer, caller.Username)
	switch {
	case err == nil:
		return approval, nil
	case errors.Is(err, store.ErrNotFound):
		return api.RuntimeApproval{}, &Error{Kind: KindNotFound, Message: "RuntimeApproval not found"}
	case errors.Is(err, store.ErrConflict):
		return api.RuntimeApproval{}, &Error{Kind: KindConflict, Message: "RuntimeApproval conflict"}
	default:
		return api.RuntimeApproval{}, &Error{Kind: KindInternal, Message: "reconciliation failed"}
	}
}
