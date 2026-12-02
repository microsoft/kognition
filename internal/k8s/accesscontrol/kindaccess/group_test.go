// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package kindaccess

import (
	"context"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

const (
	groupMembersNS   = "e2e-group-members"
	groupOutsidersNS = "e2e-group-outsiders"
)

func groupSubject(name string) rbacv1.Subject {
	return rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: rbacv1.GroupKind, Name: name}
}

// bindGroup binds a shipped role to a group the way an operator binds it to a group
// an identity provider fills, and removes the binding when the test ends.
func bindGroup(t *testing.T, ctx context.Context, bindingName string, role accesscatalog.Role, group rbacv1.Subject) {
	t.Helper()
	clusterBound := role.Binding == accesscatalog.BindingCluster
	if err := s.bindSubject(ctx, bindingName, role.Name, clusterBound, group); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if clusterBound {
			_ = s.kube.RbacV1().ClusterRoleBindings().Delete(context.Background(), bindingName, metav1.DeleteOptions{})
		} else {
			_ = s.kube.RbacV1().RoleBindings(nsA).Delete(context.Background(), bindingName, metav1.DeleteOptions{})
		}
	})
}

func ensureNamespace(t *testing.T, ctx context.Context, name string) {
	t.Helper()
	if _, err := s.kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.kube.CoreV1().Namespaces().Delete(context.Background(), name, metav1.DeleteOptions{}) })
}

// Operators bind roles to groups, not to people (ADR-0031). Every shipped role must
// give the catalog's answer to a member of the group it is bound to and none to
// anyone else, in the bound namespace and, for a namespace-bound role, not beyond it.
// Group names come from the certificate's organization fields, so this runs for
// certificates; the token case, whose groups come from the ServiceAccount's
// namespace, is in the membership test below.
func TestEveryShippedRoleBoundToAGroupGivesTheCatalogAnswerToItsMembersOnly(t *testing.T) {
	withRoles(t)
	for _, role := range s.catalog.Roles {
		t.Run(role.Name, func(t *testing.T) {
			ctx := testContext(t)
			attrs, ok := s.probe(role)
			if !ok {
				t.Skip("the role holds no standard verb on a Kognition kind to probe")
			}
			short := strings.TrimPrefix(role.Name, "kognition-")
			group := "e2e-group-" + short
			bindGroup(t, ctx, "e2e-grp-"+short, role, groupSubject(group))

			member, err := s.newPrincipalAs(ctx, "e2e-grp-member-"+short, certificate, identity{groups: []string{group}})
			if err != nil {
				t.Fatal(err)
			}
			outsider, err := s.newPrincipalAs(ctx, "e2e-grp-outsider-"+short, certificate, identity{groups: []string{"e2e-group-unrelated"}})
			if err != nil {
				t.Fatal(err)
			}
			eventually(t, 30*time.Second, "the group binding is observed", func() (bool, error) { return member.can(ctx, attrs) })
			if allowed, err := outsider.can(ctx, attrs); err != nil || allowed {
				t.Errorf("a principal outside the group may %s %s: allowed=%v err=%v", attrs.Verb, attrs.Resource, allowed, err)
			}
			if role.Binding == accesscatalog.BindingNamespace {
				elsewhere := attrs
				elsewhere.Namespace = nsB
				if allowed, err := member.can(ctx, elsewhere); err != nil || allowed {
					t.Errorf("a member of a group bound in %s may %s %s in %s: allowed=%v err=%v", nsA, attrs.Verb, attrs.Resource, nsB, allowed, err)
				}
			}
		})
	}
}

// A person's groups are whatever their credential presents. Changing a group
// membership therefore takes effect when a credential with the new groups is
// presented, not on the next request of a credential issued earlier: Kubernetes
// does not revoke a credential that was already issued, so an old one keeps its old
// groups until it expires (TC-0407). Revoking access at once means deleting the
// binding, which the revocation test covers.
func TestChangingGroupMembershipTakesEffectOnceTheNewGroupsArePresented(t *testing.T) {
	withRoles(t)
	viewer, ok := findRole("kognition-viewer")
	if !ok {
		t.Fatal("the catalog has no kognition-viewer role")
	}
	read := func(namespace string) authorizationv1.ResourceAttributes {
		return authorizationv1.ResourceAttributes{Namespace: namespace, Group: accesscatalog.APIGroup, Resource: "agents", Verb: "get"}
	}

	type scenario struct {
		group  rbacv1.Subject
		member identity
		moved  identity
	}
	scenarios := map[credential]scenario{
		// The certificate lists its groups itself.
		certificate: {
			group:  groupSubject("e2e-group-change-viewers"),
			member: identity{groups: []string{"e2e-group-change-viewers"}},
			moved:  identity{groups: []string{"e2e-group-elsewhere"}},
		},
		// A token's groups come from its ServiceAccount's namespace.
		token: {
			group:  groupSubject("system:serviceaccounts:" + groupMembersNS),
			member: identity{namespace: groupMembersNS},
			moved:  identity{namespace: groupOutsidersNS},
		},
	}
	for _, cred := range credentials {
		sc := scenarios[cred]
		t.Run(string(cred), func(t *testing.T) {
			ctx := testContext(t)
			if cred == token {
				ensureNamespace(t, ctx, groupMembersNS)
				ensureNamespace(t, ctx, groupOutsidersNS)
			}
			name := "e2e-group-change-" + string(cred)
			bindGroup(t, ctx, name, viewer, sc.group)

			before, err := s.newPrincipalAs(ctx, name, cred, sc.member)
			if err != nil {
				t.Fatal(err)
			}
			eventually(t, 30*time.Second, "the group binding is observed", func() (bool, error) { return before.can(ctx, read(nsA)) })
			if allowed, err := before.can(ctx, read(nsB)); err != nil || allowed {
				t.Fatalf("a group bound in %s reached %s: allowed=%v err=%v", nsA, nsB, allowed, err)
			}

			// The same person after the change: a credential that no longer presents
			// the group is denied as soon as it is presented.
			after, err := s.newPrincipalAs(ctx, name, cred, sc.moved)
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				if allowed, err := after.can(ctx, read(nsA)); err != nil || allowed {
					t.Fatalf("a credential without the group was allowed: allowed=%v err=%v", allowed, err)
				}
				if time.Now().After(deadline) {
					break
				}
				time.Sleep(200 * time.Millisecond)
			}

			// The credential issued before the change still presents the old group,
			// so it still works until it expires. This is the behavior operators must
			// plan for, not a gap in the roles.
			if allowed, err := before.can(ctx, read(nsA)); err != nil || !allowed {
				t.Errorf("a credential issued before the change stopped working before it expired: allowed=%v err=%v", allowed, err)
			}

			// Presenting the group again restores access.
			restored, err := s.newPrincipalAs(ctx, name+"-again", cred, sc.member)
			if err != nil {
				t.Fatal(err)
			}
			eventually(t, 30*time.Second, "a credential presenting the group works", func() (bool, error) { return restored.can(ctx, read(nsA)) })
		})
	}
}

func findRole(name string) (accesscatalog.Role, bool) {
	for _, role := range s.catalog.Roles {
		if role.Name == name {
			return role, true
		}
	}
	return accesscatalog.Role{}, false
}
