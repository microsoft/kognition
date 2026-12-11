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
	// Channel is how the request arrived, set by the endpoint that took it, never by the caller.
	Channel string
}

// Validate checks the request is well formed. It reads nothing and decides nothing, so an entry
// point can call it before it authenticates the caller.
func (r ReconcileRequest) Validate() *Error {
	if !validApprovalTarget(r.Namespace, r.Name, r.InvocationID) || r.ExpectedResourceVersion <= 0 {
		return &Error{Kind: KindInvalid, Message: "invalid RuntimeApproval target"}
	}
	if !runtimeapproval.ValidDecisionChannel(r.Channel) {
		return &Error{Kind: KindInvalid, Message: "invalid channel"}
	}
	if err := runtimeapproval.ValidateReconciliationDisposition(r.Disposition); err != nil {
		return &Error{Kind: KindInvalid, Message: "invalid reconciliation disposition"}
	}
	if length := len(r.EvidenceRef); length < 1 || length > MaxReconciliationEvidenceRef || !PrintableText(r.EvidenceRef) {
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
	audit     AuditSink
	facts     ApprovalFactsLookup
	attempts  AttemptLimiter
}

// WithAttemptLimit bounds how many reconciliations one person may have recorded against one
// approval, per window, as for decisions (see AttemptLimiter). It has an effect only with an audit
// sink.
func (r *ApprovalReconciler) WithAttemptLimit(limiter AttemptLimiter) *ApprovalReconciler {
	r.attempts = limiter
	return r
}

// WithFacts lets the reconciler see the approval before it acts, for two things only: an approval
// that does not exist is a 404, and one whose execution is not Uncertain is a conflict, answered
// here without reaching the store. Only a call that can change the approval is recorded and
// written, so nothing is recorded for a target that is not there, and a state that changes between
// this read and the write cannot land a reconciliation that has no record.
func (r *ApprovalReconciler) WithFacts(facts ApprovalFactsLookup) *ApprovalReconciler {
	r.facts = facts
	return r
}

// WithAudit makes the reconciler record each authorized reconciliation in the platform's audit log
// before anything is written. Reconciliation had no record at all until this: its status holds only
// who reconciled it, and the approval is compacted after its retention.
func (r *ApprovalReconciler) WithAudit(audit AuditSink) *ApprovalReconciler {
	r.audit = audit
	return r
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
	if !validCaller(caller) {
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
		return api.RuntimeApproval{}, &Error{Kind: KindUnavailable, Message: "authorization unavailable", Cause: err}
	}
	if !allowed {
		return api.RuntimeApproval{}, &Error{Kind: KindForbidden, Message: "forbidden"}
	}
	if r.facts != nil {
		facts, err := r.facts.ApprovalFacts(ctx, request.Namespace, request.InvocationID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return api.RuntimeApproval{}, &Error{Kind: KindNotFound, Message: "RuntimeApproval not found"}
		case err != nil:
			return api.RuntimeApproval{}, &Error{Kind: KindUnavailable, Message: "approval lookup unavailable", Cause: err}
		}
		// Only an Uncertain execution can be reconciled; the store refuses the rest as a conflict.
		if facts.Current.ExecutionState != api.RuntimeApprovalExecutionUncertain {
			return api.RuntimeApproval{}, &Error{Kind: KindConflict, Message: "RuntimeApproval conflict"}
		}
		// And only at its current version: a call at another is a conflict here, before it is recorded,
		// so repeating it cannot fill the audit log. The store enforces the version too.
		if facts.ResourceVersion > 0 && request.ExpectedResourceVersion != facts.ResourceVersion {
			return api.RuntimeApproval{}, &Error{Kind: KindConflict, Message: "RuntimeApproval conflict"}
		}
	}
	if refusal := limitedRecord(ctx, r.audit, r.attempts, AuditRecord{Action: AuditActionReconcile, Outcome: AuditOutcomeAttempt, Caller: caller, Channel: request.Channel,
		Namespace: request.Namespace, Name: request.Name, InvocationID: request.InvocationID, ExpectedResourceVersion: request.ExpectedResourceVersion,
		Disposition: request.Disposition, EvidenceRef: request.EvidenceRef}); refusal != nil {
		return api.RuntimeApproval{}, refusal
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
		return api.RuntimeApproval{}, &Error{Kind: KindInternal, Message: "reconciliation failed", Cause: err}
	}
}
