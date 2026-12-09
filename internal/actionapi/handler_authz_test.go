// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericrequest "k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

// recordingAuthorizer answers from decide and records every question it was asked.
type recordingAuthorizer struct {
	mu     sync.Mutex
	asked  []authorizer.Attributes
	decide func(authorizer.Attributes) (authorizer.Decision, error)
}

func (r *recordingAuthorizer) Authorize(_ context.Context, attrs authorizer.Attributes) (authorizer.Decision, string, error) {
	r.mu.Lock()
	r.asked = append(r.asked, attrs)
	r.mu.Unlock()
	decision, err := r.decide(attrs)
	return decision, "", err
}

func (r *recordingAuthorizer) questions() []authorizer.Attributes {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]authorizer.Attributes(nil), r.asked...)
}

func allowing() *recordingAuthorizer {
	return &recordingAuthorizer{decide: func(authorizer.Attributes) (authorizer.Decision, error) { return authorizer.DecisionAllow, nil }}
}

func denying() *recordingAuthorizer {
	return &recordingAuthorizer{decide: func(authorizer.Attributes) (authorizer.Decision, error) { return authorizer.DecisionNoOpinion, nil }}
}

func failing() *recordingAuthorizer {
	return &recordingAuthorizer{decide: func(authorizer.Attributes) (authorizer.Decision, error) {
		return authorizer.DecisionNoOpinion, errors.New("the API server said: connection refused to 10.0.0.1")
	}}
}

const invocationsPath = groupVersionPath + "/namespaces/team-a/agentinvocations"

// Every authenticated request is authorized, as the caller the aggregator forwarded, for exactly
// what it asked for: the verb the request means, the namespace, the resource in the action group
// and the name.
func TestHandlerAuthorizesEachRequestAsTheForwardedCaller(t *testing.T) {
	authz := allowing()
	f := newServerFixtureWith(t, nil, authz)

	for _, tc := range []struct {
		method, path string
		verb         string
		namespace    string
		resource     string
		name         string
		nonResource  bool
	}{
		{http.MethodPost, invocationsPath, "create", "team-a", "agentinvocations", "", false},
		{http.MethodGet, invocationsPath + "/run-1", "get", "team-a", "agentinvocations", "run-1", false},
		{http.MethodPost, groupVersionPath + "/namespaces/team-b/runtimeapprovaldecisions", "create", "team-b", "runtimeapprovaldecisions", "", false},
		{http.MethodPost, groupVersionPath + "/namespaces/team-a/runtimeapprovalreconciliations", "create", "team-a", "runtimeapprovalreconciliations", "", false},
		{http.MethodGet, groupVersionPath, "get", "", "", "", true},
		{http.MethodGet, "/apis", "get", "", "", "", true},
		{http.MethodGet, "/apis/" + accesscatalog.ActionAPIGroup, "get", "", "", "", true},
	} {
		before := len(authz.questions())
		f.do(t, tc.method, tc.path, true, `{}`)
		asked := authz.questions()
		if len(asked) != before+1 {
			t.Fatalf("%s %s: authorizer asked %d times, want 1", tc.method, tc.path, len(asked)-before)
		}
		attrs := asked[before]
		if attrs.GetVerb() != tc.verb || attrs.IsResourceRequest() == tc.nonResource {
			t.Errorf("%s %s: verb = %q, resource request = %v", tc.method, tc.path, attrs.GetVerb(), attrs.IsResourceRequest())
		}
		if tc.nonResource {
			if attrs.GetPath() != strings.TrimSuffix(tc.path, "/") {
				t.Errorf("%s: path = %q", tc.path, attrs.GetPath())
			}
		} else if attrs.GetNamespace() != tc.namespace || attrs.GetAPIGroup() != accesscatalog.ActionAPIGroup || attrs.GetAPIVersion() != Version ||
			attrs.GetResource() != tc.resource || attrs.GetName() != tc.name || attrs.GetSubresource() != "" {
			t.Errorf("%s %s: attributes = ns %q group %q version %q resource %q name %q sub %q", tc.method, tc.path,
				attrs.GetNamespace(), attrs.GetAPIGroup(), attrs.GetAPIVersion(), attrs.GetResource(), attrs.GetName(), attrs.GetSubresource())
		}
		who := attrs.GetUser()
		if who == nil || who.GetName() != "alice@example.com" || who.GetUID() != "uid-1" || !contains(who.GetGroups(), "team-a") || !contains(who.GetGroups(), "system:authenticated") {
			t.Errorf("%s %s: the authorizer was asked about %+v, not the forwarded caller", tc.method, tc.path, who)
		}
		if got := who.GetExtra()["scope"]; len(got) != 1 || got[0] != "read" {
			t.Errorf("%s %s: extra = %v", tc.method, tc.path, who.GetExtra())
		}
	}
}

