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
	"github.com/kognition-ai/kognition/internal/store"
)

// solutionListStore answers List with a fixed set of Solutions; every other
// method would panic, which proves the hook uses nothing else.
type solutionListStore struct {
	store.Store
	solutions [][]byte
}

func (s solutionListStore) List(context.Context, string, store.ListOptions) ([][]byte, error) {
	return s.solutions, nil
}

func TestHandleDeniesRepointingAServiceASolutionTargets(t *testing.T) {
	solution, err := json.Marshal(map[string]any{
		"apiVersion": "kognition.dev/v1alpha1", "kind": "Solution",
		"metadata": map[string]any{"name": "s", "namespace": "team-a"},
		"spec":     map[string]any{"goal": "run it", "target": map[string]any{"kind": "AgentService", "ref": map[string]any{"name": "svc"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	service := func(agent string) runtime.RawExtension {
		raw, err := json.Marshal(map[string]any{
			"apiVersion": "kognition.dev/v1alpha1", "kind": "AgentService",
			"metadata": map[string]any{"name": "svc", "namespace": "team-a"},
			"spec":     map[string]any{"agentRef": map[string]any{"name": agent}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return runtime.RawExtension{Raw: raw}
	}
	update := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		UID: "svc", Operation: admissionv1.Update, Namespace: "team-a", Name: "svc",
		Kind:      metav1.GroupVersionKind{Group: "kognition.dev", Version: "v1alpha1", Kind: "AgentService"},
		Object:    service("payroll"),
		OldObject: service("analyst"),
		UserInfo:  authenticationv1.UserInfo{Username: "builder", UID: "u-9"},
	}}
	chain := func(reviews *recordedAccessReview) *intadmission.Chain {
		return intadmission.NewChain(nil, []intadmission.ValidatingHook{
			intadmission.NewAgentServiceRepointAuthorizer(NewSubjectAccessReviewer(reviews), solutionListStore{solutions: [][]byte{solution}}),
		})
	}

	denying := &recordedAccessReview{response: &authorizationv1.SubjectAccessReview{}}
	if response := NewHandler(chain(denying), testScheme(), testLogger()).Handle(context.Background(), update); response.Allowed {
		t.Fatal("repointing a service a Solution targets was admitted for a caller who may not invoke the new Agent")
	}
	if len(denying.specs) != 1 {
		t.Fatalf("expected one review, got %+v", denying.specs)
	}
	got := denying.specs[0]
	if got.User != "builder" || got.UID != "u-9" || got.ResourceAttributes.Verb != "invoke" || got.ResourceAttributes.Name != "payroll" || got.ResourceAttributes.Namespace != "team-a" {
		t.Fatalf("the caller was not reviewed for invoke on the new Agent: %+v", got)
	}

	allowing := &recordedAccessReview{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}}
	if response := NewHandler(chain(allowing), testScheme(), testLogger()).Handle(context.Background(), update); !response.Allowed {
		t.Fatalf("an authorized repoint was denied: %v", response.Result)
	}
}
