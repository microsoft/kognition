// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
)

func instanceObject(t *testing.T, agent string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v1alpha1.AgentInstance{
		TypeMeta:   v1alpha1.TypeMeta{APIVersion: v1alpha1.APIVersion, Kind: "AgentInstance"},
		ObjectMeta: v1alpha1.ObjectMeta{Name: "chat-1", Namespace: "team-a"},
		Spec:       v1alpha1.AgentInstanceSpec{AgentRef: v1alpha1.LocalObjectReference{Name: agent}, Revision: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func instanceRequest(t *testing.T, op Operation, user, agent, previousAgent string) *Request {
	t.Helper()
	request := &Request{Operation: op, Kind: "AgentInstance", Namespace: "team-a", Name: "chat-1", Object: instanceObject(t, agent),
		UserInfo: UserInfo{Username: user, UID: "u-2", Groups: []string{"chatters"}}}
	if previousAgent != "" {
		request.OldObject = instanceObject(t, previousAgent)
	}
	return request
}

func TestAgentInstanceAuthorizerHandlesCreateAndUpdateOfInstancesOnly(t *testing.T) {
	hook := NewAgentInstanceAuthorizer(&recordingAccessReviewer{})
	for _, op := range []Operation{OperationCreate, OperationUpdate} {
		if !hook.Handles("AgentInstance", op) {
			t.Fatalf("must handle %s", op)
		}
	}
	if hook.Handles("AgentInstance", OperationDelete) || hook.Handles("Agent", OperationCreate) {
		t.Fatal("must not handle delete or other kinds")
	}
}

func TestAgentInstanceCreationNeedsInvokeOnTheAgentForThePerson(t *testing.T) {
	reviewer := allowOnly()
	response := NewAgentInstanceAuthorizer(reviewer).Validate(context.Background(), instanceRequest(t, OperationCreate, "mallory", "payroll", ""))
	if response.Allowed {
		t.Fatal("a person without invoke started a conversation with the Agent")
	}
	if len(reviewer.calls) != 1 || reviewer.calls[0] != attrs("agents", "invoke", "payroll") {
		t.Fatalf("reviews = %v, want invoke on the named Agent", reviewer.calls)
	}
	if reviewer.users[0].Username != "mallory" || reviewer.users[0].UID != "u-2" || len(reviewer.users[0].Groups) != 1 {
		t.Fatalf("the review did not carry the requester identity: %+v", reviewer.users[0])
	}

	allowing := allowOnly(attrs("agents", "invoke", "payroll"))
	if response := NewAgentInstanceAuthorizer(allowing).Validate(context.Background(), instanceRequest(t, OperationCreate, "alice", "payroll", "")); !response.Allowed {
		t.Fatalf("denied with invoke: %s", response.Reason)
	}
	// invoke on one Agent never reaches another.
	if response := NewAgentInstanceAuthorizer(allowing).Validate(context.Background(), instanceRequest(t, OperationCreate, "alice", "analyst", "")); response.Allowed {
		t.Fatal("invoke on payroll allowed a conversation with analyst")
	}
}

func TestAgentInstanceUpdateReviewsOnlyARetarget(t *testing.T) {
	reviewer := allowOnly()
	if response := NewAgentInstanceAuthorizer(reviewer).Validate(context.Background(), instanceRequest(t, OperationUpdate, "alice", "payroll", "payroll")); !response.Allowed || len(reviewer.calls) != 0 {
		t.Fatalf("an update that keeps agentRef is not reviewed: allowed=%v calls=%v", response.Allowed, reviewer.calls)
	}
	if response := NewAgentInstanceAuthorizer(allowOnly()).Validate(context.Background(), instanceRequest(t, OperationUpdate, "alice", "payroll", "analyst")); response.Allowed {
		t.Fatal("retargeting an instance to an Agent the person may not invoke must be denied")
	}
	if response := NewAgentInstanceAuthorizer(allowOnly(attrs("agents", "invoke", "payroll"))).Validate(context.Background(), instanceRequest(t, OperationUpdate, "alice", "payroll", "analyst")); !response.Allowed {
		t.Fatalf("retargeting to an Agent the person may invoke is allowed: %s", response.Reason)
	}
}

func TestAgentInstanceAuthorizerFailsClosed(t *testing.T) {
	allowing := allowOnly(attrs("agents", "invoke", "payroll"))
	for name, response := range map[string]*Response{
		"reviewer error": NewAgentInstanceAuthorizer(&recordingAccessReviewer{err: errors.New("boom")}).Validate(context.Background(), instanceRequest(t, OperationCreate, "alice", "payroll", "")),
		"nil reviewer":   NewAgentInstanceAuthorizer(nil).Validate(context.Background(), instanceRequest(t, OperationCreate, "alice", "payroll", "")),
		"anonymous":      NewAgentInstanceAuthorizer(allowing).Validate(context.Background(), instanceRequest(t, OperationCreate, "system:anonymous", "payroll", "")),
		"empty user":     NewAgentInstanceAuthorizer(allowing).Validate(context.Background(), instanceRequest(t, OperationCreate, "", "payroll", "")),
		"no agent":       NewAgentInstanceAuthorizer(allowing).Validate(context.Background(), instanceRequest(t, OperationCreate, "alice", "", "")),
		"bad json":       NewAgentInstanceAuthorizer(allowing).Validate(context.Background(), &Request{Operation: OperationCreate, Kind: "AgentInstance", Namespace: "team-a", Object: json.RawMessage(`{`), UserInfo: UserInfo{Username: "alice"}}),
		"bad old json":   NewAgentInstanceAuthorizer(allowing).Validate(context.Background(), &Request{Operation: OperationUpdate, Kind: "AgentInstance", Namespace: "team-a", Object: instanceObject(t, "payroll"), OldObject: json.RawMessage(`{`), UserInfo: UserInfo{Username: "alice"}}),
	} {
		if response.Allowed {
			t.Errorf("%s: must fail closed", name)
		}
	}
}

// The aggregated action server applies actionrules.CheckInvoke to the same person and
// Agent that this hook sees. The hook must give the same verdict and the same reason for
// every case, so a person never gets a different answer on the two paths.
func TestAgentInstanceAuthorizerMatchesTheSharedInvokeRule(t *testing.T) {
	invokePayroll := attrs("agents", "invoke", "payroll")
	for name, tc := range map[string]struct {
		user, agent string
		reviewer    func() *recordingAccessReviewer
		nilReviewer bool
	}{
		"allowed":        {user: "alice", agent: "payroll", reviewer: func() *recordingAccessReviewer { return allowOnly(invokePayroll) }},
		"not allowed":    {user: "mallory", agent: "payroll", reviewer: func() *recordingAccessReviewer { return allowOnly() }},
		"other agent":    {user: "alice", agent: "analyst", reviewer: func() *recordingAccessReviewer { return allowOnly(invokePayroll) }},
		"anonymous":      {user: "system:anonymous", agent: "payroll", reviewer: func() *recordingAccessReviewer { return allowOnly(invokePayroll) }},
		"empty user":     {user: "", agent: "payroll", reviewer: func() *recordingAccessReviewer { return allowOnly(invokePayroll) }},
		"no agent":       {user: "alice", agent: "", reviewer: func() *recordingAccessReviewer { return allowOnly(invokePayroll) }},
		"reviewer error": {user: "alice", agent: "payroll", reviewer: func() *recordingAccessReviewer { return &recordingAccessReviewer{err: errors.New("boom")} }},
		"nil reviewer":   {user: "alice", agent: "payroll", nilReviewer: true},
	} {
		t.Run(name, func(t *testing.T) {
			var hookReviewer AccessReviewer
			var rulesReviewer actionrules.Reviewer
			if !tc.nilReviewer {
				hookReviewer = tc.reviewer()
				rulesReviewer = admissionReviewer{tc.reviewer()}
			}
			response := NewAgentInstanceAuthorizer(hookReviewer).Validate(context.Background(), instanceRequest(t, OperationCreate, tc.user, tc.agent, ""))
			refusal := actionrules.CheckInvoke(context.Background(), rulesReviewer, actionrules.Caller{Username: tc.user, UID: "u-2", Groups: []string{"chatters"}}, "team-a", tc.agent)
			if response.Allowed != (refusal == nil) {
				t.Fatalf("hook allowed=%v, shared rule refusal=%v", response.Allowed, refusal)
			}
			if refusal != nil && response.Reason != refusal.Message {
				t.Fatalf("hook reason %q differs from the shared rule's %q", response.Reason, refusal.Message)
			}
		})
	}
}

func TestAgentInstanceAuthorizerExemptsOnlyTheConfiguredControllerAccount(t *testing.T) {
	const controller = "system:serviceaccount:kognition-system:kognition-controller"
	reviewer := allowOnly()
	if response := NewAgentInstanceAuthorizer(reviewer, controller).Validate(context.Background(), instanceRequest(t, OperationCreate, controller, "payroll", "")); !response.Allowed || len(reviewer.calls) != 0 {
		t.Fatalf("the controller is exempt without a review: allowed=%v calls=%v", response.Allowed, reviewer.calls)
	}
	if NewAgentInstanceAuthorizer(reviewer).Validate(context.Background(), instanceRequest(t, OperationCreate, controller, "payroll", "")).Allowed {
		t.Fatal("without configuration nobody is exempt")
	}
	if NewAgentInstanceAuthorizer(reviewer, controller).Validate(context.Background(), instanceRequest(t, OperationCreate, "system:serviceaccount:team-a:builder", "payroll", "")).Allowed {
		t.Fatal("another service account must not inherit the exemption")
	}
}
