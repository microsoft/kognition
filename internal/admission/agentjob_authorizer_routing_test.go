// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
)

func jobWithRouting(t *testing.T, spec *v1alpha1.AgentJobSpec, service string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v1alpha1.AgentJob{
		TypeMeta:   v1alpha1.TypeMeta{APIVersion: v1alpha1.APIVersion, Kind: "AgentJob"},
		ObjectMeta: v1alpha1.ObjectMeta{Name: "job", Namespace: "team-a", Annotations: map[string]string{AgentServiceExecutionAnnotation: service}},
		Spec:       *spec,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// The controller copies a job's annotations onto the AgentInstance it creates, as its exempt
// account, so the instance rule never sees them. A person who could put the owner of an invocation
// on a job would have it recorded on an instance, which only the action server may do. The hook
// refuses the reserved prefix from every account but the controller, before any review and even
// for a job that names no Agent.
func TestAgentJobReservedAnnotationsAreRefusedFromEveryoneButTheController(t *testing.T) {
	invoke := attrs("agents", "invoke", "analyst")
	with := func(spec *v1alpha1.AgentJobSpec, annotations map[string]string) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(v1alpha1.AgentJob{
			TypeMeta:   v1alpha1.TypeMeta{APIVersion: v1alpha1.APIVersion, Kind: "AgentJob"},
			ObjectMeta: v1alpha1.ObjectMeta{Name: "job", Namespace: "team-a", Annotations: annotations},
			Spec:       *spec,
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	owner := map[string]string{actionrules.OwnerAnnotation: "victim"}
	request := func(op Operation, user string, spec *v1alpha1.AgentJobSpec, updated, previous map[string]string) *Request {
		r := agentJobRequest(t, op, user, spec, nil)
		r.Object = with(spec, updated)
		if op == OperationUpdate {
			r.OldObject = with(spec, previous)
		}
		return r
	}
	for name, r := range map[string]*Request{
		"creates with the owner":              request(OperationCreate, "mallory", jobByRef("analyst"), owner, nil),
		"creates with a key under the prefix": request(OperationCreate, "mallory", jobByRef("analyst"), map[string]string{actionrules.AnnotationPrefix + "x": "1"}, nil),
		"creates a job with no Agent":         request(OperationCreate, "mallory", &v1alpha1.AgentJobSpec{}, owner, nil),
		"adds the owner":                      request(OperationUpdate, "mallory", jobByRef("analyst"), owner, nil),
		"changes the owner":                   request(OperationUpdate, "mallory", jobByRef("analyst"), map[string]string{actionrules.OwnerAnnotation: "b"}, owner),
		"removes the owner":                   request(OperationUpdate, "mallory", jobByRef("analyst"), nil, owner),
	} {
		reviewer := allowOnly(invoke)
		if NewAgentJobAuthorizer(reviewer, controllerAccount).Validate(context.Background(), r).Allowed {
			t.Errorf("a person who may invoke the Agent %s", name)
		}
		if len(reviewer.calls) != 0 {
			t.Errorf("%s: refused only after asking the cluster: %v", name, reviewer.calls)
		}
	}

	if response := NewAgentJobAuthorizer(allowOnly(), controllerAccount).Validate(context.Background(), request(OperationCreate, controllerAccount, jobByRef("analyst"), owner, nil)); !response.Allowed {
		t.Fatalf("the controller keeps its exemption: %s", response.Reason)
	}
	reviewer := allowOnly()
	kept := request(OperationUpdate, "mallory", jobByRef("analyst"), map[string]string{actionrules.OwnerAnnotation: "victim", "note": "x"}, owner)
	if response := NewAgentJobAuthorizer(reviewer, controllerAccount).Validate(context.Background(), kept); !response.Allowed || len(reviewer.calls) != 0 {
		t.Fatalf("an update that leaves the reserved annotations as they were is not refused: allowed=%v calls=%v", response.Allowed, reviewer.calls)
	}
}

// The controller copies a job's annotations onto the AgentInstance it creates, so a person who
// could set the routing annotation on a job would reach the same
// unchecked destination as through an instance (review of #69).
func TestAgentJobRoutingAnnotationIsSetOnlyByTheController(t *testing.T) {
	invoke := attrs("agents", "invoke", "analyst")
	routed := func() *Request {
		request := agentJobRequest(t, OperationCreate, "mallory", jobByRef("analyst"), nil)
		request.Object = jobWithRouting(t, jobByRef("analyst"), "someone-elses-service")
		return request
	}

	reviewer := allowOnly(invoke)
	if NewAgentJobAuthorizer(reviewer, controllerAccount).Validate(context.Background(), routed()).Allowed {
		t.Fatal("a person who may invoke the Agent routed the job to another service")
	}
	if len(reviewer.calls) != 0 {
		t.Fatalf("the routing annotation is refused before any review: %v", reviewer.calls)
	}

	request := routed()
	request.UserInfo.Username = controllerAccount
	if response := NewAgentJobAuthorizer(allowOnly(), controllerAccount).Validate(context.Background(), request); !response.Allowed {
		t.Fatalf("the controller routes the jobs it creates for Solutions: %s", response.Reason)
	}

	update := agentJobRequest(t, OperationUpdate, "mallory", jobByRef("analyst"), jobByRef("analyst"))
	update.Object = jobWithRouting(t, jobByRef("analyst"), "other")
	if NewAgentJobAuthorizer(allowOnly(invoke), controllerAccount).Validate(context.Background(), update).Allowed {
		t.Fatal("a person added the routing annotation to an existing job")
	}

	unchanged := agentJobRequest(t, OperationUpdate, "mallory", jobByRef("analyst"), jobByRef("analyst"))
	unchanged.Object = jobWithRouting(t, jobByRef("analyst"), "svc")
	unchanged.OldObject = jobWithRouting(t, jobByRef("analyst"), "svc")
	reviewer = allowOnly()
	if response := NewAgentJobAuthorizer(reviewer, controllerAccount).Validate(context.Background(), unchanged); !response.Allowed || len(reviewer.calls) != 0 {
		t.Fatalf("an update that keeps the routing and the execution is not reviewed: allowed=%v calls=%v", response.Allowed, reviewer.calls)
	}
}
