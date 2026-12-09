// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package apiserver

import (
	"net/http"
	"testing"

	"github.com/kognition-ai/kognition/internal/actionrules"
)

// The aggregated action server exists only in Kubernetes. The owner it records on an instance is
// what a read of an invocation is compared with, and nothing in the standalone server stamps it,
// so a value in the reserved prefix is a forgery: the standalone API refuses it like the webhook.
func TestStandaloneServerRefusesWhatOnlyTheActionServerMaySet(t *testing.T) {
	srv, memory := newProductionTestServer(t)
	post := func(resource string, body map[string]any) int {
		return doReq(t, srv, http.MethodPost, "/apis/kognition.dev/v1alpha1/namespaces/default/"+resource, body).Code
	}
	instance := func(annotations map[string]any, context map[string]any) map[string]any {
		metadata := map[string]any{"name": "chat-1"}
		if annotations != nil {
			metadata["annotations"] = annotations
		}
		return map[string]any{"metadata": metadata, "spec": map[string]any{"agentRef": map[string]any{"name": "analyst"}, "sessionContext": context}}
	}
	job := func(annotations map[string]any) map[string]any {
		metadata := map[string]any{"name": "job-1"}
		if annotations != nil {
			metadata["annotations"] = annotations
		}
		return map[string]any{"metadata": metadata, "spec": map[string]any{"agentRef": map[string]any{"name": "analyst"}, "input": "hi"}}
	}
	owner := map[string]any{actionrules.OwnerAnnotation: "victim"}

	if code := post("agentinstances", instance(owner, nil)); code != http.StatusUnprocessableEntity {
		t.Errorf("an instance with an owner: status = %d, want 422", code)
	}
	if code := post("agentinstances", instance(nil, map[string]any{"conversation_id": actionrules.ConversationIDPrefix + "abc"})); code != http.StatusUnprocessableEntity {
		t.Errorf("an instance with a derived conversation id: status = %d, want 422", code)
	}
	if code := post("agentjobs", job(owner)); code != http.StatusUnprocessableEntity {
		t.Errorf("a job with an owner: status = %d, want 422", code)
	}
	if got := len(memory.resources); got != 0 {
		t.Errorf("%d objects were stored from refused requests", got)
	}

	// The same requests without the forged value are not what is refused.
	if code := post("agentinstances", instance(map[string]any{"note": "x"}, map[string]any{"conversation_id": "chat-7"})); code != http.StatusCreated {
		t.Errorf("an ordinary instance: status = %d, want 201", code)
	}
	if code := post("agentjobs", job(map[string]any{"note": "x"})); code != http.StatusCreated {
		t.Errorf("an ordinary job: status = %d, want 201", code)
	}
}
