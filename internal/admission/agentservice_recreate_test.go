// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"testing"
)

// Deleting a service that a Solution targets and creating it again with another
// agentRef would otherwise make the Solution start an Agent its author never held
// invoke on, because the Solution resolves the service by name (review of #69).
func TestAgentServiceRecreatedUnderASolutionsTargetNeedsInvokeOnTheNewAgent(t *testing.T) {
	memory := storeWithSolutions(t, serviceTarget("AgentService", "svc"))
	reviewer := &recordingAccessReviewer{allow: map[AccessAttributes]bool{}}
	hook := NewAgentServiceRepointAuthorizer(reviewer, memory)

	denied := hook.Validate(context.Background(), serviceRequest(t, OperationCreate, "mallory", "payroll", ""))
	if denied.Allowed {
		t.Fatal("a builder recreated a targeted service pointing at an Agent it may not invoke")
	}
	if len(reviewer.calls) != 1 || reviewer.calls[0] != attrs("agents", "invoke", "payroll") {
		t.Fatalf("reviews = %v, want invoke on the NEW agent", reviewer.calls)
	}
	if reviewer.users[0].Username != "mallory" {
		t.Fatalf("the review must carry the requester, got %+v", reviewer.users[0])
	}

	reviewer.allow[attrs("agents", "invoke", "payroll")] = true
	if response := hook.Validate(context.Background(), serviceRequest(t, OperationCreate, "alice", "payroll", "")); !response.Allowed {
		t.Fatalf("a requester who may invoke the Agent is allowed: %s", response.Reason)
	}
}

func TestAgentServiceCreationIsFreeWhenNoSolutionTargetsTheName(t *testing.T) {
	cases := map[string]*memStore{
		"no solutions":                 newMemStore(),
		"solution targets another svc": storeWithSolutions(t, serviceTarget("AgentService", "other")),
		"solution targets an Agent":    storeWithSolutions(t, serviceTarget("Agent", "svc")),
	}
	for name, memory := range cases {
		t.Run(name, func(t *testing.T) {
			reviewer := &recordingAccessReviewer{allow: map[AccessAttributes]bool{}}
			response := NewAgentServiceRepointAuthorizer(reviewer, memory).Validate(context.Background(), serviceRequest(t, OperationCreate, "mallory", "payroll", ""))
			if !response.Allowed || len(reviewer.calls) != 0 {
				t.Fatalf("a new service nothing depends on needs no review: allowed=%v calls=%v", response.Allowed, reviewer.calls)
			}
		})
	}
}

func TestAgentServiceCreationFailsClosedWhenSolutionsCannotBeListed(t *testing.T) {
	hook := NewAgentServiceRepointAuthorizer(allowOnly(attrs("agents", "invoke", "payroll")), failingListStore{newMemStore()})
	if hook.Validate(context.Background(), serviceRequest(t, OperationCreate, "alice", "payroll", "")).Allowed {
		t.Fatal("creation must fail closed when dependents cannot be listed")
	}
}
