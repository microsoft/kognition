// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package accesscatalog

import "testing"

// Chat creates an AgentInstance and reads its result, and the result carries the
// prompt, the output and bounded tool-call detail. RBAC cannot scope a reader to the
// instances it created, so the role is opt-in and the only way to create one.
func TestOnlyTheChatRoleCanCreateAnAgentInstance(t *testing.T) {
	catalog := Default()
	requireCatalog(t, catalog)
	created := 0
	for _, role := range catalog.Roles {
		for _, verb := range []string{"create", "update", "patch", "delete"} {
			if !catalog.Permits(role.Name, "AgentInstance", "", verb) {
				continue
			}
			created++
			if role.Name != "kognition-chat" || verb != "create" {
				t.Errorf("%s may %s agentinstances, which would let it run an Agent without an invoke check on the person", role.Name, verb)
			}
		}
	}
	if created != 1 {
		t.Fatalf("expected exactly one role to create agentinstances, found %d grants", created)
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
	for _, role := range catalog.Roles {
		if role.Name == "kognition-chat" && role.AggregateTo != "" {
			t.Errorf("kognition-chat aggregates into %q; the exposure must stay an explicit binding", role.AggregateTo)
		}
	}
}
