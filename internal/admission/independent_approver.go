// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import "github.com/kognition-ai/kognition/api/v1alpha1"

// RefuseNonIndependentApproval says why an approval from approver cannot count for
// a gate that requires an independent approver, given who submitted the run (empty
// when no submitter was recorded). It returns "" when the approval may count.
func RefuseNonIndependentApproval(submitter, approver string) string {
	if submitter == "" {
		return "this gate requires an independent approver, but the run has no recorded submitter to compare with"
	}
	if approver == submitter {
		return "this gate requires an approver other than the person who submitted the run"
	}
	return ""
}

// GateCountsApproval reports whether an approval from approver counts toward a
// gate, given who submitted the run (empty when no submitter was recorded). It is
// the one rule the admission check, the standalone approval endpoint and the
// controller's tally share, so a vote one refuses is never counted by another.
// Only approvals are judged: a rejection by the submitter is the submitter
// withdrawing their own work.
func GateCountsApproval(gate v1alpha1.WorkflowApprovalGate, submitter, approver string) (bool, string) {
	if !gate.RequireIndependentApprover {
		return true, ""
	}
	if reason := RefuseNonIndependentApproval(submitter, approver); reason != "" {
		return false, reason
	}
	return true, ""
}
