// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package kindaccess

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
	"github.com/kognition-ai/kognition/internal/accesscheck"
)

var customVerbs = []string{"use", "invoke", "grant", "approve", "reject", "reconcile", "bind", "escalate", "impersonate"}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// withRoles skips a test in the phase that removed the chart's roles.
func withRoles(t *testing.T) {
	t.Helper()
	if s.phase == phaseRemoved {
		t.Skip("the roles are removed in this phase")
	}
}

// attributes asks about no particular object: every shipped Kognition grant is
// unrestricted by name, so a review that named one would pass for a role that had
// been narrowed to that name.
func attributes(crd accesscatalog.ShippedCRD, namespace, subresource, verb string) authorizationv1.ResourceAttributes {
	return authorizationv1.ResourceAttributes{Namespace: namespace, Group: crd.Group, Resource: crd.Resource, Subresource: subresource, Verb: verb}
}

func namespacesFor(crd accesscatalog.ShippedCRD) []string {
	if crd.Scope == accesscatalog.ScopeNamespaced {
		return []string{nsA, nsB}
	}
	return []string{""}
}

// expected is the catalog's answer, including how the binding is scoped: a role
// bound in team-a applies only there and never to cluster-scoped kinds.
func expected(role accesscatalog.Role, crd accesscatalog.ShippedCRD, namespace, subresource, verb string) bool {
	if !s.catalog.PermitsWithoutActionAPI(role.Name, crd.Kind, subresource, verb) {
		return false
	}
	if role.Binding == accesscatalog.BindingNamespace {
		return crd.Scope == accesscatalog.ScopeNamespaced && namespace == nsA
	}
	return true
}

func TestEveryShippedRoleMatchesTheCatalogForBothCredentialTypes(t *testing.T) {
	withRoles(t)
	for _, role := range s.catalog.Roles {
		for _, cred := range credentials {
			role, p := role, s.byRole[role.Name][cred]
			t.Run(role.Name+"/"+string(cred), func(t *testing.T) {
				t.Parallel()
				ctx := testContext(t)
				for _, crd := range s.crds {
					for _, namespace := range namespacesFor(crd) {
						for _, verb := range standardVerbs {
							got, err := p.can(ctx, attributes(crd, namespace, "", verb))
							if err != nil {
								t.Fatal(err)
							}
							if want := expected(role, crd, namespace, "", verb); got != want {
								t.Errorf("%s (%s) may %s %s in %q = %v, catalog says %v", role.Name, p.cred, verb, crd.Resource, namespace, got, want)
							}
						}
					}
				}
			})
		}
	}
}

func TestCustomVerbsAndSubresourcesMatchTheCatalogForBothCredentialTypes(t *testing.T) {
	withRoles(t)
	for _, role := range s.catalog.Roles {
		for _, cred := range credentials {
			role, p := role, s.byRole[role.Name][cred]
			t.Run(role.Name+"/"+string(cred), func(t *testing.T) {
				t.Parallel()
				ctx := testContext(t)
				check := func(crd accesscatalog.ShippedCRD, namespace, subresource, verb string) {
					got, err := p.can(ctx, attributes(crd, namespace, subresource, verb))
					if err != nil {
						t.Fatal(err)
					}
					if want := expected(role, crd, namespace, subresource, verb); got != want {
						t.Errorf("%s (%s) may %s %s/%s in %q = %v, catalog says %v", role.Name, p.cred, verb, crd.Resource, subresource, namespace, got, want)
					}
				}
				for _, crd := range s.crds {
					for _, namespace := range namespacesFor(crd) {
						for _, verb := range customVerbs {
							check(crd, namespace, "", verb)
						}
						if crd.HasStatus {
							for _, verb := range []string{"get", "update", "patch"} {
								check(crd, namespace, "status", verb)
							}
						}
						if crd.Resource == "runtimeapprovals" {
							for _, subresource := range []string{"decision", "reconcile"} {
								for _, verb := range customVerbs {
									check(crd, namespace, subresource, verb)
								}
							}
						}
					}
				}
			})
		}
	}
}

