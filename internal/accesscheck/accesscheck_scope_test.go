// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package accesscheck

import (
	"context"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
)

func listedResources(t *testing.T, rules []authorizationv1.ResourceRule) map[string]Row {
	t.Helper()
	client, _ := newClient(t, nil, &authorizationv1.SubjectRulesReviewStatus{ResourceRules: rules}, nil)
	set, err := Rules(context.Background(), client.AuthorizationV1(), "team-a")
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]Row{}
	for _, row := range set.Rows {
		rows[row.Resource] = row
	}
	return rows
}

// SelfSubjectRulesReview describes the rules of a namespace, including rules that a
// RoleBinding to a ClusterRole brings in, but a RoleBinding can never authorize a
// cluster-scoped request. The list must not advertise the classes (review of #65).
func TestRulesOmitClusterScopedResourcesAndTheirSubresources(t *testing.T) {
	rows := listedResources(t, []authorizationv1.ResourceRule{
		{APIGroups: []string{"kognition.dev"}, Resources: []string{"modelclasses", "toolclasses/status", "knowledgebindingrecords"}, Verbs: []string{"get", "list", "watch"}},
		{APIGroups: []string{"kognition.dev"}, Resources: []string{"autonomyclasses"}, Verbs: []string{"create"}, ResourceNames: []string{"x"}},
		{APIGroups: []string{"kognition.dev"}, Resources: []string{"agents", "agents/status"}, Verbs: []string{"get"}},
	})
	for resource := range rows {
		switch resource {
		case "agents", "agents/status":
		default:
			t.Errorf("a cluster-scoped resource was advertised in a namespace list: %q", resource)
		}
	}
	if _, ok := rows["agents"]; !ok {
		t.Fatalf("a namespaced resource was dropped: %+v", rows)
	}
	if _, ok := rows["agents/status"]; !ok {
		t.Fatalf("a namespaced subresource was dropped: %+v", rows)
	}
}

// A rule for the wildcard group covers every group's resources, but a resource that
// is not a Kognition resource (pods, secrets) is not Kognition access.
func TestRulesIgnoreOtherGroupsResourcesThatAWildcardGroupCovers(t *testing.T) {
	rows := listedResources(t, []authorizationv1.ResourceRule{
		{APIGroups: []string{"*"}, Resources: []string{"pods", "secrets"}, Verbs: []string{"get"}},
		{APIGroups: []string{"*"}, Resources: []string{"workflows"}, Verbs: []string{"get"}},
		{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"get"}},
		{APIGroups: []string{"kognition.dev"}, Resources: []string{"newkinds"}, Verbs: []string{"get"}},
	})
	for _, other := range []string{"pods", "secrets"} {
		if _, ok := rows[other]; ok {
			t.Errorf("%q is not a Kognition resource, yet a wildcard group rule listed it", other)
		}
	}
	for _, want := range []string{"workflows", "*", "newkinds"} {
		if _, ok := rows[want]; !ok {
			t.Errorf("%q was dropped: a Kognition resource, a wildcard resource and a resource this CLI does not know in the Kognition group must all be kept (%+v)", want, rows)
		}
	}
	if !rows["workflows"].Wildcard {
		t.Error("a Kognition resource reached through a wildcard group must be flagged as a wildcard")
	}
}

func TestRulesOfEveryShippedClusterScopedKindAreOmitted(t *testing.T) {
	var resources []string
	for _, kind := range []string{"AutonomyClass", "KnowledgeBaseClass", "MemoryClass", "ModelClass", "ToolClass", "KnowledgeBindingRecord"} {
		resource, namespaced, err := ResolveResource(kind)
		if err != nil || namespaced {
			t.Fatalf("%s must resolve to a cluster-scoped resource: %q %v %v", kind, resource, namespaced, err)
		}
		resources = append(resources, resource, resource+"/status")
	}
	rows := listedResources(t, []authorizationv1.ResourceRule{{APIGroups: []string{"kognition.dev"}, Resources: resources, Verbs: []string{"get"}}})
	if len(rows) != 0 {
		t.Fatalf("cluster-scoped rows were listed: %+v", rows)
	}
}
