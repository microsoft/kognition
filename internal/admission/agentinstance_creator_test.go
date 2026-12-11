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

func creatorInstanceObject(annotations map[string]string) []byte {
	instance := v1alpha1.AgentInstance{
		TypeMeta:   v1alpha1.TypeMeta{Kind: "AgentInstance", APIVersion: v1alpha1.APIVersion},
		ObjectMeta: v1alpha1.ObjectMeta{Name: "chat-1", Namespace: "team-a", Annotations: annotations},
		Spec:       v1alpha1.AgentInstanceSpec{AgentRef: v1alpha1.LocalObjectReference{Name: "payroll"}},
	}
	raw, _ := json.Marshal(instance)
	return raw
}

func jobObject(annotations map[string]string) []byte {
	job := v1alpha1.AgentJob{
		TypeMeta:   v1alpha1.TypeMeta{Kind: "AgentJob", APIVersion: v1alpha1.APIVersion},
		ObjectMeta: v1alpha1.ObjectMeta{Name: "job-1", Namespace: "team-a", Annotations: annotations},
		Spec:       v1alpha1.AgentJobSpec{AgentRef: &v1alpha1.LocalObjectReference{Name: "payroll"}, Input: "go"},
	}
	raw, _ := json.Marshal(job)
	return raw
}

// The person who creates an AgentInstance is recorded in kognition.dev/submitted-by from the
// authenticated requester. It is how a decision on the invocation's approval knows who may not
// approve it when nobody else (the action server) has named an owner (ADR-0035). The controller
// may supply it, and only it: it does so for an instance it starts for an AgentJob, copying the
// creator the job's own stamp vouches for. What it starts for anything else records the controller.
func TestTheRequesterIsRecordedAsTheCreatorOfAnAgentInstance(t *testing.T) {
	create := func(user string, annotations map[string]string) Request {
		return Request{Operation: OperationCreate, Kind: "AgentInstance", Object: creatorInstanceObject(annotations), UserInfo: UserInfo{Username: user}}
	}
	for name, test := range map[string]struct {
		controller string
		request    Request
		want       string
	}{
		"a person's instance records the person":            {submitterController, create("alice", nil), "alice"},
		"a forged creator is replaced by the requester":     {submitterController, create("alice", map[string]string{SubmittedByAnnotation: "bob"}), "alice"},
		"another ServiceAccount is a creator like anyone":   {submitterController, create(submitterOther, nil), submitterOther},
		"the controller is recorded when it names no one":   {submitterController, create(submitterController, nil), submitterController},
		"the controller keeps the creator it was told":      {submitterController, create(submitterController, map[string]string{SubmittedByAnnotation: "carol"}), "carol"},
		"an unauthenticated request records nobody":         {submitterController, create("", map[string]string{SubmittedByAnnotation: "bob"}), ""},
		"without a configured controller it is just a name": {"", create(submitterController, map[string]string{SubmittedByAnnotation: "carol"}), submitterController},
	} {
		final, _, denial := admitSubmitter(t, test.controller, test.request)
		if denial != "" || annotationOf(t, final) != test.want {
			t.Errorf("%s: denial=%q annotation=%q, want %q", name, denial, annotationOf(t, final), test.want)
		}
	}

	final, _, _ := admitSubmitter(t, submitterController, create("alice", map[string]string{"team": "a"}))
	var instance v1alpha1.AgentInstance
	if err := json.Unmarshal(final, &instance); err != nil || instance.Annotations["team"] != "a" || instance.Spec.AgentRef.Name != "payroll" {
		t.Fatalf("the instance changed beyond the annotation: %v %#v", err, instance)
	}
}