func TestNoRoleReachesSecretsPodsOrClusterAdministration(t *testing.T) {
	withRoles(t)
	type probe struct {
		group, resource, subresource, verb string
	}
	rbac := rbacv1.GroupName
	probes := []probe{
		{"", "secrets", "", "get"}, {"", "secrets", "", "list"}, {"", "secrets", "", "watch"}, {"", "secrets", "", "create"},
		{"", "pods", "", "get"}, {"", "pods", "", "list"}, {"", "pods", "", "create"},
		{"", "pods", "portforward", "create"}, {"", "pods", "exec", "create"}, {"", "pods", "attach", "create"},
		{"", "serviceaccounts", "token", "create"},
		{rbac, "roles", "", "create"}, {rbac, "roles", "", "update"}, {rbac, "roles", "", "delete"},
		{rbac, "rolebindings", "", "create"}, {rbac, "rolebindings", "", "update"}, {rbac, "rolebindings", "", "patch"}, {rbac, "rolebindings", "", "delete"},
		{rbac, "clusterroles", "", "bind"}, {rbac, "clusterroles", "", "escalate"},
		{rbac, "clusterrolebindings", "", "create"}, {rbac, "clusterrolebindings", "", "delete"},
	}
	for _, role := range s.catalog.Roles {
		for _, cred := range credentials {
			role, p := role, s.byRole[role.Name][cred]
			t.Run(role.Name+"/"+string(cred), func(t *testing.T) {
				ctx := testContext(t)
				for _, namespace := range []string{nsA, nsB} {
					for _, pr := range probes {
						// The access-admin manages bindings in its own namespace, and may
						// bind only the namespace-bound Kognition roles.
						if role.Name == "kognition-access-admin" && namespace == nsA && pr.group == rbac &&
							(pr.resource == "rolebindings" || (pr.resource == "clusterroles" && pr.verb == "bind")) {
							continue
						}
						got, err := p.can(ctx, authorizationv1.ResourceAttributes{Namespace: namespace, Group: pr.group, Resource: pr.resource, Subresource: pr.subresource, Verb: pr.verb})
						if err != nil {
							t.Fatal(err)
						}
						if got {
							t.Errorf("%s (%s) may %s %s/%s in %s", role.Name, p.cred, pr.verb, pr.resource, pr.subresource, namespace)
						}
					}
					if _, err := p.kube.CoreV1().Secrets(namespace).List(ctx, metav1.ListOptions{}); !apierrors.IsForbidden(err) {
						t.Errorf("listing Secrets in %s must be Forbidden (err=%v)", namespace, err)
					}
				}
				for _, cluster := range []authorizationv1.ResourceAttributes{
					{Resource: "nodes", Verb: "list"}, {Resource: "namespaces", Verb: "list"}, {Resource: "namespaces", Verb: "create"},
					{Group: rbacv1.GroupName, Resource: "clusterroles", Verb: "create"}, {Group: rbacv1.GroupName, Resource: "clusterrolebindings", Verb: "create"},
					{Resource: "*", Verb: "*"},
				} {
					got, err := p.can(ctx, cluster)
					if err != nil {
						t.Fatal(err)
					}
					if got {
						t.Errorf("%s (%s) may %s %s", role.Name, p.cred, cluster.Verb, cluster.Resource)
					}
				}
			})
		}
	}
}

