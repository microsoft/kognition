// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package accesscheck

import (
	"context"
	"errors"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

func rulesFor(rules ...authorizationv1.ResourceRule) *authorizationv1.SubjectRulesReviewStatus {
	return &authorizationv1.SubjectRulesReviewStatus{ResourceRules: rules}
}

func allowNothing(authorizationv1.ResourceAttributes) (bool, bool, string, string) {
	return false, false, "", ""
}

func TestAdviseAnswersFromTheRulesReviewForNamespacedKinds(t *testing.T) {
	client, _ := newClient(t, allowNothing, rulesFor(
		authorizationv1.ResourceRule{APIGroups: []string{"kognition.dev"}, Resources: []string{"agents"}, Verbs: []string{"get", "create", "update"}},
		authorizationv1.ResourceRule{APIGroups: []string{"kognition.dev"}, Resources: []string{"workflows"}, Verbs: []string{"get", "list"}},
	), nil)

	advice, err := Advise(context.Background(), client.AuthorizationV1(), "team-a")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]Verdict{
		"Agent":    {"create": VerdictAllowed, "update": VerdictAllowed, "delete": VerdictDenied},
		"Workflow": {"create": VerdictDenied, "update": VerdictDenied, "delete": VerdictDenied},
		"Tool":     {"create": VerdictDenied, "update": VerdictDenied, "delete": VerdictDenied},
	}
	for kind, verbs := range want {
		for verb, verdict := range verbs {
			if got := advice.Kinds[kind][verb]; got != verdict {
				t.Errorf("%s %s = %q, want %q", kind, verb, got, verdict)
			}
		}
	}
	if advice.Namespace != "team-a" || advice.Incomplete {
		t.Errorf("advice = %+v", advice)
	}
}

func TestAdviseNamesEveryKognitionKindAndEveryVerbItAnswers(t *testing.T) {
	client, _ := newClient(t, allowNothing, rulesFor(), nil)
	advice, err := Advise(context.Background(), client.AuthorizationV1(), "team-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range accesscatalog.Default().Kinds {
		verbs, ok := advice.Kinds[kind.Name]
		if !ok {
			t.Errorf("kind %s is missing from the advice", kind.Name)
			continue
		}
		for _, verb := range AdviceVerbs {
			if verbs[verb] == "" {
				t.Errorf("%s has no verdict for %s", kind.Name, verb)
			}
		}
	}
}

