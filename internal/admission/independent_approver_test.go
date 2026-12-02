// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/store"
)

func TestAGateCountsAnApprovalOnlyWhenItsConditionsAreMet(t *testing.T) {
	open := v1alpha1.WorkflowApprovalGate{From: "a", To: "b"}
	strict := v1alpha1.WorkflowApprovalGate{From: "a", To: "b", RequireIndependentApprover: true}
	for _, test := range []struct {
		name      string
		gate      v1alpha1.WorkflowApprovalGate
		submitter string
		approver  string
		want      bool
		reason    string
	}{
		{name: "a gate that does not ask counts the submitter's own approval", gate: open, submitter: "alice", approver: "alice", want: true},
		{name: "a gate that does not ask counts an approval from a run with no recorded submitter", gate: open, approver: "alice", want: true},
		{name: "an independent approver counts", gate: strict, submitter: "alice", approver: "bob", want: true},
		{name: "the submitter's own approval does not count", gate: strict, submitter: "alice", approver: "alice", reason: "other than the person who submitted the run"},
		{name: "an unknown submitter cannot be shown to be someone else", gate: strict, approver: "bob", reason: "no recorded submitter"},
		{name: "names are compared exactly", gate: strict, submitter: "alice", approver: "Alice", want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, reason := GateCountsApproval(test.gate, test.submitter, test.approver)
			if got != test.want || (!got && !strings.Contains(reason, test.reason)) || (got && reason != "") {
				t.Fatalf("counts=%v reason=%q, want counts=%v mentioning %q", got, reason, test.want, test.reason)
			}
		})
	}
}

func gateWorkflowSpec(requireIndependent bool) v1alpha1.WorkflowSpec {
	return v1alpha1.WorkflowSpec{ApprovalGates: []v1alpha1.WorkflowApprovalGate{
		{From: "draft", To: "publish", RequiredApprovers: 1, RequireIndependentApprover: requireIndependent},
		{From: "publish", To: "announce"},
	}}
}

func storeJSON(t *testing.T, memory *memStore, kind, name string, object any) {
	t.Helper()
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	if err := memory.Create(context.Background(), kind, "team-a", name, raw); err != nil {
		t.Fatal(err)
	}
}

func storeRun(t *testing.T, memory *memStore, name string, annotations map[string]string, snapshot *v1alpha1.WorkflowSpec) {
	t.Helper()
	run := v1alpha1.WorkflowRun{
		ObjectMeta: v1alpha1.ObjectMeta{Name: name, Namespace: "team-a", Annotations: annotations},
		Spec:       v1alpha1.WorkflowRunSpec{WorkflowRef: v1alpha1.LocalObjectReference{Name: "release"}},
		Status:     v1alpha1.WorkflowRunStatus{SnapshotSpec: snapshot},
	}
	storeJSON(t, memory, "WorkflowRun", name, run)
}

func vote(approver, decision, step string) []byte {
	raw, _ := json.Marshal(v1alpha1.ApprovalDecision{
		ObjectMeta: v1alpha1.ObjectMeta{Name: "vote", Namespace: "team-a"},
		Spec: v1alpha1.ApprovalDecisionSpec{
			WorkflowRunRef: v1alpha1.LocalObjectReference{Name: "run-1"}, Step: step, Decision: decision, Approver: approver,
		},
	})
	return raw
}

func castVote(t *testing.T, validator *ApprovalDecisionValidator, user string, object []byte) *Response {
	t.Helper()
	return validator.Validate(context.Background(), &Request{
		Operation: OperationCreate, Kind: "ApprovalDecision", Namespace: "team-a", Object: object, UserInfo: UserInfo{Username: user},
	})
}

type failingGetStore struct{ *memStore }

func (failingGetStore) Get(context.Context, string, string, string) ([]byte, error) {
	return nil, errors.New("store unavailable")
}

