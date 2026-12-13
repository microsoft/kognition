// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"go.uber.org/zap"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

// The delegated endpoints are how the aggregated action server (ADR-0035) records a person's
// decision or reconciliation of a RuntimeApproval without holding the binding keys or becoming a
// second writer: it authenticates to this webhook as itself, says who the person is, and the
// webhook does what it does for a bearer token, with the same shared rules and its own authority.
const (
	DelegatedRuntimeApprovalDecisionPath       = "/runtimeapprovals/delegated/decision"
	DelegatedRuntimeApprovalReconciliationPath = "/runtimeapprovals/delegated/reconcile"

	maxDelegatedRequestBytes = 64 << 10

	podNameExtraKey = "authentication.kubernetes.io/pod-name"
	podUIDExtraKey  = "authentication.kubernetes.io/pod-uid"

	// What a forwarded identity may carry. The aggregator forwards what the identity provider issued,
	// so the limits are generous; they only bound what one request makes the webhook hold and send on.
	maxAttestedUsername    = 512
	maxAttestedUID         = 256
	maxAttestedGroups      = 256
	maxAttestedGroup       = 512
	maxAttestedExtraKeys   = 64
	maxAttestedExtraKey    = 256
	maxAttestedExtraValues = 64
	maxAttestedExtraValue  = 1024
)

// DelegatedApprovalConfig names the one identity that may call the delegated endpoints and the
// audience its token must have been minted for. Both are required: with either missing the
// endpoints are not registered at all.
type DelegatedApprovalConfig struct {
	// Username is the action server's service account, as the API server names it:
	// system:serviceaccount:<namespace>:<name>.
	Username string
	// Audience is the audience of the projected token the server presents. It must be the server's
	// own: a token that the API server also accepts for its own audiences is refused at request
	// time (see authenticate), whatever those audiences are.
	Audience string
}

// Valid reports whether both values are well formed.
func (c DelegatedApprovalConfig) Valid() bool {
	parts := strings.Split(c.Username, ":")
	if len(parts) != 4 || parts[0] != "system" || parts[1] != "serviceaccount" || parts[2] == "" || parts[3] == "" {
		return false
	}
	// A URL audience is refused early, as a configuration mistake: the API server's default audience
	// is the issuer URL. This is a convenience; the request-time check is what separates the two.
	return c.Audience != "" && c.Audience == strings.TrimSpace(c.Audience) && !strings.ContainsAny(c.Audience, " \t\r\n") && !strings.Contains(c.Audience, "://")
}

// actionServerAuthenticator proves that a call comes from the action server's pod. TokenReview is
// asked for the server's audience, so the API server itself refuses a token minted for another one;
// the audience it reports back is checked again, the username must be exactly the configured
// account, and the token must be bound to a pod, which a long-lived secret token or a token minted
// without a bound object is not.
type actionServerAuthenticator struct {
	tokenReviews tokenReviewer
	config       DelegatedApprovalConfig
}

func (a actionServerAuthenticator) authenticate(ctx context.Context, authorization string) *actionrules.Error {
	token := bearerToken(authorization)
	if token == "" {
		return &actionrules.Error{Kind: actionrules.KindUnauthenticated, Message: "authentication required"}
	}
	review, err := a.tokenReviews.Create(ctx, &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{
		Token: token, Audiences: []string{a.config.Audience},
	}}, metav1.CreateOptions{})
	if err != nil {
		return &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "authentication unavailable", Cause: err}
	}
	invalid := &actionrules.Error{Kind: actionrules.KindUnauthenticated, Message: "invalid credentials"}
	if review == nil || !review.Status.Authenticated || review.Status.User.Username == "" || !containsString(review.Status.Audiences, a.config.Audience) {
		return invalid
	}
	if review.Status.User.Username != a.config.Username {
		return &actionrules.Error{Kind: actionrules.KindForbidden, Message: "forbidden"}
	}
	if !boundToPod(review.Status.User.Extra) {
		return invalid
	}
	// The audience is the server's own only if the API server would not accept the same token for its
	// own audiences. The webhook cannot know those (they are whatever the cluster configured, and
	// can be an ordinary name), so it asks: a review with no audience is judged against them. A token
	// that also authenticates there is the account's ordinary API credential, which anyone who can
	// read the pod's mounted token holds, and is refused. A cluster that sets its API audiences to
	// the server's therefore refuses every call, which is visible, instead of accepting them all.
	apiReview, err := a.tokenReviews.Create(ctx, &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{Token: token}}, metav1.CreateOptions{})
	if err != nil || apiReview == nil {
		return &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "authentication unavailable", Cause: err}
	}
	if apiReview.Status.Authenticated {
		return invalid
	}
	return nil
}

