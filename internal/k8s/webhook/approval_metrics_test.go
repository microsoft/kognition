// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	authenticationv1 "k8s.io/api/authentication/v1"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

// The bearer-token endpoints are retired by criteria, not by date (ADR-0035, OD-7g), and one criterion
// is that nobody uses them for a period the owners set. That needs a number the cluster keeps, by the
// kind of credential, so the line in the log is not the only record.

func countOf(endpoint, channel, credential, code string) float64 {
	return testutil.ToFloat64(approvalRequests().WithLabelValues(endpoint, channel, credential, code))
}

func TestApprovalEndpointsCountEveryCallByTheCredentialThatMadeIt(t *testing.T) {
	serviceAccount := &authenticationv1.TokenReview{Status: authenticationv1.TokenReviewStatus{
		Authenticated: true, User: authenticationv1.UserInfo{Username: "system:serviceaccount:team-a:automation"},
	}}
	post := func(handler http.Handler, path string, body map[string]any, token string) {
		payload, _ := json.Marshal(body)
		request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(payload))
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}
	reconcileBody := map[string]any{"namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", "inv-1"), "invocationID": "inv-1",
		"disposition": runtimeapproval.ExecutionDispositionReconciledCompleted, "evidenceRef": "ticket://incident-42", "expectedResourceVersion": 7}
	bearer, delegated := runtimeapproval.ChannelBearerToken, runtimeapproval.ChannelActionAPI

	for name, test := range map[string]struct {
		call                                func(e loggedEndpoints)
		endpoint, channel, credential, code string
	}{
		"a person's token decides": {
			call:     func(e loggedEndpoints) { post(e.decision, RuntimeApprovalDecisionPath, decisionBody(7), "tok") },
			endpoint: RuntimeApprovalDecisionPath, channel: bearer, credential: "person", code: "200",
		},
		"a person's token reconciles": {
			call:     func(e loggedEndpoints) { post(e.reconcile, RuntimeApprovalReconciliationPath, reconcileBody, "tok") },
			endpoint: RuntimeApprovalReconciliationPath, channel: bearer, credential: "person", code: "200",
		},
		"a service account's token": {
			call: func(e loggedEndpoints) {
				e.tokens.response = serviceAccount
				post(e.decision, RuntimeApprovalDecisionPath, decisionBody(7), "tok")
			},
			endpoint: RuntimeApprovalDecisionPath, channel: bearer, credential: "service-account", code: "200",
		},
		"a token the cluster refuses": {
			call: func(e loggedEndpoints) {
				e.tokens.response = &authenticationv1.TokenReview{}
				post(e.decision, RuntimeApprovalDecisionPath, decisionBody(7), "tok")
			},
			endpoint: RuntimeApprovalDecisionPath, channel: bearer, credential: "rejected", code: "401",
		},
		"no credential at all": {
			call:     func(e loggedEndpoints) { post(e.decision, RuntimeApprovalDecisionPath, decisionBody(7), "") },
			endpoint: RuntimeApprovalDecisionPath, channel: bearer, credential: "none", code: "401",
		},
		"a malformed request, before any credential is looked at": {
			call: func(e loggedEndpoints) {
				post(e.decision, RuntimeApprovalDecisionPath, map[string]any{"namespace": "team-a"}, "tok")
			},
			endpoint: RuntimeApprovalDecisionPath, channel: bearer, credential: "none", code: "400",
		},
		"the action server's relayed decision": {
			call: func(e loggedEndpoints) {
				post(e.delegated, DelegatedRuntimeApprovalDecisionPath, delegatedDecisionBody(attestedPerson("carol"), "inv-1", 7), "projected-token")
			},
			endpoint: DelegatedRuntimeApprovalDecisionPath, channel: delegated, credential: "action-server", code: "200",
		},
		"a relayed decision with no token at all": {
			call: func(e loggedEndpoints) {
				refusing := NewDelegatedRuntimeApprovalDecisionHandler(delegatedTestConfig(), &recordingTokenReviewer{response: &authenticationv1.TokenReview{}}, e.access, e.store)
				post(refusing, DelegatedRuntimeApprovalDecisionPath, delegatedDecisionBody(attestedPerson("carol"), "inv-1", 7), "")
			},
			endpoint: DelegatedRuntimeApprovalDecisionPath, channel: delegated, credential: "none", code: "401",
		},
		"a relayed decision with a token that is not the server's": {
			call: func(e loggedEndpoints) {
				refusing := NewDelegatedRuntimeApprovalDecisionHandler(delegatedTestConfig(), &recordingTokenReviewer{response: &authenticationv1.TokenReview{}}, e.access, e.store)
				post(refusing, DelegatedRuntimeApprovalDecisionPath, delegatedDecisionBody(attestedPerson("carol"), "inv-1", 7), "not-the-server")
			},
			endpoint: DelegatedRuntimeApprovalDecisionPath, channel: delegated, credential: "rejected", code: "401",
		},
	} {
		t.Run(name, func(t *testing.T) {
			before := countOf(test.endpoint, test.channel, test.credential, test.code)
			e := loggedSetup(true, nil)
			test.call(e)
			if got := countOf(test.endpoint, test.channel, test.credential, test.code) - before; got != 1 {
				t.Fatalf("%s %s %s %s counted %v times, want once", test.endpoint, test.channel, test.credential, test.code, got)
			}
		})
	}
}

