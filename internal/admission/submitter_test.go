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

const (
	submitterController = "system:serviceaccount:kognition-system:kognition-controller"
	submitterOther      = "system:serviceaccount:team-a:builder"
)

func runObject(annotations map[string]string) []byte {
	run := v1alpha1.WorkflowRun{
		TypeMeta:   v1alpha1.TypeMeta{Kind: "WorkflowRun", APIVersion: v1alpha1.APIVersion},
		ObjectMeta: v1alpha1.ObjectMeta{Name: "run", Namespace: "team-a", Annotations: annotations},
		Spec:       v1alpha1.WorkflowRunSpec{WorkflowRef: v1alpha1.LocalObjectReference{Name: "release"}},
	}
	raw, _ := json.Marshal(run)
	return raw
}

func solutionObject(annotations map[string]string, goal, targetKind, targetName string) []byte {
	solution := v1alpha1.Solution{
		TypeMeta:   v1alpha1.TypeMeta{Kind: "Solution", APIVersion: v1alpha1.APIVersion},
		ObjectMeta: v1alpha1.ObjectMeta{Name: "sol", Namespace: "team-a", Annotations: annotations},
		Spec:       v1alpha1.SolutionSpec{Goal: goal},
	}
	if targetKind != "" {
		solution.Spec.Target = &v1alpha1.SolutionTarget{Kind: targetKind, Ref: v1alpha1.LocalObjectReference{Name: targetName}}
	}
	raw, _ := json.Marshal(solution)
	return raw
}

func annotationOf(t *testing.T, object []byte) string {
	t.Helper()
	var meta struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(object, &meta); err != nil {
		t.Fatal(err)
	}
	return meta.Metadata.Annotations[SubmittedByAnnotation]
}

// admitSubmitter runs the stamper and then the guard the way the webhook chain does,
// and returns the object the guard saw.
func admitSubmitter(t *testing.T, controller string, req Request) (final []byte, mutated bool, denial string) {
	t.Helper()
	stamper, guard := NewSubmitterStamper(controller), NewSubmitterGuard(controller)
	final = req.Object
	if response := stamper.Mutate(context.Background(), &req); !response.Allowed {
		t.Fatalf("the stamper refused: %s", response.Reason)
	} else if response.Patch != nil {
		final, mutated = response.Patch, true
	}
	req.Object = final
	if response := guard.Validate(context.Background(), &req); !response.Allowed {
		return final, mutated, response.Reason
	}
	return final, mutated, ""
}

func TestSubmitterHooksHandleOnlyRunsSolutionsJobsAndInstances(t *testing.T) {
	stamper, guard := NewSubmitterStamper(submitterController), NewSubmitterGuard(submitterController)
	for _, test := range []struct {
		kind string
		op   Operation
		want bool
	}{
		{"WorkflowRun", OperationCreate, true}, {"WorkflowRun", OperationUpdate, true}, {"WorkflowRun", OperationDelete, false},
		{"Solution", OperationCreate, true}, {"Solution", OperationUpdate, true}, {"Solution", OperationDelete, false},
		{"AgentInstance", OperationCreate, true}, {"AgentInstance", OperationUpdate, true}, {"AgentInstance", OperationDelete, false},
		{"AgentJob", OperationCreate, true}, {"AgentJob", OperationUpdate, true}, {"AgentJob", OperationDelete, false},
		{"Workflow", OperationCreate, false},
	} {
		if got := stamper.Handles(test.kind, test.op); got != test.want {
			t.Errorf("stamper.Handles(%s, %s) = %v, want %v", test.kind, test.op, got, test.want)
		}
		if got := guard.Handles(test.kind, test.op); got != test.want {
			t.Errorf("guard.Handles(%s, %s) = %v, want %v", test.kind, test.op, got, test.want)
		}
	}
}

