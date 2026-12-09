// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

package actionapi

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

// The roles the chart ships are generated from the access catalog. This applies them to a real
// kube-apiserver and asks it, through the real authorizer, what each caller may do with the action
// resources, so the group, the resource names and the verbs the server asks about are the ones the
// roles grant. Nothing serves the action group here: RBAC does not need it to.
func TestRealAPIServerAuthorizesTheActionResourcesAccordingToTheGeneratedRoles(t *testing.T) {
	client, cfg := startAPIServerWithConfig(t, nil)
	ctx := context.Background()

	for _, namespace := range []string{"team-a", "team-b"} {
		if _, err := client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	roles, err := accesscatalog.Default().ClusterRoles()
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range roles {
		if _, err := client.RbacV1().ClusterRoles().Create(ctx, role.DeepCopy(), metav1.CreateOptions{}); err != nil {
			t.Fatalf("create %s: %v", role.Name, err)
		}
	}
	bind := func(namespace, role string, subject rbacv1.Subject) {
		t.Helper()
		binding := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: role + "-" + subject.Name, Namespace: namespace},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects:   []rbacv1.Subject{subject},
		}
		if _, err := client.RbacV1().RoleBindings(namespace).Create(ctx, binding, metav1.CreateOptions{}); err != nil {
			t.Fatalf("bind %s: %v", role, err)
		}
	}
	bind("team-a", "kognition-chat", rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "alice"})
	bind("team-a", "kognition-approver", rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "approvers"})
	bind("team-a", "kognition-operator", rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "olga"})
	bind("team-a", "kognition-invoker", rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "robot"})

	authz, err := NewAccessAuthorizer(AccessConfig{RESTConfig: cfg, Timeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	// A created binding is seen by the API server's authorizer a moment later, so an expected allow
	// would fail intermittently. Wait, with reviews that are never cached, until every binding made
	// above has taken effect; then the denials below are real and not a binding not yet seen.
	waitAllowed := func(who, group, resource string) {
		t.Helper()
		groups := []string{"system:authenticated"}
		if who == "carol" {
			groups = append(groups, "approvers")
		}
		attrs := authorizer.AttributesRecord{
			User: &user.DefaultInfo{Name: who, Groups: groups}, Verb: "create", Namespace: "team-a",
			APIGroup: group, APIVersion: "v1", Resource: resource, ResourceRequest: true,
		}
		deadline := time.Now().Add(30 * time.Second)
		for {
			decision, _, err := authz.Authorize(ctx, attrs)
			if err == nil && decision == authorizer.DecisionAllow {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s was never allowed to create %s: decision = %v, err = %v", who, resource, decision, err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	waitAllowed("alice", accesscatalog.ActionAPIGroup, "agentinvocations")
	waitAllowed("carol", accesscatalog.ActionAPIGroup, "runtimeapprovaldecisions")
	waitAllowed("olga", accesscatalog.ActionAPIGroup, "runtimeapprovalreconciliations")
	waitAllowed("robot", accesscatalog.APIGroup, "agentinstances")
	ask := func(who user.Info, namespace, verb, resource, name string) bool {
		t.Helper()
		decision, _, err := authz.Authorize(ctx, authorizer.AttributesRecord{
			User: who, Verb: verb, Namespace: namespace, APIGroup: accesscatalog.ActionAPIGroup, APIVersion: Version,
			Resource: resource, Name: name, ResourceRequest: true,
		})
		if err != nil {
			t.Fatalf("%s %s %s: %v", who.GetName(), verb, resource, err)
		}
		return decision == authorizer.DecisionAllow
	}
	alice := &user.DefaultInfo{Name: "alice", Groups: []string{"system:authenticated"}}
	approver := &user.DefaultInfo{Name: "carol", Groups: []string{"approvers", "system:authenticated"}}
	olga := &user.DefaultInfo{Name: "olga", Groups: []string{"system:authenticated"}}
	robot := &user.DefaultInfo{Name: "robot", Groups: []string{"system:authenticated"}}
	mallory := &user.DefaultInfo{Name: "mallory", Groups: []string{"system:authenticated"}}

	for _, tc := range []struct {
		name                      string
		who                       user.Info
		namespace, verb, resource string
		resourceName              string
		want                      bool
	}{
		{"chat creates an invocation", alice, "team-a", "create", "agentinvocations", "", true},
		{"chat reads an invocation by name", alice, "team-a", "get", "agentinvocations", "run-1", true},
		{"chat does not list invocations", alice, "team-a", "list", "agentinvocations", "", false},
		{"chat does not delete an invocation", alice, "team-a", "delete", "agentinvocations", "run-1", false},
		{"chat does not decide approvals", alice, "team-a", "create", "runtimeapprovaldecisions", "", false},
		{"chat does not reconcile", alice, "team-a", "create", "runtimeapprovalreconciliations", "", false},
		{"chat is bound per namespace", alice, "team-b", "create", "agentinvocations", "", false},
		{"the approver decides, through its group", approver, "team-a", "create", "runtimeapprovaldecisions", "", true},
		{"the approver does not invoke", approver, "team-a", "create", "agentinvocations", "", false},
		{"the approver does not reconcile", approver, "team-a", "create", "runtimeapprovalreconciliations", "", false},
		{"the operator reconciles", olga, "team-a", "create", "runtimeapprovalreconciliations", "", true},
		{"the operator does not decide", olga, "team-a", "create", "runtimeapprovaldecisions", "", false},
		{"the invoker has no action rights: it creates instances directly", robot, "team-a", "create", "agentinvocations", "", false},
		{"a caller with no role may do nothing", mallory, "team-a", "create", "agentinvocations", "", false},
		{"a caller with no role may not read an invocation", mallory, "team-a", "get", "agentinvocations", "run-1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ask(tc.who, tc.namespace, tc.verb, tc.resource, tc.resourceName); got != tc.want {
				t.Fatalf("%s %s %s in %s as %s = %v, want %v", tc.who.GetName(), tc.verb, tc.resource, tc.namespace, tc.who.GetName(), got, tc.want)
			}
		})
	}
	// Discovery of the group: every authenticated caller may read it (system:discovery), which is
	// what lets the aggregator's availability check and a client's discovery succeed.
	t.Run("discovery is readable by an authenticated caller", func(t *testing.T) {
		decision, _, err := authz.Authorize(ctx, authorizer.AttributesRecord{User: alice, Verb: "get", Path: groupVersionPath})
		if err != nil || decision != authorizer.DecisionAllow {
			t.Fatalf("decision = %v, err = %v", decision, err)
		}
	})
	t.Run("the aggregator's discovery requests pass", func(t *testing.T) {
		for _, aggregator := range []*user.DefaultInfo{
			{Name: "system:kube-aggregator", Groups: []string{"system:masters", "system:authenticated"}},
			{Name: "system:kube-aggregator", Groups: []string{"system:authenticated"}},
		} {
			for _, path := range []string{"/apis", groupVersionPath} {
				decision, _, err := authz.Authorize(ctx, authorizer.AttributesRecord{User: aggregator, Verb: "get", Path: path})
				if err != nil || decision != authorizer.DecisionAllow {
					t.Errorf("%v %s: decision = %v, err = %v", aggregator.Groups, path, decision, err)
				}
			}
		}
	})
	t.Run("an unauthenticated caller may not read it", func(t *testing.T) {
		anonymous := &user.DefaultInfo{Name: "system:anonymous", Groups: []string{"system:unauthenticated"}}
		decision, _, err := authz.Authorize(ctx, authorizer.AttributesRecord{User: anonymous, Verb: "get", Path: groupVersionPath})
		if err != nil || decision == authorizer.DecisionAllow {
			t.Fatalf("decision = %v, err = %v", decision, err)
		}
	})
}