func TestAnApprovalVoteByTheRunsSubmitterIsRefusedWhereTheGateAsksForIndependence(t *testing.T) {
	submitted := map[string]string{SubmittedByAnnotation: "alice"}
	strict, open := gateWorkflowSpec(true), gateWorkflowSpec(false)

	type scenario struct {
		name      string
		prepare   func(*testing.T, *memStore)
		user      string
		decision  string
		step      string
		allowed   bool
		wantInMsg string
	}
	for _, test := range []scenario{
		{name: "the submitter approving a strict gate", user: "alice", decision: "approve", step: "publish", wantInMsg: "other than the person who submitted the run",
			prepare: func(t *testing.T, m *memStore) { storeRun(t, m, "run-1", submitted, &strict) }},
		{name: "another person approving a strict gate", user: "bob", decision: "approve", step: "publish", allowed: true,
			prepare: func(t *testing.T, m *memStore) { storeRun(t, m, "run-1", submitted, &strict) }},
		{name: "the submitter rejecting a strict gate", user: "alice", decision: "deny", step: "publish", allowed: true,
			prepare: func(t *testing.T, m *memStore) { storeRun(t, m, "run-1", submitted, &strict) }},
		{name: "the submitter approving a gate that does not ask", user: "alice", decision: "approve", step: "publish", allowed: true,
			prepare: func(t *testing.T, m *memStore) { storeRun(t, m, "run-1", submitted, &open) }},
		{name: "the submitter approving a different, open gate of the same workflow", user: "alice", decision: "approve", step: "announce", allowed: true,
			prepare: func(t *testing.T, m *memStore) { storeRun(t, m, "run-1", submitted, &strict) }},
		{name: "a step with no gate", user: "alice", decision: "approve", step: "nowhere", allowed: true,
			prepare: func(t *testing.T, m *memStore) { storeRun(t, m, "run-1", submitted, &strict) }},
		{name: "a strict gate and a run with no recorded submitter", user: "bob", decision: "approve", step: "publish", wantInMsg: "no recorded submitter",
			prepare: func(t *testing.T, m *memStore) { storeRun(t, m, "run-1", nil, &strict) }},
		{name: "the gate is read from the workflow before the run has a snapshot", user: "alice", decision: "approve", step: "publish", wantInMsg: "other than the person who submitted the run",
			prepare: func(t *testing.T, m *memStore) {
				storeRun(t, m, "run-1", submitted, nil)
				storeJSON(t, m, "Workflow", "release", v1alpha1.Workflow{ObjectMeta: v1alpha1.ObjectMeta{Name: "release", Namespace: "team-a"}, Spec: strict})
			}},
		{name: "the snapshot wins over a workflow edited since", user: "alice", decision: "approve", step: "publish", allowed: true,
			prepare: func(t *testing.T, m *memStore) {
				storeRun(t, m, "run-1", submitted, &open)
				storeJSON(t, m, "Workflow", "release", v1alpha1.Workflow{ObjectMeta: v1alpha1.ObjectMeta{Name: "release", Namespace: "team-a"}, Spec: strict})
			}},
		{name: "a workflow that is itself the target has no recorded submitter", user: "bob", decision: "approve", step: "publish", wantInMsg: "no recorded submitter",
			prepare: func(t *testing.T, m *memStore) {
				storeJSON(t, m, "Workflow", "run-1", v1alpha1.Workflow{ObjectMeta: v1alpha1.ObjectMeta{Name: "run-1", Namespace: "team-a"}, Spec: strict})
			}},
		{name: "a vote for a run that does not exist yet", user: "alice", decision: "approve", step: "publish", allowed: true,
			prepare: func(*testing.T, *memStore) {}},
		{name: "a run whose workflow is gone and has no snapshot", user: "alice", decision: "approve", step: "publish", allowed: true,
			prepare: func(t *testing.T, m *memStore) { storeRun(t, m, "run-1", submitted, nil) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			memory := newMemStore()
			test.prepare(t, memory)
			response := castVote(t, NewApprovalDecisionValidator().WithRunReader(memory), test.user, vote(test.user, test.decision, test.step))
			if response.Allowed != test.allowed || (!response.Allowed && !strings.Contains(response.Reason, test.wantInMsg)) {
				t.Fatalf("allowed=%v reason=%q, want allowed=%v mentioning %q", response.Allowed, response.Reason, test.allowed, test.wantInMsg)
			}
		})
	}

	t.Run("a store that cannot answer refuses the approval rather than guessing", func(t *testing.T) {
		response := castVote(t, NewApprovalDecisionValidator().WithRunReader(failingGetStore{newMemStore()}), "bob", vote("bob", "approve", "publish"))
		if response.Allowed || !strings.Contains(response.Reason, "cannot be checked") {
			t.Fatalf("allowed=%v reason=%q", response.Allowed, response.Reason)
		}
	})
	t.Run("a rejection needs no lookup", func(t *testing.T) {
		if response := castVote(t, NewApprovalDecisionValidator().WithRunReader(failingGetStore{newMemStore()}), "bob", vote("bob", "deny", "publish")); !response.Allowed {
			t.Fatalf("refused: %s", response.Reason)
		}
	})
	t.Run("without a reader the validator behaves as before", func(t *testing.T) {
		if response := castVote(t, NewApprovalDecisionValidator(), "alice", vote("alice", "approve", "publish")); !response.Allowed {
			t.Fatalf("refused: %s", response.Reason)
		}
	})
	t.Run("the existing rules still apply", func(t *testing.T) {
		memory := newMemStore()
		storeRun(t, memory, "run-1", submitted, &strict)
		validator := NewApprovalDecisionValidator().WithRunReader(memory)
		if response := castVote(t, validator, "mallory", vote("bob", "approve", "publish")); response.Allowed {
			t.Fatal("a vote in another person's name was admitted")
		}
	})
	_ = store.ErrNotFound
}

func TestProductionHooksGiveTheApprovalDecisionValidatorItsStore(t *testing.T) {
	memory := newMemStore()
	storeRun(t, memory, "run-1", map[string]string{SubmittedByAnnotation: "alice"}, ptr(gateWorkflowSpec(true)))
	_, validating := ProductionHooks(memory, nil)
	for _, hook := range validating {
		if validator, ok := hook.(*ApprovalDecisionValidator); ok {
			if response := castVote(t, validator, "alice", vote("alice", "approve", "publish")); response.Allowed {
				t.Fatal("the production validator did not check the run's submitter")
			}
			return
		}
	}
	t.Fatal("ProductionHooks has no ApprovalDecision validator")
}

func ptr[T any](value T) *T { return &value }
