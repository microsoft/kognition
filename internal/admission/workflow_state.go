// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kognition-ai/kognition/api/v1alpha1"
)

// Annotations in which the workflow engine keeps a run's progress. A gate is open
// when its step is listed as approved, so only the platform may write them.
const (
	ApprovedStepsAnnotation          = "kognition.dev/approved-steps"
	RejectedStepsAnnotation          = "kognition.dev/rejected-steps"
	ApproversAnnotationPrefix        = "kognition.dev/approvers."
	GateEnteredAnnotationPrefix      = "kognition.dev/gate-entered."
	CurrentIterationAnnotation       = "kognition.dev/current-iteration"
	IgnoredFailuresAnnotation        = "kognition.dev/ignored-failures"
	CompletedToolStepsAnnotation     = "kognition.dev/completed-tool-steps"
	EmergentStepsConsumedAnnotation  = "kognition.dev/emergent-steps-consumed"
	EmergentTokensConsumedAnnotation = "kognition.dev/emergent-tokens-consumed"
	EmergentCostConsumedAnnotation   = "kognition.dev/emergent-cost-consumed"

	// EmergentProposalAnnotation asks a running run to add steps.
	EmergentProposalAnnotation = "kognition.dev/emergent-proposal"
)

func isWorkflowStateAnnotation(key string) bool {
	switch key {
	case ApprovedStepsAnnotation, RejectedStepsAnnotation, CurrentIterationAnnotation,
		IgnoredFailuresAnnotation, CompletedToolStepsAnnotation, EmergentStepsConsumedAnnotation,
		EmergentTokensConsumedAnnotation, EmergentCostConsumedAnnotation:
		return true
	}
	return strings.HasPrefix(key, ApproversAnnotationPrefix) || strings.HasPrefix(key, GateEnteredAnnotationPrefix)
}

// WorkflowStateGuard refuses a WorkflowRun whose recorded progress was set, changed
// or removed by anyone but the controller, which would let the caller decide an
// approval gate without an ApprovalDecision.
type WorkflowStateGuard struct{ controllerUsername string }

// NewWorkflowStateGuard takes the controller's authenticated username. With none
// configured nobody may write run progress through admission.
func NewWorkflowStateGuard(controllerUsername string) *WorkflowStateGuard {
	return &WorkflowStateGuard{controllerUsername: controllerUsername}
}

func (*WorkflowStateGuard) Name() string { return "workflow-state-guard" }

func (*WorkflowStateGuard) Handles(kind string, op Operation) bool {
	return kind == "WorkflowRun" && (op == OperationCreate || op == OperationUpdate)
}

func (g *WorkflowStateGuard) Validate(_ context.Context, req *Request) *Response {
	if g.controllerUsername != "" && req.UserInfo.Username == g.controllerUsername {
		return &Response{Allowed: true}
	}
	var current, previous v1alpha1.WorkflowRun
	if err := json.Unmarshal(req.Object, &current); err != nil {
		return &Response{Allowed: false, Reason: fmt.Sprintf("invalid WorkflowRun: %v", err)}
	}
	if req.Operation == OperationUpdate && len(req.OldObject) > 0 {
		if err := json.Unmarshal(req.OldObject, &previous); err != nil {
			return &Response{Allowed: false, Reason: fmt.Sprintf("invalid existing WorkflowRun: %v", err)}
		}
	}
	if key, changed := annotationChanged(previous.ObjectMeta.Annotations, current.ObjectMeta.Annotations, isWorkflowStateAnnotation); changed {
		return &Response{Allowed: false, Reason: fmt.Sprintf("%s records workflow progress and is written by the platform; to decide an approval gate, create an ApprovalDecision", key)}
	}
	// A proposal at submission would let whoever starts a run add steps that no gate covers.
	if _, proposed := current.ObjectMeta.Annotations[EmergentProposalAnnotation]; proposed && req.Operation == OperationCreate {
		return &Response{Allowed: false, Reason: fmt.Sprintf("%s cannot be provided when a run is submitted", EmergentProposalAnnotation)}
	}
	return &Response{Allowed: true}
}
