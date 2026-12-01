// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

package accesscontrol

import (
	"context"
	"encoding/json"
	"testing"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/admission"
	"github.com/kognition-ai/kognition/internal/k8s/webhook"
	"github.com/kognition-ai/kognition/internal/store"
)

type solutionsStore struct {
	store.Store
	solutions [][]byte
}

func (s solutionsStore) List(context.Context, string, store.ListOptions) ([][]byte, error) {
	return s.solutions, nil
}

func repointAdmission(t *testing.T, user, namespace string, targeted bool) *admission.Response {
	t.Helper()
	service := func(agent string) json.RawMessage {
		raw, err := json.Marshal(api.AgentService{
			TypeMeta:   api.TypeMeta{APIVersion: api.APIVersion, Kind: "AgentService"},
			ObjectMeta: api.ObjectMeta{Name: "svc", Namespace: namespace},
			Spec:       api.AgentServiceSpec{AgentRef: api.LocalObjectReference{Name: agent}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	var solutions [][]byte
	if targeted {
		raw, err := json.Marshal(api.Solution{
			TypeMeta:   api.TypeMeta{APIVersion: api.APIVersion, Kind: "Solution"},
			ObjectMeta: api.ObjectMeta{Name: "s", Namespace: namespace},
			Spec:       api.SolutionSpec{Goal: "g", Target: &api.SolutionTarget{Kind: "AgentService", Ref: api.LocalObjectReference{Name: "svc"}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		solutions = [][]byte{raw}
	}
	hook := admission.NewAgentServiceRepointAuthorizer(webhook.NewSubjectAccessReviewer(h.kube.AuthorizationV1().SubjectAccessReviews()), solutionsStore{solutions: solutions})
	return hook.Validate(context.Background(), &admission.Request{
		Operation: admission.OperationUpdate, Kind: "AgentService", Namespace: namespace, Name: "svc",
		Object: service("payroll"), OldObject: service("analyst"),
		UserInfo: admission.UserInfo{Username: user},
	})
}

func TestRepointingAServiceASolutionTargetsIsAuthorizedAgainstRealRBAC(t *testing.T) {
	builder, consumer := userFor("kognition-builder"), userFor("kognition-consumer")

	// The builder may edit AgentServices but holds no invoke, so it must not use a
	// repoint to make another author's Solution start an Agent.
	if response := repointAdmission(t, builder, nsA, true); response.Allowed {
		t.Fatal("a builder repointed a service that a Solution targets")
	}
	if response := repointAdmission(t, consumer, nsA, true); !response.Allowed {
		t.Fatalf("a principal that may invoke the new Agent was denied: %s", response.Reason)
	}
	if response := repointAdmission(t, consumer, nsB, true); response.Allowed {
		t.Fatal("a binding in team-a reached team-b")
	}
	if response := repointAdmission(t, builder, nsA, false); !response.Allowed {
		t.Fatalf("repointing a service no Solution targets must stay free: %s", response.Reason)
	}
}
