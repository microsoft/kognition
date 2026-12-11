// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/observability"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
	"github.com/kognition-ai/kognition/internal/store"
)

const (
	delegatedUsername = "system:serviceaccount:kognition-system:kognition-action-server"
	delegatedAudience = "kognition-action-server.kognition-system"
)

func delegatedTestConfig() DelegatedApprovalConfig {
	return DelegatedApprovalConfig{Username: delegatedUsername, Audience: delegatedAudience}
}

// actionServerReview is what the API server answers for the action server's projected token: it
// is bound to a pod, and it was minted for the server's own audience.
func actionServerReview() *authenticationv1.TokenReview {
	return &authenticationv1.TokenReview{Status: authenticationv1.TokenReviewStatus{
		Authenticated: true,
		Audiences:     []string{delegatedAudience},
		User: authenticationv1.UserInfo{Username: delegatedUsername, UID: "sa-uid", Extra: map[string]authenticationv1.ExtraValue{
			"authentication.kubernetes.io/pod-name": {"action-server-0"},
			"authentication.kubernetes.io/pod-uid":  {"pod-uid"},
		}},
	}}
}

func attestedPerson(username string) map[string]any {
	return map[string]any{
		"username": username, "uid": username + "-uid",
		"groups": []string{"approvers", "system:authenticated"},
		"extra":  map[string][]string{"scopes": {"read", "write"}},
	}
}

func delegatedDecisionBody(identity any, invocationID string, version int64) map[string]any {
	name := runtimeapproval.CanonicalName("team-a", invocationID)
	return map[string]any{
		"identity": identity, "namespace": "team-a", "name": name, "invocationID": invocationID,
		"decision": "approve", "expectedResourceVersion": version,
	}
}

func delegatedReconcileBody(identity any, invocationID string, version int64) map[string]any {
	return map[string]any{
		"identity": identity, "namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", invocationID), "invocationID": invocationID,
		"disposition": runtimeapproval.ExecutionDispositionReconciledCompleted, "evidenceRef": "ticket://incident-42", "expectedResourceVersion": version,
	}
}

func serveDelegated(t *testing.T, handler http.Handler, path, query, authorization string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var payload []byte
	switch value := body.(type) {
	case []byte:
		payload = value
	default:
		var err error
		if payload, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	target := path
	if query != "" {
		target += "?" + query
	}
	request := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(payload))
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

type delegatedFixture struct {
	tokens    *recordingTokenReviewer
	access    *recordingSubjectAccessReviewer
	decisions *recordingRuntimeApprovalDecisionStore
	reconcile *recordingRuntimeApprovalReconciliationStore
	decision  http.Handler
	reconcil  http.Handler
}

func newDelegatedFixture(forbidden ...string) *delegatedFixture {
	f := &delegatedFixture{
		tokens: &recordingTokenReviewer{response: actionServerReview(), withoutAudience: func() (*authenticationv1.TokenReview, error) {
			return &authenticationv1.TokenReview{}, nil // the token is not valid for the API server's own audiences
		}},
		access: &recordingSubjectAccessReviewer{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}},
		decisions: &recordingRuntimeApprovalDecisionStore{result: api.RuntimeApproval{
			Status: api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionApproved},
		}},
		reconcile: &recordingRuntimeApprovalReconciliationStore{},
	}
	f.decision = NewDelegatedRuntimeApprovalDecisionHandler(delegatedTestConfig(), f.tokens, f.access, f.decisions, forbidden...)
	f.reconcil = NewDelegatedRuntimeApprovalReconciliationHandler(delegatedTestConfig(), f.tokens, f.access, f.reconcile, forbidden...)
	return f
}

const actionServerBearer = "Bearer projected-token"