// classify turns an API error into an authorization outcome. Anything other than
// Forbidden means the request was authorized and then failed on the object: it
// did not exist or an empty object was invalid.
func classify(err error) (bool, error) {
	switch {
	case err == nil:
		return true, nil
	case apierrors.IsForbidden(err):
		// RBAC's own refusal reads "... is forbidden: ...". With the chart's webhook
		// deployed, an empty probe object is also refused by its validation, which
		// reads `admission webhook "..." denied the request` and happens after RBAC
		// has already allowed the request.
		return strings.Contains(err.Error(), "admission webhook"), nil
	case apierrors.IsUnauthorized(err):
		return false, fmt.Errorf("the principal's credentials were rejected: %w", err)
	case apierrors.IsNotFound(err), apierrors.IsInvalid(err), apierrors.IsBadRequest(err), apierrors.IsConflict(err), apierrors.IsAlreadyExists(err):
		return true, nil
	default:
		return false, fmt.Errorf("unexpected API error: %w", err)
	}
}

func TestRealRequestsAreAuthorizedAsTheReviewsSay(t *testing.T) {
	withRoles(t)
	type request struct {
		role, verb, kind, namespace string
		want                        bool
	}
	requests := []request{
		{"kognition-builder", "create", "Agent", nsA, true},
		{"kognition-builder", "create", "Agent", nsB, false},
		{"kognition-builder", "list", "Agent", nsA, true},
		{"kognition-consumer", "create", "Agent", nsA, false},
		{"kognition-viewer", "list", "Agent", nsA, true},
		{"kognition-viewer", "list", "Agent", nsB, false},
		{"kognition-viewer", "create", "Agent", nsA, false},
		{"kognition-viewer", "list", "SecretRef", nsA, false},
		{"kognition-class-viewer", "list", "ModelClass", "", true},
		{"kognition-class-viewer", "create", "ModelClass", "", false},
		{"kognition-class-viewer", "list", "Agent", nsA, false},
		{"kognition-platform-admin", "create", "ModelClass", "", true},
		{"kognition-platform-admin", "list", "ModelClass", "", true},
		{"kognition-auditor", "list", "MemoryRecord", nsA, false},
	}
	crdByKind := map[string]accesscatalog.ShippedCRD{}
	for _, crd := range s.crds {
		crdByKind[crd.Kind] = crd
	}
	for _, cred := range credentials {
		for _, r := range requests {
			p, crd := s.byRole[r.role][cred], crdByKind[r.kind]
			t.Run(fmt.Sprintf("%s/%s/%s %s in %q", cred, r.role, r.verb, r.kind, r.namespace), func(t *testing.T) {
				resource := p.dyn.Resource(schema.GroupVersionResource{Group: crd.Group, Version: "v1alpha1", Resource: crd.Resource})
				err := retryThroughWebhookOutage(func(ctx context.Context) error {
					var callErr error
					switch {
					case r.verb == "list" && r.namespace == "":
						_, callErr = resource.List(ctx, metav1.ListOptions{})
					case r.verb == "list":
						_, callErr = resource.Namespace(r.namespace).List(ctx, metav1.ListOptions{})
					case r.verb == "create":
						empty := &unstructured.Unstructured{Object: map[string]any{"apiVersion": crd.Group + "/v1alpha1", "kind": crd.Kind, "metadata": map[string]any{"name": "e2e-probe"}}}
						if r.namespace == "" {
							_, callErr = resource.Create(ctx, empty, metav1.CreateOptions{})
						} else {
							_, callErr = resource.Namespace(r.namespace).Create(ctx, empty, metav1.CreateOptions{})
						}
					}
					return callErr
				})
				got, classifyErr := classify(err)
				if classifyErr != nil {
					t.Fatal(classifyErr)
				}
				if got != r.want {
					t.Errorf("authorized = %v, want %v (err=%v)", got, r.want, err)
				}
			})
		}
	}
}

