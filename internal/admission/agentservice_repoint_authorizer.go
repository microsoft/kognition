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

// AgentServiceRepointAuthorizer closes the residual left by the Solution target
// check (T-0474). A Solution that targets an AgentService is authorized against
// the Agent the service reaches when the Solution is written, but the controller
// resolves the service again on every recompile. Without this hook, anyone who may
// edit the service could repoint it and make another author's Solution start an
// Agent that author never held `invoke` on.
//
// Changing agentRef on a service that a Solution targets therefore needs the
// requester to hold `invoke` on the new Agent: the person who causes the work to
// run must be allowed to run it. Creating a service counts too, because a Solution
// refers to its service by name: deleting a targeted service and creating it again
// with another agentRef is the same repoint. Services that no Solution targets, and
// updates that keep agentRef, are not reviewed.
type AgentServiceRepointAuthorizer struct {
	reviewer AccessReviewer
	store    store.Store
}

// NewAgentServiceRepointAuthorizer creates the hook. The store finds the Solutions
// that target the service.
func NewAgentServiceRepointAuthorizer(reviewer AccessReviewer, st store.Store) *AgentServiceRepointAuthorizer {
	return &AgentServiceRepointAuthorizer{reviewer: reviewer, store: st}
}

func (a *AgentServiceRepointAuthorizer) Name() string { return "agentservice-repoint-authorizer" }

func (a *AgentServiceRepointAuthorizer) Handles(kind string, op Operation) bool {
	return kind == "AgentService" && (op == OperationCreate || op == OperationUpdate)
}

func (a *AgentServiceRepointAuthorizer) Validate(ctx context.Context, req *Request) *Response {
	var service, previous v1alpha1.AgentService
	if err := json.Unmarshal(req.Object, &service); err != nil {
		return solutionDenied("invalid agent service JSON: %v", err)
	}
	if len(req.OldObject) > 0 {
		if err := json.Unmarshal(req.OldObject, &previous); err != nil {
			return solutionDenied("invalid previous agent service JSON: %v", err)
		}
		if previous.Spec.AgentRef.Name == service.Spec.AgentRef.Name {
			return &Response{Allowed: true}
		}
	}

	dependent, err := a.targetedBySolution(ctx, req.Namespace, req.Name)
	if err != nil {
		return solutionDenied("agentRef cannot be changed: Solutions that target this service cannot be listed")
	}
	if !dependent {
		return &Response{Allowed: true}
	}

	if req.UserInfo.Username == "" || req.UserInfo.Username == "system:anonymous" {
		return solutionDenied("changing agentRef of a service that a Solution targets requires an authenticated user")
	}
	if a.reviewer == nil || service.Spec.AgentRef.Name == "" {
		return solutionDenied("changing agentRef of a service that a Solution targets is unavailable")
	}
	attributes := AccessAttributes{Namespace: req.Namespace, Group: kognitionAPIGroup, Resource: "agents", Verb: "invoke", Name: service.Spec.AgentRef.Name}
	allowed, err := a.reviewer.Allowed(ctx, req.UserInfo, attributes)
	if err != nil {
		return solutionDenied("changing agentRef of a service that a Solution targets is unavailable")
	}
	if !allowed {
		return solutionDenied("%s may not invoke agents %s, so it may not point a service that a Solution targets at it",
			req.UserInfo.Username, service.Spec.AgentRef.Name)
	}
	return &Response{Allowed: true}
}

func (a *AgentServiceRepointAuthorizer) targetedBySolution(ctx context.Context, namespace, service string) (bool, error) {
	if a.store == nil {
		return false, errors.New("no store is configured")
	}
	items, err := a.store.List(ctx, "Solution", store.ListOptions{Namespace: namespace})
	if err != nil {
		return false, err
	}
	for _, raw := range items {
		var solution v1alpha1.Solution
		if err := json.Unmarshal(raw, &solution); err != nil {
			return false, fmt.Errorf("decode Solution: %w", err)
		}
		target := solution.Spec.Target
		if target != nil && target.Kind == "AgentService" && target.Ref.Name == service {
			return true, nil
		}
	}
	return false, nil
}
