// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

// Paths of the resource webhook's delegated endpoints (internal/k8s/webhook/delegated_approval.go).
const (
	delegatedDecisionPath       = "/runtimeapprovals/delegated/decision"
	delegatedReconciliationPath = "/runtimeapprovals/delegated/reconcile"

	maxWebhookAnswerBytes = 1 << 20
)

// Person is the identity the aggregator forwarded, as the server relays it to the webhook, which
// asks the cluster what that person may do. The server holds no keys and writes nothing itself.
type Person struct {
	Username string              `json:"username"`
	UID      string              `json:"uid"`
	Groups   []string            `json:"groups"`
	Extra    map[string][]string `json:"extra"`
}

// DecisionCall is what the server asks the webhook to record for a person.
type DecisionCall struct {
	Namespace, Name, InvocationID, Decision string
	ExpectedResourceVersion                 int64
}

// ReconciliationCall is what the server asks the webhook to record for a person.
type ReconciliationCall struct {
	Namespace, Name, InvocationID, Disposition, EvidenceRef string
	ExpectedResourceVersion                                 int64
}

// ApprovalOutcome is what the webhook reports back, and all of it the API passes on: where the
// approval stands. Its resource version, binding and evidence stay with the approval.
type ApprovalOutcome struct {
	DecisionState        string
	ExecutionState       string
	ExecutionDisposition string
}

// Approvals records a person's decision or reconciliation of a RuntimeApproval through the resource
// webhook (ADR-0035, OD-7k). A refusal is the webhook's own, mapped to the kind of refusal it was.
type Approvals interface {
	Decide(ctx context.Context, person Person, call DecisionCall) (ApprovalOutcome, *actionrules.Error)
	Reconcile(ctx context.Context, person Person, call ReconciliationCall) (ApprovalOutcome, *actionrules.Error)
}

// WebhookConfig configures the client for the resource webhook.
type WebhookConfig struct {
	// URL is the webhook's base address, for example https://kognition-webhook.<namespace>.svc:9443.
	URL string
	// CAFile is the webhook's CA certificate: the server verifies the webhook with it and never
	// skips verification. It holds no key.
	CAFile string
	// TokenFile is the projected service-account token minted for the webhook's own audience. It is
	// read on every call, because the kubelet rotates it.
	TokenFile string
	// Timeout bounds one call. Zero means the request's own deadline only.
	Timeout time.Duration
	// Transport replaces the TLS transport, for tests.
	Transport http.RoundTripper
}

type webhookApprovals struct {
	url       string
	tokenFile string
	client    *http.Client
}