// An AgentJob records the person who created it, so that the instance the controller starts for it
// can carry that person: otherwise creating a job would be a way to invoke an agent and approve its
// action as the owner of nothing. Like a run's submitter, it cannot be forged or changed, and the
// controller (which creates jobs for Solutions and Workflows) may supply it.
func TestTheRequesterIsRecordedAsTheCreatorOfAnAgentJob(t *testing.T) {
	create := func(user string, annotations map[string]string) Request {
		return Request{Operation: OperationCreate, Kind: "AgentJob", Object: jobObject(annotations), UserInfo: UserInfo{Username: user}}
	}
	for name, test := range map[string]struct {
		request Request
		want    string
	}{
		"a person's job records the person":    {create("alice", nil), "alice"},
		"a forged creator is replaced":         {create("alice", map[string]string{SubmittedByAnnotation: "bob"}), "alice"},
		"the controller keeps what it is told": {create(submitterController, map[string]string{SubmittedByAnnotation: "carol"}), "carol"},
		"the controller records no one":        {create(submitterController, nil), ""},
		"an unauthenticated request":           {create("", map[string]string{SubmittedByAnnotation: "bob"}), ""},
	} {
		final, _, denial := admitSubmitter(t, submitterController, test.request)
		if denial != "" || annotationOf(t, final) != test.want {
			t.Errorf("%s: denial=%q annotation=%q, want %q", name, denial, annotationOf(t, final), test.want)
		}
	}
	recorded := map[string]string{SubmittedByAnnotation: "alice"}
	for _, user := range []string{"alice", "bob", submitterController} {
		update := Request{Operation: OperationUpdate, Kind: "AgentJob", Object: jobObject(map[string]string{SubmittedByAnnotation: "bob"}), OldObject: jobObject(recorded), UserInfo: UserInfo{Username: user}}
		if final, _, denial := admitSubmitter(t, submitterController, update); denial != "" || annotationOf(t, final) != "alice" {
			t.Errorf("a rewrite of a job's creator by %s: denial=%q annotation=%q", user, denial, annotationOf(t, final))
		}
	}
	var job v1alpha1.AgentJob
	final, _, _ := admitSubmitter(t, submitterController, create("alice", nil))
	if err := json.Unmarshal(final, &job); err != nil || job.Spec.Input != "go" || job.Spec.AgentRef == nil || job.Spec.AgentRef.Name != "payroll" {
		t.Fatalf("the job changed beyond the annotation: %v %#v", err, job)
	}
}

// Once recorded, the creator never changes, and an instance created before it was recorded cannot be
// given one: someone who could, by editing an old instance, would name themselves or anyone as its
// creator. Both leave the owner "unknown", which an approval policy that requires an independent
// approver refuses.
func TestTheCreatorOfAnAgentInstanceNeverChanges(t *testing.T) {
	update := func(user string, previous, current map[string]string) Request {
		return Request{Operation: OperationUpdate, Kind: "AgentInstance", Object: creatorInstanceObject(current), OldObject: creatorInstanceObject(previous), UserInfo: UserInfo{Username: user}}
	}
	recorded := map[string]string{SubmittedByAnnotation: "alice"}
	for _, user := range []string{"alice", "bob", submitterController} {
		if final, _, denial := admitSubmitter(t, submitterController, update(user, recorded, map[string]string{SubmittedByAnnotation: "bob"})); denial != "" || annotationOf(t, final) != "alice" {
			t.Errorf("a rewrite by %s: denial=%q annotation=%q", user, denial, annotationOf(t, final))
		}
		if final, _, denial := admitSubmitter(t, submitterController, update(user, recorded, nil)); denial != "" || annotationOf(t, final) != "alice" {
			t.Errorf("a removal by %s: denial=%q annotation=%q", user, denial, annotationOf(t, final))
		}
		if final, _, denial := admitSubmitter(t, submitterController, update(user, nil, map[string]string{SubmittedByAnnotation: user})); denial != "" || annotationOf(t, final) != "" {
			t.Errorf("a creator given to an old instance by %s: denial=%q annotation=%q", user, denial, annotationOf(t, final))
		}
	}
	if _, mutated, denial := admitSubmitter(t, submitterController, update("bob", recorded, recorded)); denial != "" || mutated {
		t.Errorf("an update that leaves it alone: mutated=%v denial=%q", mutated, denial)
	}
}