// The server's audience is dedicated only if the API server does not accept the same token for its
// own audiences, and the webhook cannot know those: they are whatever the cluster configured, and
// can be an ordinary name. So it asks. A token that also authenticates for the API server is the
// account's ordinary API credential, which anyone who can read the pod's mounted token holds, and
// it is refused. The check is made only after the cheaper ones pass.
func TestDelegatedEndpointsRefuseACredentialThatAlsoAuthenticatesToTheAPIServer(t *testing.T) {
	apiToo := func() (*authenticationv1.TokenReview, error) {
		review := actionServerReview()
		review.Status.Audiences = []string{"kognition.dev/envtest-api"}
		return review, nil
	}
	for name, test := range map[string]struct {
		answer func() (*authenticationv1.TokenReview, error)
		want   int
	}{
		"it also authenticates for the API server": {apiToo, http.StatusUnauthorized},
		"the check cannot be made":                 {func() (*authenticationv1.TokenReview, error) { return nil, errors.New("down") }, http.StatusServiceUnavailable},
		"the API server gives no answer":           {func() (*authenticationv1.TokenReview, error) { return nil, nil }, http.StatusServiceUnavailable},
		"it does not authenticate for the API server": {func() (*authenticationv1.TokenReview, error) {
			return &authenticationv1.TokenReview{Status: authenticationv1.TokenReviewStatus{Error: "token audiences do not match"}}, nil
		}, http.StatusOK},
	} {
		f := newDelegatedFixture()
		f.tokens.withoutAudience = test.answer
		decision := serveDelegated(t, f.decision, DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, delegatedDecisionBody(attestedPerson("alice"), "inv-1", 7))
		reconcile := serveDelegated(t, f.reconcil, DelegatedRuntimeApprovalReconciliationPath, "", actionServerBearer, delegatedReconcileBody(attestedPerson("olga"), "inv-1", 7))
		if decision.Code != test.want || reconcile.Code != test.want {
			t.Errorf("%s: decision = %d, reconciliation = %d, want %d", name, decision.Code, reconcile.Code, test.want)
		}
		if test.want != http.StatusOK && (f.access.calls != 0 || f.decisions.calls != 0 || f.reconcile.calls != 0) {
			t.Errorf("%s: a refused credential reached the review (%d) or a store (%d, %d)", name, f.access.calls, f.decisions.calls, f.reconcile.calls)
		}
		if f.tokens.withoutAudienceCalls != 2 {
			t.Errorf("%s: the API-audience check was made %d times for two calls", name, f.tokens.withoutAudienceCalls)
		}
	}

	// It is not made for a caller the cheaper checks already refused.
	f := newDelegatedFixture()
	review := actionServerReview()
	review.Status.User.Username = "system:serviceaccount:kognition-system:kognition-controller"
	f.tokens.response = review
	serveDelegated(t, f.decision, DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, delegatedDecisionBody(attestedPerson("alice"), "inv-1", 7))
	if f.tokens.withoutAudienceCalls != 0 {
		t.Errorf("the API-audience check was made for a caller that was already refused")
	}
}

// The action server proves who it is with a projected token that has an audience of its own,
// checked by TokenReview for that audience. A token for the default audience (which anyone who can
// mint tokens for the account in the namespace can get) is not accepted, and neither is a token
// for any other account, so the endpoint is open only to the one pod identity.
func TestDelegatedDecisionAuthenticatesOnlyTheActionServerWithItsOwnAudience(t *testing.T) {
	f := newDelegatedFixture()
	response := serveDelegated(t, f.decision, DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, delegatedDecisionBody(attestedPerson("alice"), "inv-1", 7))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	if f.tokens.token != "projected-token" || len(f.tokens.audiences) != 1 || f.tokens.audiences[0] != delegatedAudience {
		t.Fatalf("TokenReview was asked %q for audiences %v; it must be asked for exactly %q", f.tokens.token, f.tokens.audiences, delegatedAudience)
	}

	withExtra := func(mutate func(*authenticationv1.TokenReviewStatus)) *authenticationv1.TokenReview {
		review := actionServerReview()
		mutate(&review.Status)
		return review
	}
	for name, test := range map[string]struct {
		authorization string
		review        *authenticationv1.TokenReview
		err           error
		want          int
	}{
		"no credential":            {"", actionServerReview(), nil, http.StatusUnauthorized},
		"not a bearer credential":  {"Basic abc", actionServerReview(), nil, http.StatusUnauthorized},
		"token review unavailable": {actionServerBearer, nil, errors.New("down"), http.StatusServiceUnavailable},
		"an empty answer":          {actionServerBearer, nil, nil, http.StatusUnauthorized},
		"not authenticated (a default-audience token is refused by the API server)": {actionServerBearer, &authenticationv1.TokenReview{}, nil, http.StatusUnauthorized},
		"authenticated but no audience reported":                                    {actionServerBearer, withExtra(func(s *authenticationv1.TokenReviewStatus) { s.Audiences = nil }), nil, http.StatusUnauthorized},
		"authenticated for another audience":                                        {actionServerBearer, withExtra(func(s *authenticationv1.TokenReviewStatus) { s.Audiences = []string{"https://kubernetes.default.svc"} }), nil, http.StatusUnauthorized},
		"another service account": {actionServerBearer, withExtra(func(s *authenticationv1.TokenReviewStatus) {
			s.User.Username = "system:serviceaccount:kognition-system:kognition-controller"
		}), nil, http.StatusForbidden},
		"a person": {actionServerBearer, withExtra(func(s *authenticationv1.TokenReviewStatus) { s.User.Username = "alice" }), nil, http.StatusForbidden},
		"the same name in another namespace": {actionServerBearer, withExtra(func(s *authenticationv1.TokenReviewStatus) {
			s.User.Username = "system:serviceaccount:other:kognition-action-server"
		}), nil, http.StatusForbidden},
		"not bound to a pod": {actionServerBearer, withExtra(func(s *authenticationv1.TokenReviewStatus) { s.User.Extra = nil }), nil, http.StatusUnauthorized},
		"bound to a pod name only": {actionServerBearer, withExtra(func(s *authenticationv1.TokenReviewStatus) {
			delete(s.User.Extra, "authentication.kubernetes.io/pod-uid")
		}), nil, http.StatusUnauthorized},
		"an empty pod binding": {actionServerBearer, withExtra(func(s *authenticationv1.TokenReviewStatus) {
			s.User.Extra["authentication.kubernetes.io/pod-name"] = authenticationv1.ExtraValue{""}
		}), nil, http.StatusUnauthorized},
	} {
		f := newDelegatedFixture()
		f.tokens.response, f.tokens.err = test.review, test.err
		response := serveDelegated(t, f.decision, DelegatedRuntimeApprovalDecisionPath, "", test.authorization, delegatedDecisionBody(attestedPerson("alice"), "inv-1", 7))
		if response.Code != test.want {
			t.Errorf("%s: status = %d, want %d: %s", name, response.Code, test.want, response.Body.String())
		}
		if f.access.calls != 0 || f.decisions.calls != 0 {
			t.Errorf("%s: a refused caller reached the review (%d) or the store (%d)", name, f.access.calls, f.decisions.calls)
		}
	}
}

