// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kognition-ai/kognition/api/v1alpha1"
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

// The controller copies a job's annotations onto the AgentInstance it creates, so a
// person who could set the routing annotation on a job would reach the same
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
