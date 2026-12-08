// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package accesscatalog

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

// The resources and the verbs the aggregated action API serves are ADR-0035 decision 1.
// expectedActions holds them independently of the catalog.
func TestActionResourcesMatchTheADR(t *testing.T) {
	catalog := Default()
	if len(catalog.Actions) != len(expectedActions) {
		t.Fatalf("catalog has %d action resources, the ADR has %d", len(catalog.Actions), len(expectedActions))
	}
	for _, action := range catalog.Actions {
		want, ok := expectedActions[action.Name]
		if !ok {
			t.Errorf("action %s is not in the ADR", action.Name)
			continue
		}
		if action.Resource != want.resource {
			t.Errorf("%s resource = %q, want %q", action.Name, action.Resource, want.resource)
		}
		if got := canonical(action.Verbs); !reflect.DeepEqual(got, canonical(want.verbs)) {
			t.Errorf("%s serves %v, the ADR says %v", action.Name, got, want.verbs)
		}
	}
	if err := catalog.VerifyActions(); err != nil {
		t.Fatalf("the shipped actions are inconsistent: %v", err)
	}
}

// No action serves a read of everyone's records or a change to one: a command is created,
// and an invocation is read by name. A verb the server does not serve must never be in a role.
func TestNoActionServesListWatchUpdatePatchOrDelete(t *testing.T) {
	catalog := Default()
	if len(catalog.Actions) == 0 {
		t.Fatal("the catalog has no actions; the check would pass vacuously")
	}
	for _, action := range catalog.Actions {
		for _, verb := range action.Verbs {
			switch verb {
			case "list", "watch", "update", "patch", "delete", "deletecollection":
				t.Errorf("%s serves %q, which the action API never serves", action.Name, verb)
			}
		}
	}
}

// The CRD helpers (kind lookup for access checks, the grant check, the shipped-CRD
// comparison) treat everything they resolve as a CRD in kognition.dev. An action must
// never resolve there, or an access check would ask the wrong group.
func TestActionsAreNotCRDKinds(t *testing.T) {
	if ActionAPIGroup == APIGroup {
		t.Fatalf("the action group must differ from %s", APIGroup)
	}
	catalog := Default()
	for _, action := range catalog.Actions {
		for _, name := range []string{action.Name, action.Resource, strings.ToUpper(action.Resource)} {
			if kind, ok := LookupKind(name); ok {
				t.Errorf("LookupKind(%q) resolved to CRD kind %s", name, kind.Name)
			}
			if _, ok := ResolveResource(name); ok {
				t.Errorf("ResolveResource(%q) resolved an action", name)
			}
		}
		for _, kind := range catalog.Kinds {
			if kind.Name == action.Name || kind.Resource == action.Resource {
				t.Errorf("action %s collides with CRD kind %s", action.Name, kind.Name)
			}
		}
	}
}

// A runtime approval is decided by a person who holds the verb on the approval itself; the
// action server asks for exactly that right. A role that can create a decision command
// but lacks the right would fail every time, and one that holds the right without the
// command would silently stay on the CRD path.
func TestDecisionAndReconciliationCommandsComeWithTheRightTheServerChecks(t *testing.T) {
	catalog := Default()
	requireCatalog(t, catalog)
	decisionRoles, reconcileRoles := 0, 0
	for _, role := range catalog.Roles {
		decide := catalog.PermitsAction(role.Name, "RuntimeApprovalDecision", "create")
		holdsRight := catalog.Permits(role.Name, "RuntimeApproval", "decision", "approve") && catalog.Permits(role.Name, "RuntimeApproval", "decision", "reject")
		if decide != holdsRight {
			t.Errorf("%s: create runtimeapprovaldecisions=%v but approve and reject on runtimeapprovals/decision=%v", role.Name, decide, holdsRight)
		}
		if decide {
			decisionRoles++
		}
		reconcile := catalog.PermitsAction(role.Name, "RuntimeApprovalReconciliation", "create")
		if reconcile != catalog.Permits(role.Name, "RuntimeApproval", "reconcile", "reconcile") {
			t.Errorf("%s: create runtimeapprovalreconciliations=%v but reconcile on runtimeapprovals/reconcile differs", role.Name, reconcile)
		}
		if reconcile {
			reconcileRoles++
		}
	}
	if decisionRoles != 1 || reconcileRoles != 1 {
		t.Fatalf("expected one decision role and one reconciliation role, found %d and %d", decisionRoles, reconcileRoles)
	}
}

