// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kognition-ai/kognition/api/v1alpha1"
)

const controllerAccount = "system:serviceaccount:kognition-system:kognition-controller"

func instanceWith(t *testing.T, agent string, mutate func(*v1alpha1.AgentInstance)) json.RawMessage {
	t.Helper()
	instance := v1alpha1.AgentInstance{
		TypeMeta:   v1alpha1.TypeMeta{APIVersion: v1alpha1.APIVersion, Kind: "AgentInstance"},
		ObjectMeta: v1alpha1.ObjectMeta{Name: "chat-1", Namespace: "team-a"},
		Spec: v1alpha1.AgentInstanceSpec{
			AgentRef: v1alpha1.LocalObjectReference{Name: agent}, Revision: 1,
			SessionContext: map[string]string{"input": "hello"},
		},
	}
	if mutate != nil {
		mutate(&instance)
	}
	raw, err := json.Marshal(instance)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func instanceChange(user string, operation Operation, updated, previous json.RawMessage) *Request {
	return &Request{Operation: operation, Kind: "AgentInstance", Namespace: "team-a", Name: "chat-1", Object: updated, OldObject: previous,
		UserInfo: UserInfo{Username: user, UID: "u-2", Groups: []string{"chatters"}}}
}

func withRouting(service string) func(*v1alpha1.AgentInstance) {
	return func(instance *v1alpha1.AgentInstance) {
		instance.ObjectMeta.Annotations = map[string]string{AgentServiceExecutionAnnotation: service}
	}
}

// The annotation routes execution to a named AgentService's workload and, with a
// pinned revision, the dispatcher builds the destination from it. Only the
// controller sets it, so a caller who may invoke one Agent cannot aim the run at
// another Agent's workload (review of #69).
func TestAgentInstanceRoutingAnnotationIsSetOnlyByTheController(t *testing.T) {
	invoke := allowOnly(attrs("agents", "invoke", "payroll"))
	routed := instanceWith(t, "payroll", withRouting("someone-elses-service"))
	plain := instanceWith(t, "payroll", nil)

	if response := NewAgentInstanceAuthorizer(invoke, controllerAccount).Validate(context.Background(), instanceChange("mallory", OperationCreate, routed, nil)); response.Allowed {
		t.Fatal("a person who may invoke the Agent routed the instance to another service")
	}
	if len(invoke.calls) != 0 {
		t.Fatalf("the routing annotation is refused before any review: %v", invoke.calls)
	}
	if response := NewAgentInstanceAuthorizer(allowOnly(), controllerAccount).Validate(context.Background(), instanceChange(controllerAccount, OperationCreate, routed, nil)); !response.Allowed {
		t.Fatalf("the controller routes instances for Solutions: %s", response.Reason)
	}
	for name, change := range map[string]*Request{
		"adds the annotation":     instanceChange("mallory", OperationUpdate, routed, plain),
		"changes the annotation":  instanceChange("mallory", OperationUpdate, instanceWith(t, "payroll", withRouting("other")), routed),
		"removes the annotation":  instanceChange("mallory", OperationUpdate, plain, routed),
		"adds it with new input":  instanceChange("mallory", OperationUpdate, instanceWith(t, "payroll", func(i *v1alpha1.AgentInstance) { withRouting("x")(i); i.Spec.SessionContext["input"] = "other" }), plain),
		"creates without a check": instanceChange("mallory", OperationCreate, routed, nil),
	} {
		if NewAgentInstanceAuthorizer(allowOnly(attrs("agents", "invoke", "payroll")), controllerAccount).Validate(context.Background(), change).Allowed {
			t.Errorf("a person who %s", name)
		}
	}

	// An instance the controller already routed can still be touched in ways that
	// change nothing it runs.
	labelled := instanceWith(t, "payroll", func(i *v1alpha1.AgentInstance) {
		withRouting("svc")(i)
		i.ObjectMeta.Labels = map[string]string{"team": "a"}
	})
	reviewer := allowOnly()
	if response := NewAgentInstanceAuthorizer(reviewer, controllerAccount).Validate(context.Background(), instanceChange("mallory", OperationUpdate, labelled, instanceWith(t, "payroll", withRouting("svc")))); !response.Allowed || len(reviewer.calls) != 0 {
		t.Fatalf("a metadata-only update of a routed instance is not reviewed: allowed=%v calls=%v", response.Allowed, reviewer.calls)
	}
}

// Anything in the spec decides what the controller runs, so every change to it is
// reviewed as a new invocation, as a changed AgentJob is.
func TestAgentInstanceUpdateReviewsEveryChangeToWhatRuns(t *testing.T) {
	pinned := int64(3)
	before := instanceWith(t, "payroll", nil)
	changes := map[string]json.RawMessage{
		"a new prompt":               instanceWith(t, "payroll", func(i *v1alpha1.AgentInstance) { i.Spec.SessionContext["input"] = "send the money" }),
		"another context key":        instanceWith(t, "payroll", func(i *v1alpha1.AgentInstance) { i.Spec.SessionContext["extra"] = "x" }),
		"a removed context key":      instanceWith(t, "payroll", func(i *v1alpha1.AgentInstance) { i.Spec.SessionContext = nil }),
		"a pinned agent revision":    instanceWith(t, "payroll", func(i *v1alpha1.AgentInstance) { i.Spec.AgentRevision = &pinned }),
		"another instance revision":  instanceWith(t, "payroll", func(i *v1alpha1.AgentInstance) { i.Spec.Revision = 2 }),
		"another agent (a retarget)": instanceWith(t, "analyst", nil),
	}
	for name, updated := range changes {
		t.Run(name, func(t *testing.T) {
			denied := allowOnly()
			if NewAgentInstanceAuthorizer(denied, controllerAccount).Validate(context.Background(), instanceChange("mallory", OperationUpdate, updated, before)).Allowed {
				t.Fatalf("a person without invoke changed %s of a Pending instance", name)
			}
			if len(denied.calls) == 0 {
				t.Fatal("the change was refused without asking the cluster")
			}
			agent := "payroll"
			if name == "another agent (a retarget)" {
				agent = "analyst"
			}
			allowing := allowOnly(attrs("agents", "invoke", agent))
			if response := NewAgentInstanceAuthorizer(allowing, controllerAccount).Validate(context.Background(), instanceChange("alice", OperationUpdate, updated, before)); !response.Allowed {
				t.Fatalf("a person who may invoke the Agent is allowed: %s", response.Reason)
			}
		})
	}

	t.Run("a controller update is exempt", func(t *testing.T) {
		if response := NewAgentInstanceAuthorizer(allowOnly(), controllerAccount).Validate(context.Background(), instanceChange(controllerAccount, OperationUpdate, changes["a new prompt"], before)); !response.Allowed {
			t.Fatalf("the controller changes instances after its own checks: %s", response.Reason)
		}
	})

	for name, unchanged := range map[string]json.RawMessage{
		"a label":           instanceWith(t, "payroll", func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Labels = map[string]string{"a": "b"} }),
		"an annotation":     instanceWith(t, "payroll", func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations = map[string]string{"note": "x"} }),
		"the status output": instanceWith(t, "payroll", func(i *v1alpha1.AgentInstance) { i.Status.Output = "done" }),
	} {
		reviewer := allowOnly()
		if response := NewAgentInstanceAuthorizer(reviewer, controllerAccount).Validate(context.Background(), instanceChange("mallory", OperationUpdate, unchanged, before)); !response.Allowed || len(reviewer.calls) != 0 {
			t.Errorf("changing %s changes nothing that runs, so it is not reviewed: allowed=%v calls=%v", name, response.Allowed, reviewer.calls)
		}
	}
}
