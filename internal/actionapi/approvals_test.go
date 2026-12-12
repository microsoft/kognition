// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/k8s/webhook"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
	"github.com/kognition-ai/kognition/internal/store"
)

func approvalID() (name, invocation string) {
	return runtimeapproval.CanonicalName("team-a", "inv-1"), "inv-1"
}

func decisionRequestBody(version int64, decision string) string {
	name, invocation := approvalID()
	raw, _ := json.Marshal(map[string]any{"apiVersion": groupVersion, "kind": kindDecision, "spec": map[string]any{
		"approvalName": name, "invocationID": invocation, "decision": decision, "expectedResourceVersion": version}})
	return string(raw)
}

func reconciliationRequestBody(version int64) string {
	name, invocation := approvalID()
	raw, _ := json.Marshal(map[string]any{"apiVersion": groupVersion, "kind": kindReconciliation, "spec": map[string]any{
		"approvalName": name, "invocationID": invocation, "disposition": runtimeapproval.ExecutionDispositionReconciledCompleted,
		"evidenceRef": "ticket://incident-42", "expectedResourceVersion": version}})
	return string(raw)
}

// A decision is relayed to the webhook with the whole identity the aggregator forwarded, and the
// answer says where the approval stands. The server records nothing itself.
func TestDecisionIsRelayedForTheForwardedPerson(t *testing.T) {
	f := newActionFixture(t, Limits{})
	response := f.do(t, alice, http.MethodPost, actDecisionsPath, decisionRequestBody(7, "approve"))
	wantStatus(t, response, http.StatusCreated, "")
	name, invocation := approvalID()
	if len(f.approvals.decisions) != 1 || f.approvals.decisions[0] != (DecisionCall{Namespace: "team-a", Name: name, InvocationID: invocation, Decision: "approve", ExpectedResourceVersion: 7}) {
		t.Fatalf("relayed %+v", f.approvals.decisions)
	}
	person := f.approvals.people[0]
	if person.Username != "alice@example.com" || person.UID != "uid-1" || len(person.Groups) != 2 || person.Extra["scope"][0] != "read" {
		t.Errorf("relayed as %+v: the whole forwarded identity must be attested", person)
	}
	var out commandResult
	if err := json.Unmarshal(response.Body.Bytes(), &out); err != nil || out.Kind != kindDecision || out.Status.DecisionState != "Approved" || out.Metadata.Namespace != "team-a" {
		t.Errorf("response %s: %v", response.Body.String(), err)
	}
	if len(f.instances.order) != 0 {
		t.Error("a decision touched an instance")
	}
}

func TestReconciliationIsRelayedForTheForwardedPerson(t *testing.T) {
	f := newActionFixture(t, Limits{})
	response := f.do(t, alice, http.MethodPost, actReconcilesPath, reconciliationRequestBody(9))
	wantStatus(t, response, http.StatusCreated, "")
	name, invocation := approvalID()
	if len(f.approvals.recons) != 1 || f.approvals.recons[0] != (ReconciliationCall{Namespace: "team-a", Name: name, InvocationID: invocation,
		Disposition: runtimeapproval.ExecutionDispositionReconciledCompleted, EvidenceRef: "ticket://incident-42", ExpectedResourceVersion: 9}) {
		t.Fatalf("relayed %+v", f.approvals.recons)
	}
	if f.approvals.people[0].Username != "alice@example.com" {
		t.Errorf("relayed as %+v", f.approvals.people[0])
	}
}

