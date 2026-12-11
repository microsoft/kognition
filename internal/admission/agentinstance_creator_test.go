// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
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

func createdBy(who string) map[string]string { return map[string]string{CreatedByAnnotation: who} }

// createdByOf reads the creator stamp from an instance or a job.
func createdByOf(t *testing.T, object []byte) string {
	t.Helper()
	var meta struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(object, &meta); err != nil {
		t.Fatal(err)
	}
	return meta.Metadata.Annotations[CreatedByAnnotation]
}

// The person who creates an AgentInstance is recorded in kognition.dev/created-by from the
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
		"a forged creator is replaced by the requester":     {submitterController, create("alice", createdBy("bob")), "alice"},
		"another ServiceAccount is a creator like anyone":   {submitterController, create(submitterOther, nil), submitterOther},
		"the controller is recorded when it names no one":   {submitterController, create(submitterController, nil), submitterController},
		"the controller keeps the creator it was told":      {submitterController, create(submitterController, createdBy("carol")), "carol"},
		"an unauthenticated request records nobody":         {submitterController, create("", createdBy("bob")), ""},
		"without a configured controller it is just a name": {"", create(submitterController, createdBy("carol")), submitterController},
	} {
		final, _, denial := admitSubmitter(t, test.controller, test.request)
		if denial != "" || createdByOf(t, final) != test.want {
			t.Errorf("%s: denial=%q annotation=%q, want %q", name, denial, createdByOf(t, final), test.want)
		}
	}

	final, _, _ := admitSubmitter(t, submitterController, create("alice", map[string]string{"team": "a"}))
	var instance v1alpha1.AgentInstance
	if err := json.Unmarshal(final, &instance); err != nil || instance.Annotations["team"] != "a" || instance.Spec.AgentRef.Name != "payroll" {
		t.Fatalf("the instance changed beyond the annotation: %v %#v", err, instance)
	}
}

