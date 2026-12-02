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

func grantAdmission(t *testing.T, user, namespace, kind string, object any) *admission.Response {
	t.Helper()
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	hook := admission.NewGrantAuthorizer(webhook.NewSubjectAccessReviewer(h.kube.AuthorizationV1().SubjectAccessReviews()))
	return hook.Validate(context.Background(), &admission.Request{
		Operation: admission.OperationCreate, Kind: kind, Namespace: namespace, Name: "g", Object: raw,
		UserInfo: admission.UserInfo{Username: user},
	})
}

func toolGrant(namespace, tool string) api.ToolGrant {
	return api.ToolGrant{
		TypeMeta:   api.TypeMeta{APIVersion: api.APIVersion, Kind: "ToolGrant"},
		ObjectMeta: api.ObjectMeta{Name: "g", Namespace: namespace},
		Spec:       api.ToolGrantSpec{ToolRef: api.LocalObjectReference{Name: tool}, AgentRef: api.LocalObjectReference{Name: "a"}},
	}
}

func share(namespace, to, kind, name string) api.CrossNamespaceGrant {
	return api.CrossNamespaceGrant{
		TypeMeta:   api.TypeMeta{APIVersion: api.APIVersion, Kind: "CrossNamespaceGrant"},
		ObjectMeta: api.ObjectMeta{Name: "g", Namespace: namespace},
		Spec:       api.CrossNamespaceGrantSpec{From: namespace, To: to, Resources: []api.GrantResource{{Kind: kind, Name: name}}},
	}
}

// bindCustomGrantRole binds a user to a role holding the grant verb on tools, either
// in one namespace (Role) or cluster-wide (ClusterRole), optionally limited by name.
func bindCustomGrantRole(t *testing.T, user, role string, clusterWide bool, names ...string) {
	t.Helper()
	ctx := context.Background()
	if err := h.addUser(user); err != nil {
		t.Fatal(err)
	}
	rules := []rbacv1.PolicyRule{{APIGroups: []string{accesscatalog.APIGroup}, Resources: []string{"tools"}, Verbs: []string{"grant"}, ResourceNames: names}}
	subjects := []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: user}}
	var namespace string
	if clusterWide {
		if _, err := h.kube.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: role}, Rules: rules}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.kube.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: role},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects:   subjects,
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	} else {
		namespace = nsA
		if _, err := h.kube.RbacV1().Roles(nsA).Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: role}, Rules: rules}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.kube.RbacV1().RoleBindings(nsA).Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: role},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role},
			Subjects:   subjects,
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	probe := "search"
	if len(names) > 0 {
		probe = names[0]
	}
	waitForAuthorization(t, user, authorizationv1.ResourceAttributes{Namespace: namespace, Group: accesscatalog.APIGroup, Resource: "tools", Verb: "grant", Name: probe}, true)
}