// Whatever the webhook refuses, the caller is told in its own kind, and never what the webhook said
// about itself.
func TestApprovalRefusalsKeepTheirKind(t *testing.T) {
	for name, test := range map[string]struct {
		refusal *actionrules.Error
		code    int
		reason  metav1.StatusReason
	}{
		"forbidden":   {&actionrules.Error{Kind: actionrules.KindForbidden, Message: "bob may not approve"}, 403, metav1.StatusReasonForbidden},
		"conflict":    {&actionrules.Error{Kind: actionrules.KindConflict, Message: "the approval has changed"}, 409, metav1.StatusReasonConflict},
		"not found":   {&actionrules.Error{Kind: actionrules.KindNotFound, Message: "the approval was not found"}, 404, metav1.StatusReasonNotFound},
		"rate limit":  {&actionrules.Error{Kind: actionrules.KindRateLimited, Message: "slow down", RetryAfter: 90 * time.Second}, 429, metav1.StatusReasonTooManyRequests},
		"unavailable": {&actionrules.Error{Kind: actionrules.KindUnavailable, Message: "the approval could not be recorded", Cause: errors.New("dial tcp 10.0.0.7")}, 503, metav1.StatusReasonServiceUnavailable},
	} {
		f := newActionFixture(t, Limits{})
		f.approvals.refusal = test.refusal
		for _, path := range []struct{ url, body string }{{actDecisionsPath, decisionRequestBody(7, "approve")}, {actReconcilesPath, reconciliationRequestBody(7)}} {
			response := f.do(t, alice, http.MethodPost, path.url, path.body)
			wantStatus(t, response, test.code, test.reason)
			if strings.Contains(response.Body.String(), "10.0.0.7") {
				t.Errorf("%s: the cause reached the caller: %s", name, response.Body.String())
			}
			if test.code == 429 && response.Header().Get("Retry-After") != "90" {
				t.Errorf("%s: Retry-After %q", name, response.Header().Get("Retry-After"))
			}
		}
	}
}

func TestApprovalCommandsRefuseAMalformedRequestBeforeRelayingIt(t *testing.T) {
	name, invocation := approvalID()
	wrong := runtimeapproval.CanonicalName("team-b", invocation)
	body := func(spec map[string]any) string {
		raw, _ := json.Marshal(map[string]any{"spec": spec})
		return string(raw)
	}
	good := map[string]any{"approvalName": name, "invocationID": invocation, "decision": "approve", "expectedResourceVersion": 7}
	with := func(key string, value any) map[string]any {
		copied := map[string]any{}
		for k, v := range good {
			copied[k] = v
		}
		copied[key] = value
		return copied
	}
	for label, request := range map[string]string{
		"not JSON":                    `{`,
		"an unknown field":            body(with("channel", "bearer-token")),
		"a chosen name":               `{"metadata":{"name":"x"},"spec":{}}`,
		"another kind":                `{"kind":"RuntimeApproval","spec":{}}`,
		"no version":                  body(with("expectedResourceVersion", 0)),
		"a negative version":          body(with("expectedResourceVersion", -1)),
		"a decision that is no verb":  body(with("decision", "maybe")),
		"a name of another namespace": body(with("approvalName", wrong)),
		"an invisible character":      body(with("invocationID", "inv\u200b-1")),
		"trailing text":               body(good) + `{}`,
	} {
		f := newActionFixture(t, Limits{})
		if response := f.do(t, alice, http.MethodPost, actDecisionsPath, request); response.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400: %s", label, response.Code, response.Body.String())
		}
		if len(f.approvals.decisions) != 0 {
			t.Errorf("%s: relayed to the webhook", label)
		}
	}
	f := newActionFixture(t, Limits{})
	for _, query := range []string{"?dryRun=All", "?dryRun=All%ZZ"} {
		for _, path := range []string{actDecisionsPath, actReconcilesPath} {
			if response := f.do(t, alice, http.MethodPost, path+query, decisionRequestBody(7, "approve")); response.Code != http.StatusBadRequest {
				t.Errorf("%s%s: status %d: a dry run would otherwise commit a decision", path, query, response.Code)
			}
		}
	}
	if len(f.approvals.decisions)+len(f.approvals.recons) != 0 {
		t.Error("a dry run was relayed")
	}
	// A reconciliation names a disposition and its evidence.
	bad := map[string]any{"approvalName": name, "invocationID": invocation, "disposition": "nonsense", "evidenceRef": "x", "expectedResourceVersion": 7}
	if response := f.do(t, alice, http.MethodPost, actReconcilesPath, body(bad)); response.Code != http.StatusBadRequest {
		t.Errorf("a bad disposition: status %d", response.Code)
	}
}