func TestAccessAdminCanBindKognitionRolesButCannotEscalate(t *testing.T) {
	withRoles(t)
	target := rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: "e2e-bind-target"}
	for _, cred := range credentials {
		admin := s.byRole["kognition-access-admin"][cred]
		t.Run(string(cred), func(t *testing.T) {
			ctx := testContext(t)
			bindIn := func(p *principal, namespace, clusterRole string) error {
				name := fmt.Sprintf("e2e-esc-%s-%d", strings.ReplaceAll(clusterRole, ":", "-"), time.Now().UnixNano())
				_, err := p.kube.RbacV1().RoleBindings(namespace).Create(ctx, &rbacv1.RoleBinding{
					ObjectMeta: metav1.ObjectMeta{Name: name},
					RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: clusterRole},
					Subjects:   []rbacv1.Subject{target},
				}, metav1.CreateOptions{})
				if err == nil {
					t.Cleanup(func() {
						_ = s.kube.RbacV1().RoleBindings(namespace).Delete(context.Background(), name, metav1.DeleteOptions{})
					})
				}
				return err
			}

			for _, role := range []string{"kognition-viewer", "kognition-builder", "kognition-consumer", "kognition-approver"} {
				if err := bindIn(admin, nsA, role); err != nil {
					t.Errorf("an access-admin must be able to bind %s in team-a: %v", role, err)
				}
				if err := bindIn(admin, nsB, role); !apierrors.IsForbidden(err) {
					t.Errorf("an access-admin of team-a must not bind %s in team-b (err=%v)", role, err)
				}
			}
			// Roles that would add permissions the access-admin lacks, including the
			// aggregated built-ins, and the cluster-bound Kognition roles.
			for _, role := range []string{"cluster-admin", "admin", "edit", "view", "kognition-platform-admin", "kognition-class-viewer"} {
				if err := bindIn(admin, nsA, role); !apierrors.IsForbidden(err) {
					t.Errorf("an access-admin must not bind %s (err=%v)", role, err)
				}
			}

			// If the cluster wrongly allowed any of these, do not leave them behind.
			t.Cleanup(func() {
				background := context.Background()
				_ = s.kube.RbacV1().ClusterRoleBindings().Delete(background, "e2e-esc-cluster", metav1.DeleteOptions{})
				_ = s.kube.RbacV1().ClusterRoles().Delete(background, "e2e-esc-role", metav1.DeleteOptions{})
				_ = s.kube.RbacV1().Roles(nsA).Delete(background, "e2e-esc-role", metav1.DeleteOptions{})
			})
			if _, err := admin.kube.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "e2e-esc-cluster"},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "kognition-viewer"},
				Subjects:   []rbacv1.Subject{target},
			}, metav1.CreateOptions{}); !apierrors.IsForbidden(err) {
				t.Errorf("an access-admin must not create a ClusterRoleBinding (err=%v)", err)
			}
			if _, err := admin.kube.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "e2e-esc-role"}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"}}}}, metav1.CreateOptions{}); !apierrors.IsForbidden(err) {
				t.Errorf("an access-admin must not create a ClusterRole (err=%v)", err)
			}
			if _, err := admin.kube.RbacV1().Roles(nsA).Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "e2e-esc-role"}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"}}}}, metav1.CreateOptions{}); !apierrors.IsForbidden(err) {
				t.Errorf("an access-admin must not create a Role (err=%v)", err)
			}
			viewer, err := admin.kube.RbacV1().ClusterRoles().Get(ctx, "kognition-viewer", metav1.GetOptions{})
			if err == nil {
				viewer.Rules = append(viewer.Rules, rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}})
				if _, err := admin.kube.RbacV1().ClusterRoles().Update(ctx, viewer, metav1.UpdateOptions{}); !apierrors.IsForbidden(err) {
					t.Errorf("an access-admin must not edit a ClusterRole (err=%v)", err)
				}
			} else if !apierrors.IsForbidden(err) {
				t.Errorf("reading a ClusterRole: %v", err)
			}
		})
	}

	// No other shipped role may create bindings at all.
	for _, role := range s.catalog.Roles {
		if role.Name == "kognition-access-admin" {
			continue
		}
		for _, cred := range credentials {
			p := s.byRole[role.Name][cred]
			t.Run(role.Name+"/"+string(cred)+" cannot bind", func(t *testing.T) {
				_, err := p.kube.RbacV1().RoleBindings(nsA).Create(testContext(t), &rbacv1.RoleBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "e2e-nobind-" + role.Name + "-" + string(cred)},
					RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "kognition-viewer"},
					Subjects:   []rbacv1.Subject{target},
				}, metav1.CreateOptions{})
				if err == nil {
					t.Cleanup(func() {
						_ = s.kube.RbacV1().RoleBindings(nsA).Delete(context.Background(), "e2e-nobind-"+role.Name+"-"+string(cred), metav1.DeleteOptions{})
					})
				}
				if !apierrors.IsForbidden(err) {
					t.Errorf("%s (%s) created a RoleBinding (err=%v)", role.Name, p.cred, err)
				}
			})
		}
	}
}