// The identity the server attests is what the cluster is asked about, whole, and is what the
// decision is recorded for, under the issuer the independence rule compares.
func TestDelegatedDecisionReviewsAndRecordsTheAttestedPerson(t *testing.T) {
	f := newDelegatedFixture()
	response := serveDelegated(t, f.decision, DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, delegatedDecisionBody(attestedPerson("alice"), "inv-1", 7))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	spec := f.access.spec
	if spec.User != "alice" || spec.UID != "alice-uid" || !equalStrings(spec.Groups, []string{"approvers", "system:authenticated"}) ||
		len(spec.Extra["scopes"]) != 2 || spec.Extra["scopes"][0] != "read" {
		t.Fatalf("the review must be about the person the server attested, with UID, groups and extra: %+v", spec)
	}
	name := runtimeapproval.CanonicalName("team-a", "inv-1")
	want := authorizationv1.ResourceAttributes{Namespace: "team-a", Verb: "approve", Group: "kognition.dev", Resource: "runtimeapprovals", Subresource: "decision", Name: name}
	if spec.ResourceAttributes == nil || *spec.ResourceAttributes != want {
		t.Fatalf("attributes = %+v, want %+v", spec.ResourceAttributes, want)
	}
	got := f.decisions.decision
	if got.Issuer != KubernetesTokenReviewIssuer || got.Subject != "alice" || got.Decision != api.RuntimeApprovalDecisionApproved || got.ExpectedResourceVersion != 7 {
		t.Fatalf("decision = %+v: it must be recorded for the person, under the token-review issuer", got)
	}
	if f.decisions.workspace != "team-a" || f.decisions.invocationID != "inv-1" {
		t.Fatalf("target = %s/%s", f.decisions.workspace, f.decisions.invocationID)
	}
}