// NewWebhookApprovals builds the client. It refuses a configuration that would send a token over a
// connection it does not verify.
func NewWebhookApprovals(cfg WebhookConfig) (Approvals, error) {
	base := strings.TrimRight(cfg.URL, "/")
	if !strings.HasPrefix(base, "https://") {
		return nil, errors.New("the resource webhook's address must be an https URL")
	}
	if cfg.TokenFile == "" {
		return nil, errors.New("the projected token file is required")
	}
	transport := cfg.Transport
	if transport == nil {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read the webhook's CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("the webhook's CA file holds no certificate")
		}
		transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, ResponseHeaderTimeout: 30 * time.Second}
	}
	return &webhookApprovals{url: base, tokenFile: cfg.TokenFile, client: &http.Client{
		Transport: transport, Timeout: cfg.Timeout,
		// A redirect would send the server's token somewhere the operator did not configure.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

type webhookDecisionBody struct {
	Identity                Person `json:"identity"`
	Namespace               string `json:"namespace"`
	Name                    string `json:"name"`
	InvocationID            string `json:"invocationID"`
	Decision                string `json:"decision"`
	ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
}

type webhookReconciliationBody struct {
	Identity                Person `json:"identity"`
	Namespace               string `json:"namespace"`
	Name                    string `json:"name"`
	InvocationID            string `json:"invocationID"`
	Disposition             string `json:"disposition"`
	EvidenceRef             string `json:"evidenceRef"`
	ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
}

func (w *webhookApprovals) Decide(ctx context.Context, person Person, call DecisionCall) (ApprovalOutcome, *actionrules.Error) {
	return w.post(ctx, delegatedDecisionPath, webhookDecisionBody{
		Identity: person, Namespace: call.Namespace, Name: call.Name, InvocationID: call.InvocationID,
		Decision: call.Decision, ExpectedResourceVersion: call.ExpectedResourceVersion,
	})
}

func (w *webhookApprovals) Reconcile(ctx context.Context, person Person, call ReconciliationCall) (ApprovalOutcome, *actionrules.Error) {
	return w.post(ctx, delegatedReconciliationPath, webhookReconciliationBody{
		Identity: person, Namespace: call.Namespace, Name: call.Name, InvocationID: call.InvocationID,
		Disposition: call.Disposition, EvidenceRef: call.EvidenceRef, ExpectedResourceVersion: call.ExpectedResourceVersion,
	})
}

func (w *webhookApprovals) post(ctx context.Context, path string, body any) (ApprovalOutcome, *actionrules.Error) {
	unavailable := func(cause error) (ApprovalOutcome, *actionrules.Error) {
		return ApprovalOutcome{}, &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "the approval could not be recorded", Cause: cause}
	}
	token, err := os.ReadFile(w.tokenFile)
	if err != nil || strings.TrimSpace(string(token)) == "" {
		return unavailable(fmt.Errorf("read the projected token: %w", err))
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return ApprovalOutcome{}, &actionrules.Error{Kind: actionrules.KindInternal, Message: "the approval could not be recorded", Cause: err}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url+path, bytes.NewReader(payload))
	if err != nil {
		return unavailable(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	response, err := w.client.Do(request)
	if err != nil {
		return unavailable(err)
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxWebhookAnswerBytes+1))
	if err != nil || len(raw) > maxWebhookAnswerBytes {
		return unavailable(fmt.Errorf("read the webhook's answer: %v", err))
	}
	if response.StatusCode == http.StatusOK {
		var approval struct {
			Status struct {
				DecisionState        string `json:"decisionState"`
				ExecutionState       string `json:"executionState"`
				ExecutionDisposition string `json:"executionDisposition"`
			} `json:"status"`
		}
		if err := json.Unmarshal(raw, &approval); err != nil {
			return unavailable(fmt.Errorf("decode the webhook's answer: %w", err))
		}
		s := approval.Status
		return ApprovalOutcome{DecisionState: s.DecisionState, ExecutionState: s.ExecutionState, ExecutionDisposition: s.ExecutionDisposition}, nil
	}
	return ApprovalOutcome{}, webhookRefusal(response, raw)
}

// webhookRefusal maps the webhook's answer to the refusal it stands for. What the webhook says in its
// body is for the caller only where it is about the caller (a version, a missing approval, a denied
// right); a failure on the server's own side is never told as the caller's.
func webhookRefusal(response *http.Response, raw []byte) *actionrules.Error {
	message := strings.TrimSpace(string(raw))
	if len(message) > 256 {
		message = message[:256]
	}
	cause := fmt.Errorf("the resource webhook answered %d: %s", response.StatusCode, message)
	switch response.StatusCode {
	case http.StatusBadRequest:
		return &actionrules.Error{Kind: actionrules.KindInvalid, Message: neutralOr(message, "the request was refused as invalid"), Cause: cause}
	case http.StatusForbidden:
		return &actionrules.Error{Kind: actionrules.KindForbidden, Message: neutralOr(message, "forbidden"), Cause: cause}
	case http.StatusNotFound:
		// Only the decider's own answer is about the approval. Any other 404 is the webhook not serving
		// the delegated routes (they are registered only with an audit log and a facts reader), which is
		// the platform's fault and not a wrong name.
		if !strings.HasPrefix(message, "RuntimeApproval not found") {
			return &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "the approval could not be recorded", Cause: cause}
		}
		return &actionrules.Error{Kind: actionrules.KindNotFound, Message: "the approval was not found", Cause: cause}
	case http.StatusConflict:
		return &actionrules.Error{Kind: actionrules.KindConflict, Message: neutralOr(message, "the approval has changed or is already decided"), Cause: cause}
	case http.StatusTooManyRequests:
		wait := time.Minute
		if seconds, err := strconv.Atoi(response.Header.Get("Retry-After")); err == nil && seconds > 0 {
			wait = time.Duration(seconds) * time.Second
		}
		return &actionrules.Error{Kind: actionrules.KindRateLimited, Message: "too many attempts on this approval; try again later", RetryAfter: wait, Cause: cause}
	case http.StatusUnauthorized:
		// The webhook did not accept the server's own token: that is the platform's fault, not the caller's.
		return &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "the approval could not be recorded", Cause: cause}
	case http.StatusInternalServerError:
		return &actionrules.Error{Kind: actionrules.KindInternal, Message: "the approval could not be recorded", Cause: cause}
	}
	return &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "the approval could not be recorded", Cause: cause}
}

// neutralOr is the webhook's message when it is plain text about the caller's request, and the
// fallback when it is empty.
func neutralOr(message, fallback string) string {
	if message == "" || !actionrules.PrintableText(message) {
		return fallback
	}
	return message
}

type decisionRequest struct {
	metav1.TypeMeta `json:",inline"`
	Metadata        createMeta   `json:"metadata"`
	Spec            decisionSpec `json:"spec"`
}

type decisionSpec struct {
	ApprovalName            string `json:"approvalName"`
	InvocationID            string `json:"invocationID"`
	Decision                string `json:"decision"`
	ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
}

type reconciliationRequest struct {
	metav1.TypeMeta `json:",inline"`
	Metadata        createMeta         `json:"metadata"`
	Spec            reconciliationSpec `json:"spec"`
}