// A caller who may not do it gets 403, and the action never runs. The message names what was
// refused and never the internal reason.
func TestHandlerRefusesWhatTheCallerMayNotDo(t *testing.T) {
	reached := make(chan struct{}, 1)
	f := newServerFixtureWith(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached <- struct{}{} }), denying())

	for _, path := range []string{invocationsPath, invocationsPath + "/run-1", groupVersionPath, "/apis"} {
		method := http.MethodPost
		if !strings.Contains(path, "namespaces") {
			method = http.MethodGet
		}
		response, raw := f.do(t, method, path, true, `{}`)
		if response.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s: status = %d, want 403: %s", method, path, response.StatusCode, raw)
		}
		status := decodeStatus(t, raw)
		if status.Reason != metav1.StatusReasonForbidden || status.Code != http.StatusForbidden {
			t.Errorf("status = %+v", status)
		}
	}
	select {
	case <-reached:
		t.Fatal("a refused request reached the action handler")
	default:
	}
}

// If the cluster cannot say, the answer is 503, not 403 and never an allow, and the cause stays in
// the logs and the metrics.
func TestHandlerFailsClosedWhenAuthorizationIsUnavailable(t *testing.T) {
	reached := make(chan struct{}, 1)
	f := newServerFixtureWith(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached <- struct{}{} }), failing())

	response, raw := f.do(t, http.MethodPost, invocationsPath, true, `{}`)
	if response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", response.StatusCode, raw)
	}
	if status := decodeStatus(t, raw); status.Reason != metav1.StatusReasonServiceUnavailable {
		t.Errorf("status = %+v", status)
	}
	if strings.Contains(string(raw), "10.0.0.1") || strings.Contains(string(raw), "connection refused") {
		t.Errorf("the response discloses the failure: %s", raw)
	}
	select {
	case <-reached:
		t.Fatal("a request whose authorization failed reached the action handler")
	default:
	}
}

// A server built without an authorizer allows nothing.
func TestHandlerWithoutAnAuthorizerAllowsNothing(t *testing.T) {
	f := newServerFixtureWith(t, nil, nil)
	for _, path := range []string{invocationsPath, groupVersionPath} {
		method := http.MethodPost
		if path == groupVersionPath {
			method = http.MethodGet
		}
		if response, _ := f.do(t, method, path, true, `{}`); response.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s: status = %d, want 503", path, response.StatusCode)
		}
	}
}

// What the request cannot be authorized for never reaches the authorizer: a caller is told nothing
// about the cluster by a path that is not part of this API.
func TestHandlerDoesNotAuthorizeWhatIsNotItsAPI(t *testing.T) {
	authz := allowing()
	f := newServerFixtureWith(t, nil, authz)
	for _, path := range []string{
		"/nowhere", "/api/v1/namespaces", "/apis/kognition.dev/v1alpha1/namespaces/team-a/agents",
		groupVersionPath + "/namespaces/team-a/agentinstances",
		groupVersionPath + "/agentinvocations",
		groupVersionPath + "/namespaces//agentinvocations",
		invocationsPath + "/run-1/status",
		"/apis/" + accesscatalog.ActionAPIGroup + "/v1beta9/namespaces/team-a/agentinvocations",
		// Paths that are not canonical. The library trims only the outer slashes, so an empty segment
		// would be served as a read of the name before it, and a later handler reading the URL would
		// disagree with what was authorized.
		invocationsPath + "/run-1//x",
		invocationsPath + "/run-1/%2F",
		invocationsPath + "//run-1",
		groupVersionPath + "//namespaces/team-a/agentinvocations",
		invocationsPath + "/run-1/a/b",
	} {
		if response, _ := f.do(t, http.MethodGet, path, true, ""); response.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", path, response.StatusCode)
		}
	}
	if got := len(authz.questions()); got != 0 {
		t.Errorf("the authorizer was asked %d times about paths that are not part of the API", got)
	}
}

