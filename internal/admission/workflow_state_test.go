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
)

const stateController = "system:serviceaccount:kognition-system:kognition-controller"

func stateRun(t *testing.T, annotations map[string]string) []byte {
	t.Helper()
	raw, err := json.Marshal(v1alpha1.WorkflowRun{
		ObjectMeta: v1alpha1.ObjectMeta{Name: "run-1", Namespace: "default", Annotations: annotations},
		Spec:       v1alpha1.WorkflowRunSpec{WorkflowRef: v1alpha1.LocalObjectReference{Name: "publish"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestOnlyTheControllerWritesWorkflowProgress(t *testing.T) {
	approved := map[string]string{"kognition.dev/approved-steps": "publisher"}
	for name, test := range map[string]struct {
		user      string
		operation Operation
		before    map[string]string
		after     map[string]string
		allowed   bool
	}{
		"a run submitted already approved":        {"alice", OperationCreate, nil, approved, false},
		"a run submitted with a forged tally":     {"alice", OperationCreate, nil, map[string]string{"kognition.dev/approvers.publisher": "bob,carol"}, false},
		"a run submitted with a future gate time": {"alice", OperationCreate, nil, map[string]string{"kognition.dev/gate-entered.publisher": "2999-01-01T00:00:00Z"}, false},
		"a run submitted with a tool step done":   {"alice", OperationCreate, nil, map[string]string{"kognition.dev/completed-tool-steps": "check"}, false},
		"a run submitted with a proposal":         {"alice", OperationCreate, nil, map[string]string{"kognition.dev/emergent-proposal": "{}"}, false},
		"a plain run":                             {"alice", OperationCreate, nil, map[string]string{"team": "a"}, true},
		"approving a pending run":                 {"alice", OperationUpdate, nil, approved, false},
		"clearing a rejection":                    {"alice", OperationUpdate, map[string]string{"kognition.dev/rejected-steps": "publisher"}, nil, false},
		"relabelling a run that has progress":     {"alice", OperationUpdate, approved, map[string]string{"kognition.dev/approved-steps": "publisher", "team": "a"}, true},
		"proposing steps to a running run":        {"alice", OperationUpdate, nil, map[string]string{"kognition.dev/emergent-proposal": "{}"}, true},
		"the controller recording an approval":    {stateController, OperationUpdate, nil, approved, true},
	} {
		t.Run(name, func(t *testing.T) {
			request := &Request{Operation: test.operation, Kind: "WorkflowRun", Namespace: "default", Name: "run-1", Object: stateRun(t, test.after), UserInfo: UserInfo{Username: test.user}}
			if test.operation == OperationUpdate {
				request.OldObject = stateRun(t, test.before)
			}
			response := NewWorkflowStateGuard(stateController).Validate(context.Background(), request)
			if response.Allowed != test.allowed {
				t.Errorf("allowed = %v (%s), want %v", response.Allowed, response.Reason, test.allowed)
			}
		})
	}
}

func TestProductionAdmissionRefusesAPreApprovedRun(t *testing.T) {
	mutating, validating := ProductionHooks(nil, nil, stateController)
	chain := NewChain(mutating, validating)
	_, err := chain.Admit(context.Background(), &Request{
		Operation: OperationCreate, Kind: "WorkflowRun", Namespace: "default", Name: "run-1",
		Object: stateRun(t, map[string]string{"kognition.dev/approved-steps": "publisher"}), UserInfo: UserInfo{Username: "alice"},
	})
	var denied *DeniedError
	if !errors.As(err, &denied) || !strings.Contains(denied.Reason, "create an ApprovalDecision") {
		t.Fatalf("err = %v, want the run refused", err)
	}
}