// A request that is not well formed is refused before the credential is even looked at, as the
// bearer endpoint does, and nothing the caller sends can ask the platform to do a dry run.
func TestDelegatedEndpointsRefuseMalformedRequestsBeforeTheCredential(t *testing.T) {
	long := strings.Repeat("a", 600)
	person := func(mutate func(map[string]any)) map[string]any {
		identity := attestedPerson("alice")
		mutate(identity)
		return identity
	}
	manyGroups := make([]string, 300)
	for i := range manyGroups {
		manyGroups[i] = "g"
	}
	manyKeys := map[string][]string{}
	for i := 0; i < 70; i++ {
		manyKeys[strings.Repeat("k", i+1)] = []string{"v"}
	}
	manyValues := make([]string, 70)
	for i := range manyValues {
		manyValues[i] = "v"
	}
	body := func(identity any) map[string]any { return delegatedDecisionBody(identity, "inv-1", 7) }
	cases := map[string]struct {
		query string
		body  any
	}{
		"not JSON":         {"", []byte(`{`)},
		"an unknown field": {"", func() map[string]any { b := body(attestedPerson("alice")); b["dryRun"] = true; return b }()},
		"a duplicate key":  {"", []byte(`{"namespace":"team-a","namespace":"team-b"}`)},
		"a body over the limit": {"", func() []byte {
			valid, _ := json.Marshal(body(attestedPerson("alice")))
			return append(valid, bytes.Repeat([]byte(" "), 70<<10)...)
		}()},
		"no identity":                   {"", func() map[string]any { b := body(nil); delete(b, "identity"); return b }()},
		"no username":                   {"", body(person(func(i map[string]any) { i["username"] = "" }))},
		"the anonymous user":            {"", body(person(func(i map[string]any) { i["username"] = "system:anonymous" }))},
		"the unauthenticated user":      {"", body(person(func(i map[string]any) { i["username"] = "system:unauthenticated" }))},
		"a padded username":             {"", body(person(func(i map[string]any) { i["username"] = " alice" }))},
		"a long username":               {"", body(person(func(i map[string]any) { i["username"] = long }))},
		"a long uid":                    {"", body(person(func(i map[string]any) { i["uid"] = long }))},
		"too many groups":               {"", body(person(func(i map[string]any) { i["groups"] = manyGroups }))},
		"an empty group":                {"", body(person(func(i map[string]any) { i["groups"] = []string{""} }))},
		"a long group":                  {"", body(person(func(i map[string]any) { i["groups"] = []string{long} }))},
		"too many extra keys":           {"", body(person(func(i map[string]any) { i["extra"] = manyKeys }))},
		"too many extra values":         {"", body(person(func(i map[string]any) { i["extra"] = map[string][]string{"k": manyValues} }))},
		"a long extra value":            {"", body(person(func(i map[string]any) { i["extra"] = map[string][]string{"k": {strings.Repeat("v", 2000)}} }))},
		"an empty extra key":            {"", body(person(func(i map[string]any) { i["extra"] = map[string][]string{"": {"v"}} }))},
		"a bad target":                  {"", func() map[string]any { b := body(attestedPerson("alice")); b["name"] = "other"; return b }()},
		"a system username":             {"", body(person(func(i map[string]any) { i["username"] = "system:kube-aggregator" }))},
		"a service account":             {"", body(person(func(i map[string]any) { i["username"] = "system:serviceaccount:kognition-system:kognition-controller" }))},
		"the superuser group":           {"", body(person(func(i map[string]any) { i["groups"] = []string{"approvers", "system:masters"} }))},
		"a zero-width username":         {"", body(person(func(i map[string]any) { i["username"] = "ali\u200bce" }))},
		"a bidi override":               {"", body(person(func(i map[string]any) { i["username"] = "alice\u202e" }))},
		"a control character":           {"", body(person(func(i map[string]any) { i["groups"] = []string{"app\x07rovers"} }))},
		"a non-breaking space":          {"", body(person(func(i map[string]any) { i["groups"] = []string{"approvers\u00a0x"} }))},
		"a server-side dry run":         {"dryRun=All", body(attestedPerson("alice"))},
		"a malformed dry run":           {"dryRun=All%ZZ", body(attestedPerson("alice"))},
		"a semicolon-separated dry run": {"dryRun=All;ignored=x", body(attestedPerson("alice"))},
		"a malformed query":             {"%ZZ=1", body(attestedPerson("alice"))},
		"a malformed key":               {"dry%ZZRun=All", body(attestedPerson("alice"))},
		"a dry run, lower case":         {"dryrun=All", body(attestedPerson("alice"))},
		"an empty dry run":              {"dryRun=", body(attestedPerson("alice"))},
	}
	for name, test := range cases {
		f := newDelegatedFixture()
		response := serveDelegated(t, f.decision, DelegatedRuntimeApprovalDecisionPath, test.query, actionServerBearer, test.body)
		if response.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400: %s", name, response.Code, response.Body.String())
		}
		if f.tokens.calls != 0 || f.access.calls != 0 || f.decisions.calls != 0 {
			t.Errorf("%s: a malformed request reached TokenReview (%d), the review (%d) or the store (%d)", name, f.tokens.calls, f.access.calls, f.decisions.calls)
		}
	}
	for name, query := range map[string]string{
		"a server-side dry run": "dryRun=All", "an empty dry run": "dryRun=", "a malformed dry run": "dryRun=All%ZZ",
		"a semicolon-separated dry run": "dryRun=All;ignored=x", "a malformed query": "%ZZ=1", "a malformed key": "dry%ZZRun=All",
	} {
		f := newDelegatedFixture()
		response := serveDelegated(t, f.reconcil, DelegatedRuntimeApprovalReconciliationPath, query, actionServerBearer, delegatedReconcileBody(attestedPerson("olga"), "inv-1", 7))
		if response.Code != http.StatusBadRequest || f.reconcile.calls != 0 || f.tokens.calls != 0 {
			t.Errorf("reconciliation with %s: status = %d, store calls = %d, TokenReview calls = %d", name, response.Code, f.reconcile.calls, f.tokens.calls)
		}
	}
}

