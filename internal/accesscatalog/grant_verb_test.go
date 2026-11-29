// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package accesscatalog

import "testing"

// The grant verb is what admission checks before accepting a grant (T-0452). Only
// the role that manages grants may hold it, and no shipped role holds it
// cluster-wide: a wildcard or cross-namespace share needs an operator-written
// ClusterRole.
func TestOnlyGrantAdminHoldsTheGrantVerb(t *testing.T) {
	catalog := Default()
	requireCatalog(t, catalog)
	held := 0
	for _, role := range catalog.Roles {
		for _, kind := range catalog.Kinds {
			if !catalog.Permits(role.Name, kind.Name, "", "grant") {
				continue
			}
			held++
			if role.Name != "kognition-grant-admin" {
				t.Errorf("%s holds grant on %s", role.Name, kind.Name)
			}
			if role.Binding != BindingNamespace {
				t.Errorf("%s is cluster-bound and holds grant on %s, which would allow cluster-wide shares", role.Name, kind.Name)
			}
		}
	}
	if held == 0 {
		t.Fatal("kognition-grant-admin must hold the grant verb or its shipped behavior would regress")
	}
}

func TestGrantAdminCanGrantEveryKindTheGrantChecksNameAndNoPlatformOwnedKind(t *testing.T) {
	catalog := Default()
	for _, kind := range []string{"Tool", "Model", "MemoryClaim", "Memory", "ExternalAgent", "AgentRole", "Agent", "Workflow"} {
		if !catalog.Permits("kognition-grant-admin", kind, "", "grant") {
			t.Errorf("kognition-grant-admin cannot grant %s", kind)
		}
	}
	for _, kind := range []string{"SecretRef", "Workspace", "RuntimeApproval", "TrustProfile", "AgentJob", "MemoryRecord"} {
		if catalog.Permits("kognition-grant-admin", kind, "", "grant") {
			t.Errorf("kognition-grant-admin may grant %s, which no grant check names", kind)
		}
	}
}

func TestResolveResourceMapsKindsAndRefusesGuesses(t *testing.T) {
	for input, want := range map[string]string{
		"Tool": "tools", "tools": "tools", "MEMORY": "memories", "MemoryClaim": "memoryclaims",
		"ExternalAgent": "externalagents", "AgentRole": "agentroles",
	} {
		got, ok := ResolveResource(input)
		if !ok || got != want {
			t.Errorf("ResolveResource(%q) = %q, %v; want %q", input, got, ok, want)
		}
	}
	for _, input := range []string{"", "*", "Tool/x", "tools.kognition.dev", "Nope", " "} {
		if got, ok := ResolveResource(input); ok {
			t.Errorf("ResolveResource(%q) = %q; want a refusal", input, got)
		}
	}
}