func TestApprovalCommandsWithoutAWebhookAreUnavailable(t *testing.T) {
	f := newActionFixture(t, Limits{})
	handler, _ := NewResources(ResourcesConfig{Instances: f.instances, Reviewer: f.reviewer})
	f.handler = handler
	wantStatus(t, f.do(t, alice, http.MethodPost, actDecisionsPath, decisionRequestBody(7, "approve")), http.StatusServiceUnavailable, "")
	wantStatus(t, f.do(t, alice, http.MethodPost, actReconcilesPath, reconciliationRequestBody(7)), http.StatusServiceUnavailable, "")
}

func TestApprovalCommandsRefuseACallerThatIsNotAPerson(t *testing.T) {
	f := newActionFixture(t, Limits{})
	for _, who := range []*user.DefaultInfo{{Name: "system:anonymous"}, {Name: ""}, {Name: "al\u200bice"}} {
		if response := f.do(t, who, http.MethodPost, actDecisionsPath, decisionRequestBody(7, "approve")); response.Code != http.StatusUnauthorized {
			t.Errorf("%q: status %d, want 401", who.Name, response.Code)
		}
	}
	if len(f.approvals.decisions) != 0 {
		t.Error("relayed")
	}
}

// The log says that an approval failed and why, and never who decided or what it was about.
func TestApprovalFailureLogsTheCauseAndNothingAboutThePerson(t *testing.T) {
	f := newActionFixture(t, Limits{})
	f.approvals.refusal = &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "the approval could not be recorded", Cause: errors.New("the webhook answered 503")}
	f.do(t, alice, http.MethodPost, actReconcilesPath, reconciliationRequestBody(7))
	lines := f.logs.all()
	if len(lines) != 1 || !strings.Contains(lines[0], "the webhook answered 503") {
		t.Fatalf("log %v", lines)
	}
	for _, secret := range []string{"alice@example.com", "uid-1", "ticket://incident-42", "team-a-"} {
		if strings.Contains(lines[0], secret) {
			t.Errorf("the log carries %q: %s", secret, lines[0])
		}
	}
}

// ---- the client for the webhook ----

type webhookFixture struct {
	server    *httptest.Server
	tokenFile string
	calls     atomic.Int32
	last      struct {
		path, authorization, body string
	}
	status int
	header http.Header
	answer string
}

