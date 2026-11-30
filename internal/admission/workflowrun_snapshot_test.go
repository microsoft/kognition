// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kognition-ai/kognition/api/v1alpha1"
)

// Once the controller has snapshotted a Workflow into status.snapshotSpec it executes
// that snapshot, whatever spec.workflowRef says. Authorizing a changed reference
// would then check a Workflow that is not the one running, so the reference is
// immutable from that point (review of #60).
func snapshottedRunRequest(t *testing.T, op Operation, user string, spec, old *v1alpha1.WorkflowRunSpec, snapshotInOld, snapshotInNew bool) *Request {
	t.Helper()
	marshal := func(spec *v1alpha1.WorkflowRunSpec, snapshot bool) json.RawMessage {
		run := v1alpha1.WorkflowRun{
			TypeMeta:   v1alpha1.TypeMeta{APIVersion: v1alpha1.APIVersion, Kind: "WorkflowRun"},
			ObjectMeta: v1alpha1.ObjectMeta{Name: "run", Namespace: "team-a"},
			Spec:       *spec,
		}
		if snapshot {
			run.Status.SnapshotSpec = &v1alpha1.WorkflowSpec{}
		}
		raw, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	return &Request{Operation: op, Kind: "WorkflowRun", Namespace: "team-a", Name: "run",
		Object: marshal(spec, snapshotInNew), OldObject: marshal(old, snapshotInOld),
		UserInfo: UserInfo{Username: user, Groups: []string{"consumers"}}}
}

func TestSnapshottedRunKeepsItsWorkflowReference(t *testing.T) {
	// The updater may use A (the new reference) but not B (the snapshot that runs).
	mayUseA := func() *recordingAccessReviewer {
		return &recordingAccessReviewer{allow: map[AccessAttributes]bool{attrs("workflows", "use", "a"): true}}
	}
	const controller = "system:serviceaccount:kognition-system:kognition-controller"

	tests := []struct {
		name  string
		after func() *v1alpha1.WorkflowRunSpec
	}{
		{name: "repointed to a workflow the updater may use", after: func() *v1alpha1.WorkflowRunSpec { return runOf("a") }},
		{name: "repointed and the input changed", after: func() *v1alpha1.WorkflowRunSpec {
			spec := runOf("a")
			spec.Input = "different input"
			return spec
		}},
		{name: "reference cleared", after: func() *v1alpha1.WorkflowRunSpec {
			spec := runOf("")
			spec.Input = "different input"
			return spec
		}},
	}
	for _, test := range tests {
		for _, where := range []struct {
			name         string
			old, current bool
		}{{"snapshot in the stored object", true, false}, {"snapshot in the submitted object", false, true}, {"snapshot in both", true, true}} {
			t.Run(test.name+" ("+where.name+")", func(t *testing.T) {
				reviewer := mayUseA()
				request := snapshottedRunRequest(t, OperationUpdate, "alice", test.after(), runOf("b"), where.old, where.current)
				response := NewWorkflowRunAuthorizer(reviewer).Validate(context.Background(), request)
				if response.Allowed {
					t.Fatal("the reference of a snapshotted run was changed, so authorization would check a Workflow that is not the one executing")
				}
				if !strings.Contains(response.Reason, "workflowRef") {
					t.Fatalf("the denial must name the field, got %q", response.Reason)
				}
				if len(reviewer.calls) != 0 {
					t.Fatalf("an immutable field is rejected before any review: %v", reviewer.calls)
				}
			})
		}
	}

	t.Run("the exempt controller account may not retarget a snapshotted run either", func(t *testing.T) {
		hook := NewWorkflowRunAuthorizer(&recordingAccessReviewer{}, controller)
		if hook.Validate(context.Background(), snapshottedRunRequest(t, OperationUpdate, controller, runOf("a"), runOf("b"), true, true)).Allowed {
			t.Fatal("the exemption must not cover changing the reference of a run whose snapshot is executing")
		}
	})
}

func TestSnapshottedRunInputChangesNeedUseOnTheWorkflowThatRuns(t *testing.T) {
	changed := runOf("b")
	changed.Input = "new input"

	// Changing the input keeps the reference, so it is reviewed against B, the snapshot.
	reviewer := &recordingAccessReviewer{allow: map[AccessAttributes]bool{attrs("workflows", "use", "a"): true}}
	if NewWorkflowRunAuthorizer(reviewer).Validate(context.Background(), snapshottedRunRequest(t, OperationUpdate, "alice", changed, runOf("b"), true, true)).Allowed {
		t.Fatal("an updater who may use only A changed the input of a run executing B")
	}
	if len(reviewer.calls) != 1 || reviewer.calls[0] != attrs("workflows", "use", "b") {
		t.Fatalf("reviews = %v, want use on b, the Workflow that is executing", reviewer.calls)
	}

	reviewer = &recordingAccessReviewer{allow: map[AccessAttributes]bool{attrs("workflows", "use", "b"): true}}
	if response := NewWorkflowRunAuthorizer(reviewer).Validate(context.Background(), snapshottedRunRequest(t, OperationUpdate, "alice", changed, runOf("b"), true, true)); !response.Allowed {
		t.Fatalf("an updater who may use B was denied: %s", response.Reason)
	}
}

func TestSnapshottedRunUpdatesThatKeepTheReferenceStillWork(t *testing.T) {
	const controller = "system:serviceaccount:kognition-system:kognition-controller"
	reviewer := &recordingAccessReviewer{}
	// A finalizer or annotation update by the controller changes nothing in spec.
	if response := NewWorkflowRunAuthorizer(reviewer, controller).Validate(context.Background(), snapshottedRunRequest(t, OperationUpdate, controller, runOf("b"), runOf("b"), true, true)); !response.Allowed || len(reviewer.calls) != 0 {
		t.Fatalf("an unchanged update of a snapshotted run was blocked or reviewed: %+v %v", response, reviewer.calls)
	}
}

func TestRunWithoutASnapshotMayStillBeRepointedByAnAuthorizedUser(t *testing.T) {
	// Behavior preserved: before the run starts there is no snapshot, so changing the
	// reference is an ordinary change reviewed against the new Workflow.
	reviewer := &recordingAccessReviewer{allow: map[AccessAttributes]bool{attrs("workflows", "use", "a"): true}}
	if response := NewWorkflowRunAuthorizer(reviewer).Validate(context.Background(), snapshottedRunRequest(t, OperationUpdate, "alice", runOf("a"), runOf("b"), false, false)); !response.Allowed {
		t.Fatalf("an authorized repoint before the run started was denied: %s", response.Reason)
	}
	if len(reviewer.calls) != 1 || reviewer.calls[0] != attrs("workflows", "use", "a") {
		t.Fatalf("reviews = %v, want use on the new Workflow", reviewer.calls)
	}
	if NewWorkflowRunAuthorizer(&recordingAccessReviewer{}).Validate(context.Background(), snapshottedRunRequest(t, OperationUpdate, "alice", runOf("a"), runOf("b"), false, false)).Allowed {
		t.Fatal("a repoint to a Workflow the user may not use must stay denied")
	}
}
