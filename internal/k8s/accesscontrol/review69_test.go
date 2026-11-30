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
)

func realReviewer() admission.AccessReviewer {
	return webhook.NewSubjectAccessReviewer(h.kube.AuthorizationV1().SubjectAccessReviews())
}

func marshalObject(t *testing.T, object any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func instanceJSON(t *testing.T, agent string, mutate func(*api.AgentInstance)) json.RawMessage {
	t.Helper()
	instance := api.AgentInstance{
		TypeMeta:   api.TypeMeta{APIVersion: api.APIVersion, Kind: "AgentInstance"},
		ObjectMeta: api.ObjectMeta{Name: "chat-1", Namespace: nsA},
		Spec:       api.AgentInstanceSpec{AgentRef: api.LocalObjectReference{Name: agent}, Revision: 1, SessionContext: map[string]string{"input": "hello"}},
	}
	if mutate != nil {
		mutate(&instance)
	}
	return marshalObject(t, instance)
}

// Changing what a Pending instance runs is a new invocation, and only the controller
// may route it to a published service (review of #69), on a real API server.
func TestChangingWhatAnInstanceRunsIsAuthorizedAgainstRealRBAC(t *testing.T) {
	// The consumer holds invoke on every Agent in team-a; the chat role holds none.
	consumer, chat := userFor("kognition-consumer"), userFor("kognition-chat")
	hook := admission.NewAgentInstanceAuthorizer(realReviewer())
	before := instanceJSON(t, "analyst", nil)
	update := func(user string, after json.RawMessage) *admission.Response {
		return hook.Validate(context.Background(), &admission.Request{
			Operation: admission.OperationUpdate, Kind: "AgentInstance", Namespace: nsA, Name: "chat-1",
			Object: after, OldObject: before, UserInfo: admission.UserInfo{Username: user},
		})
	}
	prompt := instanceJSON(t, "analyst", func(i *api.AgentInstance) { i.Spec.SessionContext["input"] = "something else" })
	pinned := int64(3)
	revision := instanceJSON(t, "analyst", func(i *api.AgentInstance) { i.Spec.AgentRevision = &pinned })
	routed := instanceJSON(t, "analyst", func(i *api.AgentInstance) {
		i.ObjectMeta.Annotations = map[string]string{admission.AgentServiceExecutionAnnotation: "payroll-api"}
	})

	if update(chat, prompt).Allowed || update(chat, revision).Allowed {
		t.Fatal("a person without invoke changed what a Pending instance runs")
	}
	if !update(consumer, prompt).Allowed || !update(consumer, revision).Allowed {
		t.Fatal("a person who may invoke the Agent was denied a change to its own instance")
	}
	if update(consumer, routed).Allowed {
		t.Fatal("a person who may invoke the Agent routed the instance to another service")
	}
	labelled := instanceJSON(t, "analyst", func(i *api.AgentInstance) { i.ObjectMeta.Labels = map[string]string{"a": "b"} })
	if !update(chat, labelled).Allowed {
		t.Fatal("a label-only update changes nothing that runs and must stay free")
	}
}

func TestRecreatingATargetedAgentServiceIsAuthorizedAgainstRealRBAC(t *testing.T) {
	builder, consumer := userFor("kognition-builder"), userFor("kognition-consumer")
	solution := marshalObject(t, api.Solution{
		TypeMeta:   api.TypeMeta{APIVersion: api.APIVersion, Kind: "Solution"},
		ObjectMeta: api.ObjectMeta{Name: "s", Namespace: nsA},
		Spec:       api.SolutionSpec{Goal: "g", Target: &api.SolutionTarget{Kind: "AgentService", Ref: api.LocalObjectReference{Name: "svc"}}},
	})
	hook := admission.NewAgentServiceRepointAuthorizer(realReviewer(), solutionsStore{solutions: [][]byte{solution}})
	create := func(user string) *admission.Response {
		return hook.Validate(context.Background(), &admission.Request{
			Operation: admission.OperationCreate, Kind: "AgentService", Namespace: nsA, Name: "svc",
			Object: marshalObject(t, api.AgentService{
				TypeMeta:   api.TypeMeta{APIVersion: api.APIVersion, Kind: "AgentService"},
				ObjectMeta: api.ObjectMeta{Name: "svc", Namespace: nsA},
				Spec:       api.AgentServiceSpec{AgentRef: api.LocalObjectReference{Name: "payroll"}},
			}),
			UserInfo: admission.UserInfo{Username: user},
		})
	}
	if create(builder).Allowed {
		t.Fatal("a builder deleted and recreated a targeted service pointing at an Agent it may not invoke")
	}
	if !create(consumer).Allowed {
		t.Fatal("a principal that may invoke the Agent was denied")
	}
}

func TestGrantUpdatesAreAuthorizedAgainstRealRBAC(t *testing.T) {
	// The grant-admin holds grant on tools; the builder writes tools but holds no grant.
	admin, builder := userFor("kognition-grant-admin"), userFor("kognition-builder")
	hook := admission.NewGrantAuthorizer(realReviewer())
	toolGrant := func(agent string, verbs ...api.ToolGrantVerb) json.RawMessage {
		return marshalObject(t, api.ToolGrant{
			TypeMeta:   api.TypeMeta{APIVersion: api.APIVersion, Kind: "ToolGrant"},
			ObjectMeta: api.ObjectMeta{Name: "g", Namespace: nsA},
			Spec:       api.ToolGrantSpec{ToolRef: api.LocalObjectReference{Name: "search"}, AgentRef: api.LocalObjectReference{Name: agent}, Verbs: verbs},
		})
	}
	update := func(user string, after, before json.RawMessage) *admission.Response {
		return hook.Validate(context.Background(), &admission.Request{
			Operation: admission.OperationUpdate, Kind: "ToolGrant", Namespace: nsA, Name: "g",
			Object: after, OldObject: before, UserInfo: admission.UserInfo{Username: user},
		})
	}
	before := toolGrant("a", "invoke", "discover")

	// The target stays the same: only who receives the grant, or how much, changes.
	if update(builder, toolGrant("b", "invoke", "discover"), before).Allowed {
		t.Fatal("a person without the grant verb gave an existing tool grant to another agent")
	}
	if update(builder, toolGrant("a", "invoke", "discover", "inspect"), toolGrant("a", "invoke", "discover")).Allowed {
		t.Fatal("a person without the grant verb widened a tool grant")
	}
	if !update(admin, toolGrant("b", "invoke", "discover"), before).Allowed {
		t.Fatal("a grant-admin was denied a change to a grant on a tool it may grant")
	}
	if !update(builder, toolGrant("a", "invoke"), before).Allowed {
		t.Fatal("narrowing a grant must stay free, so a revocation is never blocked")
	}
}