func TestPolicyRulesRejectsUnsafeOrInconsistentActionGrants(t *testing.T) {
	base := Catalog{
		Kinds:   []Kind{{Name: "Agent", Resource: "agents", Scope: ScopeNamespaced, Class: ClassConfig}},
		Actions: []Action{{Name: "AgentInvocation", Resource: "agentinvocations", Verbs: []string{"create", "get"}}},
	}
	role := func(grant Grant) Role { return Role{Name: "r", Binding: BindingNamespace, Grants: []Grant{grant}} }
	cases := map[string]Role{
		"the action class beside a CRD class": role(Grant{Classes: []Class{ClassConfig, ClassAction}, Verbs: []string{"get"}}),
		"a conflicting API group":             role(Grant{Actions: []string{"AgentInvocation"}, APIGroup: APIGroup, Verbs: []string{"create"}}),
		"the action group stated redundantly": role(Grant{Actions: []string{"AgentInvocation"}, APIGroup: ActionAPIGroup, Verbs: []string{"create"}}),
		"a verb the action does not serve":    role(Grant{Actions: []string{"AgentInvocation"}, Verbs: []string{"list"}}),
		"watch":                               role(Grant{Actions: []string{"AgentInvocation"}, Verbs: []string{"watch"}}),
		"one served and one unserved verb":    role(Grant{Actions: []string{"AgentInvocation"}, Verbs: []string{"create", "delete"}}),
		"unknown action":                      role(Grant{Actions: []string{"Nope"}, Verbs: []string{"create"}}),
		"the resource name, not the kind":     role(Grant{Actions: []string{"agentinvocations"}, Verbs: []string{"create"}}),
		"no verbs":                            role(Grant{Actions: []string{"AgentInvocation"}}),
		"a subresource":                       role(Grant{Actions: []string{"AgentInvocation"}, Subresource: "status", Verbs: []string{"create"}}),
		"mixed with a CRD kind":               role(Grant{Actions: []string{"AgentInvocation"}, Kinds: []string{"Agent"}, Verbs: []string{"create"}}),
		"mixed with a class":                  role(Grant{Actions: []string{"AgentInvocation"}, Classes: []Class{ClassConfig}, Verbs: []string{"create"}}),
		"mixed with explicit resources":       role(Grant{Actions: []string{"AgentInvocation"}, Resources: []string{"roles"}, APIGroup: rbacGroup, Verbs: []string{"create"}}),
		"the action class selects nothing":    role(Grant{Classes: []Class{ClassAction}, Verbs: []string{"create"}}),
		"an explicit grant in the group":      role(Grant{Resources: []string{"agentinvocations"}, APIGroup: ActionAPIGroup, Verbs: []string{"create"}}),
		"a never-shipped verb":                role(Grant{Actions: []string{"AgentInvocation"}, Verbs: []string{"impersonate"}}),
		"a wildcard verb":                     role(Grant{Actions: []string{"AgentInvocation"}, Verbs: []string{"*"}}),
		"resource names on a created thing":   role(Grant{Actions: []string{"AgentInvocation"}, Verbs: []string{"create"}, ResourceNames: []string{"x"}}),
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			catalog := base
			catalog.Roles = []Role{r}
			if rules, err := catalog.PolicyRules("r"); err == nil {
				t.Fatalf("expected an error, got rules %+v", rules)
			}
		})
	}

	t.Run("a served grant renders in the action group only", func(t *testing.T) {
		catalog := base
		catalog.Roles = []Role{role(Grant{Actions: []string{"AgentInvocation"}, Verbs: []string{"create", "get"}})}
		rules, err := catalog.PolicyRules("r")
		if err != nil || len(rules) != 1 {
			t.Fatalf("rules = %+v, err = %v", rules, err)
		}
		if !reflect.DeepEqual(rules[0].APIGroups, []string{ActionAPIGroup}) || !reflect.DeepEqual(rules[0].Resources, []string{"agentinvocations"}) {
			t.Fatalf("rule = %+v", rules[0])
		}
	})
}