func TestRevokingABindingStopsAuthorizingWithinABoundedWindowAndStays(t *testing.T) {
	withRoles(t)
	for _, cred := range credentials {
		t.Run(string(cred), func(t *testing.T) {
			ctx := testContext(t)
			name := "e2e-revoke-" + string(cred)
			p, err := s.newPrincipal(ctx, name, cred)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.kube.RbacV1().RoleBindings(nsA).Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "kognition-viewer"},
				Subjects:   []rbacv1.Subject{p.subject},
			}, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = s.kube.RbacV1().RoleBindings(nsA).Delete(context.Background(), name, metav1.DeleteOptions{})
			})

			canRead := func(ctx context.Context, namespace string) (bool, error) {
				return p.can(ctx, authorizationv1.ResourceAttributes{Namespace: namespace, Group: accesscatalog.APIGroup, Resource: "agents", Verb: "get"})
			}
			read := func(namespace string) func() (bool, error) {
				return func() (bool, error) { return canRead(ctx, namespace) }
			}
			eventually(t, 20*time.Second, "the binding is observed", read(nsA))
			if allowed, err := read(nsB)(); err != nil || allowed {
				t.Fatalf("a binding in team-a reached team-b: allowed=%v err=%v", allowed, err)
			}

			if err := s.kube.RbacV1().RoleBindings(nsA).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			// The review itself is bound to the window, so a call that hangs cannot
			// produce a late pass.
			window, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			eventually(t, 10*time.Second, "the revoked binding is no longer used", func() (bool, error) {
				allowed, err := canRead(window, nsA)
				return !allowed, err
			})
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if allowed, err := read(nsA)(); err != nil || allowed {
					t.Fatalf("access came back after the revocation: allowed=%v err=%v", allowed, err)
				}
				time.Sleep(200 * time.Millisecond)
			}
		})
	}
}

// builtInExpected is what a holder of Kubernetes' view, edit or admin gets from
// Kognition. Nothing while the roles are inert. With aggregation, view gets what
// kognition-viewer allows; edit and admin also get what the builder and curator
// allow (the built-in view flows into edit, and edit into admin).
func builtInExpected(builtin string, crd accesscatalog.ShippedCRD, namespace, subresource, verb string) bool {
	if s.phase != phaseAggregated || crd.Scope != accesscatalog.ScopeNamespaced || namespace != nsA {
		return false
	}
	targets := map[string]bool{"view": true}
	if builtin != "view" {
		targets["edit"] = true
	}
	for _, role := range s.catalog.Roles {
		if targets[role.AggregateTo] && s.catalog.PermitsWithoutActionAPI(role.Name, crd.Kind, subresource, verb) {
			return true
		}
	}
	return false
}

