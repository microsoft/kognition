// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/requestid"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

type loggedEndpoints struct {
	logs      *observer.ObservedLogs
	decision  http.Handler
	reconcile http.Handler
	delegated http.Handler // the delegated decision endpoint
	delRecon  http.Handler
	store     *recordingRuntimeApprovalDecisionStore
	access    *recordingSubjectAccessReviewer
	tokens    *recordingTokenReviewer
}

// loggedSetup builds all four endpoints over fakes, each logging to one observer. storeErr is what
// the decision and reconciliation stores fail with; allowed is the answer to the real review.
func loggedSetup(allowed bool, storeErr error) loggedEndpoints {
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	e := loggedEndpoints{
		logs:   logs,
		store:  &recordingRuntimeApprovalDecisionStore{result: api.RuntimeApproval{Status: api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionApproved}}, err: storeErr},
		access: &recordingSubjectAccessReviewer{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allowed}}},
		tokens: &recordingTokenReviewer{response: authenticatedTokenReview()},
	}
	reconciliations := &recordingRuntimeApprovalReconciliationStore{err: storeErr}
	serverTokens := &recordingTokenReviewer{response: actionServerReview(), withoutAudience: func() (*authenticationv1.TokenReview, error) { return &authenticationv1.TokenReview{}, nil }}
	e.decision = NewRuntimeApprovalDecisionHandler(e.tokens, e.access, e.store).WithLogger(logger)
	e.reconcile = NewRuntimeApprovalReconciliationHandler(e.tokens, e.access, reconciliations).WithLogger(logger)
	e.delegated = NewDelegatedRuntimeApprovalDecisionHandler(delegatedTestConfig(), serverTokens, e.access, e.store).WithLogger(logger)
	e.delRecon = NewDelegatedRuntimeApprovalReconciliationHandler(delegatedTestConfig(), serverTokens, e.access, reconciliations).WithLogger(logger)
	return e
}

func decisionBody(version int64) map[string]any {
	return map[string]any{"namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", "inv-1"), "invocationID": "inv-1", "decision": "approve", "expectedResourceVersion": version}
}

func fieldsOf(entry observer.LoggedEntry) map[string]any { return entry.ContextMap() }