// A relayed identity is the action server's word, so a person the cluster would let do anything at
// all is not accepted through it: a cluster-admin, or a group an identity provider maps onto it,
// is exactly what a compromised server would claim to be. The webhook asks the cluster whether the
// attested person could do any verb on any resource in any group, cluster-wide, before it asks
// whether they may decide this approval, and refuses if so, with nothing written. A cluster
// administrator uses the bearer-token endpoint, where the API server authenticated them. If the
// question cannot be answered, nothing is allowed.
func TestDelegatedEndpointsRefuseAnAttestedIdentityTheClusterWouldLetDoAnything(t *testing.T) {
	for name, test := range map[string]struct {
		admin   bool
		wideErr error
		want    int
	}{
		"a cluster administrator":    {admin: true, want: http.StatusForbidden},
		"the wildcard review failed": {wideErr: errors.New("down"), want: http.StatusServiceUnavailable},
		"an ordinary approver":       {want: http.StatusOK},
	} {
		f := newDelegatedFixture()
		f.access.admin, f.access.wideErr = test.admin, test.wideErr
		if response := serveDelegated(t, f.decision, DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, delegatedDecisionBody(attestedPerson("alice"), "inv-1", 7)); response.Code != test.want {
			t.Errorf("decision, %s: status = %d, want %d", name, response.Code, test.want)
		}
		if response := serveDelegated(t, f.reconcil, DelegatedRuntimeApprovalReconciliationPath, "", actionServerBearer, delegatedReconcileBody(attestedPerson("olga"), "inv-1", 7)); response.Code != test.want {
			t.Errorf("reconciliation, %s: status = %d, want %d", name, response.Code, test.want)
		}
		wantWrites := 0
		if test.want == http.StatusOK {
			wantWrites = 1
		}
		if f.decisions.calls != wantWrites || f.reconcile.calls != wantWrites {
			t.Errorf("%s: decisions written %d, reconciliations %d, want %d of each", name, f.decisions.calls, f.reconcile.calls, wantWrites)
		}
		// The wildcard question comes first, is about the attested person, and is asked once per call;
		// the real question is asked only if the wildcard one allowed the call to go on.
		if f.access.wideCalls != 2 || (f.access.realReviews != 2*wantWrites) {
			t.Errorf("%s: wildcard reviews %d, real reviews %d", name, f.access.wideCalls, f.access.realReviews)
		}
		if spec := f.access.wideSpec; spec.User != "olga" || spec.UID != "olga-uid" || !equalStrings(spec.Groups, []string{"approvers", "system:authenticated"}) ||
			len(spec.Extra["scopes"]) != 2 || spec.ResourceAttributes == nil || spec.ResourceAttributes.Namespace != "" || spec.ResourceAttributes.Name != "" {
			t.Errorf("%s: the wildcard review was %+v: it must be about the attested person, with groups and extra, and cluster-wide", name, spec)
		}
	}

	// The bearer-token endpoint never asks it: there the API server authenticated the person, so a
	// cluster administrator can decide with their own credential.
	reviews := &recordingSubjectAccessReviewer{admin: true, response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}}
	decisions := &recordingRuntimeApprovalDecisionStore{result: api.RuntimeApproval{Status: api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionApproved}}}
	handler := NewRuntimeApprovalDecisionHandler(&recordingTokenReviewer{response: authenticatedTokenReview()}, reviews, decisions)
	response := serveRuntimeApprovalDecision(t, handler, "token", map[string]any{
		"namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", "inv-1"), "invocationID": "inv-1", "decision": "approve", "expectedResourceVersion": 7,
	})
	if response.Code != http.StatusOK || reviews.wideCalls != 0 || decisions.calls != 1 {
		t.Fatalf("the bearer-token endpoint: status %d, wildcard reviews %d, decisions %d: a cluster administrator must be able to decide there", response.Code, reviews.wideCalls, decisions.calls)
	}
}

// The attested identity is checked for what renders as nothing as well as for what is not printable:
// an invisible character in a name or a group would let it look like another while comparing
// differently.
func TestDelegatedEndpointsRefuseInvisibleCharactersInTheAttestedIdentity(t *testing.T) {
	for name, mutate := range map[string]func(map[string]any){
		"a combining grapheme joiner in the username": func(i map[string]any) { i["username"] = "al\u034Fice" },
		"a variation selector in the username":        func(i map[string]any) { i["username"] = "alice\uFE0F" },
		"the Hangul filler in the username":           func(i map[string]any) { i["username"] = "alice\u3164" },
		"the braille blank in the username":           func(i map[string]any) { i["username"] = "alice\u2800" },
		"an invisible character in a group":           func(i map[string]any) { i["groups"] = []string{"approvers\u034F"} },
		"an invisible character in the UID":           func(i map[string]any) { i["uid"] = "u\u2800" },
	} {
		f := newDelegatedFixture()
		identity := attestedPerson("alice")
		mutate(identity)
		response := serveDelegated(t, f.decision, DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, delegatedDecisionBody(identity, "inv-1", 7))
		if response.Code != http.StatusBadRequest || f.tokens.calls != 0 || f.access.calls != 0 || f.decisions.calls != 0 {
			t.Errorf("%s: status %d, TokenReview %d, reviews %d, decisions %d: want 400 and nothing reached", name, response.Code, f.tokens.calls, f.access.calls, f.decisions.calls)
		}
	}
}