func TestBuiltInRolesFollowTheAggregationSetting(t *testing.T) {
	for _, builtin := range builtInRoles {
		for _, cred := range credentials {
			builtin, p := builtin, s.builtIn[builtin][cred]
			t.Run(builtin+"/"+string(cred), func(t *testing.T) {
				t.Parallel()
				ctx := testContext(t)
				verbs := append(append([]string{}, standardVerbs...), customVerbs...)
				eventually(t, 60*time.Second, "the built-in role reflects the aggregation setting", func() (bool, error) {
					for _, crd := range s.crds {
						for _, namespace := range namespacesFor(crd) {
							for _, verb := range verbs {
								got, err := p.can(ctx, attributes(crd, namespace, "", verb))
								if err != nil {
									return false, err
								}
								if got != builtInExpected(builtin, crd, namespace, "", verb) {
									return false, nil
								}
							}
						}
					}
					return true, nil
				})

				set, err := accesscheck.Rules(ctx, p.kube.AuthorizationV1(), nsA)
				if err != nil {
					t.Fatal(err)
				}
				if s.phase == phaseAggregated && len(set.Rows) == 0 {
					t.Error("auth list shows nothing although the aggregated role allows Kognition access")
				}
				if s.phase != phaseAggregated && len(set.Rows) != 0 {
					t.Errorf("auth list shows %+v although the roles are not aggregated", set.Rows)
				}
			})
		}
	}
}

func TestAccessAdminStillCannotBindTheBuiltInRoles(t *testing.T) {
	withRoles(t)
	for _, cred := range credentials {
		admin := s.byRole["kognition-access-admin"][cred]
		for _, builtin := range builtInRoles {
			t.Run(string(cred)+"/"+builtin, func(t *testing.T) {
				name := fmt.Sprintf("e2e-builtin-bind-%s-%d", builtin, time.Now().UnixNano())
				_, err := admin.kube.RbacV1().RoleBindings(nsA).Create(testContext(t), &rbacv1.RoleBinding{
					ObjectMeta: metav1.ObjectMeta{Name: name},
					RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: builtin},
					Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: "e2e-bind-target"}},
				}, metav1.CreateOptions{})
				if err == nil {
					_ = s.kube.RbacV1().RoleBindings(nsA).Delete(context.Background(), name, metav1.DeleteOptions{})
				}
				if !apierrors.IsForbidden(err) {
					t.Errorf("the %s role adds permissions an access-admin lacks, so binding it must be Forbidden (err=%v)", builtin, err)
				}
			})
		}
	}
}

func TestAuthListAndCanIAgreeWithTheClusterForBothCredentialTypes(t *testing.T) {
	withRoles(t)
	for _, role := range s.catalog.Roles {
		for _, cred := range credentials {
			role, p := role, s.byRole[role.Name][cred]
			t.Run(role.Name+"/"+string(cred), func(t *testing.T) {
				t.Parallel()
				ctx := testContext(t)
				set, err := accesscheck.Rules(ctx, p.kube.AuthorizationV1(), nsA)
				if err != nil {
					t.Fatal(err)
				}
				listed := map[string]map[string]bool{}
				for _, row := range set.Rows {
					if strings.Contains(row.Resource, "/") {
						continue
					}
					// The shipped roles are unrestricted by name and never use a wildcard,
					// so a row that is either has been narrowed or widened by mistake.
					if row.Wildcard || len(row.ResourceNames) > 0 {
						t.Errorf("auth list shows a wildcard or name-restricted row for a shipped role: %+v", row)
						continue
					}
					resource := row.Resource
					for _, kind := range s.catalog.Kinds {
						if kind.Resource == resource && kind.Scope == accesscatalog.ScopeCluster {
							t.Errorf("auth list advertises the cluster-scoped %s", resource)
						}
					}
					if listed[resource] == nil {
						listed[resource] = map[string]bool{}
					}
					for _, verb := range row.Verbs {
						listed[resource][verb] = true
						got, err := p.can(ctx, authorizationv1.ResourceAttributes{Namespace: nsA, Group: accesscatalog.APIGroup, Resource: resource, Verb: verb})
						if err != nil {
							t.Fatal(err)
						}
						if !got {
							t.Errorf("auth list claims %s on %s, the cluster denies it", verb, resource)
						}
					}
				}
				// Every verb the role allows must be listed, the custom ones included.
				allVerbs := append(append([]string{}, standardVerbs...), customVerbs...)
				for _, kind := range s.catalog.Kinds {
					if kind.Scope != accesscatalog.ScopeNamespaced {
						continue
					}
					for _, verb := range allVerbs {
						if s.catalog.PermitsWithoutActionAPI(role.Name, kind.Name, "", verb) && !listed[kind.Resource][verb] {
							t.Errorf("auth list omits %s on %s, which the role allows", verb, kind.Resource)
						}
					}
				}

				// The production can-i must agree with an independent review of the same
				// request for every kind, in the bound namespace and another, including
				// cluster-scoped kinds, where the namespace must be ignored.
				for _, crd := range s.crds {
					for _, namespace := range namespacesFor(crd) {
						for _, verb := range []string{"get", "create", "delete", "deletecollection", "use", "invoke", "approve"} {
							decision, err := accesscheck.CanI(ctx, p.kube.AuthorizationV1(), accesscheck.Request{Verb: verb, Kind: crd.Kind, Namespace: namespace})
							if err != nil {
								t.Fatalf("can-i %s %s: %v", verb, crd.Kind, err)
							}
							independent, err := p.can(ctx, attributes(crd, namespace, "", verb))
							if err != nil {
								t.Fatal(err)
							}
							if decision.Allowed != independent {
								t.Errorf("can-i %s %s in %q = %v, an independent review says %v", verb, crd.Kind, namespace, decision.Allowed, independent)
							}
						}
					}
				}
			})
		}
	}
}

