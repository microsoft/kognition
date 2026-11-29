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

func TestHandleDeniesAConversationWithAnAgentTheCallerMayNotInvoke(t *testing.T) {
	raw, err := json.Marshal(map[string]any{
		"apiVersion": "kognition.dev/v1alpha1", "kind": "AgentInstance",
		"metadata": map[string]any{"name": "chat-1", "namespace": "team-a"},
		"spec":     map[string]any{"agentRef": map[string]any{"name": "payroll"}, "revision": 1, "sessionContext": map[string]any{"input": "hello"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	request := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		UID: "chat", Operation: admissionv1.Create, Namespace: "team-a", Name: "chat-1",
		Kind:     metav1.GroupVersionKind{Group: "kognition.dev", Version: "v1alpha1", Kind: "AgentInstance"},
		Object:   runtime.RawExtension{Raw: raw},
		UserInfo: authenticationv1.UserInfo{Username: "mallory", UID: "u-7", Groups: []string{"chatters"}},
	}}
	chain := func(reviews *recordedAccessReview) *intadmission.Chain {
		return intadmission.NewChain(nil, []intadmission.ValidatingHook{intadmission.NewAgentInstanceAuthorizer(NewSubjectAccessReviewer(reviews))})
	}

	denying := &recordedAccessReview{response: &authorizationv1.SubjectAccessReview{}}
	if response := NewHandler(chain(denying), testScheme(), testLogger()).Handle(context.Background(), request); response.Allowed {
		t.Fatal("a conversation with an Agent the caller may not invoke was admitted")
	}
	if len(denying.specs) != 1 {
		t.Fatalf("expected one review, got %+v", denying.specs)
	}
	got := denying.specs[0]
	if got.User != "mallory" || got.UID != "u-7" || got.ResourceAttributes.Verb != "invoke" || got.ResourceAttributes.Resource != "agents" || got.ResourceAttributes.Name != "payroll" || got.ResourceAttributes.Namespace != "team-a" {
		t.Fatalf("the caller was not reviewed for invoke on the Agent: %+v", got)
	}

	allowing := &recordedAccessReview{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}}
	if response := NewHandler(chain(allowing), testScheme(), testLogger()).Handle(context.Background(), request); !response.Allowed {
		t.Fatalf("an authorized conversation was denied: %v", response.Result)
	}
}