// The server's own account can never be the decider, whatever it attests, and neither can the
// platform accounts the direct endpoint already refuses. Two layers refuse them: a `system:`
// username is not an acceptable person at all (400), and the forbidden-subject list (403) holds
// even for a name that got past that. Either way nothing is reviewed or written.
func TestDelegatedEndpointsNeverLetThePlatformDecideOrReconcile(t *testing.T) {
	controller := "system:serviceaccount:kognition-system:kognition-controller"
	refused := func(code int) bool { return code == http.StatusBadRequest || code == http.StatusForbidden }
	for _, who := range []string{delegatedUsername, controller} {
		f := newDelegatedFixture(controller)
		if response := serveDelegated(t, f.decision, DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, delegatedDecisionBody(attestedPerson(who), "inv-1", 7)); !refused(response.Code) {
			t.Errorf("decision as %s: status = %d, want a refusal", who, response.Code)
		}
		if response := serveDelegated(t, f.reconcil, DelegatedRuntimeApprovalReconciliationPath, "", actionServerBearer, delegatedReconcileBody(attestedPerson(who), "inv-1", 7)); !refused(response.Code) {
			t.Errorf("reconciliation as %s: status = %d, want a refusal", who, response.Code)
		}
		if f.access.calls != 0 || f.decisions.calls != 0 || f.reconcile.calls != 0 {
			t.Errorf("%s: reached the review (%d) or a store (%d, %d)", who, f.access.calls, f.decisions.calls, f.reconcile.calls)
		}
	}
	// A person whose name is not a system name but is on the forbidden list is refused by the list.
	f := newDelegatedFixture("carol-the-writer")
	if response := serveDelegated(t, f.decision, DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, delegatedDecisionBody(attestedPerson("carol-the-writer"), "inv-1", 7)); response.Code != http.StatusForbidden || f.access.calls != 0 {
		t.Errorf("a forbidden subject: status = %d, reviews = %d, want 403 and none", response.Code, f.access.calls)
	}
}

func TestDelegatedEndpointsFailClosedWhenTheClusterDoesNotAllowThePerson(t *testing.T) {
	for name, test := range map[string]struct {
		response *authorizationv1.SubjectAccessReview
		err      error
		want     int
	}{
		"denied":                   {&authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Denied: true}}, nil, http.StatusForbidden},
		"not allowed":              {&authorizationv1.SubjectAccessReview{}, nil, http.StatusForbidden},
		"denied overrides allowed": {&authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true, Denied: true}}, nil, http.StatusForbidden},
		"the review failed":        {nil, errors.New("down"), http.StatusServiceUnavailable},
		"an evaluation error":      {&authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true, EvaluationError: "x"}}, nil, http.StatusServiceUnavailable},
	} {
		f := newDelegatedFixture()
		f.access.response, f.access.err = test.response, test.err
		if response := serveDelegated(t, f.decision, DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, delegatedDecisionBody(attestedPerson("alice"), "inv-1", 7)); response.Code != test.want {
			t.Errorf("decision, %s: status = %d, want %d", name, response.Code, test.want)
		}
		if response := serveDelegated(t, f.reconcil, DelegatedRuntimeApprovalReconciliationPath, "", actionServerBearer, delegatedReconcileBody(attestedPerson("olga"), "inv-1", 7)); response.Code != test.want {
			t.Errorf("reconciliation, %s: status = %d, want %d", name, response.Code, test.want)
		}
		if f.decisions.calls != 0 || f.reconcile.calls != 0 {
			t.Errorf("%s: a refused person reached a store", name)
		}
	}
}

// The person is reviewed for the same verbs and subresources as on the direct endpoint, and the
// reconciliation is recorded for the person under the same issuer.
func TestDelegatedReconciliationReviewsAndRecordsTheAttestedPerson(t *testing.T) {
	f := newDelegatedFixture()
	response := serveDelegated(t, f.reconcil, DelegatedRuntimeApprovalReconciliationPath, "", actionServerBearer, delegatedReconcileBody(attestedPerson("olga"), "inv-1", 7))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	want := authorizationv1.ResourceAttributes{Namespace: "team-a", Verb: "reconcile", Group: "kognition.dev", Resource: "runtimeapprovals", Subresource: "reconcile", Name: runtimeapproval.CanonicalName("team-a", "inv-1")}
	if f.access.spec.User != "olga" || f.access.spec.UID != "olga-uid" || f.access.spec.ResourceAttributes == nil || *f.access.spec.ResourceAttributes != want {
		t.Fatalf("review = %+v, want olga for %+v", f.access.spec, want)
	}
	if f.tokens.audiences[0] != delegatedAudience {
		t.Fatalf("audiences = %v", f.tokens.audiences)
	}
	r := f.reconcile
	if r.subject != "olga" || r.issuer != KubernetesTokenReviewIssuer || r.expectedResourceVersion != 7 || r.evidenceRef != "ticket://incident-42" || r.workspace != "team-a" || r.invocationID != "inv-1" {
		t.Fatalf("recorded %+v", r)
	}
	// A reconciliation is authenticated like a decision: nothing is reviewed for a stranger.
	g := newDelegatedFixture()
	g.tokens.response = &authenticationv1.TokenReview{}
	if response := serveDelegated(t, g.reconcil, DelegatedRuntimeApprovalReconciliationPath, "", actionServerBearer, delegatedReconcileBody(attestedPerson("olga"), "inv-1", 7)); response.Code != http.StatusUnauthorized || g.access.calls != 0 || g.reconcile.calls != 0 {
		t.Fatalf("an unauthenticated reconciliation: status %d, review %d, store %d", response.Code, g.access.calls, g.reconcile.calls)
	}
}