// Every call to every approval endpoint leaves one line in the webhook's own log: where it came in,
// how it ended, which approval it was about and where it came from, so that an operator can answer
// "why did this return 503" or "who is hammering this approval" without the audit log, which holds
// only the calls that were authorized and could still change the approval. It is one line per call,
// at a level that matches what happened.
func TestEveryApprovalEndpointLogsOneLinePerCall(t *testing.T) {
	type call struct {
		name     string
		run      func(e loggedEndpoints) int
		wantCode int
		level    zapcore.Level
		endpoint string
		channel  string
	}
	bearer := func(handler func(e loggedEndpoints) http.Handler, path string, body map[string]any, token string) func(e loggedEndpoints) int {
		return func(e loggedEndpoints) int {
			payload, _ := json.Marshal(body)
			request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(payload))
			request.RemoteAddr = "10.1.2.3:51000"
			if token != "" {
				request.Header.Set("Authorization", "Bearer "+token)
			}
			response := httptest.NewRecorder()
			handler(e).ServeHTTP(response, request)
			return response.Code
		}
	}
	decision := func(e loggedEndpoints) http.Handler { return e.decision }
	reconcile := func(e loggedEndpoints) http.Handler { return e.reconcile }
	reconcileBody := map[string]any{"namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", "inv-1"), "invocationID": "inv-1",
		"disposition": runtimeapproval.ExecutionDispositionReconciledCompleted, "evidenceRef": "ticket://incident-42", "expectedResourceVersion": 7}
	delegated := func(handler func(e loggedEndpoints) http.Handler, path string, body any) func(e loggedEndpoints) int {
		return func(e loggedEndpoints) int {
			payload, _ := json.Marshal(body)
			request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(payload))
			request.RemoteAddr = "10.9.9.9:4000"
			request.Header.Set("Authorization", actionServerBearer)
			response := httptest.NewRecorder()
			handler(e).ServeHTTP(response, request)
			return response.Code
		}
	}
	delDecision := func(e loggedEndpoints) http.Handler { return e.delegated }
	delRecon := func(e loggedEndpoints) http.Handler { return e.delRecon }

	for _, test := range []call{
		{"a bearer decision", bearer(decision, RuntimeApprovalDecisionPath, decisionBody(7), "tok"), http.StatusOK, zapcore.InfoLevel, RuntimeApprovalDecisionPath, runtimeapproval.ChannelBearerToken},
		{"a bearer reconciliation", bearer(reconcile, RuntimeApprovalReconciliationPath, reconcileBody, "tok"), http.StatusOK, zapcore.InfoLevel, RuntimeApprovalReconciliationPath, runtimeapproval.ChannelBearerToken},
		{"a delegated decision", delegated(delDecision, DelegatedRuntimeApprovalDecisionPath, delegatedDecisionBody(attestedPerson("carol"), "inv-1", 7)), http.StatusOK, zapcore.InfoLevel, DelegatedRuntimeApprovalDecisionPath, runtimeapproval.ChannelActionAPI},
		{"a delegated reconciliation", delegated(delRecon, DelegatedRuntimeApprovalReconciliationPath, delegatedReconcileBody(attestedPerson("olga"), "inv-1", 7)), http.StatusOK, zapcore.InfoLevel, DelegatedRuntimeApprovalReconciliationPath, runtimeapproval.ChannelActionAPI},
	} {
		e := loggedSetup(true, nil)
		if code := test.run(e); code != test.wantCode {
			t.Fatalf("%s: status %d", test.name, code)
		}
		entries := e.logs.All()
		if len(entries) != 1 {
			t.Fatalf("%s: %d log lines, want exactly one: %v", test.name, len(entries), entries)
		}
		fields := fieldsOf(entries[0])
		if entries[0].Level != test.level || fields["endpoint"] != test.endpoint || fields["channel"] != test.channel || fields["status"] != int64(http.StatusOK) ||
			fields["namespace"] != "team-a" || fields["approval"] != runtimeapproval.CanonicalName("team-a", "inv-1") || fields["remoteAddr"] == "" {
			t.Errorf("%s: level %s, fields %v", test.name, entries[0].Level, fields)
		}
		if uid, _ := fields["requestUID"].(string); uid == "" {
			t.Errorf("%s: no request id to correlate the line with: %v", test.name, fields)
		}
	}
}