// The first run on a cluster records every operator-created binding's UID. Changing
// the chart's roles (aggregation on, aggregation off, roles removed) must leave
// those bindings in place, untouched and not recreated.
func TestOperatorBindingsSurviveEveryChangeOfTheRoles(t *testing.T) {
	ctx := testContext(t)
	record, err := s.kube.CoreV1().ConfigMaps(identityNS).Get(ctx, recordName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.bindingUIDs(ctx)
	if err != nil {
		t.Fatalf("an operator-created binding is gone: %v", err)
	}
	for name, uid := range record.Data {
		if current[name] != uid {
			t.Errorf("%s was recreated or removed (uid %q, recorded %q)", name, current[name], uid)
		}
	}
	if len(current) != len(record.Data) {
		t.Errorf("%d bindings now, %d recorded", len(current), len(record.Data))
	}
}

func TestRemovingTheRolesRemovesOnlyChartOwnedRolesAndAccess(t *testing.T) {
	if s.phase != phaseRemoved {
		t.Skip("runs after the chart's roles are removed")
	}
	ctx := testContext(t)
	for _, role := range s.catalog.Roles {
		if _, err := s.kube.RbacV1().ClusterRoles().Get(ctx, role.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("%s survived the removal (err=%v)", role.Name, err)
		}
	}
	left, err := s.kube.RbacV1().ClusterRoles().List(ctx, metav1.ListOptions{LabelSelector: "kognition.dev/access-role"})
	if err != nil || len(left.Items) != 0 {
		t.Errorf("chart-owned roles are left behind: %d, err=%v", len(left.Items), err)
	}
	for _, builtin := range builtInRoles {
		if _, err := s.kube.RbacV1().ClusterRoles().Get(ctx, builtin, metav1.GetOptions{}); err != nil {
			t.Errorf("the built-in %s role must not be touched: %v", builtin, err)
		}
	}
	for _, cred := range credentials {
		p := s.byRole["kognition-viewer"][cred]
		eventually(t, 30*time.Second, "access ends with the roles", func() (bool, error) {
			allowed, err := p.can(ctx, authorizationv1.ResourceAttributes{Namespace: nsA, Group: accesscatalog.APIGroup, Resource: "agents", Verb: "get"})
			return !allowed, err
		})
	}
}
