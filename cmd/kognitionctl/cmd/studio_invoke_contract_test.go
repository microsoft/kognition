// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestStudioAgentRunCarriesItsOutputContract(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	previousClient, previousMode := k8sDynClient, k8sMode
	k8sDynClient, k8sMode = client, true
	t.Cleanup(func() { k8sDynClient, k8sMode = previousClient, previousMode })
	var created *unstructured.Unstructured
	client.PrependReactor("create", "agentinstances", func(action k8stesting.Action) (bool, runtime.Object, error) {
		created = action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		return true, created, nil
	})
	client.PrependReactor("get", "agents", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "kognition.dev/v1alpha1", "kind": "Agent",
			"metadata": map[string]any{"name": "writer", "namespace": "team-a"}}}, nil
	})
	client.PrependReactor("get", "agentinstances", func(k8stesting.Action) (bool, runtime.Object, error) {
		done := created.DeepCopy()
		done.Object["status"] = map[string]any{"phase": "Ready", "output": "{}",
			"validation": map[string]any{"status": "Passed", "reason": "ContractSatisfied", "formatRequest": "JSONMode"}}
		return true, done, nil
	})

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/invoke/agent/writer?namespace=team-a",
		strings.NewReader(`{"message":"Summarize","outputContract":{"format":"JSON","requiredFields":["summary"]}}`))
	request.SetPathValue("name", "writer")
	handleStudioInvokeAgent(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body)
	}
	contract, _, _ := unstructured.NestedString(created.Object, "spec", "sessionContext", "output_contract")
	if contract != `{"format":"JSON","requiredFields":["summary"]}` {
		t.Fatalf("sessionContext output_contract = %q", contract)
	}
	var body struct {
		Validation map[string]any `json:"validation"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body.Validation["formatRequest"] != "JSONMode" || body.Validation["status"] != "Passed" {
		t.Fatalf("response = %s", response.Body)
	}
}

func TestStudioRefusesAPerRunContractItCannotCarry(t *testing.T) {
	previousMode := k8sMode
	t.Cleanup(func() { k8sMode = previousMode })
	for _, tc := range []struct {
		name       string
		kubernetes bool
		body       string
	}{
		{"standalone mode", false, `{"message":"hi","outputContract":{"format":"JSON"}}`},
		{"unsupported format", true, `{"message":"hi","outputContract":{"format":"XML"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k8sMode = tc.kubernetes
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/api/invoke/agent/writer", strings.NewReader(tc.body))
			request.SetPathValue("name", "writer")
			handleStudioInvokeAgent(response, request)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "output contract") {
				t.Fatalf("status = %d: %s", response.Code, response.Body)
			}
		})
	}
}

func TestStudioOffersAPerRunContractOnlyWithoutTheActionAPI(t *testing.T) {
	previousMode := k8sMode
	k8sMode = true
	t.Cleanup(func() { k8sMode = previousMode })
	for _, listed := range []bool{false, true} {
		serveActionAPI(t, listed, nil)
		if got := dashboardMetadata(context.Background()).OutputContractPerRun; got == listed {
			t.Fatalf("action API served=%t, per-run contract offered=%t", listed, got)
		}
	}
}