// What went wrong is logged where it is known and was being discarded: an operator who sees "decision
// failed" or "audit unavailable" needs the cause. It stays out of the response, and the line never
// carries the person, the token, the groups or anything the request body said.
func TestApprovalEndpointLogsTheCauseOfAFailureAndNothingSensitive(t *testing.T) {
	const causeText = "dial tcp 10.0.0.7:5432: connection refused"
	e := loggedSetup(true, errors.New(causeText))
	payload, _ := json.Marshal(decisionBody(7))
	request := httptest.NewRequest(http.MethodPost, RuntimeApprovalDecisionPath, bytes.NewReader(payload))
	request.Header.Set("Authorization", "Bearer s3cret-bearer-token")
	response := httptest.NewRecorder()
	e.decision.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "10.0.0.7") {
		t.Fatalf("status %d, body %q: the cause must stay out of the response", response.Code, response.Body.String())
	}
	entries := e.logs.All()
	if len(entries) != 1 || entries[0].Level != zapcore.ErrorLevel {
		t.Fatalf("log: %v, want one error line", entries)
	}
	fields := fieldsOf(entries[0])
	if fields["kind"] != "internal" || fields["status"] != int64(500) || !strings.Contains(fmt.Sprint(fields["error"]), causeText) {
		t.Fatalf("fields %v: want the kind, the status and the cause", fields)
	}

	// Run every call that identifies or carries something sensitive through every endpoint and look
	// at everything that was logged.
	f := loggedSetup(true, errors.New(causeText))
	person := attestedPerson("carol")
	person["groups"] = []string{"payroll-approvers-group"}
	paths := []struct {
		handler http.Handler
		path    string
		body    any
		token   string
	}{
		{f.decision, RuntimeApprovalDecisionPath, decisionBody(7), "s3cret-bearer-token"},
		{f.reconcile, RuntimeApprovalReconciliationPath, map[string]any{"namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", "inv-1"), "invocationID": "inv-1",
			"disposition": runtimeapproval.ExecutionDispositionReconciledCompleted, "evidenceRef": "ticket://incident-42", "expectedResourceVersion": 7}, "s3cret-bearer-token"},
		{f.delegated, DelegatedRuntimeApprovalDecisionPath, delegatedDecisionBody(person, "inv-1", 7), "projected-token"},
		{f.delRecon, DelegatedRuntimeApprovalReconciliationPath, delegatedReconcileBody(person, "inv-1", 7), "projected-token"},
	}
	for _, p := range paths {
		body, _ := json.Marshal(p.body)
		r := httptest.NewRequest(http.MethodPost, p.path, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+p.token)
		p.handler.ServeHTTP(httptest.NewRecorder(), r)
	}
	if len(f.logs.All()) != len(paths) {
		t.Fatalf("%d lines for %d calls", len(f.logs.All()), len(paths))
	}
	for _, entry := range f.logs.All() {
		line := fmt.Sprint(entry.Message, entry.ContextMap())
		for _, secret := range []string{"s3cret-bearer-token", "projected-token", "alice", "carol", "olga", "payroll-approvers-group", "ticket://incident-42", "approvers"} {
			if strings.Contains(line, secret) {
				t.Errorf("the log line carries %q: %s", secret, line)
			}
		}
	}
}

// Authorization is where a failure is most likely to be an outage of something else (the API server,
// a webhook authorizer), so the log has to say which. The adapter that asks the cluster used to
// replace both the failed call and the review's evaluation error with a fixed sentence, so every
// outage read the same. The diagnostic is kept for the log, without the caller's name or groups,
// which an authorizer's message may repeat, and the response stays neutral. This runs the real
// adapter on all four endpoints, and on the delegated ones for both of the questions they ask.
func TestAuthorizationFailureLogsItsDiagnosticAndNothingAboutTheCaller(t *testing.T) {
	type endpoint struct {
		name      string
		handler   func(e loggedEndpoints) http.Handler
		path      string
		body      any
		token     string
		caller    string
		delegated bool
	}
	person := attestedPerson("carol")
	endpoints := []endpoint{
		{"bearer decision", func(e loggedEndpoints) http.Handler { return e.decision }, RuntimeApprovalDecisionPath, decisionBody(7), "tok", "alice", false},
		{"bearer reconciliation", func(e loggedEndpoints) http.Handler { return e.reconcile }, RuntimeApprovalReconciliationPath, map[string]any{
			"namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", "inv-1"), "invocationID": "inv-1",
			"disposition": runtimeapproval.ExecutionDispositionReconciledCompleted, "evidenceRef": "ticket://x", "expectedResourceVersion": 7}, "tok", "alice", false},
		{"delegated decision", func(e loggedEndpoints) http.Handler { return e.delegated }, DelegatedRuntimeApprovalDecisionPath, delegatedDecisionBody(person, "inv-1", 7), "projected-token", "carol", true},
		{"delegated reconciliation", func(e loggedEndpoints) http.Handler { return e.delRecon }, DelegatedRuntimeApprovalReconciliationPath, delegatedReconcileBody(person, "inv-1", 7), "projected-token", "carol", true},
	}
	for _, ep := range endpoints {
		// The delegated endpoints ask two questions, and either may be the one that fails.
		questions := []string{"the decision question"}
		if ep.delegated {
			questions = append(questions, "the cluster-administrator question")
		}
		for _, question := range questions {
			for _, failure := range []string{"the call to the API server fails", "an authorizer reports an evaluation error"} {
				e := loggedSetup(true, nil)
				var want, hidden string
				callErr := errors.New(`Post "https://10.0.0.1:443/apis/authorization.k8s.io/v1/subjectaccessreviews": i/o timeout`)
				evaluation := &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{
					EvaluationError: fmt.Sprintf("webhook authorizer unreachable while reviewing %q in group approvers", ep.caller)}}
				switch {
				case failure == "the call to the API server fails" && question == "the decision question":
					e.access.err, want = callErr, "i/o timeout"
				case failure == "the call to the API server fails":
					e.access.wideErr, want = callErr, "i/o timeout"
				case question == "the decision question":
					e.access.response, want, hidden = evaluation, "webhook authorizer unreachable", "approvers"
				default:
					e.access.wideResponse, want, hidden = evaluation, "webhook authorizer unreachable", "approvers"
				}
				payload, _ := json.Marshal(ep.body)
				request := httptest.NewRequest(http.MethodPost, ep.path, bytes.NewReader(payload))
				request.Header.Set("Authorization", "Bearer "+ep.token)
				response := httptest.NewRecorder()
				ep.handler(e).ServeHTTP(response, request)
				label := ep.name + ", " + question + ": " + failure
				if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), want) {
					t.Errorf("%s: status %d, body %q: want 503 with a neutral body", label, response.Code, response.Body.String())
				}
				entries := e.logs.All()
				if len(entries) != 1 {
					t.Fatalf("%s: %d log lines", label, len(entries))
				}
				line := fmt.Sprint(entries[0].Message, entries[0].ContextMap())
				if !strings.Contains(fmt.Sprint(fieldsOf(entries[0])["error"]), want) {
					t.Errorf("%s: the log does not say what failed: %s", label, line)
				}
				for _, secret := range []string{hidden, ep.caller} {
					if secret != "" && strings.Contains(line, secret) {
						t.Errorf("%s: the log carries %q: %s", label, secret, line)
					}
				}
			}
		}
	}
}

