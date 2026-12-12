// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	genericrequest "k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

// The action resources (ADR-0035, decision 12). The server has already authenticated the caller and
// asked the cluster whether they may do what the URL says (NewHandler); what is here is what each
// action does after that.
const (
	kindInvocation     = "AgentInvocation"
	kindDecision       = "RuntimeApprovalDecision"
	kindReconciliation = "RuntimeApprovalReconciliation"

	// Defaults for Limits.
	defaultMaxBodyBytes    = 256 << 10
	defaultMaxMessageBytes = 128 << 10
	defaultMaxInFlight     = 5
	defaultRequestTimeout  = 30 * time.Second
)

// Limits bound what one request may ask of the server and of the platform behind it. Zero values mean
// the defaults.
type Limits struct {
	// MaxBodyBytes is the largest request body read. A larger one is refused with 400.
	MaxBodyBytes int64
	// MaxMessageBytes is the largest prompt an invocation may carry.
	MaxMessageBytes int
	// MaxInFlight is how many invocations one person may have running in a namespace. Each runs a
	// model and costs money. It is a cost bound and not an exact quota: replicas race by a small margin,
	// and the namespace's own quota is the hard cap.
	MaxInFlight int
	// RequestTimeout bounds everything one request asks of the cluster and of the resource webhook.
	RequestTimeout time.Duration
}

func (l Limits) withDefaults() Limits {
	if l.MaxBodyBytes <= 0 {
		l.MaxBodyBytes = defaultMaxBodyBytes
	}
	if l.MaxMessageBytes <= 0 {
		l.MaxMessageBytes = defaultMaxMessageBytes
	}
	if l.MaxInFlight <= 0 {
		l.MaxInFlight = defaultMaxInFlight
	}
	if l.RequestTimeout <= 0 {
		l.RequestTimeout = defaultRequestTimeout
	}
	return l
}

// ResourcesConfig configures the action handlers.
type ResourcesConfig struct {
	// Instances creates and reads the AgentInstances that back invocations. It is required.
	Instances Instances
	// Reviewer answers whether the caller may invoke the Agent they named. It is required, and it
	// must not cache: the invoke right is judged on every call, as admission judges it.
	Reviewer actionrules.Reviewer
	// Approvals records a person's decision or reconciliation through the resource webhook. Nil answers
	// 501 for both approval resources.
	Approvals Approvals
	Logger    *zap.Logger
	Metrics   *Metrics
	Limits    Limits
}

type resources struct {
	instances Instances
	reviewer  actionrules.Reviewer
	approvals Approvals
	logger    *zap.Logger
	metrics   *Metrics
	limits    Limits
}

// NewResources returns the handler for the action resources, to be passed as ServerOptions.Resources.
// It trusts the context it is given: the authenticated user and the request information, which
// NewHandler puts there after the caller's right to do what the URL says has been confirmed.
func NewResources(cfg ResourcesConfig) (http.Handler, error) {
	if cfg.Instances == nil || cfg.Reviewer == nil {
		return nil, errors.New("the action handlers need the cluster's instances and a reviewer")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	return &resources{
		instances: cfg.Instances, reviewer: cfg.Reviewer, approvals: cfg.Approvals,
		logger: logger, metrics: cfg.Metrics, limits: cfg.Limits.withDefaults(),
	}, nil
}

func (h *resources) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	info, hasInfo := genericrequest.RequestInfoFrom(r.Context())
	who, hasUser := genericrequest.UserFrom(r.Context())
	if !hasInfo || !hasUser {
		// NewHandler always sets both; without them nothing is known about the caller.
		writeStatus(w, http.StatusInternalServerError, metav1.StatusReasonInternalError, "the request carries no caller")
		return
	}
	caller := actionrules.Caller{Username: who.GetName(), UID: who.GetUID(), Groups: who.GetGroups(), Extra: who.GetExtra()}
	ctx, cancel := context.WithTimeout(r.Context(), h.limits.RequestTimeout)
	defer cancel()
	r = r.WithContext(ctx)

	request := &actionCall{h: h, w: w, r: r, caller: caller, namespace: info.Namespace, name: info.Name, resource: info.Resource, verb: info.Verb}
	switch {
	case info.Resource == "agentinvocations" && info.Verb == "create":
		request.finish(h.createInvocation(request))
	case info.Resource == "agentinvocations" && info.Verb == "get":
		request.finish(h.getInvocation(request))
	case info.Resource == "runtimeapprovaldecisions" && info.Verb == "create":
		request.finish(h.decide(request))
	case info.Resource == "runtimeapprovalreconciliations" && info.Verb == "create":
		request.finish(h.reconcile(request))
	default:
		writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound, "the requested resource was not found")
	}
}

// actionCall is one request to an action: who asked, for what, and the way to answer.
type actionCall struct {
	h         *resources
	w         http.ResponseWriter
	r         *http.Request
	caller    actionrules.Caller
	namespace string
	name      string
	resource  string
	verb      string
}

