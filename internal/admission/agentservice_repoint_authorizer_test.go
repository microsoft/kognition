// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/store"
)

type failingListStore struct {
	*memStore
}

func (s failingListStore) List(context.Context, string, store.ListOptions) ([][]byte, error) {
	return nil, errors.New("list unavailable")
}

func serviceRequest(t *testing.T, op Operation, user, agent, previousAgent string) *Request {
	t.Helper()
	marshal := func(agent string) json.RawMessage {
		raw, err := json.Marshal(v1alpha1.AgentService{
			TypeMeta:   v1alpha1.TypeMeta{APIVersion: v1alpha1.APIVersion, Kind: "AgentService"},
			ObjectMeta: v1alpha1.ObjectMeta{Name: "svc", Namespace: "team-a"},
			Spec:       v1alpha1.AgentServiceSpec{AgentRef: v1alpha1.LocalObjectReference{Name: agent}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	request := &Request{Operation: op, Kind: "AgentService", Namespace: "team-a", Name: "svc", Object: marshal(agent), UserInfo: UserInfo{Username: user, UID: "u-1"}}
	if previousAgent != "" {
		request.OldObject = marshal(previousAgent)
	}
	return request
}

func storeWithSolutions(t *testing.T, targets ...*v1alpha1.SolutionTarget) *memStore {
	t.Helper()
	memory := newMemStore()
	for index, target := range targets {
		raw, err := json.Marshal(v1alpha1.Solution{
			TypeMeta:   v1alpha1.TypeMeta{APIVersion: v1alpha1.APIVersion, Kind: "Solution"},
			ObjectMeta: v1alpha1.ObjectMeta{Name: string(rune('a' + index)), Namespace: "team-a"},
			Spec:       v1alpha1.SolutionSpec{Goal: "g", Target: target},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := memory.Create(context.Background(), "Solution", "team-a", string(rune('a'+index)), raw); err != nil {
			t.Fatal(err)
		}
	}
	return memory
}

func serviceTarget(kind, name string) *v1alpha1.SolutionTarget {
	return &v1alpha1.SolutionTarget{Kind: kind, Ref: v1alpha1.LocalObjectReference{Name: name}}
}

func TestAgentServiceRepointAuthorizerHandlesAgentServiceCreateAndUpdate(t *testing.T) {
	hook := NewAgentServiceRepointAuthorizer(&recordingAccessReviewer{}, newMemStore())
	// A Solution keeps a name-only reference to its service, so deleting a service
	// and creating it again under the same name with another agentRef is a repoint.
	for _, op := range []Operation{OperationCreate, OperationUpdate} {
		if !hook.Handles("AgentService", op) {
			t.Fatalf("must handle AgentService %s", op)
		}
	}
	if hook.Handles("AgentService", OperationDelete) {
		t.Fatal("must not handle delete: removing a service points no Solution anywhere")
	}
	if hook.Handles("Solution", OperationUpdate) {
		t.Fatal("must not handle other kinds")
	}
}

func TestAgentServiceRepointNeedsInvokeOnTheNewAgentWhenASolutionTargetsTheService(t *testing.T) {
	memory := storeWithSolutions(t, serviceTarget("AgentService", "svc"))
	reviewer := &recordingAccessReviewer{allow: map[AccessAttributes]bool{}}
	hook := NewAgentServiceRepointAuthorizer(reviewer, memory)

	denied := hook.Validate(context.Background(), serviceRequest(t, OperationUpdate, "mallory", "payroll", "analyst"))
	if denied.Allowed {
		t.Fatal("a requester without invoke on the new Agent must not repoint a service a Solution targets")
	}
	if len(reviewer.calls) != 1 || reviewer.calls[0] != attrs("agents", "invoke", "payroll") {
		t.Fatalf("reviews = %v, want invoke on the NEW agent", reviewer.calls)
	}
	if reviewer.users[0].Username != "mallory" || reviewer.users[0].UID != "u-1" {
		t.Fatalf("review must carry the requester's identity, got %+v", reviewer.users[0])
	}

	reviewer.allow[attrs("agents", "invoke", "payroll")] = true
	if response := hook.Validate(context.Background(), serviceRequest(t, OperationUpdate, "alice", "payroll", "analyst")); !response.Allowed {
		t.Fatalf("a requester who may invoke the new Agent is allowed: %s", response.Reason)
	}
}

func TestAgentServiceRepointIsFreeWhenNothingDependsOnTheService(t *testing.T) {
	cases := map[string]*memStore{
		"no solutions":                    newMemStore(),
		"solution targets another svc":    storeWithSolutions(t, serviceTarget("AgentService", "other")),
		"solution targets an Agent named": storeWithSolutions(t, serviceTarget("Agent", "svc")),
		"solution without a target":       storeWithSolutions(t, nil),
	}
	for name, memory := range cases {
		t.Run(name, func(t *testing.T) {
			reviewer := &recordingAccessReviewer{allow: map[AccessAttributes]bool{}}
			response := NewAgentServiceRepointAuthorizer(reviewer, memory).Validate(context.Background(), serviceRequest(t, OperationUpdate, "mallory", "payroll", "analyst"))
			if !response.Allowed {
				t.Fatalf("denied: %s", response.Reason)
			}
			if len(reviewer.calls) != 0 {
				t.Fatalf("nothing depends on the service, so no review is needed: %v", reviewer.calls)
			}
		})
	}
}

func TestAgentServiceUpdateWithoutRepointIsNotReviewed(t *testing.T) {
	memory := storeWithSolutions(t, serviceTarget("AgentService", "svc"))
	reviewer := &recordingAccessReviewer{allow: map[AccessAttributes]bool{}}
	response := NewAgentServiceRepointAuthorizer(reviewer, memory).Validate(context.Background(), serviceRequest(t, OperationUpdate, "mallory", "analyst", "analyst"))
	if !response.Allowed || len(reviewer.calls) != 0 {
		t.Fatalf("an update that keeps agentRef is not a repoint: allowed=%v calls=%v", response.Allowed, reviewer.calls)
	}
}

func TestAgentServiceRepointFailsClosed(t *testing.T) {
	dependent := storeWithSolutions(t, serviceTarget("AgentService", "svc"))
	allowed := &recordingAccessReviewer{allow: map[AccessAttributes]bool{attrs("agents", "invoke", "payroll"): true}}

	tests := map[string]*Response{
		"reviewer error": NewAgentServiceRepointAuthorizer(&recordingAccessReviewer{err: errors.New("boom")}, dependent).
			Validate(context.Background(), serviceRequest(t, OperationUpdate, "alice", "payroll", "analyst")),
		"nil reviewer": NewAgentServiceRepointAuthorizer(nil, dependent).
			Validate(context.Background(), serviceRequest(t, OperationUpdate, "alice", "payroll", "analyst")),
		"anonymous": NewAgentServiceRepointAuthorizer(allowed, dependent).
			Validate(context.Background(), serviceRequest(t, OperationUpdate, "system:anonymous", "payroll", "analyst")),
		"empty user": NewAgentServiceRepointAuthorizer(allowed, dependent).
			Validate(context.Background(), serviceRequest(t, OperationUpdate, "", "payroll", "analyst")),
		"list error": NewAgentServiceRepointAuthorizer(allowed, failingListStore{newMemStore()}).
			Validate(context.Background(), serviceRequest(t, OperationUpdate, "alice", "payroll", "analyst")),
		"nil store": NewAgentServiceRepointAuthorizer(allowed, nil).
			Validate(context.Background(), serviceRequest(t, OperationUpdate, "alice", "payroll", "analyst")),
		"empty new agent": NewAgentServiceRepointAuthorizer(allowed, dependent).
			Validate(context.Background(), serviceRequest(t, OperationUpdate, "alice", "", "analyst")),
	}
	for name, response := range tests {
		if response.Allowed {
			t.Errorf("%s: must fail closed", name)
		}
	}
}

func TestAgentServiceRepointRejectsMalformedObjects(t *testing.T) {
	request := serviceRequest(t, OperationUpdate, "alice", "payroll", "analyst")
	request.Object = json.RawMessage(`{`)
	if NewAgentServiceRepointAuthorizer(&recordingAccessReviewer{}, newMemStore()).Validate(context.Background(), request).Allowed {
		t.Fatal("malformed object must be denied")
	}
	request = serviceRequest(t, OperationUpdate, "alice", "payroll", "analyst")
	request.OldObject = json.RawMessage(`{`)
	if NewAgentServiceRepointAuthorizer(&recordingAccessReviewer{}, newMemStore()).Validate(context.Background(), request).Allowed {
		t.Fatal("malformed previous object must be denied")
	}
}