func TestAdviseWildcardsAllowAndSubresourceRulesDoNot(t *testing.T) {
	client, _ := newClient(t, allowNothing, rulesFor(
		authorizationv1.ResourceRule{APIGroups: []string{"kognition.dev"}, Resources: []string{"*"}, Verbs: []string{"get"}},
		authorizationv1.ResourceRule{APIGroups: []string{"kognition.dev"}, Resources: []string{"tools"}, Verbs: []string{"*"}},
		authorizationv1.ResourceRule{APIGroups: []string{"kognition.dev"}, Resources: []string{"agents/status"}, Verbs: []string{"update", "create", "delete"}},
	), nil)
	advice, err := Advise(context.Background(), client.AuthorizationV1(), "team-a")
	if err != nil {
		t.Fatal(err)
	}
	if got := advice.Kinds["Tool"]["delete"]; got != VerdictAllowed {
		t.Errorf("a wildcard verb on tools must allow delete, got %q", got)
	}
	if got := advice.Kinds["Workflow"]["create"]; got != VerdictDenied {
		t.Errorf("get on every resource must not allow create, got %q", got)
	}
	for _, verb := range AdviceVerbs {
		if got := advice.Kinds["Agent"][verb]; got != VerdictDenied {
			t.Errorf("a rule on agents/status must not allow %s on agents, got %q", verb, got)
		}
	}

	client, _ = newClient(t, allowNothing, rulesFor(
		authorizationv1.ResourceRule{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"}},
	), nil)
	advice, err = Advise(context.Background(), client.AuthorizationV1(), "team-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, verb := range AdviceVerbs {
		if got := advice.Kinds["Agent"][verb]; got != VerdictAllowed {
			t.Errorf("an all-wildcard rule must allow %s, got %q", verb, got)
		}
	}
}

func TestAdviseDoesNotClaimAnythingFromNameRestrictedRules(t *testing.T) {
	client, _ := newClient(t, allowNothing, rulesFor(
		authorizationv1.ResourceRule{APIGroups: []string{"kognition.dev"}, Resources: []string{"agents"}, Verbs: []string{"update", "delete"}, ResourceNames: []string{"planner"}},
	), nil)
	advice, err := Advise(context.Background(), client.AuthorizationV1(), "team-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"update", "delete"} {
		if got := advice.Kinds["Agent"][verb]; got != VerdictUnknown {
			t.Errorf("%s on named agents only must be unknown (it depends on the object), got %q", verb, got)
		}
	}
	if got := advice.Kinds["Agent"]["create"]; got != VerdictDenied {
		t.Errorf("create is not granted at all, got %q", got)
	}
}

func TestAdviseNeverTurnsAnIncompleteReviewIntoADenial(t *testing.T) {
	for name, status := range map[string]*authorizationv1.SubjectRulesReviewStatus{
		"incomplete": {Incomplete: true, ResourceRules: []authorizationv1.ResourceRule{
			{APIGroups: []string{"kognition.dev"}, Resources: []string{"agents"}, Verbs: []string{"create"}}}},
		"evaluation error": {EvaluationError: "webhook authorizer unavailable", ResourceRules: []authorizationv1.ResourceRule{
			{APIGroups: []string{"kognition.dev"}, Resources: []string{"agents"}, Verbs: []string{"create"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			client, _ := newClient(t, allowNothing, status, nil)
			advice, err := Advise(context.Background(), client.AuthorizationV1(), "team-a")
			if err != nil {
				t.Fatal(err)
			}
			if !advice.Incomplete {
				t.Error("the advice must say it is incomplete")
			}
			if got := advice.Kinds["Agent"]["create"]; got != VerdictAllowed {
				t.Errorf("a listed grant is still a grant, got %q", got)
			}
			if got := advice.Kinds["Agent"]["delete"]; got != VerdictUnknown {
				t.Errorf("absence from an incomplete list is not a denial, got %q", got)
			}
		})
	}
}

func TestAdviseAsksTheClusterForClusterScopedKinds(t *testing.T) {
	client, recorder := newClient(t, func(attributes authorizationv1.ResourceAttributes) (bool, bool, string, string) {
		return attributes.Resource == "modelclasses" && attributes.Verb == "create", false, "", ""
	}, rulesFor(), nil)
	advice, err := Advise(context.Background(), client.AuthorizationV1(), "team-a")
	if err != nil {
		t.Fatal(err)
	}
	if got := advice.Kinds["ModelClass"]["create"]; got != VerdictAllowed {
		t.Errorf("ModelClass create = %q, want allowed", got)
	}
	if got := advice.Kinds["ModelClass"]["delete"]; got != VerdictDenied {
		t.Errorf("ModelClass delete = %q, want denied", got)
	}
	for _, review := range recorder.created {
		attributes := review.Spec.ResourceAttributes
		if attributes.Namespace != "" {
			t.Errorf("a cluster-scoped review must not carry a namespace: %+v", attributes)
		}
	}
	if len(recorder.created) == 0 {
		t.Fatal("cluster-scoped kinds were not asked about")
	}
}

func TestAdviseTreatsAFailedClusterScopedAnswerAsUnknownAndKeepsTheRest(t *testing.T) {
	client, _ := newClient(t, func(attributes authorizationv1.ResourceAttributes) (bool, bool, string, string) {
		if attributes.Resource == "modelclasses" {
			return false, false, "", "authorizer unavailable"
		}
		return false, false, "", ""
	}, rulesFor(
		authorizationv1.ResourceRule{APIGroups: []string{"kognition.dev"}, Resources: []string{"agents"}, Verbs: []string{"create"}},
	), nil)
	advice, err := Advise(context.Background(), client.AuthorizationV1(), "team-a")
	if err != nil {
		t.Fatalf("one failed answer must not fail the advice: %v", err)
	}
	if got := advice.Kinds["ModelClass"]["create"]; got != VerdictUnknown {
		t.Errorf("an evaluation error must be unknown, got %q", got)
	}
	if got := advice.Kinds["Agent"]["create"]; got != VerdictAllowed {
		t.Errorf("namespaced answers must survive, got %q", got)
	}
	if got := advice.Kinds["ToolClass"]["create"]; got != VerdictDenied {
		t.Errorf("an ordinary denial stays a denial, got %q", got)
	}
}

func TestAdviseFailsWhenTheRulesReviewCannotBeAsked(t *testing.T) {
	client, _ := newClient(t, allowNothing, nil, errors.New("connection refused"))
	if _, err := Advise(context.Background(), client.AuthorizationV1(), "team-a"); err == nil {
		t.Fatal("an unreachable cluster must be an error, never an empty set of denials")
	}
	if _, err := Advise(context.Background(), client.AuthorizationV1(), ""); err == nil {
		t.Fatal("a namespace is required")
	}
}
