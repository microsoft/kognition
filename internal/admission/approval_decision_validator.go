// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/store"
)

// ApprovalDecisionValidator enforces two invariants on ApprovalDecision objects:
//  1. On CREATE, Spec.Approver must match the authenticated request user. This
//     prevents one identity from forging another user's vote toward the gate
//     quorum.
//  2. On UPDATE, Spec is immutable. Re-voting requires creating a new
//     ApprovalDecision (which preserves the audit trail).
//
// The Approver==user check is skipped when the API is running without
// authentication. Kubernetes webhooks and authenticated standalone requests
// both populate UserInfo.
type ApprovalDecisionValidator struct {
	runs store.Store
}

// NewApprovalDecisionValidator creates a new ApprovalDecisionValidator.
func NewApprovalDecisionValidator() *ApprovalDecisionValidator {
	return &ApprovalDecisionValidator{}
}

// WithRunReader lets the validator read the WorkflowRun a vote is for, so that a
// gate that requires an independent approver can refuse the run's submitter.
// Without a reader that check is skipped.
func (v *ApprovalDecisionValidator) WithRunReader(runs store.Store) *ApprovalDecisionValidator {
	v.runs = runs
	return v
}

func (v *ApprovalDecisionValidator) Name() string { return "approvaldecision-validator" }

func (v *ApprovalDecisionValidator) Handles(kind string, op Operation) bool {
	return kind == "ApprovalDecision" && (op == OperationCreate || op == OperationUpdate)
}

func (v *ApprovalDecisionValidator) Validate(ctx context.Context, req *Request) *Response {
	var ad v1alpha1.ApprovalDecision
	if err := json.Unmarshal(req.Object, &ad); err != nil {
		return &Response{Allowed: false, Reason: fmt.Sprintf("invalid ApprovalDecision JSON: %v", err)}
	}

	switch req.Operation {
	case OperationCreate:
		if ad.Spec.Approver == "" {
			return &Response{Allowed: false, Reason: "spec.approver is required"}
		}
		if req.UserInfo.Username != "" && ad.Spec.Approver != req.UserInfo.Username {
			return &Response{Allowed: false, Reason: fmt.Sprintf(
				"spec.approver (%q) must match the requesting user (%q)",
				ad.Spec.Approver, req.UserInfo.Username,
			)}
		}
		if ad.Spec.Decision == v1alpha1.ApprovalDecisionApprove && v.runs != nil {
			namespace := req.Namespace
			if namespace == "" {
				namespace = ad.ObjectMeta.Namespace
			}
			if response := v.checkIndependence(ctx, namespace, &ad); response != nil {
				return response
			}
		}
	case OperationUpdate:
		var old v1alpha1.ApprovalDecision
		if err := json.Unmarshal(req.OldObject, &old); err != nil {
			return &Response{Allowed: false, Reason: fmt.Sprintf("invalid old ApprovalDecision JSON: %v", err)}
		}
		if !reflect.DeepEqual(ad.Spec, old.Spec) {
			return &Response{Allowed: false, Reason: "ApprovalDecision.spec is immutable"}
		}
		if ad.ObjectMeta.Annotations[ApprovalRunUIDAnnotation] != old.ObjectMeta.Annotations[ApprovalRunUIDAnnotation] {
			return &Response{Allowed: false, Reason: fmt.Sprintf("%s cannot change", ApprovalRunUIDAnnotation)}
		}
	}

	return &Response{Allowed: true}
}

// checkIndependence refuses an approval that the gate would not count. It reads the
// run's recorded submitter and the gate the vote is for (from the run's snapshot, or
// from the Workflow before the run has one), and answers nil when the vote may
// proceed: the run or the gate is not there to judge, or the gate does not ask.
func (v *ApprovalDecisionValidator) checkIndependence(ctx context.Context, namespace string, ad *v1alpha1.ApprovalDecision) *Response {
	cannotCheck := func(err error) *Response {
		return &Response{Allowed: false, Reason: fmt.Sprintf("the approval cannot be checked against its run right now: %v", err)}
	}
	spec, submitter, err := v.workflowFor(ctx, namespace, ad.Spec.WorkflowRunRef.Name)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return cannotCheck(err)
	}
	for _, gate := range spec.ApprovalGates {
		if gate.To != ad.Spec.Step {
			continue
		}
		if counts, reason := GateCountsApproval(gate, submitter, ad.Spec.Approver); !counts {
			return &Response{Allowed: false, Reason: reason}
		}
		return nil
	}
	return nil
}

// workflowFor returns the spec whose gates govern a run, and who submitted the run.
// A name that is not a run may be a Workflow that is executed directly; it has no
// recorded submitter.
func (v *ApprovalDecisionValidator) workflowFor(ctx context.Context, namespace, name string) (v1alpha1.WorkflowSpec, string, error) {
	raw, err := v.runs.Get(ctx, "WorkflowRun", namespace, name)
	if errors.Is(err, store.ErrNotFound) {
		raw, err = v.runs.Get(ctx, "Workflow", namespace, name)
		if err != nil {
			return v1alpha1.WorkflowSpec{}, "", err
		}
		var workflow v1alpha1.Workflow
		if err := json.Unmarshal(raw, &workflow); err != nil {
			return v1alpha1.WorkflowSpec{}, "", err
		}
		return workflow.Spec, workflow.ObjectMeta.Annotations[SubmittedByAnnotation], nil
	}
	if err != nil {
		return v1alpha1.WorkflowSpec{}, "", err
	}
	var run v1alpha1.WorkflowRun
	if err := json.Unmarshal(raw, &run); err != nil {
		return v1alpha1.WorkflowSpec{}, "", err
	}
	submitter := run.ObjectMeta.Annotations[SubmittedByAnnotation]
	if run.Status.SnapshotSpec != nil {
		return *run.Status.SnapshotSpec, submitter, nil
	}
	raw, err = v.runs.Get(ctx, "Workflow", namespace, run.Spec.WorkflowRef.Name)
	if err != nil {
		return v1alpha1.WorkflowSpec{}, "", err
	}
	var workflow v1alpha1.Workflow
	if err := json.Unmarshal(raw, &workflow); err != nil {
		return v1alpha1.WorkflowSpec{}, "", err
	}
	return workflow.Spec, submitter, nil
}