type reconciliationSpec struct {
	ApprovalName            string `json:"approvalName"`
	InvocationID            string `json:"invocationID"`
	Disposition             string `json:"disposition"`
	EvidenceRef             string `json:"evidenceRef"`
	ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
}

// commandResult is what a command answers: where the approval stands. A command is not read back; the
// RuntimeApproval is, by the roles that already read it.
type commandResult struct {
	metav1.TypeMeta `json:",inline"`
	Metadata        objectMeta    `json:"metadata"`
	Spec            any           `json:"spec"`
	Status          commandStatus `json:"status"`
}

type commandStatus struct {
	DecisionState        string `json:"decisionState,omitempty"`
	ExecutionState       string `json:"executionState,omitempty"`
	ExecutionDisposition string `json:"executionDisposition,omitempty"`
}

func person(caller actionrules.Caller) Person {
	return Person{Username: caller.Username, UID: caller.UID, Groups: append([]string(nil), caller.Groups...), Extra: caller.Extra}
}

func (h *resources) decide(c *actionCall) *actionrules.Error {
	if h.approvals == nil {
		return &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "approvals are not configured on this server"}
	}
	var request decisionRequest
	if refusal := c.readObject(&request); refusal != nil {
		return refusal
	}
	if refusal := c.checkEnvelope(request.TypeMeta, kindDecision, request.Metadata); refusal != nil {
		return refusal
	}
	spec := request.Spec
	// The shared rules judge the target and the decision before anything is relayed, exactly as the
	// webhook's own endpoints do, so a malformed call never reaches the webhook.
	rules := actionrules.ApprovalRequest{Namespace: c.namespace, Name: spec.ApprovalName, InvocationID: spec.InvocationID, Decision: spec.Decision,
		ExpectedResourceVersion: spec.ExpectedResourceVersion, Channel: runtimeapproval.ChannelActionAPI}
	if _, refusal := rules.Validate(); refusal != nil {
		return refusal
	}
	if !validOwner(c.caller) {
		return &actionrules.Error{Kind: actionrules.KindUnauthenticated, Message: "deciding an approval requires an authenticated user"}
	}
	outcome, refusal := h.approvals.Decide(c.r.Context(), person(c.caller), DecisionCall{
		Namespace: c.namespace, Name: spec.ApprovalName, InvocationID: spec.InvocationID, Decision: spec.Decision, ExpectedResourceVersion: spec.ExpectedResourceVersion,
	})
	if refusal != nil {
		return refusal
	}
	return c.respond(201, commandResult{
		TypeMeta: metav1.TypeMeta{Kind: kindDecision, APIVersion: groupVersion},
		Metadata: objectMeta{Namespace: c.namespace}, Spec: spec,
		Status: commandStatus{DecisionState: outcome.DecisionState, ExecutionState: outcome.ExecutionState, ExecutionDisposition: outcome.ExecutionDisposition},
	})
}

func (h *resources) reconcile(c *actionCall) *actionrules.Error {
	if h.approvals == nil {
		return &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "approvals are not configured on this server"}
	}
	var request reconciliationRequest
	if refusal := c.readObject(&request); refusal != nil {
		return refusal
	}
	if refusal := c.checkEnvelope(request.TypeMeta, kindReconciliation, request.Metadata); refusal != nil {
		return refusal
	}
	spec := request.Spec
	rules := actionrules.ReconcileRequest{Namespace: c.namespace, Name: spec.ApprovalName, InvocationID: spec.InvocationID, Disposition: spec.Disposition,
		EvidenceRef: spec.EvidenceRef, ExpectedResourceVersion: spec.ExpectedResourceVersion, Channel: runtimeapproval.ChannelActionAPI}
	if refusal := rules.Validate(); refusal != nil {
		return refusal
	}
	if !validOwner(c.caller) {
		return &actionrules.Error{Kind: actionrules.KindUnauthenticated, Message: "reconciling an approval requires an authenticated user"}
	}
	outcome, refusal := h.approvals.Reconcile(c.r.Context(), person(c.caller), ReconciliationCall{
		Namespace: c.namespace, Name: spec.ApprovalName, InvocationID: spec.InvocationID, Disposition: spec.Disposition,
		EvidenceRef: spec.EvidenceRef, ExpectedResourceVersion: spec.ExpectedResourceVersion,
	})
	if refusal != nil {
		return refusal
	}
	return c.respond(201, commandResult{
		TypeMeta: metav1.TypeMeta{Kind: kindReconciliation, APIVersion: groupVersion},
		Metadata: objectMeta{Namespace: c.namespace}, Spec: spec,
		Status: commandStatus{DecisionState: outcome.DecisionState, ExecutionState: outcome.ExecutionState, ExecutionDisposition: outcome.ExecutionDisposition},
	})
}