// A call that ends in a panic is still a call. net/http recovers it and answers nothing countable, so
// without this the use that mattered most, a handler that failed after the credential was accepted,
// would leave no trace in the number the retirement is judged by.
func TestApprovalCounterCountsACallWhoseHandlerPanicsAndLetsThePanicThrough(t *testing.T) {
	const endpoint = "/runtimeapprovals/test-panic"
	before := countOf(endpoint, runtimeapproval.ChannelBearerToken, credentialPerson, "500")
	logger := newApprovalLogger(endpoint, runtimeapproval.ChannelBearerToken)
	request := httptest.NewRequest(http.MethodPost, endpoint, nil)

	recovered := func() (value any) {
		defer func() { value = recover() }()
		logger.serve(httptest.NewRecorder(), request, func(_ http.ResponseWriter, _ *http.Request, trace *approvalTrace) {
			trace.credential = credentialPerson
			panic("boom")
		})
		return nil
	}()
	if recovered != "boom" {
		t.Fatalf("the panic did not reach the server: %v", recovered)
	}
	if got := countOf(endpoint, runtimeapproval.ChannelBearerToken, credentialPerson, "500") - before; got != 1 {
		t.Fatalf("the panicking call was counted %v times, want once", got)
	}
}

// The counter says how often, and cannot say whether anything happened in a period: a series starts at
// its first call, and a pod that has been idle for months still exposes the old total. What the
// retirement asks is "has anyone called in the last N days", so each call also stamps the time.
func TestApprovalEndpointsStampTheTimeOfTheLastCallByKindOfCredential(t *testing.T) {
	stamp := func(endpoint, channel, credential string) float64 {
		return testutil.ToFloat64(approvalLastRequest().WithLabelValues(endpoint, channel, credential))
	}
	e := loggedSetup(true, nil)
	payload, _ := json.Marshal(decisionBody(7))
	call := func() {
		request := httptest.NewRequest(http.MethodPost, RuntimeApprovalDecisionPath, bytes.NewReader(payload))
		request.Header.Set("Authorization", "Bearer tok")
		e.decision.ServeHTTP(httptest.NewRecorder(), request)
	}

	serviceAccountBefore := stamp(RuntimeApprovalDecisionPath, runtimeapproval.ChannelBearerToken, credentialServiceAccount)
	started := time.Now()
	call()
	first := stamp(RuntimeApprovalDecisionPath, runtimeapproval.ChannelBearerToken, credentialPerson)
	if first < float64(started.Unix()) || first > float64(time.Now().Unix())+1 {
		t.Fatalf("last-call time = %v, want the time of the call (%v)", first, started.Unix())
	}
	// A different kind of credential has its own stamp, which this call must not have moved.
	if got := stamp(RuntimeApprovalDecisionPath, runtimeapproval.ChannelBearerToken, credentialServiceAccount); got != serviceAccountBefore {
		t.Fatalf("a person's call moved the service-account stamp from %v to %v", serviceAccountBefore, got)
	}
	time.Sleep(1100 * time.Millisecond)
	call()
	if second := stamp(RuntimeApprovalDecisionPath, runtimeapproval.ChannelBearerToken, credentialPerson); second <= first {
		t.Fatalf("a later call left the stamp at %v (was %v)", second, first)
	}
}

// A person is a label's value only as the kind of credential. The username, UID and groups are not
// recorded, because a metric label is not access controlled the way the audit log is.
func TestApprovalCounterNeverCarriesWhoTheCallerWas(t *testing.T) {
	e := loggedSetup(true, nil)
	payload, _ := json.Marshal(decisionBody(7))
	request := httptest.NewRequest(http.MethodPost, RuntimeApprovalDecisionPath, bytes.NewReader(payload))
	request.Header.Set("Authorization", "Bearer s3cret-bearer-token")
	e.decision.ServeHTTP(httptest.NewRecorder(), request)

	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, family := range families {
		if family.GetName() != "kognition_runtime_approval_requests_total" {
			continue
		}
		found = true
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				for _, secret := range []string{"alice", "alice-uid", "approvers", "s3cret-bearer-token", "team-a", "inv-1"} {
					if strings.Contains(label.GetValue(), secret) {
						t.Errorf("label %s=%q carries %q", label.GetName(), label.GetValue(), secret)
					}
				}
			}
		}
	}
	if !found {
		t.Fatal("kognition_runtime_approval_requests_total is not registered on the controller registry that the metrics endpoint serves")
	}
}