// An approval that is already decided gets the same answer through both channels: a second
// person is told 409, and the person who decided may repeat.
func TestDelegatedDecisionAnswersAnAlreadyDecidedApprovalLikeTheDirectEndpoint(t *testing.T) {
	decidedBy := func(subject string) api.RuntimeApproval {
		return api.RuntimeApproval{Status: api.RuntimeApprovalStatus{
			DecisionState: api.RuntimeApprovalDecisionApproved, DecidedByIssuer: KubernetesTokenReviewIssuer, DecidedBySubject: subject,
		}}
	}
	for _, test := range []struct {
		name    string
		decider string
		version int64
		want    int
	}{
		{"a second person", "dave", 7, http.StatusConflict},
		{"a second person with a stale version", "dave", 1, http.StatusConflict},
		{"the same person repeating", "alice", 7, http.StatusOK},
	} {
		f := newDelegatedFixture()
		f.decisions.result, f.decisions.notApplied = decidedBy(test.decider), true
		delegated := serveDelegated(t, f.decision, DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, delegatedDecisionBody(attestedPerson("alice"), "inv-1", test.version))

		direct := NewRuntimeApprovalDecisionHandler(
			&recordingTokenReviewer{response: authenticatedTokenReview()}, f.access, f.decisions)
		directResponse := serveRuntimeApprovalDecision(t, direct, "token-a", map[string]any{
			"namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", "inv-1"), "invocationID": "inv-1", "decision": "approve", "expectedResourceVersion": test.version,
		})
		if delegated.Code != test.want || directResponse.Code != test.want {
			t.Errorf("%s: delegated = %d, direct = %d, want %d", test.name, delegated.Code, directResponse.Code, test.want)
		}
		if test.want == http.StatusConflict && strings.Contains(delegated.Body.String(), "dave") {
			t.Errorf("%s: a conflict must not say who decided: %s", test.name, delegated.Body.String())
		}
	}
}

// selfDecidingStore applies the real independence rule, so the test shows the rule holds on the
// delegated channel the same way as on the direct one.
type selfDecidingStore struct{ approval api.RuntimeApproval }

func (s *selfDecidingStore) DecideRuntimeApproval(_ context.Context, _, _ string, decision store.RuntimeApprovalDecision) (api.RuntimeApproval, bool, error) {
	if runtimeapproval.IsSelfDecision(s.approval, decision.Issuer, decision.Subject) {
		return api.RuntimeApproval{}, false, store.ErrSelfApproval
	}
	return s.approval, true, nil
}

// An initiator who holds `approve` must not approve their own action through the action API.
// Initiators are recorded under the token-review issuer, so the decision is recorded under it too:
// a distinct issuer for this channel would make the comparison never match.
func TestDelegatedDecisionRefusesSelfApprovalLikeTheDirectEndpoint(t *testing.T) {
	approval := api.RuntimeApproval{Spec: api.RuntimeApprovalSpec{ExecutorAction: &api.WorkflowExecutorActionReference{
		Initiator: api.ControlPlaneRoleSubject{Method: "kubernetes", Issuer: KubernetesTokenReviewIssuer, Subject: "alice"},
	}}}
	decisions := &selfDecidingStore{approval: approval}
	access := &recordingSubjectAccessReviewer{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}}
	delegated := NewDelegatedRuntimeApprovalDecisionHandler(delegatedTestConfig(), &recordingTokenReviewer{response: actionServerReview(), withoutAudience: func() (*authenticationv1.TokenReview, error) {
		return &authenticationv1.TokenReview{}, nil
	}}, access, decisions)
	direct := func(user string) http.Handler {
		review := authenticatedTokenReview()
		review.Status.User.Username = user
		return NewRuntimeApprovalDecisionHandler(&recordingTokenReviewer{response: review}, access, decisions)
	}
	directBody := map[string]any{"namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", "inv-1"), "invocationID": "inv-1", "decision": "approve", "expectedResourceVersion": 7}

	for _, person := range []struct {
		name string
		want int
	}{{"alice", http.StatusForbidden}, {"carol", http.StatusOK}} {
		viaAction := serveDelegated(t, delegated, DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, delegatedDecisionBody(attestedPerson(person.name), "inv-1", 7))
		viaBearer := serveRuntimeApprovalDecision(t, direct(person.name), "token-a", directBody)
		if viaAction.Code != person.want || viaBearer.Code != person.want {
			t.Errorf("%s: action API = %d, direct = %d, want %d on both", person.name, viaAction.Code, viaBearer.Code, person.want)
		}
	}
}

func TestDelegatedEndpointsServeOnlyPost(t *testing.T) {
	f := newDelegatedFixture()
	for _, handler := range []http.Handler{f.decision, f.reconcil} {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodPatch} {
			request := httptest.NewRequest(method, "/x", nil)
			request.Header.Set("Authorization", actionServerBearer)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusMethodNotAllowed || response.Header().Get("Allow") != http.MethodPost {
				t.Errorf("%s: status = %d, Allow = %q", method, response.Code, response.Header().Get("Allow"))
			}
		}
	}
	if f.tokens.calls != 0 {
		t.Fatal("a refused method reached TokenReview")
	}
}

