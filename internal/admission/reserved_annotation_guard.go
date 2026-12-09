// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/kognition-ai/kognition/api/v1alpha1"
)

// ReservedAnnotationGuard refuses what only the aggregated action server may set on an
// AgentInstance or an AgentJob (ADR-0035 decisions 4 and 5): an annotation under
// actions.kognition.dev/, and a conversation id with the derived form. It is for a deployment that
// has no action server, such as the standalone API server, where nothing stamps those values, so
// any value is a forgery and nobody is exempt. In Kubernetes the AgentInstanceAuthorizer and the
// AgentJobAuthorizer apply the same rule, with the action server's account and the controller as
// the only exceptions.
type ReservedAnnotationGuard struct{}

// NewReservedAnnotationGuard creates the hook.
func NewReservedAnnotationGuard() *ReservedAnnotationGuard { return &ReservedAnnotationGuard{} }

func (*ReservedAnnotationGuard) Name() string { return "reserved-annotation-guard" }

func (*ReservedAnnotationGuard) Handles(kind string, op Operation) bool {
	return (kind == "AgentInstance" || kind == "AgentJob") && (op == OperationCreate || op == OperationUpdate)
}

func (*ReservedAnnotationGuard) Validate(_ context.Context, req *Request) *Response {
	deny := func(format string, args ...any) *Response {
		return &Response{Allowed: false, Reason: fmt.Sprintf(format, args...)}
	}
	if req.Kind == "AgentJob" {
		var job, previous v1alpha1.AgentJob
		if err := json.Unmarshal(req.Object, &job); err != nil {
			return deny("invalid AgentJob JSON: %v", err)
		}
		if req.Operation == OperationUpdate && len(req.OldObject) > 0 {
			if err := json.Unmarshal(req.OldObject, &previous); err != nil {
				return deny("invalid previous AgentJob JSON: %v", err)
			}
		}
		if key, changed := reservedAnnotationChanged(previous.ObjectMeta.Annotations, job.ObjectMeta.Annotations); changed {
			return deny("the %s annotation is set only by the action server", key)
		}
		return &Response{Allowed: true}
	}
	var instance v1alpha1.AgentInstance
	if err := json.Unmarshal(req.Object, &instance); err != nil {
		return deny("invalid AgentInstance JSON: %v", err)
	}
	var previous *v1alpha1.AgentInstance
	if req.Operation == OperationUpdate && len(req.OldObject) > 0 {
		previous = &v1alpha1.AgentInstance{}
		if err := json.Unmarshal(req.OldObject, previous); err != nil {
			return deny("invalid previous AgentInstance JSON: %v", err)
		}
	}
	if field, changed := reservedFieldsChanged(previous, &instance); changed {
		return deny("%s is set only by the action server", field)
	}
	return &Response{Allowed: true}
}