func TestTheRequesterIsRecordedAsTheSubmitterOfAWorkflowRun(t *testing.T) {
	create := func(user string, annotations map[string]string) Request {
		return Request{Operation: OperationCreate, Kind: "WorkflowRun", Object: runObject(annotations), UserInfo: UserInfo{Username: user}}
	}
	t.Run("a person's run records the person", func(t *testing.T) {
		final, mutated, denial := admitSubmitter(t, submitterController, create("alice", nil))
		if denial != "" || !mutated || annotationOf(t, final) != "alice" {
			t.Fatalf("mutated=%v denial=%q annotation=%q", mutated, denial, annotationOf(t, final))
		}
	})
	t.Run("a forged submitter is replaced by the requester", func(t *testing.T) {
		final, _, denial := admitSubmitter(t, submitterController, create("alice", map[string]string{SubmittedByAnnotation: "bob"}))
		if denial != "" || annotationOf(t, final) != "alice" {
			t.Fatalf("denial=%q annotation=%q", denial, annotationOf(t, final))
		}
	})
	t.Run("the other annotations are kept", func(t *testing.T) {
		final, _, _ := admitSubmitter(t, submitterController, create("alice", map[string]string{"team": "a"}))
		var run v1alpha1.WorkflowRun
		if err := json.Unmarshal(final, &run); err != nil || run.Annotations["team"] != "a" || run.Spec.WorkflowRef.Name != "release" {
			t.Fatalf("object changed: %v %#v", err, run)
		}
	})
	t.Run("an unauthenticated request cannot claim a submitter", func(t *testing.T) {
		final, _, denial := admitSubmitter(t, submitterController, create("", map[string]string{SubmittedByAnnotation: "bob"}))
		if denial != "" || annotationOf(t, final) != "" {
			t.Fatalf("denial=%q annotation=%q", denial, annotationOf(t, final))
		}
	})
	t.Run("the controller keeps the author it was told about", func(t *testing.T) {
		final, mutated, denial := admitSubmitter(t, submitterController, create(submitterController, map[string]string{SubmittedByAnnotation: "carol"}))
		if denial != "" || mutated || annotationOf(t, final) != "carol" {
			t.Fatalf("mutated=%v denial=%q annotation=%q", mutated, denial, annotationOf(t, final))
		}
	})
	t.Run("the controller records no submitter when it has none", func(t *testing.T) {
		final, mutated, denial := admitSubmitter(t, submitterController, create(submitterController, nil))
		if denial != "" || mutated || annotationOf(t, final) != "" {
			t.Fatalf("mutated=%v denial=%q annotation=%q", mutated, denial, annotationOf(t, final))
		}
	})
	t.Run("another ServiceAccount is a submitter like anyone else", func(t *testing.T) {
		final, _, denial := admitSubmitter(t, submitterController, create(submitterOther, map[string]string{SubmittedByAnnotation: "carol"}))
		if denial != "" || annotationOf(t, final) != submitterOther {
			t.Fatalf("denial=%q annotation=%q", denial, annotationOf(t, final))
		}
	})
	t.Run("without a configured controller nobody is exempt", func(t *testing.T) {
		final, _, denial := admitSubmitter(t, "", create(submitterController, map[string]string{SubmittedByAnnotation: "carol"}))
		if denial != "" || annotationOf(t, final) != submitterController {
			t.Fatalf("denial=%q annotation=%q", denial, annotationOf(t, final))
		}
	})
}

func TestTheSubmitterOfAWorkflowRunNeverChanges(t *testing.T) {
	update := func(user string, previous, current map[string]string) Request {
		return Request{Operation: OperationUpdate, Kind: "WorkflowRun", Object: runObject(current), OldObject: runObject(previous), UserInfo: UserInfo{Username: user}}
	}
	recorded := map[string]string{SubmittedByAnnotation: "alice"}
	for _, user := range []string{"alice", "bob", submitterController} {
		t.Run("a rewrite by "+user+" is undone", func(t *testing.T) {
			final, mutated, denial := admitSubmitter(t, submitterController, update(user, recorded, map[string]string{SubmittedByAnnotation: "bob"}))
			if denial != "" || !mutated || annotationOf(t, final) != "alice" {
				t.Fatalf("mutated=%v denial=%q annotation=%q", mutated, denial, annotationOf(t, final))
			}
		})
		t.Run("removal by "+user+" is undone", func(t *testing.T) {
			final, _, denial := admitSubmitter(t, submitterController, update(user, recorded, nil))
			if denial != "" || annotationOf(t, final) != "alice" {
				t.Fatalf("denial=%q annotation=%q", denial, annotationOf(t, final))
			}
		})
	}
	t.Run("a run that had no submitter cannot be given one", func(t *testing.T) {
		final, _, denial := admitSubmitter(t, submitterController, update("bob", nil, map[string]string{SubmittedByAnnotation: "bob"}))
		if denial != "" || annotationOf(t, final) != "" {
			t.Fatalf("denial=%q annotation=%q", denial, annotationOf(t, final))
		}
	})
	t.Run("an update that leaves it alone changes nothing", func(t *testing.T) {
		_, mutated, denial := admitSubmitter(t, submitterController, update(submitterController, recorded, recorded))
		if denial != "" || mutated {
			t.Fatalf("mutated=%v denial=%q", mutated, denial)
		}
	})
}