func newWebhookFixture(t *testing.T) (*webhookFixture, Approvals) {
	t.Helper()
	f := &webhookFixture{status: http.StatusOK, answer: `{"status":{"decisionState":"Approved","executionState":"Pending"}}`}
	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		raw := make([]byte, 1<<16)
		n, _ := r.Body.Read(raw)
		f.last.path, f.last.authorization, f.last.body = r.URL.Path, r.Header.Get("Authorization"), string(raw[:n])
		for key, values := range f.header {
			w.Header()[key] = values
		}
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(f.answer))
	}))
	t.Cleanup(f.server.Close)
	f.tokenFile = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f.tokenFile, []byte("token-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	transport := f.server.Client().Transport.(*http.Transport).Clone()
	approvals, err := NewWebhookApprovals(WebhookConfig{URL: f.server.URL, TokenFile: f.tokenFile, Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	return f, approvals
}

func TestWebhookClientSendsTheTokenAndTheIdentityToTheDelegatedEndpoint(t *testing.T) {
	f, approvals := newWebhookFixture(t)
	person := Person{Username: "alice@example.com", UID: "uid-1", Groups: []string{"team-a"}, Extra: map[string][]string{"scope": {"read"}}}
	name, invocation := approvalID()
	outcome, refusal := approvals.Decide(context.Background(), person, DecisionCall{Namespace: "team-a", Name: name, InvocationID: invocation, Decision: "approve", ExpectedResourceVersion: 7})
	if refusal != nil || outcome.DecisionState != "Approved" || outcome.ExecutionState != "Pending" {
		t.Fatalf("outcome %+v, refusal %v", outcome, refusal)
	}
	if f.last.path != "/runtimeapprovals/delegated/decision" || f.last.authorization != "Bearer token-1" {
		t.Errorf("path %q, authorization %q", f.last.path, f.last.authorization)
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(f.last.body), &sent); err != nil {
		t.Fatal(err)
	}
	identity := sent["identity"].(map[string]any)
	if identity["username"] != "alice@example.com" || identity["uid"] != "uid-1" || sent["decision"] != "approve" || sent["expectedResourceVersion"] != float64(7) || sent["namespace"] != "team-a" {
		t.Errorf("body %s", f.last.body)
	}
	if _, refusal := approvals.Reconcile(context.Background(), person, ReconciliationCall{Namespace: "team-a", Name: name, InvocationID: invocation,
		Disposition: runtimeapproval.ExecutionDispositionReconciledCompleted, EvidenceRef: "ticket://1", ExpectedResourceVersion: 7}); refusal != nil || f.last.path != "/runtimeapprovals/delegated/reconcile" {
		t.Errorf("reconcile: %v, path %q", refusal, f.last.path)
	}
	// The kubelet rotates the token: it is read on every call.
	if err := os.WriteFile(f.tokenFile, []byte("token-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = approvals.Decide(context.Background(), person, DecisionCall{Namespace: "team-a", Name: name, InvocationID: invocation, Decision: "approve", ExpectedResourceVersion: 7})
	if f.last.authorization != "Bearer token-2" {
		t.Errorf("authorization %q: a rotated token was not used", f.last.authorization)
	}
}

func TestWebhookClientMapsWhatTheWebhookAnswers(t *testing.T) {
	name, invocation := approvalID()
	for label, test := range map[string]struct {
		status  int
		body    string
		header  http.Header
		kind    actionrules.Kind
		showing string // what the caller may be told
		hidden  string // what they must not
		retry   time.Duration
	}{
		"invalid":            {400, "invalid identity\n", nil, actionrules.KindInvalid, "invalid identity", "", 0},
		"forbidden":          {403, "bob may not approve\n", nil, actionrules.KindForbidden, "bob may not approve", "", 0},
		"not found":          {404, "RuntimeApproval not found\n", nil, actionrules.KindNotFound, "the approval was not found", "", 0},
		"no such route":      {404, "404 page not found\n", nil, actionrules.KindUnavailable, "could not be recorded", "page not found", 0},
		"conflict":           {409, "the approval is already decided\n", nil, actionrules.KindConflict, "already decided", "", 0},
		"rate limited":       {429, "too many attempts", http.Header{"Retry-After": {"120"}}, actionrules.KindRateLimited, "try again later", "", 120 * time.Second},
		"rate limit no hint": {429, "x", nil, actionrules.KindRateLimited, "try again later", "", time.Minute},
		"our token refused":  {401, "invalid credentials", nil, actionrules.KindUnavailable, "could not be recorded", "invalid credentials", 0},
		"server error":       {500, "stack trace at /srv/x.go:1", nil, actionrules.KindInternal, "could not be recorded", "stack trace", 0},
		"bad gateway":        {502, "upstream 10.1.1.1", nil, actionrules.KindUnavailable, "could not be recorded", "10.1.1.1", 0},
		"unavailable":        {503, "audit unavailable", nil, actionrules.KindUnavailable, "could not be recorded", "audit unavailable", 0},
		"redirect":           {302, "", http.Header{"Location": {"https://elsewhere.example/"}}, actionrules.KindUnavailable, "could not be recorded", "elsewhere", 0},
	} {
		f, approvals := newWebhookFixture(t)
		f.status, f.answer, f.header = test.status, test.body, test.header
		_, refusal := approvals.Decide(context.Background(), Person{Username: "alice"}, DecisionCall{Namespace: "team-a", Name: name, InvocationID: invocation, Decision: "approve", ExpectedResourceVersion: 7})
		if refusal == nil || refusal.Kind != test.kind || !strings.Contains(refusal.Message, test.showing) || (test.hidden != "" && strings.Contains(refusal.Message, test.hidden)) || refusal.RetryAfter != test.retry {
			t.Errorf("%s: %+v, want kind %s showing %q", label, refusal, test.kind, test.showing)
		}
		if refusal != nil && refusal.Cause == nil {
			t.Errorf("%s: no cause kept for the log", label)
		}
	}
}

// A redirect would carry the server's token to wherever the answer says. It is not followed.
func TestWebhookClientDoesNotFollowARedirectWithItsToken(t *testing.T) {
	var reached atomic.Bool
	var authorization atomic.Value
	elsewhere := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		authorization.Store(r.Header.Get("Authorization"))
	}))
	defer elsewhere.Close()
	f, approvals := newWebhookFixture(t)
	f.status, f.header = http.StatusTemporaryRedirect, http.Header{"Location": {elsewhere.URL}}
	if _, refusal := approvals.Decide(context.Background(), Person{Username: "a"}, DecisionCall{}); refusal == nil {
		t.Error("a redirect was taken as success")
	}
	if reached.Load() {
		t.Errorf("the redirect was followed and the token sent to %s: %v", elsewhere.URL, authorization.Load())
	}
}

func TestWebhookClientFailsClosedWhenItCannotReachOrReadTheWebhook(t *testing.T) {
	f, approvals := newWebhookFixture(t)
	f.answer = `not json`
	_, refusal := approvals.Decide(context.Background(), Person{Username: "a"}, DecisionCall{})
	if refusal == nil || refusal.Kind != actionrules.KindUnavailable {
		t.Errorf("an unreadable answer: %v", refusal)
	}
	f.answer = `{"status":{"decisionState":"Approved"}}`
	if err := os.Remove(f.tokenFile); err != nil {
		t.Fatal(err)
	}
	before := f.calls.Load()
	if _, refusal := approvals.Decide(context.Background(), Person{Username: "a"}, DecisionCall{}); refusal == nil || refusal.Kind != actionrules.KindUnavailable || f.calls.Load() != before {
		t.Errorf("no token: %v, %d calls: nothing must be sent without a credential", refusal, f.calls.Load()-before)
	}
	f.server.Close()
	_ = os.WriteFile(f.tokenFile, []byte("t"), 0o600)
	if _, refusal := approvals.Decide(context.Background(), Person{Username: "a"}, DecisionCall{}); refusal == nil || refusal.Kind != actionrules.KindUnavailable {
		t.Errorf("a webhook that is down: %v", refusal)
	}
}

func TestWebhookClientNeverSendsTheTokenWithoutVerifyingTheWebhook(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(token, []byte("t"), 0o600)
	if _, err := NewWebhookApprovals(WebhookConfig{URL: "http://webhook.local:9443", TokenFile: token, Transport: http.DefaultTransport}); err == nil {
		t.Error("a plain http address was accepted")
	}
	if _, err := NewWebhookApprovals(WebhookConfig{URL: "https://webhook.local", TokenFile: ""}); err == nil {
		t.Error("no token file was accepted")
	}
	if _, err := NewWebhookApprovals(WebhookConfig{URL: "https://webhook.local", TokenFile: token, CAFile: filepath.Join(t.TempDir(), "missing")}); err == nil {
		t.Error("a missing CA file was accepted")
	}
	bad := filepath.Join(t.TempDir(), "ca.pem")
	_ = os.WriteFile(bad, []byte("not a certificate"), 0o600)
	if _, err := NewWebhookApprovals(WebhookConfig{URL: "https://webhook.local", TokenFile: token, CAFile: bad}); err == nil {
		t.Error("a CA file with no certificate was accepted")
	}
	// A server whose certificate the client does not trust never sees the token.
	var seen atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { seen.Store(true) }))
	defer server.Close()
	pool := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	approvals, err := NewWebhookApprovals(WebhookConfig{URL: server.URL, TokenFile: token, Transport: pool})
	if err != nil {
		t.Fatal(err)
	}
	if _, refusal := approvals.Decide(context.Background(), Person{Username: "a"}, DecisionCall{}); refusal == nil || seen.Load() {
		t.Errorf("a webhook with an untrusted certificate was called (refusal %v)", refusal)
	}
}

