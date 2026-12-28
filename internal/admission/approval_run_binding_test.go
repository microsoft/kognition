// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kognition-ai/kognition/api/v1alpha1"
)

func TestAVoteIsBoundToTheRunItWasCastFor(t *testing.T) {
	memory := newMemStore()
	storeJSON(t, memory, "WorkflowRun", "run-1", v1alpha1.WorkflowRun{
		ObjectMeta: v1alpha1.ObjectMeta{Name: "run-1", Namespace: "team-a", UID: "run-uid"},
	})
	decision := func(run, claimed string) []byte {
		ad := v1alpha1.ApprovalDecision{
			ObjectMeta: v1alpha1.ObjectMeta{Name: "vote", Namespace: "team-a"},
			Spec:       v1alpha1.ApprovalDecisionSpec{WorkflowRunRef: v1alpha1.LocalObjectReference{Name: run}, Step: "publish", Decision: "approve", Approver: "bob"},
		}
		if claimed != "" {
			ad.ObjectMeta.Annotations = map[string]string{ApprovalRunUIDAnnotation: claimed}
		}
		raw, err := json.Marshal(ad)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	mutated := func(request *Request) string {
		t.Helper()
		response := NewApprovalRunBinder(memory).Mutate(context.Background(), request)
		if !response.Allowed {
			t.Fatal(response.Reason)
		}
		raw := []byte(response.Patch)
		if raw == nil {
			raw = request.Object
		}
		var ad v1alpha1.ApprovalDecision
		if err := json.Unmarshal(raw, &ad); err != nil {
			t.Fatal(err)
		}
		return ad.ObjectMeta.Annotations[ApprovalRunUIDAnnotation]
	}
	create := func(run, claimed string) *Request {
		return &Request{Operation: OperationCreate, Kind: "ApprovalDecision", Namespace: "team-a", Object: decision(run, claimed)}
	}

	if got := mutated(create("run-1", "")); got != "run-uid" {
		t.Errorf("a vote was bound to %q, want the run's UID", got)
	}
	if got := mutated(create("run-1", "another-run")); got != "run-uid" {
		t.Errorf("a forged binding became %q, want the run's UID", got)
	}
	if got := mutated(create("not-yet-created", "")); got != "" {
		t.Errorf("a vote for no run was bound to %q", got)
	}
	if response := NewApprovalRunBinder(memory).Mutate(context.Background(), create("not-yet-created", "guessed-uid")); response.Allowed {
		t.Error("a vote for no run kept the UID its caller chose")
	}
	update := &Request{Operation: OperationUpdate, Kind: "ApprovalDecision", Namespace: "team-a", OldObject: decision("run-1", "run-uid"), Object: decision("run-1", "another-run")}
	if got := mutated(update); got != "run-uid" {
		t.Errorf("an update rebound the vote to %q", got)
	}
	if response := NewApprovalDecisionValidator().Validate(context.Background(), update); response.Allowed {
		t.Error("an update that rebinds a vote was admitted")
	}
}