func boundToPod(extra map[string]authenticationv1.ExtraValue) bool {
	for _, key := range []string{podNameExtraKey, podUIDExtraKey} {
		values := extra[key]
		if len(values) == 0 || values[0] == "" {
			return false
		}
	}
	return true
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// attestedIdentity is the person the action server says made the request, as the aggregator
// forwarded it to the server. The webhook trusts the server for who it is, and asks the cluster
// what that person may do.
type attestedIdentity struct {
	Username string              `json:"username"`
	UID      string              `json:"uid"`
	Groups   []string            `json:"groups"`
	Extra    map[string][]string `json:"extra"`
}

func (i *attestedIdentity) caller() (actionrules.Caller, *actionrules.Error) {
	invalid := &actionrules.Error{Kind: actionrules.KindInvalid, Message: "invalid identity"}
	if i == nil || i.Username == "" || i.Username != strings.TrimSpace(i.Username) || len(i.Username) > maxAttestedUsername ||
		strings.HasPrefix(i.Username, "system:") || !actionrules.PrintableText(i.Username) ||
		len(i.UID) > maxAttestedUID || !actionrules.PrintableText(i.UID) || len(i.Groups) > maxAttestedGroups || len(i.Extra) > maxAttestedExtraKeys {
		return actionrules.Caller{}, invalid
	}
	for _, group := range i.Groups {
		if group == "" || len(group) > maxAttestedGroup || group == "system:masters" || group == "system:unauthenticated" || !actionrules.PrintableText(group) {
			return actionrules.Caller{}, invalid
		}
	}
	extra := make(map[string][]string, len(i.Extra))
	for key, values := range i.Extra {
		if key == "" || len(key) > maxAttestedExtraKey || len(values) > maxAttestedExtraValues {
			return actionrules.Caller{}, invalid
		}
		for _, value := range values {
			if len(value) > maxAttestedExtraValue {
				return actionrules.Caller{}, invalid
			}
		}
		extra[key] = append([]string(nil), values...)
	}
	return actionrules.Caller{Username: i.Username, UID: i.UID, Groups: append([]string(nil), i.Groups...), Extra: extra}, nil
}

// readDelegatedRequest enforces what every delegated call shares: POST only, no dry run, a bounded
// body decoded strictly. It writes the refusal itself and reports whether the caller may go on.
// A dry run is refused because a handler that ignored it would let `kubectl create
// --dry-run=server` commit a decision.
func readDelegatedRequest(response http.ResponseWriter, request *http.Request, trace *approvalTrace, into any) bool {
	if request.Method != http.MethodPost {
		response.Header().Set("Allow", http.MethodPost)
		trace.refuse(response, http.StatusMethodNotAllowed, "method not allowed", "method not allowed", nil)
		return false
	}
	// URL.Query() drops a malformed pair without a word, so `?dryRun=All%ZZ` or `?dryRun=All;x=1`
	// would leave no dryRun key and the request would be committed. Parse the raw query and refuse
	// one that does not parse.
	query, err := url.ParseQuery(request.URL.RawQuery)
	if err != nil {
		trace.refuse(response, http.StatusBadRequest, "invalid request", "malformed query", nil)
		return false
	}
	for key := range query {
		if strings.EqualFold(key, "dryRun") {
			trace.refuse(response, http.StatusBadRequest, "dryRun is not supported", "dry run refused", nil)
			return false
		}
	}
	raw, err := io.ReadAll(io.LimitReader(request.Body, maxDelegatedRequestBytes+1))
	if err != nil || len(raw) > maxDelegatedRequestBytes {
		trace.refuse(response, http.StatusBadRequest, "invalid request", "malformed request", err)
		return false
	}
	if err := runtimeapproval.DecodeStrictJSON(raw, into); err != nil {
		trace.refuse(response, http.StatusBadRequest, "invalid request", "malformed request", nil)
		return false
	}
	return true
}

type delegatedDecisionRequest struct {
	Identity *attestedIdentity `json:"identity"`
	runtimeApprovalDecisionRequest
}

// DelegatedRuntimeApprovalDecisionHandler records a person's decision on behalf of the action server.
type DelegatedRuntimeApprovalDecisionHandler struct {
	authenticator actionServerAuthenticator
	decider       *actionrules.ApprovalDecider
	log           approvalLogger
}

// NewDelegatedRuntimeApprovalDecisionHandler builds the handler. The action server's own account is
// always a forbidden subject, so it can never be the decider whatever it attests.
func NewDelegatedRuntimeApprovalDecisionHandler(config DelegatedApprovalConfig, tokenReviews tokenReviewer, accessReviews subjectAccessReviewer, decisionStore runtimeApprovalDecisionStore, forbiddenSubjects ...string) *DelegatedRuntimeApprovalDecisionHandler {
	return &DelegatedRuntimeApprovalDecisionHandler{
		authenticator: actionServerAuthenticator{tokenReviews: tokenReviews, config: config},
		decider:       actionrules.NewApprovalDecider(actionrules.WithoutClusterAdministrators(decisionReviewer{accessReviews}), decisionStore, append(append([]string(nil), forbiddenSubjects...), config.Username)...),
		log:           newApprovalLogger(DelegatedRuntimeApprovalDecisionPath, runtimeapproval.ChannelActionAPI),
	}
}

// WithLogger makes the handler write one line per call to the webhook's own log (see approval_log.go).
// Without one it logs nowhere.
func (h *DelegatedRuntimeApprovalDecisionHandler) WithLogger(logger *zap.Logger) *DelegatedRuntimeApprovalDecisionHandler {
	h.log = h.log.withLogger(logger)
	return h
}

// WithAttemptLimit bounds how many calls one person may have recorded against one approval, and how
// many anyone may, which is what bounds a server that can name any person it likes.
func (h *DelegatedRuntimeApprovalDecisionHandler) WithAttemptLimit(limiter actionrules.AttemptLimiter) *DelegatedRuntimeApprovalDecisionHandler {
	h.decider.WithAttemptLimit(limiter)
	return h
}

// WithFacts makes the handler record, with each decision, whether the person the action server
// attests owns the invocation the approval was raised for, and refuse the owner where the approval's
// policy requires an independent approver.
func (h *DelegatedRuntimeApprovalDecisionHandler) WithFacts(facts actionrules.ApprovalFactsLookup) *DelegatedRuntimeApprovalDecisionHandler {
	h.decider.WithFacts(facts)
	return h
}

// WithAudit makes the handler record each authorized decision, and each refusal of one, in the
// platform's audit log before anything is written, naming the action server's account as the actor.
func (h *DelegatedRuntimeApprovalDecisionHandler) WithAudit(audit actionrules.AuditSink) *DelegatedRuntimeApprovalDecisionHandler {
	h.decider.WithAudit(audit)
	return h
}

func (h *DelegatedRuntimeApprovalDecisionHandler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	h.log.serve(response, request, h.serve)
}

func (h *DelegatedRuntimeApprovalDecisionHandler) serve(response http.ResponseWriter, request *http.Request, trace *approvalTrace) {
	var input delegatedDecisionRequest
	if !readDelegatedRequest(response, request, trace, &input) {
		return
	}
	decisionRequest := actionrules.ApprovalRequest{
		Namespace: input.Namespace, Name: input.Name, InvocationID: input.InvocationID, Decision: input.Decision, ExpectedResourceVersion: input.ExpectedResourceVersion,
		Channel: runtimeapproval.ChannelActionAPI,
	}
	if _, refusal := decisionRequest.Validate(); refusal != nil {
		trace.refuseWith(response, refusal)
		return
	}
	trace.target(input.Namespace, input.Name)
	caller, refusal := input.Identity.caller()
	if refusal != nil {
		trace.refuseWith(response, refusal)
		return
	}
	serverRefusal := h.authenticator.authenticate(request.Context(), request.Header.Get("Authorization"))
	trace.noteServerCredential(serverRefusal, request.Header.Get("Authorization"))
	if serverRefusal != nil {
		trace.refuseWith(response, serverRefusal)
		return
	}
	approval, refusal := h.decider.Decide(request.Context(), caller, decisionRequest)
	if refusal != nil {
		trace.refuseWith(response, refusal)
		return
	}
	response.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(response).Encode(approval)
}

type delegatedReconciliationRequest struct {
	Identity *attestedIdentity `json:"identity"`
	runtimeApprovalReconciliationRequest
}

// DelegatedRuntimeApprovalReconciliationHandler records a person's reconciliation on behalf of the
// action server.
type DelegatedRuntimeApprovalReconciliationHandler struct {
	authenticator actionServerAuthenticator
	reconciler    *actionrules.ApprovalReconciler
	log           approvalLogger
}

// NewDelegatedRuntimeApprovalReconciliationHandler builds the handler. As for decisions, the action
// server's own account can never be the person reconciling.
func NewDelegatedRuntimeApprovalReconciliationHandler(config DelegatedApprovalConfig, tokenReviews tokenReviewer, accessReviews subjectAccessReviewer, reconciliationStore runtimeApprovalReconciliationStore, forbiddenSubjects ...string) *DelegatedRuntimeApprovalReconciliationHandler {
	return &DelegatedRuntimeApprovalReconciliationHandler{
		authenticator: actionServerAuthenticator{tokenReviews: tokenReviews, config: config},
		reconciler:    actionrules.NewApprovalReconciler(actionrules.WithoutClusterAdministrators(decisionReviewer{accessReviews}), reconciliationStore, append(append([]string(nil), forbiddenSubjects...), config.Username)...),
		log:           newApprovalLogger(DelegatedRuntimeApprovalReconciliationPath, runtimeapproval.ChannelActionAPI),
	}
}

// WithLogger makes the handler write one line per call to the webhook's own log (see approval_log.go).
// Without one it logs nowhere.
func (h *DelegatedRuntimeApprovalReconciliationHandler) WithLogger(logger *zap.Logger) *DelegatedRuntimeApprovalReconciliationHandler {
	h.log = h.log.withLogger(logger)
	return h
}

// WithAttemptLimit bounds how many reconciliations one person may have recorded against one
// approval, and how many anyone may.
func (h *DelegatedRuntimeApprovalReconciliationHandler) WithAttemptLimit(limiter actionrules.AttemptLimiter) *DelegatedRuntimeApprovalReconciliationHandler {
	h.reconciler.WithAttemptLimit(limiter)
	return h
}

// WithAudit makes the handler record each authorized reconciliation in the platform's audit log
// before it is written, naming the action server's account as the actor.
func (h *DelegatedRuntimeApprovalReconciliationHandler) WithAudit(audit actionrules.AuditSink) *DelegatedRuntimeApprovalReconciliationHandler {
	h.reconciler.WithAudit(audit)
	return h
}

// WithFacts lets the handler see the approval first, as for the bearer-token endpoint.
func (h *DelegatedRuntimeApprovalReconciliationHandler) WithFacts(facts actionrules.ApprovalFactsLookup) *DelegatedRuntimeApprovalReconciliationHandler {
	h.reconciler.WithFacts(facts)
	return h
}

func (h *DelegatedRuntimeApprovalReconciliationHandler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	h.log.serve(response, request, h.serve)
}

func (h *DelegatedRuntimeApprovalReconciliationHandler) serve(response http.ResponseWriter, request *http.Request, trace *approvalTrace) {
	var input delegatedReconciliationRequest
	if !readDelegatedRequest(response, request, trace, &input) {
		return
	}
	reconcileRequest := input.runtimeApprovalReconciliationRequest.rules(runtimeapproval.ChannelActionAPI)
	if refusal := reconcileRequest.Validate(); refusal != nil {
		trace.refuseWith(response, refusal)
		return
	}
	trace.target(input.Namespace, input.Name)
	caller, refusal := input.Identity.caller()
	if refusal != nil {
		trace.refuseWith(response, refusal)
		return
	}
	serverRefusal := h.authenticator.authenticate(request.Context(), request.Header.Get("Authorization"))
	trace.noteServerCredential(serverRefusal, request.Header.Get("Authorization"))
	if serverRefusal != nil {
		trace.refuseWith(response, serverRefusal)
		return
	}
	approval, refusal := h.reconciler.Reconcile(request.Context(), caller, reconcileRequest)
	if refusal != nil {
		trace.refuseWith(response, refusal)
		return
	}
	response.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(response).Encode(approval)
}