// The group names are the contract with the kube-apiserver and with ADR-0035; the role
// matrix and the chart test read the same constant the renderer does, so a typo in it would
// regenerate every file consistently and still authorize nothing. Pin the literals.
func TestAPIGroupNamesArePinned(t *testing.T) {
	if APIGroup != "kognition.dev" {
		t.Errorf("APIGroup = %q, want kognition.dev", APIGroup)
	}
	if ActionAPIGroup != "actions.kognition.dev" {
		t.Errorf("ActionAPIGroup = %q, want actions.kognition.dev (ADR-0035 decision 1)", ActionAPIGroup)
	}
	rules, err := Default().PolicyRules("kognition-approver")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, rule := range rules {
		if reflect.DeepEqual(rule.APIGroups, []string{"actions.kognition.dev"}) && reflect.DeepEqual(rule.Resources, []string{"runtimeapprovaldecisions"}) {
			found = true
		}
	}
	if !found {
		t.Errorf("the approver rules do not name actions.kognition.dev runtimeapprovaldecisions: %+v", rules)
	}
}

// A grant that PolicyRules rejects must not be readable as a permission either: the
// permission helpers answer for the same grants the generated rules come from.
func TestPermitsIgnoresGrantsThatNameActions(t *testing.T) {
	catalog := Catalog{
		Kinds:   []Kind{{Name: "Agent", Resource: "agents", Scope: ScopeNamespaced, Class: ClassConfig}},
		Actions: []Action{{Name: "AgentInvocation", Resource: "agentinvocations", Verbs: []string{"create", "get"}}},
		Roles: []Role{{Name: "r", Binding: BindingNamespace, Grants: []Grant{
			{Actions: []string{"AgentInvocation"}, Kinds: []string{"Agent"}, Verbs: []string{"create"}},
		}}},
	}
	if _, err := catalog.PolicyRules("r"); err == nil {
		t.Fatal("the mixed grant must be rejected")
	}
	if catalog.Permits("r", "Agent", "", "create") {
		t.Fatal("Permits reported a CRD right from a grant that names actions")
	}
	if catalog.PermitsAction("r", "AgentInvocation", "create") {
		t.Fatal("PermitsAction reported a right from a grant PolicyRules rejects")
	}
}