func TestTheAuthorOfASolutionIsTheOneWhoLastChangedWhatItStarts(t *testing.T) {
	update := func(user string, previous, current []byte) Request {
		return Request{Operation: OperationUpdate, Kind: "Solution", Object: current, OldObject: previous, UserInfo: UserInfo{Username: user}}
	}
	by := func(who string) map[string]string { return map[string]string{SubmittedByAnnotation: who} }
	original := solutionObject(by("alice"), "ship it", "Workflow", "release")

	t.Run("creation records the author", func(t *testing.T) {
		final, _, denial := admitSubmitter(t, submitterController, Request{Operation: OperationCreate, Kind: "Solution", Object: solutionObject(by("mallory"), "ship it", "Workflow", "release"), UserInfo: UserInfo{Username: "alice"}})
		if denial != "" || annotationOf(t, final) != "alice" {
			t.Fatalf("denial=%q annotation=%q", denial, annotationOf(t, final))
		}
	})
	t.Run("an edit that starts the same work keeps the author", func(t *testing.T) {
		final, _, denial := admitSubmitter(t, submitterController, update("bob", original, solutionObject(by("alice"), "ship it", "Workflow", "release")))
		if denial != "" || annotationOf(t, final) != "alice" {
			t.Fatalf("denial=%q annotation=%q", denial, annotationOf(t, final))
		}
	})
	t.Run("a different goal is a different request, made by the editor", func(t *testing.T) {
		final, _, denial := admitSubmitter(t, submitterController, update("bob", original, solutionObject(by("alice"), "ship something else", "Workflow", "release")))
		if denial != "" || annotationOf(t, final) != "bob" {
			t.Fatalf("denial=%q annotation=%q", denial, annotationOf(t, final))
		}
	})
	t.Run("a different target is a different request, made by the editor", func(t *testing.T) {
		final, _, denial := admitSubmitter(t, submitterController, update("bob", original, solutionObject(by("alice"), "ship it", "Workflow", "other")))
		if denial != "" || annotationOf(t, final) != "bob" {
			t.Fatalf("denial=%q annotation=%q", denial, annotationOf(t, final))
		}
	})
	t.Run("a forged author on an unchanged request is undone", func(t *testing.T) {
		final, _, denial := admitSubmitter(t, submitterController, update("bob", original, solutionObject(by("bob"), "ship it", "Workflow", "release")))
		if denial != "" || annotationOf(t, final) != "alice" {
			t.Fatalf("denial=%q annotation=%q", denial, annotationOf(t, final))
		}
	})
	t.Run("the controller never becomes the author", func(t *testing.T) {
		final, _, denial := admitSubmitter(t, submitterController, update(submitterController, original, solutionObject(by("alice"), "ship something else", "Workflow", "release")))
		if denial != "" || annotationOf(t, final) != "alice" {
			t.Fatalf("denial=%q annotation=%q", denial, annotationOf(t, final))
		}
	})
	t.Run("a Solution without a target is still recorded", func(t *testing.T) {
		final, _, denial := admitSubmitter(t, submitterController, Request{Operation: OperationCreate, Kind: "Solution", Object: solutionObject(nil, "plan it", "", ""), UserInfo: UserInfo{Username: "alice"}})
		if denial != "" || annotationOf(t, final) != "alice" {
			t.Fatalf("denial=%q annotation=%q", denial, annotationOf(t, final))
		}
	})
}

