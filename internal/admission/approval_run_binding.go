// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/store"
)

// ApprovalRunUIDAnnotation records which run an ApprovalDecision was cast for. A run
// name can be reused, so a vote counts only for the run whose UID admission recorded.
const ApprovalRunUIDAnnotation = "kognition.dev/workflow-run-uid"

// ApprovalRunBinder sets ApprovalRunUIDAnnotation from the run the vote names, whatever
// the caller sent, and keeps it from changing. A vote that names no existing run stays
// unbound and never counts.
type ApprovalRunBinder struct{ runs store.Store }

func NewApprovalRunBinder(runs store.Store) *ApprovalRunBinder {
	return &ApprovalRunBinder{runs: runs}
}

func (*ApprovalRunBinder) Name() string { return "approval-run-binder" }

func (*ApprovalRunBinder) Handles(kind string, op Operation) bool {
	return kind == "ApprovalDecision" && (op == OperationCreate || op == OperationUpdate)
}

func (b *ApprovalRunBinder) Mutate(ctx context.Context, req *Request) *Response {
	var decision v1alpha1.ApprovalDecision
	if err := json.Unmarshal(req.Object, &decision); err != nil {
		return &Response{Allowed: false, Reason: fmt.Sprintf("invalid ApprovalDecision: %v", err)}
	}
	var uid string
	if req.Operation == OperationUpdate {
		var previous v1alpha1.ApprovalDecision
		if len(req.OldObject) > 0 {
			if err := json.Unmarshal(req.OldObject, &previous); err != nil {
				return &Response{Allowed: false, Reason: fmt.Sprintf("invalid existing ApprovalDecision: %v", err)}
			}
		}
		uid = previous.ObjectMeta.Annotations[ApprovalRunUIDAnnotation]
	} else {
		namespace := req.Namespace
		if namespace == "" {
			namespace = decision.ObjectMeta.Namespace
		}
		var err error
		if uid, err = b.targetUID(ctx, namespace, decision.Spec.WorkflowRunRef.Name); err != nil {
			return &Response{Allowed: false, Reason: fmt.Sprintf("the approval cannot be bound to its run right now: %v", err)}
		}
	}
	have, supplied := decision.ObjectMeta.Annotations[ApprovalRunUIDAnnotation]
	switch {
	case uid == "" && supplied:
		// Refused rather than removed, because the webhook's patch cannot drop an annotation.
		return &Response{Allowed: false, Reason: fmt.Sprintf("%s is set by the platform and cannot be provided", ApprovalRunUIDAnnotation)}
	case have == uid:
		return &Response{Allowed: true}
	}
	if decision.ObjectMeta.Annotations == nil {
		decision.ObjectMeta.Annotations = map[string]string{}
	}
	decision.ObjectMeta.Annotations[ApprovalRunUIDAnnotation] = uid
	patched, err := json.Marshal(&decision)
	if err != nil {
		return &Response{Allowed: false, Reason: fmt.Sprintf("marshal ApprovalDecision: %v", err)}
	}
	return &Response{Allowed: true, Patch: patched}
}

// targetUID returns the UID of the run, or of the directly executed Workflow, a vote
// names, and "" when there is neither.
func (b *ApprovalRunBinder) targetUID(ctx context.Context, namespace, name string) (string, error) {
	if b.runs == nil {
		return "", nil
	}
	raw, err := b.runs.Get(ctx, "WorkflowRun", namespace, name)
	if errors.Is(err, store.ErrNotFound) {
		raw, err = b.runs.Get(ctx, "Workflow", namespace, name)
	}
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var target struct {
		Metadata v1alpha1.ObjectMeta `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &target); err != nil {
		return "", err
	}
	return target.Metadata.UID, nil
}