// An authorizer's message may repeat anything the review was asked about, so every name the caller has
// is replaced: when one contains another (a group named after the user, a UID built from the
// username) the longer is replaced first so no fragment of it is left, and the values of the caller's
// extra attributes (an email, a scope, a claim) count as names too.
func TestReviewDiagnosticHidesEveryNameTheCallerHas(t *testing.T) {
	caller := actionrules.Caller{
		Username: "alice", UID: "alice-uid",
		Groups: []string{"alice-admins", "approvers"},
		Extra:  map[string][]string{"email": {"alice@example.com"}, "scopes": {"payroll-write"}},
	}
	text := `denied for "alice" (alice-uid) in alice-admins, approvers by alice@example.com with payroll-write`
	got := reviewDiagnostic(text, caller)
	for _, name := range []string{"alice", "uid", "admins", "approvers", "example.com", "payroll-write"} {
		if strings.Contains(got, name) {
			t.Errorf("the diagnostic still holds %q: %s", name, got)
		}
	}
	if !strings.Contains(got, "denied for") {
		t.Errorf("the diagnostic lost what it said: %s", got)
	}

	long := reviewDiagnostic(strings.Repeat("x", maxReviewDiagnostic-3)+"alice and more", caller)
	if strings.Contains(long, "ali") || len(long) > maxReviewDiagnostic+3 {
		t.Errorf("a name cut by the limit leaves a fragment, or the text is too long: %q", long)
	}
}

