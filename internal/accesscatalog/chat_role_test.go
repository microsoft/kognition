// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package accesscatalog

import "testing"

// Chat creates an AgentInstance and reads its result, and the result carries the
// prompt, the output and bounded tool-call detail. RBAC cannot scope a reader to the
// instances it created, so only two opt-in roles can create one: chat, until the
// clients move to the action API (ADR-0035 OD-7f), and the automation role.
func TestOnlyTheChatAndInvokerRolesCanCreateAnAgentInstance(t *testing.T) {
	catalog := Default()
	requireCatalog(t, catalog)
	created := 0
	for _, role := range catalog.Roles {
		for _, verb := range []string{"create", "update", "patch", "delete"} {
			if !catalog.Permits(role.Name, "AgentInstance", "", verb) {
				continue
			}
			created++
			if (role.Name != "kognition-chat" && role.Name != "kognition-invoker") || verb != "create" {
				t.Errorf("%s may %s agentinstances, which would let it run an Agent without an invoke check on the person", role.Name, verb)
			}
		}
	}
	if created != 2 {
		t.Fatalf("expected exactly the chat and invoker roles to create agentinstances, found %d grants", created)
	}
}

// The automation role reads every result in its namespace, as run-viewer does, so it
// is a separate, explicit binding and never a side effect of granting chat.
func TestInvokerRoleIsAnExplicitBindingForAutomation(t *testing.T) {
	catalog := Default()
	for _, verb := range requestVerbs {
		want := verb == "create" || verb == "get"
		if got := catalog.Permits("kognition-invoker", "AgentInstance", "", verb); got != want {
			t.Errorf("kognition-invoker %s agentinstances = %v, want %v", verb, got, want)
		}
	}
	for _, kind := range []string{"Agent", "AgentJob", "WorkflowRun", "RuntimeApproval", "MemoryRecord"} {
		for _, verb := range requestVerbs {
			if catalog.Permits("kognition-invoker", kind, "", verb) {
				t.Errorf("kognition-invoker holds %s on %s, beyond the instance", verb, kind)
			}
		}
	}
	for _, action := range catalog.Actions {
		for _, verb := range requestVerbs {
			if catalog.PermitsAction("kognition-invoker", action.Name, verb) {
				t.Errorf("kognition-invoker holds %s on %s; it creates instances directly", verb, action.Name)
			}
		}
	}
	for _, role := range catalog.Roles {
		if role.Name == "kognition-invoker" && (role.AggregateTo != "" || role.Binding != BindingNamespace) {
			t.Errorf("kognition-invoker must be namespace-bound with no aggregation: %+v", role)
		}
	}
}

func TestChatRoleIsASeparateOptInAndCarriesNoListOrWatch(t *testing.T) {
	catalog := Default()
	for _, other := range []string{"kognition-consumer", "kognition-builder", "kognition-viewer", "kognition-run-viewer"} {
		if catalog.Permits(other, "AgentInstance", "", "create") {
			t.Errorf("%s must not be able to chat: the visibility exposure is an explicit, separate binding", other)
		}
	}
	for _, verb := range []string{"list", "watch"} {
		if catalog.Permits("kognition-chat", "AgentInstance", "", verb) {
			t.Errorf("kognition-chat holds %s, which exposes every conversation; chat reads one instance by name", verb)
		}
	}
	for _, kind := range []string{"Agent", "AgentJob", "WorkflowRun", "AgentService", "MemoryRecord"} {
		for _, verb := range requestVerbs {
			if catalog.Permits("kognition-chat", kind, "", verb) {
				t.Errorf("kognition-chat holds %s on %s, beyond the chat instance", verb, kind)
			}
		}
	}
	// The action API is the replacement path: chat creates an invocation and reads its own
	// result, and nothing else in the group.
	for _, action := range catalog.Actions {
		for _, verb := range requestVerbs {
			want := action.Name == "AgentInvocation" && (verb == "create" || verb == "get")
			if got := catalog.PermitsAction("kognition-chat", action.Name, verb); got != want {
				t.Errorf("kognition-chat %s %s = %v, want %v", verb, action.Name, got, want)
			}
		}
	}
	for _, role := range catalog.Roles {
		if role.Name == "kognition-chat" && role.AggregateTo != "" {
			t.Errorf("kognition-chat aggregates into %q; the exposure must stay an explicit binding", role.AggregateTo)
		}
	}
}
