// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kognition-ai/kognition/api/v1alpha1"
)

// An update delegates more when it changes who receives a grant, widens what it
// permits or changes where a share goes, even if it names no new target. Kubernetes
// treats RBAC the same way: an update is checked unless the new rules are covered by
// the old ones. Only an update that changes nothing or only narrows skips the review
// (review of #69).
func TestGrantUpdateIsReviewedUnlessItChangesNothingOrOnlyNarrows(t *testing.T) {
	invoke, discover := v1alpha1.ToolGrantVerb("invoke"), v1alpha1.ToolGrantVerb("discover")
	tool := func(mutate func(*v1alpha1.ToolGrantSpec)) json.RawMessage {
		spec := v1alpha1.ToolGrantSpec{ToolRef: ref("search"), AgentRef: ref("a"), Verbs: []v1alpha1.ToolGrantVerb{invoke, discover}}
		if mutate != nil {
			mutate(&spec)
		}
		return grantObject(t, "ToolGrant", "g", spec)
	}
	model := func(agent string) json.RawMessage {
		return grantObject(t, "ModelGrant", "g", v1alpha1.ModelGrantSpec{AgentRef: ref(agent), ModelRef: ref("gpt")})
	}
	memory := func(agent, mode string) json.RawMessage {
		return grantObject(t, "MemoryGrant", "g", v1alpha1.MemoryGrantSpec{AgentRef: ref(agent), MemoryClaimRef: ref("notes"), AccessMode: mode})
	}
	external := func(mutate func(*v1alpha1.ExternalAgentGrantSpec)) json.RawMessage {
		spec := v1alpha1.ExternalAgentGrantSpec{ExternalAgentRef: ref("partner"), WorkflowRef: ref("flow"), Verbs: []v1alpha1.ExternalAgentGrantVerb{"invoke"}}
		if mutate != nil {
			mutate(&spec)
		}
		return grantObject(t, "ExternalAgentGrant", "g", spec)
	}
	binding := func(role string, subjects ...v1alpha1.Subject) json.RawMessage {
		return grantObject(t, "AgentRoleBinding", "g", v1alpha1.AgentRoleBindingSpec{RoleRef: ref(role), Subjects: subjects})
	}
	alice, bob := v1alpha1.Subject{Kind: "Agent", Name: "alice"}, v1alpha1.Subject{Kind: "Agent", Name: "bob"}
	share := func(to string, resources ...v1alpha1.GrantResource) json.RawMessage {
		return grantObject(t, "CrossNamespaceGrant", "g", v1alpha1.CrossNamespaceGrantSpec{From: "team-a", To: to, Resources: resources})
	}
	searchTool, payrollModel := v1alpha1.GrantResource{Kind: "Tool", Name: "search"}, v1alpha1.GrantResource{Kind: "Model", Name: "gpt"}
	role := func(rules ...v1alpha1.PolicyRule) json.RawMessage { return grantObject(t, "AgentRole", "r", rules) }
	rule := func(verbs []string, kinds ...string) v1alpha1.PolicyRule {
		return v1alpha1.PolicyRule{Resources: kinds, Verbs: verbs}
	}

	cases := []struct {
		name          string
		kind          string
		before, after json.RawMessage
		review        []AccessAttributes
	}{
		{name: "tool grant, nothing changes", kind: "ToolGrant", before: tool(nil), after: tool(nil)},
		{name: "tool grant, a new recipient agent", kind: "ToolGrant", before: tool(nil), after: tool(func(s *v1alpha1.ToolGrantSpec) { s.AgentRef = ref("b") }), review: []AccessAttributes{grantAttrs("tools", "search")}},
		{name: "tool grant, a recipient selector", kind: "ToolGrant", before: tool(nil), after: tool(func(s *v1alpha1.ToolGrantSpec) { s.AgentSelector = map[string]string{"team": "a"} }), review: []AccessAttributes{grantAttrs("tools", "search")}},
		{name: "tool grant, widened verbs", kind: "ToolGrant", before: tool(func(s *v1alpha1.ToolGrantSpec) { s.Verbs = []v1alpha1.ToolGrantVerb{invoke} }), after: tool(nil), review: []AccessAttributes{grantAttrs("tools", "search")}},
		{name: "tool grant, changed argument constraints", kind: "ToolGrant", before: tool(nil), after: tool(func(s *v1alpha1.ToolGrantSpec) { s.ArgumentConstraints = map[string]any{"limit": 1} }), review: []AccessAttributes{grantAttrs("tools", "search")}},
		{name: "tool grant, narrowed verbs", kind: "ToolGrant", before: tool(nil), after: tool(func(s *v1alpha1.ToolGrantSpec) { s.Verbs = []v1alpha1.ToolGrantVerb{invoke} })},
		{name: "tool grant, narrowed verbs hiding a new recipient", kind: "ToolGrant", before: tool(nil), after: tool(func(s *v1alpha1.ToolGrantSpec) { s.Verbs = []v1alpha1.ToolGrantVerb{invoke}; s.AgentRef = ref("b") }), review: []AccessAttributes{grantAttrs("tools", "search")}},
		{name: "role binding, a subject removed while the role changes", kind: "AgentRoleBinding", before: binding("ops", alice, bob), after: binding("admin", alice), review: []AccessAttributes{grantAttrs("agentroles", "admin")}},
		{name: "cross-namespace grant, a resource removed while the destination widens", kind: "CrossNamespaceGrant", before: share("team-b", searchTool, payrollModel), after: share("*", searchTool), review: []AccessAttributes{attrsIn("", "tools", "search")}},
		{name: "memory grant, read-write to read-only while the recipient changes", kind: "MemoryGrant", before: memory("a", "ReadWrite"), after: memory("b", "ReadOnly"), review: []AccessAttributes{grantAttrs("memoryclaims", "notes")}},

		{name: "model grant, nothing changes", kind: "ModelGrant", before: model("a"), after: model("a")},
		{name: "model grant, a new recipient agent", kind: "ModelGrant", before: model("a"), after: model("b"), review: []AccessAttributes{grantAttrs("models", "gpt")}},

		{name: "memory grant, read-only to read-write", kind: "MemoryGrant", before: memory("a", "ReadOnly"), after: memory("a", "ReadWrite"), review: []AccessAttributes{grantAttrs("memoryclaims", "notes")}},
		{name: "memory grant, a new recipient agent", kind: "MemoryGrant", before: memory("a", "ReadOnly"), after: memory("b", "ReadOnly"), review: []AccessAttributes{grantAttrs("memoryclaims", "notes")}},
		{name: "memory grant, read-write to read-only", kind: "MemoryGrant", before: memory("a", "ReadWrite"), after: memory("a", "ReadOnly")},

		{name: "external agent grant, another workflow", kind: "ExternalAgentGrant", before: external(nil), after: external(func(s *v1alpha1.ExternalAgentGrantSpec) { s.WorkflowRef = ref("other") }), review: []AccessAttributes{grantAttrs("externalagents", "partner")}},
		{name: "external agent grant, a workflow selector", kind: "ExternalAgentGrant", before: external(nil), after: external(func(s *v1alpha1.ExternalAgentGrantSpec) { s.WorkflowSelector = map[string]string{"all": "yes"} }), review: []AccessAttributes{grantAttrs("externalagents", "partner")}},
		{name: "external agent grant, the only verb removed", kind: "ExternalAgentGrant", before: external(nil), after: external(func(s *v1alpha1.ExternalAgentGrantSpec) { s.Verbs = nil })},

		{name: "role binding, nothing changes", kind: "AgentRoleBinding", before: binding("ops", alice), after: binding("ops", alice)},
		{name: "role binding, a subject added", kind: "AgentRoleBinding", before: binding("ops", alice), after: binding("ops", alice, bob), review: []AccessAttributes{grantAttrs("agentroles", "ops")}},
		{name: "role binding, a subject replaced", kind: "AgentRoleBinding", before: binding("ops", alice), after: binding("ops", bob), review: []AccessAttributes{grantAttrs("agentroles", "ops")}},
		{name: "role binding, another role", kind: "AgentRoleBinding", before: binding("ops", alice), after: binding("admin", alice), review: []AccessAttributes{grantAttrs("agentroles", "admin")}},
		{name: "role binding, a subject removed", kind: "AgentRoleBinding", before: binding("ops", alice, bob), after: binding("ops", alice)},

		{name: "cross-namespace grant, nothing changes", kind: "CrossNamespaceGrant", before: share("team-b", searchTool), after: share("team-b", searchTool)},
		{name: "cross-namespace grant, another destination", kind: "CrossNamespaceGrant", before: share("team-b", searchTool), after: share("team-c", searchTool), review: []AccessAttributes{attrsIn("team-a", "tools", "search")}},
		{name: "cross-namespace grant, every namespace", kind: "CrossNamespaceGrant", before: share("team-b", searchTool), after: share("*", searchTool), review: []AccessAttributes{attrsIn("", "tools", "search")}},
		{name: "cross-namespace grant, a resource added", kind: "CrossNamespaceGrant", before: share("team-b", searchTool), after: share("team-b", searchTool, payrollModel), review: []AccessAttributes{attrsIn("team-a", "tools", "search"), attrsIn("team-a", "models", "gpt")}},
		{name: "cross-namespace grant, a resource removed", kind: "CrossNamespaceGrant", before: share("team-b", searchTool, payrollModel), after: share("team-b", searchTool)},

		{name: "agent role, nothing changes", kind: "AgentRole", before: role(rule([]string{"get"}, "Tool")), after: role(rule([]string{"get"}, "Tool"))},
		{name: "agent role, a verb added on a kind it already names", kind: "AgentRole", before: role(rule([]string{"get"}, "Tool")), after: role(rule([]string{"get", "delete"}, "Tool")), review: []AccessAttributes{grantAttrs("agentroles", "r"), grantAttrs("tools", "")}},
		{name: "agent role, a kind added", kind: "AgentRole", before: role(rule([]string{"get"}, "Tool")), after: role(rule([]string{"get"}, "Tool", "Model")), review: []AccessAttributes{grantAttrs("agentroles", "r"), grantAttrs("tools", ""), grantAttrs("models", "")}},
		{name: "agent role, a kind widened to a wildcard", kind: "AgentRole", before: role(rule([]string{"get"}, "Tool")), after: role(rule([]string{"get"}, "*")), review: []AccessAttributes{grantAttrs("agentroles", "r"), grantAttrs("*", "")}},
		{name: "agent role, a kind and a verb removed", kind: "AgentRole", before: role(rule([]string{"get", "list"}, "Tool", "Model")), after: role(rule([]string{"get"}, "Tool"))},
		{name: "agent role, a wildcard narrowed to a kind", kind: "AgentRole", before: role(rule([]string{"get"}, "*")), after: role(rule([]string{"get"}, "Tool"))},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			update := func(user string) *Request {
				return grantRequest(t, test.kind, OperationUpdate, user, test.after, test.before)
			}
			if len(test.review) == 0 {
				reviewer := allowOnly()
				if response := NewGrantAuthorizer(reviewer, controllerAccount).Validate(context.Background(), update("alice")); !response.Allowed || len(reviewer.calls) != 0 {
					t.Fatalf("an update that changes nothing or only narrows is not reviewed: allowed=%v (%s) calls=%v", response.Allowed, response.Reason, reviewer.calls)
				}
				return
			}
			if NewGrantAuthorizer(allowOnly(), controllerAccount).Validate(context.Background(), update("alice")).Allowed {
				t.Fatal("a person who may grant nothing changed what the grant delegates")
			}
			for skipped := range test.review {
				var partial []AccessAttributes
				for index, attributes := range test.review {
					if index != skipped {
						partial = append(partial, attributes)
					}
				}
				if grantAccepts(t, NewGrantAuthorizer(allowOnly(partial...), controllerAccount), update("alice")) {
					t.Errorf("allowed without %+v", test.review[skipped])
				}
			}
			everything := allowOnly(test.review...)
			if response := NewGrantAuthorizer(everything, controllerAccount).Validate(context.Background(), update("alice")); !response.Allowed {
				t.Fatalf("a person who may grant everything it delegates is allowed: %s", response.Reason)
			}
			if response := NewGrantAuthorizer(allowOnly(), controllerAccount).Validate(context.Background(), update(controllerAccount)); !response.Allowed {
				t.Fatalf("the controller is exempt: %s", response.Reason)
			}
		})
	}
}

// grantAccepts reports whether the hook accepts the request.
func grantAccepts(t *testing.T, hook *GrantAuthorizer, request *Request) bool {
	t.Helper()
	return hook.Validate(context.Background(), request).Allowed
}
