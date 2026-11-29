// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package accesscatalog

import (
	"reflect"
	"testing"
)

// Default returns a catalog the caller may modify. Nothing it returns may share
// backing arrays with the package or with another role, or a change to one grant
// could silently widen others, including the next call to Default.
func TestDefaultCatalogSharesNoSliceWithOtherRolesOrCalls(t *testing.T) {
	pristine := Default()
	catalog := Default()
	requireCatalog(t, catalog)

	for r := range catalog.Roles {
		for g := range catalog.Roles[r].Grants {
			grant := &catalog.Roles[r].Grants[g]
			for i := range grant.Classes {
				grant.Classes[i] = "mutated"
			}
			for _, list := range [][]string{grant.Kinds, grant.Verbs, grant.Resources, grant.ResourceNames} {
				for i := range list {
					list[i] = "mutated"
				}
			}
		}
	}
	if !reflect.DeepEqual(Default(), pristine) {
		t.Fatal("modifying a returned catalog changed the next Default(); grants share backing arrays with package state")
	}
}

func TestDefaultCatalogRolesDoNotShareGrantSlicesWithEachOther(t *testing.T) {
	catalog := Default()
	viewer, operator, runViewer := roleNamed(t, catalog, "kognition-viewer"), roleNamed(t, catalog, "kognition-operator"), roleNamed(t, catalog, "kognition-run-viewer")
	if len(viewer.Grants) == 0 || len(operator.Grants) == 0 || len(runViewer.Grants) == 0 {
		t.Fatal("expected grants on the roles under test")
	}

	// Widening one role's read grant must not widen another role's.
	other := operator.Grants[0].Classes[0]
	viewer.Grants[0].Verbs[0] = "create"
	runViewer.Grants[0].Classes[0] = ClassSystem
	if got := roleNamed(t, catalog, "kognition-auditor").Grants[0].Verbs[0]; got != "get" {
		t.Errorf("auditor's first verb became %q after editing the viewer", got)
	}
	if got := operator.Grants[0].Classes[0]; got != other {
		t.Errorf("operator's class became %q after editing run-viewer's identical grant", got)
	}
}

func TestAccessAdminBindListIsNotSharedWithPackageState(t *testing.T) {
	catalog := Default()
	for _, grant := range roleNamed(t, catalog, "kognition-access-admin").Grants {
		for i := range grant.ResourceNames {
			grant.ResourceNames[i] = "cluster-admin"
		}
	}
	for _, grant := range roleNamed(t, Default(), "kognition-access-admin").Grants {
		for _, name := range grant.ResourceNames {
			if name == "cluster-admin" {
				t.Fatal("editing the bind allowlist of one catalog changed the next catalog")
			}
		}
	}
}

func roleNamed(t *testing.T, catalog Catalog, name string) *Role {
	t.Helper()
	for i := range catalog.Roles {
		if catalog.Roles[i].Name == name {
			return &catalog.Roles[i]
		}
	}
	t.Fatalf("no role %q", name)
	return nil
}

// Rules that differ only in resourceNames (or in a later resource) must come out in
// a fixed order whatever the grant order and map iteration, or a drift check would
// fail at random.
func TestPolicyRulesOrderingIsTotalForNamedGrants(t *testing.T) {
	// Every rule has the same group, first resource ("agents") and verbs, so only the
	// tie-breakers decide their order. Grants with equal verbs and names would merge
	// into one rule, so each differs in its names or its resource list.
	grants := func(order ...int) []Grant {
		all := []Grant{
			{Kinds: []string{"Agent", "Workflow"}, Verbs: []string{"use"}, ResourceNames: []string{"x"}},
			{Kinds: []string{"Agent", "Tool"}, Verbs: []string{"use"}, ResourceNames: []string{"y"}},
			{Kinds: []string{"Agent"}, Verbs: []string{"use"}, ResourceNames: []string{"y", "z"}},
			{Kinds: []string{"Agent"}, Verbs: []string{"use"}, ResourceNames: []string{"x", "y"}},
			{Kinds: []string{"Agent"}, Verbs: []string{"use"}, ResourceNames: []string{"b"}},
		}
		out := make([]Grant, 0, len(order))
		for _, i := range order {
			out = append(out, all[i])
		}
		return out
	}
	build := func(order ...int) Catalog {
		return Catalog{Kinds: Default().Kinds, Roles: []Role{{Name: "custom", Binding: BindingNamespace, Grants: grants(order...)}}}
	}

	want, err := build(0, 1, 2, 3, 4).PolicyRules("custom")
	if err != nil {
		t.Fatal(err)
	}
	if len(want) != 5 {
		t.Fatalf("expected five distinct rules, got %d: %+v", len(want), want)
	}
	for _, order := range [][]int{{4, 3, 2, 1, 0}, {1, 0, 3, 2, 4}, {2, 4, 0, 3, 1}, {3, 1, 4, 0, 2}} {
		for run := 0; run < 25; run++ {
			got, err := build(order...).PolicyRules("custom")
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("order %v run %d produced a different rule order:\n got %+v\nwant %+v", order, run, got, want)
			}
		}
	}
	// Ties break on the full resource list, then on the names: the plain "agents"
	// rules by name, then agents+tools, then agents+workflows.
	var names [][]string
	for _, rule := range want {
		names = append(names, rule.ResourceNames)
	}
	if expected := [][]string{{"b"}, {"x", "y"}, {"y", "z"}, {"y"}, {"x"}}; !reflect.DeepEqual(names, expected) {
		t.Fatalf("rules are ordered by names %v, want %v", names, expected)
	}
}