// ---- the real webhook on the other end ----

type tokenReviews struct{}

func (tokenReviews) Create(_ context.Context, review *authenticationv1.TokenReview, _ metav1.CreateOptions) (*authenticationv1.TokenReview, error) {
	if len(review.Spec.Audiences) == 0 {
		return &authenticationv1.TokenReview{}, nil // the API server does not accept it for its own audiences
	}
	return &authenticationv1.TokenReview{Status: authenticationv1.TokenReviewStatus{
		Authenticated: true, Audiences: review.Spec.Audiences,
		User: authenticationv1.UserInfo{Username: "system:serviceaccount:kognition-system:kognition-action-server", Extra: map[string]authenticationv1.ExtraValue{
			"authentication.kubernetes.io/pod-name": {"p"}, "authentication.kubernetes.io/pod-uid": {"u"}}},
	}}, nil
}

type accessReviews struct {
	asked []authorizationv1.ResourceAttributes
}

func (a *accessReviews) Create(_ context.Context, review *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	a.asked = append(a.asked, *review.Spec.ResourceAttributes)
	wide := review.Spec.ResourceAttributes.Verb == "*"
	return &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: !wide}}, nil
}

type decisionStore struct {
	workspace, invocation string
	decision              store.RuntimeApprovalDecision
}