// The endpoint is registered only when both the account and the audience are configured, and
// both must be well formed: an unset audience must not become "any audience".
type recordingRegistrar struct{ paths map[string]http.Handler }

func (r *recordingRegistrar) Register(path string, handler http.Handler) {
	if r.paths == nil {
		r.paths = map[string]http.Handler{}
	}
	r.paths[path] = handler
}

// The delegated endpoints exist only when the action server's account and audience are both
// configured; without them the webhook serves what it always has. Where they exist, the server's
// account is refused on the bearer-token endpoints too, so it cannot decide through its default
// token.
func TestDelegatedEndpointsAreRegisteredOnlyWhenConfigured(t *testing.T) {
	controller := "system:serviceaccount:kognition-system:kognition-controller"
	register := func(config DelegatedApprovalConfig) (*recordingRegistrar, *recordingRuntimeApprovalDecisionStore) {
		decisions := &recordingRuntimeApprovalDecisionStore{}
		configured := &Handler{
			runtimeApprovalDecisionStore: struct {
				*recordingRuntimeApprovalDecisionStore
				*recordingRuntimeApprovalReconciliationStore
			}{decisions, &recordingRuntimeApprovalReconciliationStore{}},
			runtimeApprovalForbidden: []string{controller},
			delegatedApprovals:       config,
			auditLog:                 observability.NewCognitiveAuditLog(&auditStore{}),
			approvalFactsReader:      &fakeCluster{},
		}
		registrar := &recordingRegistrar{}
		registerRuntimeApprovalEndpoints(registrar,
			&recordingTokenReviewer{response: actionServerReview()},
			&recordingSubjectAccessReviewer{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}},
			configured)
		return registrar, decisions
	}

	for name, config := range map[string]DelegatedApprovalConfig{
		"nothing configured": {}, "no audience": {Username: delegatedUsername}, "no account": {Audience: delegatedAudience},
		"a URL audience": {Username: delegatedUsername, Audience: "https://kubernetes.default.svc"},
	} {
		registrar, decisions := register(config)
		if len(registrar.paths) != 2 || registrar.paths[RuntimeApprovalDecisionPath] == nil || registrar.paths[RuntimeApprovalReconciliationPath] == nil {
			t.Errorf("%s: registered %v, want only the two bearer-token endpoints", name, registrar.paths)
		}
		// Naming the account is enough to refuse it as a decider on the bearer endpoints, whether or
		// not the delegated endpoints could be enabled: a half-configured deployment must not lose that.
		if config.Username != "" {
			response := serveRuntimeApprovalDecision(t, registrar.paths[RuntimeApprovalDecisionPath], "token", map[string]any{
				"namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", "inv-1"), "invocationID": "inv-1", "decision": "approve", "expectedResourceVersion": 7,
			})
			if response.Code != http.StatusForbidden || decisions.calls != 0 {
				t.Errorf("%s: the named account decided through the bearer endpoint: status %d, store calls %d", name, response.Code, decisions.calls)
			}
		}
	}

	registrar, decisions := register(delegatedTestConfig())
	for _, path := range []string{RuntimeApprovalDecisionPath, RuntimeApprovalReconciliationPath, DelegatedRuntimeApprovalDecisionPath, DelegatedRuntimeApprovalReconciliationPath} {
		if registrar.paths[path] == nil {
			t.Errorf("%s was not registered", path)
		}
	}
	// The action server's own token on the bearer endpoint is refused: it is a forbidden subject there.
	response := serveRuntimeApprovalDecision(t, registrar.paths[RuntimeApprovalDecisionPath], "token", map[string]any{
		"namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", "inv-1"), "invocationID": "inv-1", "decision": "approve", "expectedResourceVersion": 7,
	})
	if response.Code != http.StatusForbidden || decisions.calls != 0 {
		t.Fatalf("the action server decided through the bearer endpoint: status %d, store calls %d", response.Code, decisions.calls)
	}
}

func TestDelegatedApprovalConfigNeedsAnAccountAndAnAudience(t *testing.T) {
	for name, test := range map[string]struct {
		config DelegatedApprovalConfig
		valid  bool
	}{
		"both":                   {delegatedTestConfig(), true},
		"nothing configured":     {DelegatedApprovalConfig{}, false},
		"no audience":            {DelegatedApprovalConfig{Username: delegatedUsername}, false},
		"no account":             {DelegatedApprovalConfig{Audience: delegatedAudience}, false},
		"a person as the server": {DelegatedApprovalConfig{Username: "alice", Audience: delegatedAudience}, false},
		"a padded audience":      {DelegatedApprovalConfig{Username: delegatedUsername, Audience: " " + delegatedAudience}, false},
		"a URL audience (the API server's default is one)": {DelegatedApprovalConfig{Username: delegatedUsername, Audience: "https://kubernetes.default.svc"}, false},
		"an audience with space":                           {DelegatedApprovalConfig{Username: delegatedUsername, Audience: "a b"}, false},
	} {
		if got := test.config.Valid(); got != test.valid {
			t.Errorf("%s: Valid() = %v, want %v", name, got, test.valid)
		}
	}
}