// Nothing guarded kognition.dev/submitted-by on an instance before the creator was recorded, so a
// value there is whatever its creator chose. The creator is recorded under another key, which means
// such a value is never read as a platform stamp, is not copied into the real one, and an instance
// that carries only the old key has no creator at all.
func TestAStampWrittenBeforeTheCreatorWasRecordedIsNotACreator(t *testing.T) {
	legacy := map[string]string{SubmittedByAnnotation: submitterController}
	final, _, denial := admitSubmitter(t, submitterController, Request{Operation: OperationCreate, Kind: "AgentInstance", Object: creatorInstanceObject(legacy), UserInfo: UserInfo{Username: "mallory"}})
	if denial != "" || createdByOf(t, final) != "mallory" {
		t.Fatalf("a legacy value stood in for the requester: denial=%q creator=%q", denial, createdByOf(t, final))
	}
	// An existing instance that holds only the old key stays without a creator, whoever updates it.
	for _, user := range []string{"mallory", submitterController} {
		update := Request{Operation: OperationUpdate, Kind: "AgentInstance", Object: creatorInstanceObject(legacy), OldObject: creatorInstanceObject(legacy), UserInfo: UserInfo{Username: user}}
		if final, _, denial := admitSubmitter(t, submitterController, update); denial != "" || createdByOf(t, final) != "" {
			t.Errorf("an update by %s gave a legacy instance a creator: denial=%q creator=%q", user, denial, createdByOf(t, final))
		}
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
		"a forged creator is replaced":         {create("alice", createdBy("bob")), "alice"},
		"the controller keeps what it is told": {create(submitterController, createdBy("carol")), "carol"},
		"the controller records no one":        {create(submitterController, nil), ""},
		"an unauthenticated request":           {create("", createdBy("bob")), ""},
	} {
		final, _, denial := admitSubmitter(t, submitterController, test.request)
		if denial != "" || createdByOf(t, final) != test.want {
			t.Errorf("%s: denial=%q annotation=%q, want %q", name, denial, createdByOf(t, final), test.want)
		}
	}
	recorded := createdBy("alice")
	for _, user := range []string{"alice", "bob", submitterController} {
		update := Request{Operation: OperationUpdate, Kind: "AgentJob", Object: jobObject(createdBy("bob")), OldObject: jobObject(recorded), UserInfo: UserInfo{Username: user}}
		if final, _, denial := admitSubmitter(t, submitterController, update); denial != "" || createdByOf(t, final) != "alice" {
			t.Errorf("a rewrite of a job's creator by %s: denial=%q annotation=%q", user, denial, createdByOf(t, final))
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
	recorded := createdBy("alice")
	for _, user := range []string{"alice", "bob", submitterController} {
		if final, _, denial := admitSubmitter(t, submitterController, update(user, recorded, createdBy("bob"))); denial != "" || createdByOf(t, final) != "alice" {
			t.Errorf("a rewrite by %s: denial=%q annotation=%q", user, denial, createdByOf(t, final))
		}
		if final, _, denial := admitSubmitter(t, submitterController, update(user, recorded, nil)); denial != "" || createdByOf(t, final) != "alice" {
			t.Errorf("a removal by %s: denial=%q annotation=%q", user, denial, createdByOf(t, final))
		}
		if final, _, denial := admitSubmitter(t, submitterController, update(user, nil, createdBy(user))); denial != "" || createdByOf(t, final) != "" {
			t.Errorf("a creator given to an old instance by %s: denial=%q annotation=%q", user, denial, createdByOf(t, final))
		}
	}
	if _, mutated, denial := admitSubmitter(t, submitterController, update("bob", recorded, recorded)); denial != "" || mutated {
		t.Errorf("an update that leaves it alone: mutated=%v denial=%q", mutated, denial)
	}
}

// The guard is what holds if the stamper did not run.
func TestTheGuardRefusesACreatorTheStamperWouldNotHaveWritten(t *testing.T) {
	guard := NewSubmitterGuard(submitterController)
	instanceCreate := func(user string, annotations map[string]string) Request {
		return Request{Operation: OperationCreate, Kind: "AgentInstance", Object: creatorInstanceObject(annotations), UserInfo: UserInfo{Username: user}}
	}
	instanceUpdate := func(user string, before, after map[string]string) Request {
		return Request{Operation: OperationUpdate, Kind: "AgentInstance", Object: creatorInstanceObject(after), OldObject: creatorInstanceObject(before), UserInfo: UserInfo{Username: user}}
	}
	for name, test := range map[string]struct {
		request Request
		reason  string // "" for allowed
	}{
		"a forged creator":                {instanceCreate("alice", createdBy("bob")), "set by the platform"},
		"a creator nobody authenticated":  {instanceCreate("", createdBy("bob")), "set by the platform"},
		"a creator the controller names":  {instanceCreate(submitterController, createdBy("carol")), ""},
		"a creator another account names": {instanceCreate(submitterOther, createdBy("carol")), "set by the platform"},
		"a forged job creator":            {Request{Operation: OperationCreate, Kind: "AgentJob", Object: jobObject(createdBy("bob")), UserInfo: UserInfo{Username: "alice"}}, "set by the platform"},
		"a changed job creator": {Request{Operation: OperationUpdate, Kind: "AgentJob", Object: jobObject(createdBy("bob")), OldObject: jobObject(createdBy("alice")),
			UserInfo: UserInfo{Username: "bob"}}, "cannot change"},
		"the requester as the creator":  {instanceCreate("alice", createdBy("alice")), ""},
		"the controller as the creator": {instanceCreate(submitterController, createdBy(submitterController)), ""},
		"no creator":                    {instanceCreate("alice", nil), ""},
		"a creator that is too long":    {instanceCreate(strings.Repeat("x", 600), createdBy(strings.Repeat("x", 600))), "too long"},
		"a changed creator":             {instanceUpdate("bob", createdBy("alice"), createdBy("bob")), "cannot change"},
		"a creator given to an old one": {instanceUpdate("bob", nil, createdBy("bob")), "cannot change"},
		"an unchanged creator":          {instanceUpdate("bob", createdBy("alice"), createdBy("alice")), ""},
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

// Mutation runs before validation, so what the action server's create meets in the authorizer is the
// object the stamper already changed: it carries the creator stamp, set to the server's own account.
// The authorizer must still admit a well-formed invocation, and must keep refusing a stamp that names
// anyone else (which the stamper would have replaced, so it means the stamper did not run) or any
// other annotation.
func TestTheActionServersInvocationSurvivesTheCreatorStamp(t *testing.T) {
	stamper := NewSubmitterStamper(submitterController)
	hook := newActionServerHook(allowOnly())
	request := instanceChange(actionServerAccount, OperationCreate, instanceWith(t, "payroll", invocation(nil)), nil)
	response := stamper.Mutate(context.Background(), request)
	if !response.Allowed || response.Patch == nil || createdByOf(t, response.Patch) != actionServerAccount {
		t.Fatalf("the server's create was not stamped with its own account: %+v", response)
	}
	request.Object = response.Patch
	if response := hook.Validate(context.Background(), request); !response.Allowed {
		t.Fatalf("an invocation the stamper had already marked was refused: %s", response.Reason)
	}
	if response := NewSubmitterGuard(submitterController).Validate(context.Background(), request); !response.Allowed {
		t.Fatalf("the guard refused the stamped invocation: %s", response.Reason)
	}

	for name, mutate := range map[string]func(*v1alpha1.AgentInstance){
		"a stamp naming another person": func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations[CreatedByAnnotation] = "mallory" },
		"a stamp naming the controller": func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations[CreatedByAnnotation] = submitterController },
		"a legacy submitted-by":         func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations[SubmittedByAnnotation] = actionServerAccount },
		"an empty stamp":                func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations[CreatedByAnnotation] = "" },
		"the stamp on top of an owner":  func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations[actionrules.OwnerAnnotation] = "" },
		"another annotation with a stamp": func(i *v1alpha1.AgentInstance) {
			i.ObjectMeta.Annotations[CreatedByAnnotation] = actionServerAccount
			i.ObjectMeta.Annotations["note"] = "x"
		},
	} {
		tampered := instanceChange(actionServerAccount, OperationCreate, instanceWith(t, "payroll", invocation(func(i *v1alpha1.AgentInstance) {
			i.ObjectMeta.Annotations[CreatedByAnnotation] = actionServerAccount
			mutate(i)
		})), nil)
		if hook.Validate(context.Background(), tampered).Allowed {
			t.Errorf("the server's account created an instance with %s", name)
		}
	}
}
