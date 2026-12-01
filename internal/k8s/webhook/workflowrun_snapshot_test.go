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

// The immutability of a started run's workflowRef depends on status.snapshotSpec
// surviving the conversion from the Kubernetes object into the admission request, so
// it is proved through the real handler (review of #60).
func TestHandleKeepsTheWorkflowReferenceOfAStartedRun(t *testing.T) {
	run := func(workflow string, started bool) runtime.RawExtension {
		object := map[string]any{
			"apiVersion": "kognition.dev/v1alpha1", "kind": "WorkflowRun",
			"metadata": map[string]any{"name": "run", "namespace": "team-a"},
			"spec":     map[string]any{"workflowRef": map[string]any{"name": workflow}, "input": "go"},
		}
		if started {
			object["status"] = map[string]any{"phase": "Running", "snapshotSpec": map[string]any{}}
		}
		raw, err := json.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		return runtime.RawExtension{Raw: raw}
	}
	update := func(after, before runtime.RawExtension) admission.Request {
		return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
			UID: "run", Operation: admissionv1.Update, Namespace: "team-a", Name: "run",
			Kind:      metav1.GroupVersionKind{Group: "kognition.dev", Version: "v1alpha1", Kind: "WorkflowRun"},
			Object:    after,
			OldObject: before,
			UserInfo:  authenticationv1.UserInfo{Username: "updater", UID: "u-3", Groups: []string{"runners"}},
		}}
	}
	allowing := func() (*recordedAccessReview, *intadmission.Chain) {
		reviews := &recordedAccessReview{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}}
		return reviews, intadmission.NewChain(nil, []intadmission.ValidatingHook{intadmission.NewWorkflowRunAuthorizer(NewSubjectAccessReviewer(reviews))})
	}

	// Even a user who may use every workflow cannot repoint a started run.
	reviews, chain := allowing()
	response := NewHandler(chain, testScheme(), testLogger()).Handle(context.Background(), update(run("a", true), run("b", true)))
	if response.Allowed {
		t.Fatal("the workflowRef of a started run was changed through the webhook")
	}
	if len(reviews.specs) != 0 {
		t.Fatalf("an immutable field is rejected before any review: %+v", reviews.specs)
	}

	// Before the run starts the same edit is an ordinary, reviewed change.
	reviews, chain = allowing()
	if response := NewHandler(chain, testScheme(), testLogger()).Handle(context.Background(), update(run("a", false), run("b", false))); !response.Allowed {
		t.Fatalf("an authorized repoint before the run started was denied: %v", response.Result)
	}
	if len(reviews.specs) != 1 || reviews.specs[0].ResourceAttributes.Name != "a" {
		t.Fatalf("the new workflow was not the one reviewed: %+v", reviews.specs)
	}

	// An update that keeps the reference is not blocked by the rule.
	_, chain = allowing()
	if response := NewHandler(chain, testScheme(), testLogger()).Handle(context.Background(), update(run("b", true), run("b", true))); !response.Allowed {
		t.Fatalf("an unchanged update of a started run was denied: %v", response.Result)
	}
}
