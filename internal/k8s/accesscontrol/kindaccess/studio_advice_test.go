// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package kindaccess

import (
	"testing"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
	"github.com/kognition-ai/kognition/internal/accesscheck"
)

// Studio disables a control when the advice says the caller is denied. That is only
// safe if the advice agrees with the cluster's own authorizer for every shipped
// role, both credential types and every kind and verb Studio gates: a wrong
// "denied" would hide a control the caller may use, and a wrong "allowed" would
// invite a request the server refuses. The shipped roles have no name restrictions
// and no external authorizer, so every verdict must be definite.
func TestStudioAdviceAgreesWithTheClusterForBothCredentialTypes(t *testing.T) {
	withRoles(t)
	for _, role := range s.catalog.Roles {
		for _, cred := range credentials {
			role, p := role, s.byRole[role.Name][cred]
			t.Run(role.Name+"/"+string(cred), func(t *testing.T) {
				t.Parallel()
				ctx := testContext(t)
				for _, namespace := range []string{nsA, nsB} {
					advice, err := accesscheck.Advise(ctx, p.kube.AuthorizationV1(), namespace)
					if err != nil {
						t.Fatal(err)
					}
					if advice.Incomplete {
						t.Errorf("the advice for %s is incomplete on a cluster with only RBAC", namespace)
					}
					for _, crd := range s.crds {
						reviewNamespace := ""
						if crd.Scope == accesscatalog.ScopeNamespaced {
							reviewNamespace = namespace
						}
						for _, verb := range accesscheck.AdviceVerbs {
							verdict := advice.Kinds[crd.Kind][verb]
							if verdict != accesscheck.VerdictAllowed && verdict != accesscheck.VerdictDenied {
								t.Errorf("%s %s in %s: verdict %q is not definite", verb, crd.Kind, namespace, verdict)
								continue
							}
							truth, err := p.can(ctx, attributes(crd, reviewNamespace, "", verb))
							if err != nil {
								t.Fatal(err)
							}
							if got := verdict == accesscheck.VerdictAllowed; got != truth {
								t.Errorf("%s %s in %s: advice says %s, an independent review says allowed=%v", verb, crd.Kind, namespace, verdict, truth)
							}
							if want := expected(role, crd, namespace, "", verb); (verdict == accesscheck.VerdictAllowed) != want {
								t.Errorf("%s %s in %s: advice says %s, the catalog says allowed=%v", verb, crd.Kind, namespace, verdict, want)
							}
						}
					}
				}
			})
		}
	}
}