// The guard is what holds if the stamper did not run.
func TestTheGuardRefusesACreatorTheStamperWouldNotHaveWritten(t *testing.T) {
	guard := NewSubmitterGuard(submitterController)
	for name, test := range map[string]struct {
		request Request
		reason  string // "" for allowed
	}{
		"a forged creator":                {Request{Operation: OperationCreate, Kind: "AgentInstance", Object: creatorInstanceObject(map[string]string{SubmittedByAnnotation: "bob"}), UserInfo: UserInfo{Username: "alice"}}, "set by the platform"},
		"a creator nobody authenticated":  {Request{Operation: OperationCreate, Kind: "AgentInstance", Object: creatorInstanceObject(map[string]string{SubmittedByAnnotation: "bob"})}, "set by the platform"},
		"a creator the controller names":  {Request{Operation: OperationCreate, Kind: "AgentInstance", Object: creatorInstanceObject(map[string]string{SubmittedByAnnotation: "carol"}), UserInfo: UserInfo{Username: submitterController}}, ""},
		"a creator another account names": {Request{Operation: OperationCreate, Kind: "AgentInstance", Object: creatorInstanceObject(map[string]string{SubmittedByAnnotation: "carol"}), UserInfo: UserInfo{Username: submitterOther}}, "set by the platform"},
		"a forged job creator":            {Request{Operation: OperationCreate, Kind: "AgentJob", Object: jobObject(map[string]string{SubmittedByAnnotation: "bob"}), UserInfo: UserInfo{Username: "alice"}}, "set by the platform"},
		"a changed job creator":           {Request{Operation: OperationUpdate, Kind: "AgentJob", Object: jobObject(map[string]string{SubmittedByAnnotation: "bob"}), OldObject: jobObject(map[string]string{SubmittedByAnnotation: "alice"}), UserInfo: UserInfo{Username: "bob"}}, "cannot change"},
		"the requester as the creator":    {Request{Operation: OperationCreate, Kind: "AgentInstance", Object: creatorInstanceObject(map[string]string{SubmittedByAnnotation: "alice"}), UserInfo: UserInfo{Username: "alice"}}, ""},
		"the controller as the creator":   {Request{Operation: OperationCreate, Kind: "AgentInstance", Object: creatorInstanceObject(map[string]string{SubmittedByAnnotation: submitterController}), UserInfo: UserInfo{Username: submitterController}}, ""},
		"no creator":                      {Request{Operation: OperationCreate, Kind: "AgentInstance", Object: creatorInstanceObject(nil), UserInfo: UserInfo{Username: "alice"}}, ""},
		"a creator that is too long":      {Request{Operation: OperationCreate, Kind: "AgentInstance", Object: creatorInstanceObject(map[string]string{SubmittedByAnnotation: strings.Repeat("x", 600)}), UserInfo: UserInfo{Username: strings.Repeat("x", 600)}}, "too long"},
		"a changed creator":               {Request{Operation: OperationUpdate, Kind: "AgentInstance", Object: creatorInstanceObject(map[string]string{SubmittedByAnnotation: "bob"}), OldObject: creatorInstanceObject(map[string]string{SubmittedByAnnotation: "alice"}), UserInfo: UserInfo{Username: "bob"}}, "cannot change"},
		"a creator given to an old one":   {Request{Operation: OperationUpdate, Kind: "AgentInstance", Object: creatorInstanceObject(map[string]string{SubmittedByAnnotation: "bob"}), OldObject: creatorInstanceObject(nil), UserInfo: UserInfo{Username: "bob"}}, "cannot change"},
		"an unchanged creator":            {Request{Operation: OperationUpdate, Kind: "AgentInstance", Object: creatorInstanceObject(map[string]string{SubmittedByAnnotation: "alice"}), OldObject: creatorInstanceObject(map[string]string{SubmittedByAnnotation: "alice"}), UserInfo: UserInfo{Username: "bob"}}, ""},
	} {
		request := test.request
		response := guard.Validate(context.Background(), &request)
		switch {
		case test.reason == "" && !response.Allowed:
			t.Errorf("%s: refused: %s", name, response.Reason)
		case test.reason != "" && (response.Allowed || !strings.Contains(response.Reason, test.reason)):
			t.Errorf("%s: allowed=%v reason=%q, want a refusal mentioning %q", name, response.Allowed, response.Reason, test.reason)
		}
	}
}
