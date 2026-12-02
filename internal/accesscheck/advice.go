// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package accesscheck

import (
	"context"
	"errors"
	"sync"

	authorizationv1client "k8s.io/client-go/kubernetes/typed/authorization/v1"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

// Verdict is an advisory answer about one verb on one kind.
type Verdict string

const (
	// VerdictAllowed means the caller's rules grant the verb on every object.
	VerdictAllowed Verdict = "allowed"
	// VerdictDenied means no rule grants the verb and the review was complete.
	VerdictDenied Verdict = "denied"
	// VerdictUnknown means the answer depends on something the review cannot show
	// (a rule limited to named objects, an incomplete review, a failed question).
	// A client must treat it as "try it": the server decides.
	VerdictUnknown Verdict = "unknown"
)

// AdviceVerbs are the verbs Studio's resource controls need.
var AdviceVerbs = []string{"create", "update", "delete"}

// Advice is what the caller may do with every Kognition kind in one namespace.
type Advice struct {
	Namespace string `json:"namespace"`
	// Incomplete reports that an authorizer could not enumerate its rules, so a
	// kind that is not granted is unknown, not denied.
	Incomplete bool `json:"incomplete,omitempty"`
	// Kinds is keyed by kind name, then verb.
	Kinds map[string]map[string]Verdict `json:"kinds"`
}

const clusterScopedConcurrency = 8

// Advise answers, for each kind and each of AdviceVerbs, whether the caller may act
// in the namespace. Namespaced kinds come from one SelfSubjectRulesReview and
// cluster-scoped kinds, which that review does not describe, from one
// SelfSubjectAccessReview each. A failed cluster-scoped question is unknown and
// does not fail the rest; a failed rules review is an error. The result is
// advisory: the API server and Kognition's admission checks decide every request.
func Advise(ctx context.Context, authz authorizationv1client.AuthorizationV1Interface, namespace string) (Advice, error) {
	if namespace == "" {
		return Advice{}, errors.New("a namespace is required")
	}
	set, err := Rules(ctx, authz, namespace)
	if err != nil {
		return Advice{}, err
	}
	advice := Advice{
		Namespace:  namespace,
		Incomplete: set.Incomplete || set.EvaluationError != "",
		Kinds:      map[string]map[string]Verdict{},
	}

	type clusterQuestion struct {
		kind accesscatalog.Kind
		verb string
	}
	var questions []clusterQuestion
	for _, kind := range accesscatalog.Default().Kinds {
		advice.Kinds[kind.Name] = map[string]Verdict{}
		for _, verb := range AdviceVerbs {
			if kind.Scope == accesscatalog.ScopeCluster {
				questions = append(questions, clusterQuestion{kind: kind, verb: verb})
				continue
			}
			advice.Kinds[kind.Name][verb] = verdictFromRules(set, kind.Resource, verb)
		}
	}

	var (
		wait  sync.WaitGroup
		lock  sync.Mutex
		slots = make(chan struct{}, clusterScopedConcurrency)
	)
	for _, question := range questions {
		wait.Add(1)
		slots <- struct{}{}
		go func() {
			defer wait.Done()
			defer func() { <-slots }()
			verdict := VerdictUnknown
			decision, err := CanI(ctx, authz, Request{Verb: question.verb, Kind: question.kind.Name})
			if err == nil {
				verdict = VerdictDenied
				if decision.Allowed {
					verdict = VerdictAllowed
				}
			}
			lock.Lock()
			advice.Kinds[question.kind.Name][question.verb] = verdict
			lock.Unlock()
		}()
	}
	wait.Wait()
	return advice, nil
}

// verdictFromRules reads one namespaced resource and verb from a rule set. Rows for
// subresources are never a grant of the base resource. A grant limited to named
// objects says nothing about a kind-level control, so it is unknown.
func verdictFromRules(set RuleSet, resource, verb string) Verdict {
	namedOnly := false
	for _, row := range set.Rows {
		if row.Resource != resource && row.Resource != "*" {
			continue
		}
		granted := false
		for _, candidate := range row.Verbs {
			if candidate == verb || candidate == "*" {
				granted = true
				break
			}
		}
		if !granted {
			continue
		}
		if len(row.ResourceNames) == 0 {
			return VerdictAllowed
		}
		namedOnly = true
	}
	if namedOnly || set.Incomplete || set.EvaluationError != "" {
		return VerdictUnknown
	}
	return VerdictDenied
}