// LookupKind matches a kind name in any case, and a resource name after lowercasing the
// input, so an action whose name or resource differs from a CRD's only by case would
// resolve to the CRD. Validation must use the same normalization.
func TestVerifyActionsRejectsNamesThatResolveToACRD(t *testing.T) {
	kinds := []Kind{{Name: "Agent", Resource: "agents", Scope: ScopeNamespaced, Class: ClassConfig}}
	cases := map[string]Action{
		"a name equal to a CRD resource, in another case": {Name: "Agents", Resource: "agentsx", Verbs: []string{"create"}},
		"a name equal to a CRD kind, in another case":     {Name: "AGENT", Resource: "agentx", Verbs: []string{"create"}},
		"a resource equal to a CRD kind, in another case": {Name: "Other", Resource: "Agent", Verbs: []string{"create"}},
		"a resource that is not lowercase":                {Name: "Other", Resource: "Others", Verbs: []string{"create"}},
	}
	for name, action := range cases {
		t.Run(name, func(t *testing.T) {
			if err := (Catalog{Kinds: kinds, Actions: []Action{action}}).VerifyActions(); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestVerifyActionsRejectsAnInconsistentActionList(t *testing.T) {
	valid := Action{Name: "AgentInvocation", Resource: "agentinvocations", Verbs: []string{"create", "get"}}
	cases := map[string][]Action{
		"duplicate kind":         {valid, {Name: "AgentInvocation", Resource: "other", Verbs: []string{"create"}}},
		"duplicate resource":     {valid, {Name: "Other", Resource: "agentinvocations", Verbs: []string{"create"}}},
		"no verbs":               {{Name: "A", Resource: "as"}},
		"no name":                {{Resource: "as", Verbs: []string{"create"}}},
		"no resource":            {{Name: "A", Verbs: []string{"create"}}},
		"a never-shipped verb":   {{Name: "A", Resource: "as", Verbs: []string{"deletecollection"}}},
		"a wildcard":             {{Name: "A", Resource: "as", Verbs: []string{"*"}}},
		"a slash in the name":    {{Name: "A", Resource: "as/status", Verbs: []string{"create"}}},
		"a read verb that lists": {{Name: "A", Resource: "as", Verbs: []string{"list"}}},
	}
	for name, actions := range cases {
		t.Run(name, func(t *testing.T) {
			if err := (Catalog{Actions: actions}).VerifyActions(); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
	if err := (Catalog{Actions: []Action{valid}}).VerifyActions(); err != nil {
		t.Fatalf("a valid action list was rejected: %v", err)
	}
}

// A CRD must never be classified as an action: the class is for resources the API server
// serves, and the drift check against the shipped CRDs would otherwise accept it.
func TestVerifyShippedCRDsRejectsACRDClassifiedAsAnAction(t *testing.T) {
	catalog := Catalog{Kinds: []Kind{{Name: "Agent", Resource: "agents", Scope: ScopeNamespaced, Class: ClassAction}}}
	err := catalog.VerifyShippedCRDs([]ShippedCRD{{Group: APIGroup, Kind: "Agent", Resource: "agents", Scope: ScopeNamespaced}})
	if err == nil || !strings.Contains(err.Error(), "action") {
		t.Fatalf("expected an error naming the action class, got %v", err)
	}
}

func TestPermitsActionDeniesUnknownRolesAndActions(t *testing.T) {
	catalog := Default()
	if catalog.PermitsAction("kognition-nonexistent", "AgentInvocation", "create") {
		t.Fatal("an unknown role must permit nothing")
	}
	if catalog.PermitsAction("kognition-chat", "NoSuchAction", "create") {
		t.Fatal("an unknown action must be denied")
	}
	if catalog.PermitsAction("kognition-chat", "agentinvocations", "create") {
		t.Fatal("PermitsAction takes the kind, not the resource name")
	}
}

func TestActionResourcesAppearInTheReferenceAsTheActionClass(t *testing.T) {
	out := string(Default().RenderReferenceMarkdown())
	var row string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "| `action` |") {
			row = line
		}
	}
	if row == "" {
		t.Fatal("the resource classes table has no action row")
	}
	for _, action := range Default().Actions {
		if !strings.Contains(row, "`"+action.Name+"`") {
			t.Errorf("the action row does not list %s: %s", action.Name, row)
		}
	}
	if !strings.Contains(row, ActionAPIGroup) {
		t.Errorf("the action row must name the %s group, which differs from the CRDs: %s", ActionAPIGroup, row)
	}
	roles := roleRows(out)
	for role, want := range map[string]string{
		"kognition-chat": "AgentInvocation", "kognition-approver": "RuntimeApprovalDecision", "kognition-operator": "RuntimeApprovalReconciliation",
	} {
		if !strings.Contains(roles[role], "`"+want+"`") {
			t.Errorf("the %s row does not show its access to %s: %s", role, want, roles[role])
		}
	}
}

func TestDefaultCatalogActionsAreNotSharedBetweenCalls(t *testing.T) {
	first := Default()
	first.Actions[0].Verbs[0] = "delete"
	first.Actions[0].Resource = "changed"
	second := Default()
	if second.Actions[0].Verbs[0] == "delete" || second.Actions[0].Resource == "changed" {
		t.Fatal("editing one catalog changed the next one's actions")
	}
	names := []string{}
	for _, action := range second.Actions {
		names = append(names, action.Name)
	}
	if !sort.StringsAreSorted(names) {
		t.Errorf("actions are not in a stable, sorted order: %v", names)
	}
}