func (s *decisionStore) DecideRuntimeApproval(_ context.Context, workspace, invocation string, decision store.RuntimeApprovalDecision) (api.RuntimeApproval, bool, error) {
	s.workspace, s.invocation, s.decision = workspace, invocation, decision
	return api.RuntimeApproval{Status: api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionApproved, ExecutionState: "Pending"}}, true, nil
}

// The client and the webhook's delegated endpoint must agree on the wire: the endpoint decodes strictly,
// so a field it does not know, or a name it does not expect, is a 400 that no mock would show.
func TestClientAndTheRealDelegatedEndpointAgreeOnTheWire(t *testing.T) {
	reviews, decisions := &accessReviews{}, &decisionStore{}
	handler := webhook.NewDelegatedRuntimeApprovalDecisionHandler(webhook.DelegatedApprovalConfig{
		Username: "system:serviceaccount:kognition-system:kognition-action-server", Audience: "kognition-action-server.kognition-system",
	}, tokenReviews{}, reviews, decisions)
	mux := http.NewServeMux()
	mux.Handle(webhook.DelegatedRuntimeApprovalDecisionPath, handler)
	server := httptest.NewTLSServer(mux)
	defer server.Close()
	token := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(token, []byte("projected"), 0o600)
	approvals, err := NewWebhookApprovals(WebhookConfig{URL: server.URL, TokenFile: token, Transport: server.Client().Transport})
	if err != nil {
		t.Fatal(err)
	}

	name, invocation := approvalID()
	outcome, refusal := approvals.Decide(context.Background(), Person{Username: "alice@example.com", UID: "uid-1", Groups: []string{"approvers"}},
		DecisionCall{Namespace: "team-a", Name: name, InvocationID: invocation, Decision: "approve", ExpectedResourceVersion: 7})
	if refusal != nil {
		t.Fatalf("the webhook refused what the client sent: %+v (%v)", refusal, refusal.Cause)
	}
	if outcome.DecisionState != api.RuntimeApprovalDecisionApproved || outcome.ExecutionState != "Pending" {
		t.Errorf("outcome %+v", outcome)
	}
	if decisions.workspace != "team-a" || decisions.invocation != invocation || decisions.decision.Subject != "alice@example.com" || decisions.decision.Channel != runtimeapproval.ChannelActionAPI {
		t.Errorf("the webhook recorded %+v for %s/%s", decisions.decision, decisions.workspace, decisions.invocation)
	}
	// A person's identity the webhook cannot accept is refused as invalid, not as the caller's fault of a server.
	_, refusal = approvals.Decide(context.Background(), Person{Username: "system:serviceaccount:a:b"}, DecisionCall{Namespace: "team-a", Name: name, InvocationID: invocation, Decision: "approve", ExpectedResourceVersion: 7})
	if refusal == nil || refusal.Kind != actionrules.KindInvalid {
		t.Errorf("a service account as the person: %v", refusal)
	}
}