// Refusals before the rules run are logged too, with why, at a level that stands out when it is a
// credential or a policy that said no.
func TestApprovalEndpointLogsRefusalsBeforeAndAfterTheRules(t *testing.T) {
	type outcome struct {
		name   string
		setup  func() loggedEndpoints
		run    func(e loggedEndpoints) int
		code   int
		level  zapcore.Level
		reason string // the early refusal's reason, or "" when the rules refused
		kind   string
	}
	post := func(handler func(e loggedEndpoints) http.Handler, path string, payload []byte, authorization string) func(e loggedEndpoints) int {
		return func(e loggedEndpoints) int {
			request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(payload))
			if authorization != "" {
				request.Header.Set("Authorization", authorization)
			}
			response := httptest.NewRecorder()
			handler(e).ServeHTTP(response, request)
			return response.Code
		}
	}
	decision := func(e loggedEndpoints) http.Handler { return e.decision }
	good, _ := json.Marshal(decisionBody(7))
	for _, test := range []outcome{
		{"a malformed body", func() loggedEndpoints { return loggedSetup(true, nil) }, post(decision, RuntimeApprovalDecisionPath, []byte(`{`), "Bearer t"), 400, zapcore.InfoLevel, "malformed request", ""},
		{"no credential", func() loggedEndpoints { return loggedSetup(true, nil) }, post(decision, RuntimeApprovalDecisionPath, good, ""), 401, zapcore.WarnLevel, "no credential", ""},
		{"a credential that does not authenticate", func() loggedEndpoints {
			e := loggedSetup(true, nil)
			e.tokens.response = &authenticationv1.TokenReview{}
			return e
		}, post(decision, RuntimeApprovalDecisionPath, good, "Bearer t"), 401, zapcore.WarnLevel, "credential not accepted", ""},
		{"authentication that is down", func() loggedEndpoints {
			e := loggedSetup(true, nil)
			e.tokens.err = errors.New("tokenreview down")
			return e
		}, post(decision, RuntimeApprovalDecisionPath, good, "Bearer t"), 503, zapcore.ErrorLevel, "authentication unavailable", ""},
		{"a person who may not decide", func() loggedEndpoints { return loggedSetup(false, nil) }, post(decision, RuntimeApprovalDecisionPath, good, "Bearer t"), 403, zapcore.WarnLevel, "", "forbidden"},
	} {
		e := test.setup()
		if code := test.run(e); code != test.code {
			t.Fatalf("%s: status %d, want %d", test.name, code, test.code)
		}
		entries := e.logs.All()
		if len(entries) != 1 {
			t.Fatalf("%s: %d lines, want one", test.name, len(entries))
		}
		fields := fieldsOf(entries[0])
		if entries[0].Level != test.level || fields["status"] != int64(test.code) {
			t.Errorf("%s: level %s, fields %v, want %s and status %d", test.name, entries[0].Level, fields, test.level, test.code)
		}
		if test.reason != "" && fields["reason"] != test.reason {
			t.Errorf("%s: reason %v, want %q", test.name, fields["reason"], test.reason)
		}
		if test.kind != "" && fields["kind"] != test.kind {
			t.Errorf("%s: kind %v, want %q", test.name, fields["kind"], test.kind)
		}
	}
	// A method that is not POST is logged as well.
	e := loggedSetup(true, nil)
	response := httptest.NewRecorder()
	e.decision.ServeHTTP(response, httptest.NewRequest(http.MethodGet, RuntimeApprovalDecisionPath, nil))
	if entries := e.logs.All(); response.Code != http.StatusMethodNotAllowed || len(entries) != 1 || fieldsOf(entries[0])["status"] != int64(405) {
		t.Errorf("a GET: status %d, log %v", response.Code, entries)
	}
}

// A request that fails validation never puts its names in the log: they are the caller's text, so an
// unbounded or unprintable value (or one made to look like another log line) would otherwise be
// written as the platform's own. Only names the shared rules accepted are logged.
func TestApprovalEndpointNeverLogsNamesFromAnInvalidRequest(t *testing.T) {
	for name, body := range map[string]map[string]any{
		"an approval name that is not canonical": func() map[string]any { b := decisionBody(7); b["name"] = "evil\nINFO fake line"; return b }(),
		"a namespace with an invisible character": func() map[string]any {
			b := decisionBody(7)
			b["namespace"] = "team\u034F-a"
			return b
		}(),
		"an invocation id that is far too long": func() map[string]any { b := decisionBody(7); b["invocationID"] = strings.Repeat("i", 5000); return b }(),
	} {
		e := loggedSetup(true, nil)
		payload, _ := json.Marshal(body)
		request := httptest.NewRequest(http.MethodPost, RuntimeApprovalDecisionPath, bytes.NewReader(payload))
		request.Header.Set("Authorization", "Bearer t")
		response := httptest.NewRecorder()
		e.decision.ServeHTTP(response, request)
		entries := e.logs.All()
		if response.Code != http.StatusBadRequest || len(entries) != 1 {
			t.Fatalf("%s: status %d, %d lines", name, response.Code, len(entries))
		}
		line := fmt.Sprint(entries[0].Message, entries[0].ContextMap())
		for _, leaked := range []string{"evil", "fake line", "\u034F", "iiii"} {
			if strings.Contains(line, leaked) {
				t.Errorf("%s: the log carries text from the invalid request (%q): %s", name, leaked, line)
			}
		}
		if _, named := fieldsOf(entries[0])["approval"]; named {
			t.Errorf("%s: an approval was named in the line: %v", name, fieldsOf(entries[0]))
		}
	}
}