// finish writes a refusal, counts the outcome and logs a failure. An action that answered itself
// returns nil. The cause of a refusal is logged here and never written: it can name an address, a
// path or another service.
func (c *actionCall) finish(refusal *actionrules.Error) {
	if refusal == nil {
		c.h.metrics.action(c.resource, c.verb, "ok")
		return
	}
	c.h.metrics.action(c.resource, c.verb, string(refusal.Kind))
	if refusal.Cause != nil || refusal.Kind == actionrules.KindInternal || refusal.Kind == actionrules.KindUnavailable {
		// No caller, prompt, result or conversation id: the resource, the namespace and what failed.
		c.h.logger.Warn("an action was refused", zap.String("resource", c.resource), zap.String("verb", c.verb),
			zap.String("namespace", c.namespace), zap.String("kind", string(refusal.Kind)), zap.String("reason", refusal.Message), zap.Error(refusal.Cause))
	}
	writeRefusal(c.w, refusal)
}

// writeRefusal answers with the Status a Kubernetes client expects for the kind of refusal. A refusal
// over a limit says when to come back, in the header and in the Status.
func writeRefusal(w http.ResponseWriter, refusal *actionrules.Error) {
	status := metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusFailure, Message: refusal.Message, Code: int32(refusal.HTTPStatus())}
	switch refusal.Kind {
	case actionrules.KindInvalid:
		status.Reason = metav1.StatusReasonBadRequest
	case actionrules.KindUnauthenticated:
		status.Reason = metav1.StatusReasonUnauthorized
	case actionrules.KindForbidden:
		status.Reason = metav1.StatusReasonForbidden
	case actionrules.KindNotFound:
		status.Reason = metav1.StatusReasonNotFound
	case actionrules.KindConflict:
		status.Reason = metav1.StatusReasonConflict
	case actionrules.KindRateLimited:
		status.Reason = metav1.StatusReasonTooManyRequests
		seconds := retryAfterSeconds(refusal.RetryAfter)
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		status.Details = &metav1.StatusDetails{RetryAfterSeconds: int32(seconds)}
	case actionrules.KindUnavailable:
		status.Reason = metav1.StatusReasonServiceUnavailable
	default:
		status.Reason = metav1.StatusReasonInternalError
	}
	writeJSON(w, refusal.HTTPStatus(), status)
}

// retryAfterSeconds is the wait in whole seconds, at least one and at most an hour.
func retryAfterSeconds(wait time.Duration) int {
	seconds := int(math.Ceil(wait.Seconds()))
	if seconds < 1 {
		return 1
	}
	if seconds > 3600 {
		return 3600
	}
	return seconds
}

// readObject reads the body of a create: a bounded, strictly decoded JSON object. It refuses a request
// that asks for a dry run, which a handler that ignored would turn into a real create, and a query
// string that does not parse, because Go drops a malformed pair without a word and the request would
// be committed (`?dryRun=All%ZZ`).
func (c *actionCall) readObject(into any) *actionrules.Error {
	query, err := url.ParseQuery(c.r.URL.RawQuery)
	if err != nil {
		return &actionrules.Error{Kind: actionrules.KindInvalid, Message: "the query string is not valid"}
	}
	for key := range query {
		if strings.EqualFold(key, "dryRun") {
			return &actionrules.Error{Kind: actionrules.KindInvalid, Message: "dryRun is not supported"}
		}
	}
	limit := c.h.limits.MaxBodyBytes
	raw, err := io.ReadAll(io.LimitReader(c.r.Body, limit+1))
	if err != nil {
		return &actionrules.Error{Kind: actionrules.KindInvalid, Message: "the request body could not be read", Cause: err}
	}
	if int64(len(raw)) > limit {
		return &actionrules.Error{Kind: actionrules.KindInvalid, Message: "the request body is too large"}
	}
	// Strict: an unknown field, a duplicate key and trailing text are refused, as the existing decision
	// endpoint does.
	if err := runtimeapproval.DecodeStrictJSON(raw, into); err != nil {
		return &actionrules.Error{Kind: actionrules.KindInvalid, Message: "the request body is not a valid object of this kind"}
	}
	return nil
}

// checkEnvelope refuses an object that is not of this kind or version, that names itself (the client
// never chooses an object's name), or that names another namespace than the URL.
func (c *actionCall) checkEnvelope(typeMeta metav1.TypeMeta, kind string, meta createMeta) *actionrules.Error {
	invalid := func(message string) *actionrules.Error {
		return &actionrules.Error{Kind: actionrules.KindInvalid, Message: message}
	}
	if typeMeta.Kind != "" && typeMeta.Kind != kind {
		return invalid("kind must be " + kind)
	}
	if typeMeta.APIVersion != "" && typeMeta.APIVersion != groupVersion {
		return invalid("apiVersion must be " + groupVersion)
	}
	if meta.Name != "" || meta.GenerateName != "" {
		return invalid("metadata.name and metadata.generateName must be empty: the server names what it creates")
	}
	if meta.Namespace != "" && meta.Namespace != c.namespace {
		return invalid("metadata.namespace must match the namespace in the URL")
	}
	return nil
}

// createMeta is the part of an object's metadata a create may carry.
type createMeta struct {
	Namespace    string `json:"namespace,omitempty"`
	Name         string `json:"name,omitempty"`
	GenerateName string `json:"generateName,omitempty"`
}

// objectMeta is the part of an object's metadata a response carries. It has no labels, annotations,
// UID or resource version: those are the platform's.
type objectMeta struct {
	Name              string       `json:"name,omitempty"`
	Namespace         string       `json:"namespace,omitempty"`
	CreationTimestamp *metav1.Time `json:"creationTimestamp,omitempty"`
}

func (c *actionCall) respond(code int, body any) *actionrules.Error {
	writeJSON(c.w, code, body)
	return nil
}