// The guard is what holds if the stamper did not run (another mutating webhook ran
// after it, or the request skipped the mutating webhook).
func TestTheSubmitterGuardRefusesWhatTheStamperWouldNotHaveWritten(t *testing.T) {
	guard := NewSubmitterGuard(submitterController)
	refuse := func(t *testing.T, req Request, want string) {
		t.Helper()
		if response := guard.Validate(context.Background(), &req); response.Allowed || !strings.Contains(response.Reason, want) {
			t.Fatalf("allowed=%v reason=%q, want a refusal mentioning %q", response.Allowed, response.Reason, want)
		}
	}
	accept := func(t *testing.T, req Request) {
		t.Helper()
		if response := guard.Validate(context.Background(), &req); !response.Allowed {
			t.Fatalf("refused: %s", response.Reason)
		}
	}
	recorded := func(who string) map[string]string { return map[string]string{SubmittedByAnnotation: who} }

	refuse(t, Request{Operation: OperationCreate, Kind: "WorkflowRun", Object: runObject(recorded("bob")), UserInfo: UserInfo{Username: "alice"}}, "set by the platform")
	refuse(t, Request{Operation: OperationCreate, Kind: "WorkflowRun", Object: runObject(recorded("bob")), UserInfo: UserInfo{}}, "set by the platform")
	accept(t, Request{Operation: OperationCreate, Kind: "WorkflowRun", Object: runObject(recorded("alice")), UserInfo: UserInfo{Username: "alice"}})
	accept(t, Request{Operation: OperationCreate, Kind: "WorkflowRun", Object: runObject(nil), UserInfo: UserInfo{Username: "alice"}})
	accept(t, Request{Operation: OperationCreate, Kind: "WorkflowRun", Object: runObject(recorded("carol")), UserInfo: UserInfo{Username: submitterController}})
	refuse(t, Request{Operation: OperationCreate, Kind: "WorkflowRun", Object: runObject(recorded(strings.Repeat("x", 600))), UserInfo: UserInfo{Username: submitterController}}, "too long")

	refuse(t, Request{Operation: OperationUpdate, Kind: "WorkflowRun", Object: runObject(recorded("bob")), OldObject: runObject(recorded("alice")), UserInfo: UserInfo{Username: "bob"}}, "cannot change")
	refuse(t, Request{Operation: OperationUpdate, Kind: "WorkflowRun", Object: runObject(nil), OldObject: runObject(recorded("alice")), UserInfo: UserInfo{Username: submitterController}}, "cannot change")
	refuse(t, Request{Operation: OperationUpdate, Kind: "WorkflowRun", Object: runObject(recorded("bob")), OldObject: runObject(nil), UserInfo: UserInfo{Username: "bob"}}, "cannot change")
	accept(t, Request{Operation: OperationUpdate, Kind: "WorkflowRun", Object: runObject(recorded("alice")), OldObject: runObject(recorded("alice")), UserInfo: UserInfo{Username: "bob"}})

	original := solutionObject(recorded("alice"), "ship it", "Workflow", "release")
	refuse(t, Request{Operation: OperationUpdate, Kind: "Solution", Object: solutionObject(recorded("bob"), "ship it", "Workflow", "release"), OldObject: original, UserInfo: UserInfo{Username: "bob"}}, "cannot change")
	accept(t, Request{Operation: OperationUpdate, Kind: "Solution", Object: solutionObject(recorded("bob"), "ship something else", "Workflow", "release"), OldObject: original, UserInfo: UserInfo{Username: "bob"}})
	refuse(t, Request{Operation: OperationUpdate, Kind: "Solution", Object: solutionObject(recorded("carol"), "ship something else", "Workflow", "release"), OldObject: original, UserInfo: UserInfo{Username: "bob"}}, "cannot change")
	refuse(t, Request{Operation: OperationUpdate, Kind: "Solution", Object: solutionObject(recorded(submitterController), "ship something else", "Workflow", "release"), OldObject: original, UserInfo: UserInfo{Username: submitterController}}, "cannot change")
}

func TestProductionHooksRecordTheSubmitterAndTrustOnlyTheController(t *testing.T) {
	mutating, validating := ProductionHooks(nil, nil, submitterController, "system:serviceaccount:kognition-system:tool-gateway")
	var stamper *SubmitterStamper
	for _, hook := range mutating {
		if found, ok := hook.(*SubmitterStamper); ok {
			stamper = found
		}
	}
	var guard *SubmitterGuard
	for _, hook := range validating {
		if found, ok := hook.(*SubmitterGuard); ok {
			guard = found
		}
	}
	if stamper == nil || guard == nil {
		t.Fatalf("ProductionHooks omitted the submitter hooks (stamper=%v guard=%v)", stamper != nil, guard != nil)
	}
	// Only the first username is the controller; the rest are RuntimeApproval writers.
	req := Request{Operation: OperationCreate, Kind: "WorkflowRun", Object: runObject(map[string]string{SubmittedByAnnotation: "carol"}), UserInfo: UserInfo{Username: "system:serviceaccount:kognition-system:tool-gateway"}}
	if response := stamper.Mutate(context.Background(), &req); response.Patch == nil || annotationOf(t, response.Patch) != "system:serviceaccount:kognition-system:tool-gateway" {
		t.Fatalf("a RuntimeApproval writer was allowed to supply a submitter: %#v", response)
	}
	req.UserInfo.Username = submitterController
	if response := stamper.Mutate(context.Background(), &req); response.Patch != nil {
		t.Fatalf("the controller's supplied submitter was changed")
	}
}
