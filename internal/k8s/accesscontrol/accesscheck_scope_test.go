// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

package accesscontrol

import (
	"context"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
	"github.com/kognition-ai/kognition/internal/accesscheck"
)

// A RoleBinding to a ClusterRole puts the ClusterRole's rules into the namespace's
// SelfSubjectRulesReview, but RBAC never applies a RoleBinding to a cluster-scoped
// request. So `auth list` must not advertise the classes for such a binding, and the
// cluster must agree that the request is denied (review of #65).
func TestNamespacedBindingToAClusterRoleDoesNotAdvertiseClusterScopedAccess(t *testing.T) {
	ctx := context.Background()
	const user = "user-classes-by-rolebinding"
	if err := h.addUser(user); err != nil {
		t.Fatal(err)
	}
	if _, err := h.kube.RbacV1().RoleBindings(nsA).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "classes-by-rolebinding"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "kognition-class-viewer"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: user}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	authz := h.users[user].kube.AuthorizationV1()

	// The raw review does contain the class rules once the binding is observed, which
	// is what made the list overstate access.
	var raw []string
	deadline := time.Now().Add(20 * time.Second)
	for {
		review, err := authz.SelfSubjectRulesReviews().Create(ctx, &authorizationv1.SelfSubjectRulesReview{Spec: authorizationv1.SelfSubjectRulesReviewSpec{Namespace: nsA}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		raw = raw[:0]
		for _, rule := range review.Status.ResourceRules {
			raw = append(raw, rule.Resources...)
		}
		if strings.Contains(strings.Join(raw, ","), "modelclasses") {
			break
		}
		time.Sleep(100 * time.Millisecond)
		if time.Now().After(deadline) {
			t.Fatalf("the binding was never observed; raw review resources: %v", raw)
		}
	}

	// The real request is denied: a RoleBinding cannot authorize a cluster-scoped kind.
	decision, err := accesscheck.CanI(ctx, authz, accesscheck.Request{Verb: "get", Kind: "ModelClass", Namespace: nsA})
	if err != nil || decision.Allowed {
		t.Fatalf("a namespaced binding authorized a cluster-scoped request: %+v, %v", decision, err)
	}

	set, err := accesscheck.Rules(ctx, authz, nsA)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range set.Rows {
		base, _, _ := strings.Cut(row.Resource, "/")
		for _, kind := range h.catalog.Kinds {
			if kind.Resource == base && kind.Scope == accesscatalog.ScopeCluster {
				t.Errorf("auth list advertises %s (%s), which the cluster denies for a namespaced binding", row.Resource, strings.Join(row.Verbs, ","))
			}
		}
	}
}
