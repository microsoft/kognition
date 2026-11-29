// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package traceability

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

const aggregatePrefix = "rbac.authorization.k8s.io/aggregate-to-"

func aggregationTargets(test *testing.T, extra ...string) map[string][]string {
	test.Helper()
	chart := renderHumanRoleChart(test, append([]string{"--set", "mode=kubernetes"}, extra...)...)
	if len(chart.roles) == 0 {
		test.Fatal("no human roles were rendered")
	}
	targets := map[string][]string{}
	for name, role := range chart.roles {
		for key, value := range role.Labels {
			if !strings.HasPrefix(key, aggregatePrefix) {
				continue
			}
			if value != "true" {
				test.Errorf("%s label %s = %q, want \"true\"", name, key, value)
			}
			targets[name] = append(targets[name], strings.TrimPrefix(key, aggregatePrefix))
		}
		sort.Strings(targets[name])
	}
	return targets
}

func catalogAggregating(target string) []string {
	var names []string
	for _, role := range accesscatalog.Default().Roles {
		if role.AggregateTo == target {
			names = append(names, role.Name)
		}
	}
	sort.Strings(names)
	return names
}

func TestAggregationIntoBuiltInRolesIsOffByDefault(test *testing.T) {
	if targets := aggregationTargets(test); len(targets) != 0 {
		test.Fatalf("no role may aggregate by default, got %v", targets)
	}
	if targets := aggregationTargets(test, "--set-json", "rbac.humanRoles.aggregateToBuiltIn=[]"); len(targets) != 0 {
		test.Fatalf("an empty list must aggregate nothing, got %v", targets)
	}
}

func TestEachAggregationTargetAddsExactlyTheDocumentedLabels(test *testing.T) {
	for _, scenario := range []struct {
		name   string
		values string
		want   map[string][]string
	}{
		{name: "view", values: `["view"]`, want: labelsFor("view")},
		{name: "edit", values: `["edit"]`, want: labelsFor("edit")},
		{name: "both", values: `["view","edit"]`, want: labelsFor("view", "edit")},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			got := aggregationTargets(test, "--set-json", "rbac.humanRoles.aggregateToBuiltIn="+scenario.values)
			if !reflect.DeepEqual(got, scenario.want) {
				test.Fatalf("labels = %v, want %v", got, scenario.want)
			}
		})
	}
	if len(catalogAggregating("view")) == 0 || len(catalogAggregating("edit")) == 0 {
		test.Fatal("the catalog must name roles for both targets, or these checks are vacuous")
	}
}

func labelsFor(targets ...string) map[string][]string {
	want := map[string][]string{}
	for _, target := range targets {
		for _, name := range catalogAggregating(target) {
			want[name] = append(want[name], target)
			sort.Strings(want[name])
		}
	}
	return want
}

// A role that aggregates into view or edit reaches everyone who holds the built-in
// role, so it must stay free of secrets, wildcards and the delegation and decision
// verbs, whatever the catalog says.
func TestAggregatedRolesNeverGainSecretsWildcardsOrCustomVerbs(test *testing.T) {
	chart := renderHumanRoleChart(test, "--set", "mode=kubernetes", "--set-json", `rbac.humanRoles.aggregateToBuiltIn=["view","edit"]`)
	banned := map[string]bool{"*": true, "use": true, "invoke": true, "approve": true, "reject": true, "reconcile": true, "bind": true, "grant": true, "escalate": true, "impersonate": true, "deletecollection": true}
	checked := 0
	for name, role := range chart.roles {
		aggregates := false
		for key := range role.Labels {
			aggregates = aggregates || strings.HasPrefix(key, aggregatePrefix)
		}
		if !aggregates {
			continue
		}
		checked++
		for _, rule := range role.Rules {
			for _, group := range rule.APIGroups {
				if group != accesscatalog.APIGroup {
					test.Errorf("%s aggregates and reaches API group %q", name, group)
				}
			}
			for _, resource := range rule.Resources {
				if strings.Contains(resource, "*") || strings.HasPrefix(resource, "secret") {
					test.Errorf("%s aggregates and reaches %q", name, resource)
				}
			}
			for _, verb := range rule.Verbs {
				if banned[verb] {
					test.Errorf("%s aggregates and holds verb %q", name, verb)
				}
			}
		}
	}
	if checked == 0 {
		test.Fatal("no aggregating role was rendered; the checks were vacuous")
	}
}

func TestAggregationTargetsAreValidated(test *testing.T) {
	for name, values := range map[string]string{
		"admin is not a target (edit flows into admin)": `["admin"]`,
		"unknown target":                                `["cluster-admin"]`,
		"duplicate target":                              `["view","view"]`,
		"not a list":                                    `"view"`,
		"empty target":                                  `[""]`,
	} {
		if output, err := runHelmTemplate(test, "--set", "mode=kubernetes", "--set-json", "rbac.humanRoles.aggregateToBuiltIn="+values); err == nil {
			test.Errorf("%s: the schema accepted it\n%s", name, output)
		}
	}
}

func TestAggregationAppliesOnlyWhenTheRolesAreInstalled(test *testing.T) {
	chart := renderHumanRoleChart(test, "--set", "mode=kubernetes", "--set", "rbac.humanRoles.enabled=false", "--set-json", `rbac.humanRoles.aggregateToBuiltIn=["view","edit"]`)
	if len(chart.roles) != 0 {
		test.Fatal("disabled roles must not render, aggregation or not")
	}
}