// A 429 says how long to wait: what the limiter reported was left of the window that blocked the call,
// rounded up to a whole second, never more than the window and never less than a second; a refusal
// that reports nothing is told the whole window.
func TestRateLimitedRefusalSetsRetryAfterFromTheWaitItCarries(t *testing.T) {
	for name, test := range map[string]struct {
		wait time.Duration
		want string
	}{
		"a minute and a half":    {90 * time.Second, "90"},
		"a fraction of a second": {1500 * time.Millisecond, "2"},
		"almost nothing":         {time.Millisecond, "1"},
		"nothing reported":       {0, "600"},
		"more than the window":   {time.Hour, "600"},
	} {
		response := httptest.NewRecorder()
		(&approvalTrace{}).refuseWith(response, &actionrules.Error{Kind: actionrules.KindRateLimited, Message: "slow down", RetryAfter: test.wait})
		if got := response.Header().Get("Retry-After"); response.Code != http.StatusTooManyRequests || got != test.want {
			t.Errorf("%s: status %d, Retry-After %q, want 429 and %q", name, response.Code, got, test.want)
		}
	}
	// Only a 429 carries it.
	response := httptest.NewRecorder()
	(&approvalTrace{}).refuseWith(response, &actionrules.Error{Kind: actionrules.KindForbidden, Message: "forbidden", RetryAfter: time.Minute})
	if got := response.Header().Get("Retry-After"); got != "" {
		t.Errorf("a 403 carries Retry-After %q", got)
	}
}

// A request id already in the context is the one logged; without one a fresh one is made, so a line
// can always be correlated with the others of the same request.
func TestApprovalEndpointLogsTheRequestIDItWasGivenOrMakesOne(t *testing.T) {
	e := loggedSetup(true, nil)
	payload, _ := json.Marshal(decisionBody(7))
	request := httptest.NewRequest(http.MethodPost, RuntimeApprovalDecisionPath, bytes.NewReader(payload))
	request = request.WithContext(requestid.NewContext(request.Context(), "req-123"))
	request.Header.Set("Authorization", "Bearer t")
	e.decision.ServeHTTP(httptest.NewRecorder(), request)
	if got := fieldsOf(e.logs.All()[0])["requestUID"]; got != "req-123" {
		t.Errorf("request id = %v, want the one it was given", got)
	}
}

// A handler built without a logger works, and logs nowhere.
func TestApprovalEndpointsWorkWithoutALogger(t *testing.T) {
	handler := NewRuntimeApprovalDecisionHandler(&recordingTokenReviewer{response: authenticatedTokenReview()},
		&recordingSubjectAccessReviewer{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}},
		&recordingRuntimeApprovalDecisionStore{result: api.RuntimeApproval{Status: api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionApproved}}})
	if response := serveRuntimeApprovalDecision(t, handler, "t", decisionBody(7)); response.Code != http.StatusOK {
		t.Fatalf("status %d", response.Code)
	}
	handler.WithLogger(nil)
	if response := serveRuntimeApprovalDecision(t, handler, "t", decisionBody(7)); response.Code != http.StatusOK {
		t.Fatalf("with a nil logger: status %d", response.Code)
	}
}
