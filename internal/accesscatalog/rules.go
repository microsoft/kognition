// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package accesscatalog

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RoleLabel marks a ClusterRole as a Kognition human role. Its value is the role
// name without the "kognition-" prefix.
const RoleLabel = "kognition.dev/access-role"

// neverShipped are verbs no human role may hold. A role that needs one must be
// designed explicitly instead of added to the catalog.
var neverShipped = map[string]bool{"deletecollection": true, "escalate": true, "impersonate": true}

func (c Catalog) role(name string) (Role, bool) {
	for _, role := range c.Roles {
		if role.Name == name {
			return role, true
		}
	}
	return Role{}, false
}

func (c Catalog) kind(name string) (Kind, bool) {
	for _, kind := range c.Kinds {
		if kind.Name == name {
			return kind, true
		}
	}
	return Kind{}, false
}

func (c Catalog) action(name string) (Action, bool) {
	for _, action := range c.Actions {
		if action.Name == name {
			return action, true
		}
	}
	return Action{}, false
}

// actionVerbs are the only verbs an action may serve. A verb is added here with the
// ADR that gives it behavior, never ahead of it.
var actionVerbs = map[string]bool{"create": true, "get": true}

// VerifyActions checks the action list is consistent: every action is named, has a plural
// resource that is unique and does not collide with a CRD kind, and serves only verbs the
// action API has behavior for. It reports every problem it finds.
func (c Catalog) VerifyActions() error {
	var problems []string
	names, resources := map[string]bool{}, map[string]bool{}
	for _, action := range c.Actions {
		label := action.Name
		if label == "" {
			label = "(unnamed)"
			problems = append(problems, "an action has no name")
		}
		switch {
		case action.Resource == "":
			problems = append(problems, fmt.Sprintf("action %s has no resource", label))
		case strings.ContainsAny(action.Resource, "/* \t"):
			problems = append(problems, fmt.Sprintf("action %s resource %q must be a plain plural name", label, action.Resource))
		case action.Resource != strings.ToLower(action.Resource):
			problems = append(problems, fmt.Sprintf("action %s resource %q must be lowercase", label, action.Resource))
		}
		if names[action.Name] {
			problems = append(problems, fmt.Sprintf("action %s is listed more than once", label))
		}
		if action.Resource != "" && resources[action.Resource] {
			problems = append(problems, fmt.Sprintf("action resource %q is listed more than once", action.Resource))
		}
		names[action.Name], resources[action.Resource] = true, true
		// LookupKind matches a kind in any case and a resource after lowercasing its
		// input, so compare both identifiers of the action with both of every CRD the same way.
		for _, kind := range c.Kinds {
			for _, id := range []string{action.Name, action.Resource} {
				if id != "" && (strings.EqualFold(id, kind.Name) || strings.EqualFold(id, kind.Resource)) {
					problems = append(problems, fmt.Sprintf("action %s identifier %q collides with CRD kind %s", label, id, kind.Name))
				}
			}
		}
		if len(action.Verbs) == 0 {
			problems = append(problems, fmt.Sprintf("action %s serves no verbs", label))
		}
		for _, verb := range action.Verbs {
			if !actionVerbs[verb] {
				problems = append(problems, fmt.Sprintf("action %s serves verb %q; the action API serves only create and get", label, verb))
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return errors.New("access catalog actions are inconsistent:\n  - " + strings.Join(problems, "\n  - "))
}

// grantActions returns the actions a grant names. It refuses a verb the action does not
// serve, so a role can never hold a right that has no behavior behind it.
func (c Catalog) grantActions(role Role, grant Grant) ([]Action, error) {
	if grant.OnlyWithoutActionAPI {
		return nil, fmt.Errorf("role %s holds an action resource only without the action API, which would never exist", role.Name)
	}
	if len(grant.Classes) > 0 || len(grant.Kinds) > 0 || len(grant.Resources) > 0 || grant.Subresource != "" || len(grant.ResourceNames) > 0 || grant.APIGroup != "" {
		return nil, fmt.Errorf("role %s mixes action resources with CRD kinds, classes, an API group, a subresource or resource names in one grant", role.Name)
	}
	if err := c.VerifyActions(); err != nil {
		return nil, err
	}
	covered := make([]Action, 0, len(grant.Actions))
	for _, name := range grant.Actions {
		action, ok := c.action(name)
		if !ok {
			return nil, fmt.Errorf("role %s grants unknown action %q", role.Name, name)
		}
		for _, verb := range grant.Verbs {
			if !hasString(action.Verbs, verb) {
				return nil, fmt.Errorf("role %s grants verb %q on action %s, which the action API does not serve", role.Name, verb, action.Name)
			}
		}
		covered = append(covered, action)
	}
	return covered, nil
}

// grantKinds returns the Kognition kinds a grant covers for a role. A role bound
// per namespace never receives cluster-scoped kinds from a class, and naming one
// explicitly is an error because the binding could not grant it.
func (c Catalog) grantKinds(role Role, grant Grant) ([]Kind, error) {
	var covered []Kind
	seen := map[string]bool{}
	add := func(kind Kind) {
		if !seen[kind.Name] {
			seen[kind.Name] = true
			covered = append(covered, kind)
		}
	}
	for _, name := range grant.Kinds {
		kind, ok := c.kind(name)
		if !ok {
			return nil, fmt.Errorf("role %s grants unknown kind %q", role.Name, name)
		}
		if role.Binding == BindingNamespace && kind.Scope == ScopeCluster {
			return nil, fmt.Errorf("role %s is bound per namespace but grants cluster-scoped kind %s", role.Name, kind.Name)
		}
		add(kind)
	}
	for _, class := range grant.Classes {
		if !validClass(class) {
			return nil, fmt.Errorf("role %s grants unknown class %q", role.Name, class)
		}
		for _, kind := range c.Kinds {
			if kind.Class != class || (role.Binding == BindingNamespace && kind.Scope == ScopeCluster) {
				continue
			}
			add(kind)
		}
	}
	return covered, nil
}

func canonical(values []string) []string {
	unique := map[string]bool{}
	for _, value := range values {
		unique[value] = true
	}
	out := make([]string, 0, len(unique))
	for value := range unique {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func rejectUnsafe(role Role, grant Grant, group string, resources []string) error {
	if len(grant.Verbs) == 0 {
		return fmt.Errorf("role %s has a grant without verbs", role.Name)
	}
	for _, verb := range grant.Verbs {
		if neverShipped[verb] {
			return fmt.Errorf("role %s grants verb %q, which no human role may hold", role.Name, verb)
		}
	}
	for _, value := range append(append(append(append([]string{group}, resources...), grant.Verbs...), grant.ResourceNames...), grant.Subresource) {
		if strings.Contains(value, "*") {
			return fmt.Errorf("role %s uses wildcard %q; roles must list resources and verbs explicitly", role.Name, value)
		}
	}
	return nil
}

// PolicyRules returns the explicit RBAC rules for a role, as it is while the cluster serves the action
// API: a grant marked OnlyWithoutActionAPI is not in it (see WithoutActionAPIRules). Grants with the
// same API group, verbs and resource names are merged, and every list is sorted, so the output is
// stable.
func (c Catalog) PolicyRules(roleName string) ([]rbacv1.PolicyRule, error) {
	return c.policyRulesFor(roleName, func(grant Grant) bool { return !grant.OnlyWithoutActionAPI })
}

// WithoutActionAPIRules returns the rules a role holds in addition to PolicyRules while the cluster
// does not serve the action API. They are not merged into PolicyRules' rules, so the chart can put
// exactly these behind a condition. A role with no such grant has none.
func (c Catalog) WithoutActionAPIRules(roleName string) ([]rbacv1.PolicyRule, error) {
	return c.policyRulesFor(roleName, func(grant Grant) bool { return grant.OnlyWithoutActionAPI })
}

func (c Catalog) policyRulesFor(roleName string, include func(Grant) bool) ([]rbacv1.PolicyRule, error) {
	role, ok := c.role(roleName)
	if !ok {
		return nil, fmt.Errorf("unknown role %q", roleName)
	}
	type key struct{ group, verbs, names string }
	merged := map[key]*rbacv1.PolicyRule{}
	for _, grant := range role.Grants {
		if !include(grant) {
			continue
		}
		group := APIGroup
		var resources []string
		if len(grant.Actions) > 0 {
			actions, err := c.grantActions(role, grant)
			if err != nil {
				return nil, err
			}
			group = ActionAPIGroup
			for _, action := range actions {
				resources = append(resources, action.Resource)
			}
		} else if len(grant.Resources) > 0 {
			if len(grant.Classes) > 0 || len(grant.Kinds) > 0 || grant.Subresource != "" {
				return nil, fmt.Errorf("role %s mixes explicit resources with Kognition kinds in one grant", role.Name)
			}
			if grant.APIGroup == "" {
				return nil, fmt.Errorf("role %s grants explicit resources without an API group", role.Name)
			}
			if grant.APIGroup == APIGroup || grant.APIGroup == ActionAPIGroup {
				return nil, fmt.Errorf("role %s names resources in %s explicitly; use kinds or actions so the catalog can check them", role.Name, grant.APIGroup)
			}
			group, resources = grant.APIGroup, grant.Resources
		} else {
			kinds, err := c.grantKinds(role, grant)
			if err != nil {
				return nil, err
			}
			if len(kinds) == 0 {
				return nil, fmt.Errorf("role %s has a grant that matches no kinds", role.Name)
			}
			for _, kind := range kinds {
				resource := kind.Resource
				if grant.Subresource != "" {
					resource += "/" + grant.Subresource
				}
				resources = append(resources, resource)
			}
		}
		if err := rejectUnsafe(role, grant, group, resources); err != nil {
			return nil, err
		}
		verbs, names := canonical(grant.Verbs), canonical(grant.ResourceNames)
		k := key{group, strings.Join(verbs, ","), strings.Join(names, ",")}
		rule, exists := merged[k]
		if !exists {
			rule = &rbacv1.PolicyRule{APIGroups: []string{group}, Verbs: verbs}
			if len(names) > 0 {
				rule.ResourceNames = names
			}
			merged[k] = rule
		}
		rule.Resources = append(rule.Resources, resources...)
	}

	rules := make([]rbacv1.PolicyRule, 0, len(merged))
	for _, rule := range merged {
		rule.Resources = canonical(rule.Resources)
		rules = append(rules, *rule)
	}
	sort.Slice(rules, func(i, j int) bool {
		a, b := rules[i], rules[j]
		if a.APIGroups[0] != b.APIGroups[0] {
			return a.APIGroups[0] < b.APIGroups[0]
		}
		if a.Resources[0] != b.Resources[0] {
			return a.Resources[0] < b.Resources[0]
		}
		if av, bv := strings.Join(a.Verbs, ","), strings.Join(b.Verbs, ","); av != bv {
			return av < bv
		}
		// Rules that match on the group, first resource and verbs still differ in
		// their other resources or resourceNames; break the tie on both so the order
		// never depends on map iteration.
		if ar, br := strings.Join(a.Resources, ","), strings.Join(b.Resources, ","); ar != br {
			return ar < br
		}
		return strings.Join(a.ResourceNames, ",") < strings.Join(b.ResourceNames, ",")
	})
	return rules, nil
}

// Permits reports whether a role allows verb on a Kognition kind (and optional
// subresource) according to the catalog's grants, without generating rules, as the
// role is while the cluster serves the action API. Unknown roles and kinds are denied.
func (c Catalog) Permits(roleName, kindName, subresource, verb string) bool {
	return c.permits(roleName, kindName, subresource, verb, false)
}

// PermitsWithoutActionAPI is Permits for a cluster that does not serve the action API, where a role
// also holds its OnlyWithoutActionAPI grants.
func (c Catalog) PermitsWithoutActionAPI(roleName, kindName, subresource, verb string) bool {
	return c.permits(roleName, kindName, subresource, verb, true)
}

func (c Catalog) permits(roleName, kindName, subresource, verb string, withoutActionAPI bool) bool {
	role, ok := c.role(roleName)
	if !ok {
		return false
	}
	for _, grant := range role.Grants {
		if grant.OnlyWithoutActionAPI && !withoutActionAPI {
			continue
		}
		if len(grant.Actions) > 0 || len(grant.Resources) > 0 || grant.Subresource != subresource || !hasString(grant.Verbs, verb) {
			continue
		}
		kinds, err := c.grantKinds(role, grant)
		if err != nil {
			continue
		}
		for _, kind := range kinds {
			if kind.Name == kindName {
				return true
			}
		}
	}
	return false
}

// PermitsAction reports whether a role allows verb on an action resource, by the action's
// kind name, according to the catalog's grants. Unknown roles and actions are denied.
func (c Catalog) PermitsAction(roleName, actionName, verb string) bool {
	role, ok := c.role(roleName)
	if !ok {
		return false
	}
	for _, grant := range role.Grants {
		if grant.OnlyWithoutActionAPI || len(grant.Actions) == 0 || !hasString(grant.Verbs, verb) || !hasString(grant.Actions, actionName) {
			continue
		}
		if _, err := c.grantActions(role, grant); err == nil {
			return true
		}
	}
	return false
}

func hasString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// ClusterRoles returns every human role as a ClusterRole, in catalog order. The
// roles carry no bindings and no aggregation rule.
func (c Catalog) ClusterRoles() ([]rbacv1.ClusterRole, error) {
	roles := make([]rbacv1.ClusterRole, 0, len(c.Roles))
	for _, role := range c.Roles {
		rules, err := c.PolicyRules(role.Name)
		if err != nil {
			return nil, err
		}
		roles = append(roles, rbacv1.ClusterRole{
			TypeMeta: metav1.TypeMeta{APIVersion: rbacAPIGroup + "/v1", Kind: "ClusterRole"},
			ObjectMeta: metav1.ObjectMeta{
				Name:   role.Name,
				Labels: map[string]string{RoleLabel: strings.TrimPrefix(role.Name, "kognition-")},
			},
			Rules: rules,
		})
	}
	return roles, nil
}