func TestGrantsAreAuthorizedAgainstRealRBAC(t *testing.T) {
	grantAdmin, builder := userFor("kognition-grant-admin"), userFor("kognition-builder")

	t.Run("the shipped grant-admin keeps working for every kind a grant check names", func(t *testing.T) {
		for name, object := range map[string]struct {
			kind   string
			object any
		}{
			"tool":     {"ToolGrant", toolGrant(nsA, "search")},
			"model":    {"ModelGrant", api.ModelGrant{TypeMeta: api.TypeMeta{APIVersion: api.APIVersion, Kind: "ModelGrant"}, ObjectMeta: api.ObjectMeta{Name: "g", Namespace: nsA}, Spec: api.ModelGrantSpec{ModelRef: api.LocalObjectReference{Name: "gpt"}, AgentRef: api.LocalObjectReference{Name: "a"}}}},
			"memory":   {"MemoryGrant", api.MemoryGrant{TypeMeta: api.TypeMeta{APIVersion: api.APIVersion, Kind: "MemoryGrant"}, ObjectMeta: api.ObjectMeta{Name: "g", Namespace: nsA}, Spec: api.MemoryGrantSpec{MemoryClaimRef: api.LocalObjectReference{Name: "notes"}, AgentRef: api.LocalObjectReference{Name: "a"}, AccessMode: "ReadOnly"}}},
			"external": {"ExternalAgentGrant", api.ExternalAgentGrant{TypeMeta: api.TypeMeta{APIVersion: api.APIVersion, Kind: "ExternalAgentGrant"}, ObjectMeta: api.ObjectMeta{Name: "g", Namespace: nsA}, Spec: api.ExternalAgentGrantSpec{ExternalAgentRef: api.LocalObjectReference{Name: "partner"}}}},
			"binding":  {"AgentRoleBinding", api.AgentRoleBinding{TypeMeta: api.TypeMeta{APIVersion: api.APIVersion, Kind: "AgentRoleBinding"}, ObjectMeta: api.ObjectMeta{Name: "g", Namespace: nsA}, Spec: api.AgentRoleBindingSpec{RoleRef: api.LocalObjectReference{Name: "reader"}}}},
			"role":     {"AgentRole", api.AgentRole{TypeMeta: api.TypeMeta{APIVersion: api.APIVersion, Kind: "AgentRole"}, ObjectMeta: api.ObjectMeta{Name: "reader", Namespace: nsA}, Rules: []api.PolicyRule{{Resources: []string{"Tool", "Memory"}, Verbs: []string{"get"}}}}},
			"share":    {"CrossNamespaceGrant", share(nsA, nsB, "Tool", "search")},
		} {
			if response := grantAdmission(t, grantAdmin, nsA, object.kind, object.object); !response.Allowed {
				t.Errorf("%s: the shipped grant-admin was denied: %s", name, response.Reason)
			}
		}
	})

	t.Run("a role that may write grants but not delegate cannot grant", func(t *testing.T) {
		// The builder authors Tools but holds no grant verb, so it must not delegate them.
		if response := grantAdmission(t, builder, nsA, "ToolGrant", toolGrant(nsA, "search")); response.Allowed {
			t.Fatal("a builder delegated a Tool it may not grant")
		}
	})

	t.Run("a grant-admin's binding does not reach another namespace", func(t *testing.T) {
		if response := grantAdmission(t, grantAdmin, nsB, "ToolGrant", toolGrant(nsB, "search")); response.Allowed {
			t.Fatal("a binding in team-a reached team-b")
		}
	})

	t.Run("a shipped grant-admin cannot create a wildcard or every-namespace share", func(t *testing.T) {
		if response := grantAdmission(t, grantAdmin, nsA, "CrossNamespaceGrant", share(nsA, nsB, "Tool", "*")); response.Allowed {
			t.Fatal("a namespace-bound grant-admin shared every Tool")
		}
		if response := grantAdmission(t, grantAdmin, nsA, "CrossNamespaceGrant", share(nsA, "*", "Tool", "search")); response.Allowed {
			t.Fatal("a namespace-bound grant-admin shared a Tool with every namespace")
		}
	})

	t.Run("a grant-admin cannot share what only another namespace owns", func(t *testing.T) {
		foreign := share(nsB, nsA, "Tool", "search")
		if response := grantAdmission(t, grantAdmin, nsA, "CrossNamespaceGrant", foreign); response.Allowed {
			t.Fatal("a grant whose spec.from is another namespace was accepted")
		}
	})

	t.Run("resourceNames scopes which Tool a grant author may delegate", func(t *testing.T) {
		const user = "user-grant-scoped"
		bindCustomGrantRole(t, user, "grant-scoped", false, "approved")
		if response := grantAdmission(t, user, nsA, "ToolGrant", toolGrant(nsA, "approved")); !response.Allowed {
			t.Fatalf("the named Tool was denied: %s", response.Reason)
		}
		if response := grantAdmission(t, user, nsA, "ToolGrant", toolGrant(nsA, "payroll")); response.Allowed {
			t.Fatal("a Tool outside the scoped grant verb was delegated")
		}
		if response := grantAdmission(t, user, nsA, "CrossNamespaceGrant", share(nsA, nsB, "Tool", "*")); response.Allowed {
			t.Fatal("a name-scoped author shared every Tool")
		}
	})

	t.Run("a cluster-wide grant verb is what a wildcard or every-namespace share needs", func(t *testing.T) {
		const user = "user-grant-cluster"
		bindCustomGrantRole(t, user, "grant-cluster", true)
		if response := grantAdmission(t, user, nsA, "CrossNamespaceGrant", share(nsA, nsB, "Tool", "*")); !response.Allowed {
			t.Fatalf("a cluster-wide author was denied a wildcard share: %s", response.Reason)
		}
		if response := grantAdmission(t, user, nsA, "CrossNamespaceGrant", share(nsA, "*", "Tool", "search")); !response.Allowed {
			t.Fatalf("a cluster-wide author was denied an every-namespace share: %s", response.Reason)
		}
		if response := grantAdmission(t, user, nsA, "CrossNamespaceGrant", share(nsA, nsB, "Model", "gpt")); response.Allowed {
			t.Fatal("a verb on tools reached models")
		}
	})

	t.Run("an AgentRole needs the grant verb on every kind it reaches, wildcards included", func(t *testing.T) {
		wildcard := api.AgentRole{TypeMeta: api.TypeMeta{APIVersion: api.APIVersion, Kind: "AgentRole"}, ObjectMeta: api.ObjectMeta{Name: "everything", Namespace: nsA}, Rules: []api.PolicyRule{{Resources: []string{"*"}, Verbs: []string{"*"}}}}
		if response := grantAdmission(t, grantAdmin, nsA, "AgentRole", wildcard); response.Allowed {
			t.Fatal("a shipped grant-admin created a wildcard AgentRole")
		}
		secret := api.AgentRole{TypeMeta: api.TypeMeta{APIVersion: api.APIVersion, Kind: "AgentRole"}, ObjectMeta: api.ObjectMeta{Name: "creds", Namespace: nsA}, Rules: []api.PolicyRule{{Resources: []string{"SecretRef"}, Verbs: []string{"get"}}}}
		if response := grantAdmission(t, grantAdmin, nsA, "AgentRole", secret); response.Allowed {
			t.Fatal("a shipped grant-admin gave an agent role over SecretRef, which no grant check names")
		}
	})

	t.Run("an authorizer that cannot decide never allows", func(t *testing.T) {
		raw, err := json.Marshal(toolGrant(nsA, "search"))
		if err != nil {
			t.Fatal(err)
		}
		hook := admission.NewGrantAuthorizer(webhook.NewSubjectAccessReviewer(nil))
		if response := hook.Validate(context.Background(), &admission.Request{Operation: admission.OperationCreate, Kind: "ToolGrant", Namespace: nsA, Object: raw, UserInfo: admission.UserInfo{Username: grantAdmin}}); response.Allowed {
			t.Fatal("a missing SubjectAccessReview client allowed a grant")
		}
	})
}
