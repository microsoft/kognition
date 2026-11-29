// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"
	"encoding/json"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	intadmission "github.com/kognition-ai/kognition/internal/admission"
)

func TestHandleDeniesEveryGrantKindTheCallerMayNotDelegate(t *testing.T) {
	tests := []struct {
		kind     string
		spec     map[string]any
		top      map[string]any
		resource string
		name     string
	}{
		{kind: "ToolGrant", spec: map[string]any{"toolRef": map[string]any{"name": "search"}, "agentRef": map[string]any{"name": "a"}, "verbs": []string{"invoke"}}, resource: "tools", name: "search"},
		{kind: "ModelGrant", spec: map[string]any{"modelRef": map[string]any{"name": "gpt"}, "agentRef": map[string]any{"name": "a"}}, resource: "models", name: "gpt"},
		{kind: "MemoryGrant", spec: map[string]any{"memoryClaimRef": map[string]any{"name": "notes"}, "agentRef": map[string]any{"name": "a"}, "accessMode": "ReadOnly"}, resource: "memoryclaims", name: "notes"},
		{kind: "ExternalAgentGrant", spec: map[string]any{"externalAgentRef": map[string]any{"name": "partner"}, "verbs": []string{"invoke"}}, resource: "externalagents", name: "partner"},
		{kind: "AgentRoleBinding", spec: map[string]any{"roleRef": map[string]any{"name": "reader"}, "subjects": []map[string]any{{"kind": "Agent", "name": "a"}}}, resource: "agentroles", name: "reader"},
		{kind: "CrossNamespaceGrant", spec: map[string]any{"from": "team-a", "to": "team-b", "resources": []map[string]any{{"kind": "Tool", "name": "search"}}}, resource: "tools", name: "search"},
		{kind: "AgentRole", top: map[string]any{"rules": []map[string]any{{"resources": []string{"Tool"}, "verbs": []string{"get"}}}}, resource: "agentroles", name: "g"},
	}
	for _, test := range tests {
		t.Run(test.kind, func(t *testing.T) {
			object := map[string]any{
				"apiVersion": "kognition.dev/v1alpha1", "kind": test.kind,
				"metadata": map[string]any{"name": "g", "namespace": "team-a"},
			}
			if test.spec != nil {
				object["spec"] = test.spec
			}
			for key, value := range test.top {
				object[key] = value
			}
			raw, err := json.Marshal(object)
			if err != nil {
				t.Fatal(err)
			}
			request := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				UID: "grant", Operation: admissionv1.Create, Namespace: "team-a", Name: "g",
				Kind:     metav1.GroupVersionKind{Group: "kognition.dev", Version: "v1alpha1", Kind: test.kind},
				Object:   runtime.RawExtension{Raw: raw},
				UserInfo: authenticationv1.UserInfo{Username: "mallory", UID: "u-5"},
			}}
			chain := func(reviews *recordedAccessReview) *intadmission.Chain {
				return intadmission.NewChain(nil, []intadmission.ValidatingHook{intadmission.NewGrantAuthorizer(NewSubjectAccessReviewer(reviews))})
			}

			denying := &recordedAccessReview{response: &authorizationv1.SubjectAccessReview{}}
			if response := NewHandler(chain(denying), testScheme(), testLogger()).Handle(context.Background(), request); response.Allowed {
				t.Fatalf("a %s the caller may not delegate was admitted", test.kind)
			}
			if len(denying.specs) == 0 {
				t.Fatalf("the caller was never reviewed for %s", test.kind)
			}
			first := denying.specs[0]
			if first.User != "mallory" || first.UID != "u-5" || first.ResourceAttributes.Verb != "grant" || first.ResourceAttributes.Resource != test.resource || first.ResourceAttributes.Name != test.name {
				t.Fatalf("%s was not reviewed for grant on %s/%s: %+v", test.kind, test.resource, test.name, first)
			}

			allowing := &recordedAccessReview{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}}
			if response := NewHandler(chain(allowing), testScheme(), testLogger()).Handle(context.Background(), request); !response.Allowed {
				t.Fatalf("an authorized %s was denied: %v", test.kind, response.Result)
			}
		})
	}
}
