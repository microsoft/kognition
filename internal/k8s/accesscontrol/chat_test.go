// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

package accesscontrol

import (
	"context"
	"encoding/json"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/accesscatalog"
	"github.com/kognition-ai/kognition/internal/admission"
	"github.com/kognition-ai/kognition/internal/k8s/webhook"
)

func chatAdmission(t *testing.T, user, namespace, agent string) *admission.Response {
	t.Helper()
	raw, err := json.Marshal(api.AgentInstance{
		TypeMeta:   api.TypeMeta{APIVersion: api.APIVersion, Kind: "AgentInstance"},
		ObjectMeta: api.ObjectMeta{Name: "chat-1", Namespace: namespace},
		Spec:       api.AgentInstanceSpec{AgentRef: api.LocalObjectReference{Name: agent}, Revision: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	hook := admission.NewAgentInstanceAuthorizer(webhook.NewSubjectAccessReviewer(h.kube.AuthorizationV1().SubjectAccessReviews()))
	return hook.Validate(context.Background(), &admission.Request{
		Operation: admission.OperationCreate, Kind: "AgentInstance", Namespace: namespace, Name: "chat-1", Object: raw,
		UserInfo: admission.UserInfo{Username: user},
	})
}

func instanceAttrs(verb, name string) authorizationv1.ResourceAttributes {
	return authorizationv1.ResourceAttributes{Namespace: nsA, Group: accesscatalog.APIGroup, Resource: "agentinstances", Verb: verb, Name: name}
}

func mustReview(t *testing.T, user string, attrs authorizationv1.ResourceAttributes) bool {
	t.Helper()
	allowed, err := h.review(context.Background(), user, attrs)
	if err != nil {
		t.Fatal(err)
	}
	return allowed
}

func bindShippedRoles(t *testing.T, user string, roles ...string) {
	t.Helper()
	if err := h.addUser(user); err != nil {
		t.Fatal(err)
	}
	for _, role := range roles {
		if _, err := h.kube.RbacV1().RoleBindings(nsA).Create(context.Background(), &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: user + "-" + role},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: user}},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestChatIsAuthorizedAgainstRealRBAC(t *testing.T) {
	ctx := context.Background()
	chat, consumer := userFor("kognition-chat"), userFor("kognition-consumer")

	t.Run("only the chat role can create an instance and read one by name", func(t *testing.T) {
		if !mustReview(t, chat, instanceAttrs("create", "")) || !mustReview(t, chat, instanceAttrs("get", "chat-1")) {
			t.Fatal("the chat role cannot create and get an instance")
		}
		for _, verb := range []string{"list", "watch", "update", "patch", "delete"} {
			if mustReview(t, chat, instanceAttrs(verb, "")) {
				t.Errorf("the chat role may %s agentinstances", verb)
			}
		}
		if mustReview(t, consumer, instanceAttrs("create", "")) {
			t.Fatal("the consumer role can create an instance; chat must be a separate, explicit binding")
		}
	})

	t.Run("chat alone does not let a person run an Agent: invoke is checked at admission", func(t *testing.T) {
		if response := chatAdmission(t, chat, nsA, "analyst"); response.Allowed {
			t.Fatal("a chat-only principal started a conversation with an Agent it may not invoke")
		}
	})

	t.Run("chat plus invoke may talk to the Agents it may invoke, in its namespace only", func(t *testing.T) {
		const user = "user-chat-consumer"
		bindShippedRoles(t, user, "kognition-chat", "kognition-consumer")
		waitForAuthorization(t, user, instanceAttrs("create", ""), true)
		waitForAuthorization(t, user, authorizationv1.ResourceAttributes{Namespace: nsA, Group: accesscatalog.APIGroup, Resource: "agents", Verb: "invoke", Name: "analyst"}, true)
		if response := chatAdmission(t, user, nsA, "analyst"); !response.Allowed {
			t.Fatalf("denied: %s", response.Reason)
		}
		if response := chatAdmission(t, user, nsB, "analyst"); response.Allowed {
			t.Fatal("a binding in team-a reached team-b")
		}
	})

	t.Run("a scoped invoke grant limits which Agent a person may chat with", func(t *testing.T) {
		const user = "user-chat-scoped"
		bindShippedRoles(t, user, "kognition-chat")
		role, err := h.kube.RbacV1().Roles(nsA).Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "chat-scoped"},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{accesscatalog.APIGroup}, Resources: []string{"agents"}, Verbs: []string{"invoke"}, ResourceNames: []string{"approved"}}},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.kube.RbacV1().RoleBindings(nsA).Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "chat-scoped"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
			Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: user}},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		waitForAuthorization(t, user, authorizationv1.ResourceAttributes{Namespace: nsA, Group: accesscatalog.APIGroup, Resource: "agents", Verb: "invoke", Name: "approved"}, true)
		if response := chatAdmission(t, user, nsA, "approved"); !response.Allowed {
			t.Fatalf("the named Agent was denied: %s", response.Reason)
		}
		if response := chatAdmission(t, user, nsA, "payroll"); response.Allowed {
			t.Fatal("an Agent outside the scoped invoke grant was reachable through chat")
		}
	})

	// Documented limitation (OD-1 option C), which holds only where the cluster does not serve the
	// action API (the harness installs the chart's default, which does not): RBAC cannot scope reads
	// to the creator, so a chat holder can read any instance in its namespace by name, in line with
	// kognition-run-viewer and kognition-auditor. Pinned so a change is deliberate.
	t.Run("characterization: chat results are readable namespace-wide, not across namespaces", func(t *testing.T) {
		if !mustReview(t, chat, instanceAttrs("get", "someone-elses-conversation")) {
			t.Fatal("the documented namespace-wide visibility changed; update the access-control guide and the ADR")
		}
		if allowed, err := h.review(ctx, chat, authorizationv1.ResourceAttributes{Namespace: nsB, Group: accesscatalog.APIGroup, Resource: "agentinstances", Verb: "get", Name: "x"}); err != nil || allowed {
			t.Fatalf("a chat binding in team-a reached team-b (allowed=%v, err=%v)", allowed, err)
		}
	})

	t.Run("an authorizer that cannot decide never allows", func(t *testing.T) {
		raw, err := json.Marshal(api.AgentInstance{Spec: api.AgentInstanceSpec{AgentRef: api.LocalObjectReference{Name: "analyst"}}})
		if err != nil {
			t.Fatal(err)
		}
		hook := admission.NewAgentInstanceAuthorizer(webhook.NewSubjectAccessReviewer(nil))
		if response := hook.Validate(ctx, &admission.Request{Operation: admission.OperationCreate, Kind: "AgentInstance", Namespace: nsA, Object: raw, UserInfo: admission.UserInfo{Username: consumer}}); response.Allowed {
			t.Fatal("a missing SubjectAccessReview client allowed a conversation")
		}
	})
}
