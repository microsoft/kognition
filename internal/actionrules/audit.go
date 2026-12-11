// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionrules

import (
	"context"
	"errors"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
)

// What the platform's audit log is told when a person decides or reconciles an approval (ADR-0035
// decision 8). The decision's own evidence lives in the approval, which is compacted after its
// retention; this record outlives it and names the person in the log an auditor reads.
const (
	AuditActionApprove   = "approve"
	AuditActionReject    = "reject"
	AuditActionReconcile = "reconcile"

	// AuditOutcomeAttempt is written before the change, once the person is authorized. Like the
	// admission audit it is attempt evidence: the approval itself says whether the change landed.
	AuditOutcomeAttempt = "attempt"
	// AuditOutcomeRefused is a decision the shared rules refused after authorizing the person.
	AuditOutcomeRefused = "refused"

	// AuditReasonIndependentApproverRequired is the reason an owner's approval is refused when the
	// approval's autonomy class requires an independent approver.
	AuditReasonIndependentApproverRequired = "independent-approver-required"
	// AuditReasonInitiatorCannotDecide is the reason the initiator of a workflow run is refused a
	// decision on the approval it raised.
	AuditReasonInitiatorCannotDecide = "initiator-cannot-decide"
	// AuditReasonOwnerUnknown is the reason an approval is refused when the approval's autonomy class
	// requires an independent approver and nobody can say who owns the invocation.
	AuditReasonOwnerUnknown = "owner-unknown"
)

// decisionAuditAction is the audit action for a stored decision value.
func decisionAuditAction(decision string) string {
	if decision == api.RuntimeApprovalDecisionApproved {
		return AuditActionApprove
	}
	return AuditActionReject
}

// AuditRecord is one authorized decision or reconciliation, or a refusal of one.
type AuditRecord struct {
	Action     string
	Outcome    string
	ReasonCode string
	// Caller is the person, whichever channel the request arrived through.
	Caller                  Caller
	Channel                 string
	Namespace               string
	Name                    string
	InvocationID            string
	ExpectedResourceVersion int64
	// SelfApproved is whether the person owns the invocation, for a decision.
	SelfApproved bool
	// OwnerUnknown is whether nobody could be named as the owner of the invocation, for a decision.
	OwnerUnknown bool
	// Disposition and EvidenceRef are what a reconciliation concluded and the reference it gave.
	Disposition string
	EvidenceRef string
}

// AuditSink writes an AuditRecord durably. A decision or reconciliation is not made unless its
// record was written (the write-ahead rule of the platform's audit log), so an error stops it.
// A sink that deliberately writes nothing (it deduplicates an identical refusal) returns
// ErrRecordSkipped: that is not a failure and the call goes on, but nothing was recorded, which the
// attempt limit needs to know. A sink that failed and knows for certain that nothing was persisted
// wraps its error with ErrRecordNotWritten. Any other error leaves it unknown whether the record
// landed (a cancelled context, a timeout or a reset connection can all fail a write the server has
// already committed), and the attempt limit then keeps the call's place: giving it back would let a
// record that exists go uncounted.
type AuditSink interface {
	RecordApprovalAction(ctx context.Context, record AuditRecord) error
}

// ErrRecordSkipped is what a sink returns when it wrote nothing on purpose.
var ErrRecordSkipped = errors.New("audit record skipped")

// ErrRecordNotWritten marks a sink's error as one where nothing was persisted for certain: the
// record was refused before any write was attempted, or the store definitely rejected it.
var ErrRecordNotWritten = errors.New("audit record not written")