// The namespace and the name come straight from the URL, and every distinct review is kept by the
// library's cache for a while, even one that is never cached on purpose. A caller with no rights at
// all could otherwise pin memory with long names. What cannot be a namespace or an object name is
// answered before the cluster is asked, so the key of a review stays small.
func TestHandlerDoesNotAuthorizeWhatCannotBeANamespaceOrAName(t *testing.T) {
	authz := allowing()
	f := newServerFixtureWith(t, nil, authz)

	valid := []string{
		groupVersionPath + "/namespaces/" + strings.Repeat("a", 63) + "/agentinvocations/" + strings.Repeat("b", 253),
		groupVersionPath + "/namespaces/team-a/agentinvocations/run.1-a",
	}
	for _, path := range valid {
		if response, _ := f.do(t, http.MethodGet, path, true, ""); response.StatusCode != http.StatusNotImplemented {
			t.Errorf("%s: status = %d, want 501 (the longest valid namespace and name are served)", path, response.StatusCode)
		}
	}
	asked := len(authz.questions())
	if asked != len(valid) {
		t.Fatalf("the authorizer was asked %d times about %d valid requests", asked, len(valid))
	}

	for name, path := range map[string]string{
		"a namespace of 64 characters":   groupVersionPath + "/namespaces/" + strings.Repeat("a", 64) + "/agentinvocations/run-1",
		"a name of 254 characters":       groupVersionPath + "/namespaces/team-a/agentinvocations/" + strings.Repeat("b", 254),
		"a namespace of 9000":            groupVersionPath + "/namespaces/" + strings.Repeat("a", 9000) + "/agentinvocations/run-1",
		"a name of 9000":                 groupVersionPath + "/namespaces/team-a/agentinvocations/" + strings.Repeat("b", 9000),
		"an upper-case namespace":        groupVersionPath + "/namespaces/Team-A/agentinvocations/run-1",
		"an underscore in a namespace":   groupVersionPath + "/namespaces/team_a/agentinvocations/run-1",
		"a dot in a namespace":           groupVersionPath + "/namespaces/team.a/agentinvocations/run-1",
		"an upper-case name":             groupVersionPath + "/namespaces/team-a/agentinvocations/Run-1",
		"a name that starts with a dash": groupVersionPath + "/namespaces/team-a/agentinvocations/-run",
		"a name with a space":            groupVersionPath + "/namespaces/team-a/agentinvocations/run%201",
		"a name that is dots":            groupVersionPath + "/namespaces/team-a/agentinvocations/..",
	} {
		if response, _ := f.do(t, http.MethodGet, path, true, ""); response.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", name, response.StatusCode)
		}
	}
	for name, path := range map[string]string{
		"a long namespace on a command": groupVersionPath + "/namespaces/" + strings.Repeat("a", 9000) + "/agentinvocations",
		"a bad namespace on a command":  groupVersionPath + "/namespaces/TEAM/runtimeapprovaldecisions",
	} {
		if response, _ := f.do(t, http.MethodPost, path, true, "{}"); response.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", name, response.StatusCode)
		}
	}
	if got := len(authz.questions()); got != asked {
		t.Errorf("the authorizer was asked %d times about names that cannot exist", got-asked)
	}
}

// The action API serves no list, watch, update, patch or delete. A caller who may not do them is
// told 403, like any other refusal, so the shape of the API says nothing to someone without rights;
// one who may is told 405, because nothing serves them.
func TestHandlerRefusesUnservedVerbsAfterAuthorizing(t *testing.T) {
	denied := newServerFixtureWith(t, nil, denying())
	allowed := newServerFixtureWith(t, nil, allowing())

	// allow is what a client may try at that URL: a collection takes a POST to create, a named
	// object takes a GET to read, and the command resources are never read.
	for _, tc := range []struct{ method, path, allow string }{
		{http.MethodGet, invocationsPath, "POST"},                 // list
		{http.MethodGet, invocationsPath + "?watch=true", "POST"}, // watch
		{http.MethodDelete, invocationsPath + "/run-1", "GET"},    // delete
		{http.MethodPut, invocationsPath + "/run-1", "GET"},       // update
		{http.MethodPatch, invocationsPath + "/run-1", "GET"},     // patch
		{http.MethodDelete, invocationsPath, "POST"},              // deletecollection
		{http.MethodGet, groupVersionPath + "/namespaces/team-a/runtimeapprovaldecisions/x", ""},
		{http.MethodPost, invocationsPath + "/run-1", "GET"},
		{http.MethodHead, invocationsPath + "/run-1", "GET"}, // the library parses HEAD as a get; the API serves GET
		{http.MethodOptions, invocationsPath + "/run-1", "GET"},
		{http.MethodGet, invocationsPath + "/", "POST"}, // a trailing slash is still a list
	} {
		if response, raw := denied.do(t, tc.method, tc.path, true, "{}"); response.StatusCode != http.StatusForbidden {
			t.Errorf("without rights, %s %s = %d, want 403: %s", tc.method, tc.path, response.StatusCode, raw)
		}
		response, raw := allowed.do(t, tc.method, tc.path, true, "{}")
		if response.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("with rights, %s %s = %d, want 405: %s", tc.method, tc.path, response.StatusCode, raw)
			continue
		}
		if got, present := response.Header["Allow"]; !present || len(got) != 1 || got[0] != tc.allow {
			t.Errorf("%s %s: Allow = %q, want %q (the methods served at that URL)", tc.method, tc.path, got, tc.allow)
		}
		if tc.method != http.MethodHead { // a response to HEAD has no body
			decodeStatus(t, raw)
		}
	}
}

