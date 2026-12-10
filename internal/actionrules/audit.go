// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionrules

import "context"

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
)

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
	// Disposition and EvidenceRef are what a reconciliation concluded and the reference it gave.
	Disposition string
	EvidenceRef string
}

// AuditSink writes an AuditRecord durably. A decision or reconciliation is not made unless its
// record was written (the write-ahead rule of the platform's audit log), so an error stops it.
type AuditSink interface {
	RecordApprovalAction(ctx context.Context, record AuditRecord) error
}