// What the server answers while it is not implemented yet is decided after authorization, so a
// caller without the right is never told which actions exist beyond what discovery says.
func TestHandlerAnswers501OnlyToAnAuthorizedCaller(t *testing.T) {
	denied := newServerFixtureWith(t, nil, denying())
	if response, _ := denied.do(t, http.MethodPost, invocationsPath, true, `{}`); response.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", response.StatusCode)
	}
	allowed := newServerFixtureWith(t, nil, allowing())
	if response, _ := allowed.do(t, http.MethodPost, invocationsPath, true, `{}`); response.StatusCode != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", response.StatusCode)
	}
}

// An unauthenticated or not-ready request never reaches the authorizer, and the action handlers see
// the request information as the library parsed it.
func TestHandlerAuthorizesOnlyAuthenticatedRequests(t *testing.T) {
	authz := allowing()
	f := newServerFixtureWith(t, nil, authz)

	f.do(t, http.MethodPost, invocationsPath, false, `{}`)
	if got := len(authz.questions()); got != 0 {
		t.Fatalf("an unauthenticated request was authorized (%d questions)", got)
	}
	f.source.set(nil, nil)
	_ = f.guard.Refresh(context.Background())
	f.do(t, http.MethodPost, invocationsPath, true, `{}`)
	if got := len(authz.questions()); got != 0 {
		t.Fatalf("a request while the platform is not trusted was authorized (%d questions)", got)
	}
}

func TestHandlerPassesTheRequestInfoToTheActionHandler(t *testing.T) {
	seen := make(chan *genericrequest.RequestInfo, 1)
	f := newServerFixtureWith(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info, _ := genericrequest.RequestInfoFrom(r.Context())
		seen <- info
		w.WriteHeader(http.StatusAccepted)
	}), allowing())
	if response, _ := f.do(t, http.MethodGet, invocationsPath+"/run-1", true, ""); response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d", response.StatusCode)
	}
	info := <-seen
	if info == nil || info.Verb != "get" || info.Namespace != "team-a" || info.Resource != "agentinvocations" || info.Name != "run-1" {
		t.Fatalf("request info = %+v", info)
	}
}

// scrapeMetrics reads the fixture's metrics the way the probe listener serves them.
func scrapeMetrics(t *testing.T, f *serverFixture) string {
	t.Helper()
	probe := httptest.NewServer(NewProbeHandler(f.guard, f.metrics))
	defer probe.Close()
	response, err := http.Get(probe.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	return string(raw)
}

func TestHandlerCountsAuthorizationRefusals(t *testing.T) {
	f := newServerFixtureWith(t, nil, denying())
	f.do(t, http.MethodPost, invocationsPath, true, `{}`)
	g := newServerFixtureWith(t, nil, failing())
	g.do(t, http.MethodPost, invocationsPath, true, `{}`)

	for fixture, want := range map[*serverFixture]string{
		f: `kognition_action_api_requests_refused_total{reason="forbidden"} 1`,
		g: `kognition_action_api_requests_refused_total{reason="authorization_unavailable"} 1`,
	} {
		if body := scrapeMetrics(t, fixture); !strings.Contains(body, want) {
			t.Errorf("metrics lack %q:\n%s", want, body)
		}
	}
}
