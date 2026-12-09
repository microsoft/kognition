// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Package actionrules holds the rules that decide whether a person may invoke an Agent
// and whether a person may decide a RuntimeApproval (ADR-0035, decision 3).
//
// Two entry points apply them: the admission webhook, for requests that reach the CRD
// path, and the aggregated action server, whose requests bypass the kube-apiserver's
// admission. Both call this package, so a rule added here is enforced on both, and a
// parity test can run the same cases through either. The package knows nothing about
// HTTP, admission requests or Kubernetes clients: callers translate their transport
// into a Caller, supply a Reviewer, and map an Error to their own response.
package actionrules

import (
	"context"
	"errors"
	"net/http"
	"strings"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
	"github.com/kognition-ai/kognition/internal/store"
)

const (
	apiGroup = "kognition.dev"

	// TokenReviewIssuer is the issuer recorded on a human decision. The independence rule
	// compares (issuer, subject) pairs, so every channel records this one, never its own.
	TokenReviewIssuer = "kubernetes.io/tokenreview"
)

// Caller is the authenticated identity an action is performed for.
type Caller struct {
	Username string
	UID      string
	Groups   []string
	Extra    map[string][]string
}

// Access is one authorization question about a Caller.
type Access struct {
	Namespace   string
	Group       string
	Resource    string
	Subresource string
	Verb        string
	Name        string
}

// Reviewer answers whether a Caller may do something. An implementation reports an
// inability to decide as an error, never as an allow.
type Reviewer interface {
	Allowed(ctx context.Context, caller Caller, access Access) (bool, error)
}

// Kind classifies a refusal so each entry point can map it to its own transport.
type Kind string

const (
	KindInvalid         Kind = "invalid"
	KindUnauthenticated Kind = "unauthenticated"
	KindForbidden       Kind = "forbidden"
	KindNotFound        Kind = "not-found"
	KindConflict        Kind = "conflict"
	KindUnavailable     Kind = "unavailable"
	KindInternal        Kind = "internal"
)

// Error is a refusal. Message is safe to show the caller: it never carries a cause.
type Error struct {
	Kind    Kind
	Message string
}

func (e *Error) Error() string { return string(e.Kind) + ": " + e.Message }

// HTTPStatus is the status an HTTP entry point returns for the refusal.
func (e *Error) HTTPStatus() int {
	switch e.Kind {
	case KindInvalid:
		return http.StatusBadRequest
	case KindUnauthenticated:
		return http.StatusUnauthorized
	case KindForbidden:
		return http.StatusForbidden
	case KindNotFound:
		return http.StatusNotFound
	case KindConflict:
		return http.StatusConflict
	case KindUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// CheckInvoke is the rule for starting an invocation: the caller must be authenticated,
// must name an Agent, and must hold `invoke` on that Agent. It returns nil when the
// invocation may start. It fails closed on a missing reviewer and on a review error.
func CheckInvoke(ctx context.Context, reviewer Reviewer, caller Caller, namespace, agent string) *Error {
	if caller.Username == "" || caller.Username == "system:anonymous" {
		return &Error{Kind: KindUnauthenticated, Message: "starting a conversation with an Agent requires an authenticated user"}
	}
	agent = strings.TrimSpace(agent)
	if agent == "" {
		return &Error{Kind: KindInvalid, Message: "spec.agentRef must name the Agent to talk to"}
	}
	if reviewer == nil {
		return &Error{Kind: KindUnavailable, Message: "agent invocation authorization is unavailable"}
	}
	allowed, err := reviewer.Allowed(ctx, caller, Access{Namespace: namespace, Group: apiGroup, Resource: "agents", Verb: "invoke", Name: agent})
	if err != nil {
		return &Error{Kind: KindUnavailable, Message: "agent invocation authorization is unavailable"}
	}
	if !allowed {
		return &Error{Kind: KindForbidden, Message: caller.Username + " may not invoke agents " + agent + ", so it may not start a conversation with it"}
	}
	return nil
}

// ApprovalStore records a decision. Its error values are the store package's. applied reports
// whether this call recorded the decision: an approval that was already decided is returned as it
// is with applied false.
type ApprovalStore interface {
	DecideRuntimeApproval(ctx context.Context, namespace, invocationID string, decision store.RuntimeApprovalDecision) (approval api.RuntimeApproval, applied bool, err error)
}

// ApprovalRequest names the approval to decide, the decision and the version the caller saw.
type ApprovalRequest struct {
	Namespace               string
	Name                    string
	InvocationID            string
	Decision                string // "approve" or "reject"
	ExpectedResourceVersion int64
}

// Validate checks the request is well formed and returns the stored decision value. It
// reads nothing and decides nothing, so an entry point can call it before it
// authenticates the caller.
func (r ApprovalRequest) Validate() (string, *Error) {
	if r.Namespace == "" || r.Name == "" || r.InvocationID == "" || r.ExpectedResourceVersion <= 0 || r.Name != runtimeapproval.CanonicalName(r.Namespace, r.InvocationID) {
		return "", &Error{Kind: KindInvalid, Message: "invalid RuntimeApproval target"}
	}
	switch r.Decision {
	case "approve":
		return api.RuntimeApprovalDecisionApproved, nil
	case "reject":
		return api.RuntimeApprovalDecisionRejected, nil
	}
	return "", &Error{Kind: KindInvalid, Message: "decision must be approve or reject"}
}

// ApprovalDecider decides a RuntimeApproval for a Caller. It is the one decision function
// that every channel calls; the webhook stays the only writer because only it constructs one
// with a store.
type ApprovalDecider struct {
	reviewer  Reviewer
	store     ApprovalStore
	forbidden map[string]struct{}
}

// NewApprovalDecider builds the decider. forbiddenSubjects can never decide an approval
// (the action server's own service account, for example).
func NewApprovalDecider(reviewer Reviewer, approvals ApprovalStore, forbiddenSubjects ...string) *ApprovalDecider {
	forbidden := make(map[string]struct{}, len(forbiddenSubjects))
	for _, subject := range forbiddenSubjects {
		if subject = strings.TrimSpace(subject); subject != "" {
			forbidden[subject] = struct{}{}
		}
	}
	return &ApprovalDecider{reviewer: reviewer, store: approvals, forbidden: forbidden}
}

// Decide validates the request, refuses a forbidden subject, asks the cluster whether the
// caller holds the verb on the approval's `decision` subresource, and records the decision
// with the token-review issuer and the caller's username. Nothing is written unless every
// check passed.
func (d *ApprovalDecider) Decide(ctx context.Context, caller Caller, request ApprovalRequest) (api.RuntimeApproval, *Error) {
	decision, refusal := request.Validate()
	if refusal != nil {
		return api.RuntimeApproval{}, refusal
	}
	if caller.Username == "" {
		return api.RuntimeApproval{}, &Error{Kind: KindUnauthenticated, Message: "invalid credentials"}
	}
	if _, forbidden := d.forbidden[caller.Username]; forbidden {
		return api.RuntimeApproval{}, &Error{Kind: KindForbidden, Message: "forbidden"}
	}
	if d.reviewer == nil {
		return api.RuntimeApproval{}, &Error{Kind: KindUnavailable, Message: "authorization unavailable"}
	}
	allowed, err := d.reviewer.Allowed(ctx, caller, Access{
		Namespace: request.Namespace, Group: apiGroup, Resource: "runtimeapprovals", Subresource: "decision", Verb: request.Decision, Name: request.Name,
	})
	if err != nil {
		return api.RuntimeApproval{}, &Error{Kind: KindUnavailable, Message: "authorization unavailable"}
	}
	if !allowed {
		return api.RuntimeApproval{}, &Error{Kind: KindForbidden, Message: "forbidden"}
	}
	approval, applied, err := d.store.DecideRuntimeApproval(ctx, request.Namespace, request.InvocationID, store.RuntimeApprovalDecision{
		Decision: decision, ExpectedResourceVersion: request.ExpectedResourceVersion, Issuer: TokenReviewIssuer, Subject: caller.Username,
	})
	switch {
	case err == nil:
		if refusal := DecisionOutcome(approval, applied, decision, TokenReviewIssuer, caller.Username); refusal != nil {
			return api.RuntimeApproval{}, refusal
		}
		return approval, nil
	case errors.Is(err, store.ErrSelfApproval):
		return api.RuntimeApproval{}, &Error{Kind: KindForbidden, Message: "forbidden"}
	case errors.Is(err, store.ErrNotFound):
		return api.RuntimeApproval{}, &Error{Kind: KindNotFound, Message: "RuntimeApproval not found"}
	case errors.Is(err, store.ErrConflict):
		return api.RuntimeApproval{}, &Error{Kind: KindConflict, Message: "RuntimeApproval conflict"}
	default:
		return api.RuntimeApproval{}, &Error{Kind: KindInternal, Message: "decision failed"}
	}
}

// DecisionOutcome says how to answer a decision the store reported without an error. It is nil
// when this call applied the decision, and when the approval is already decided by the same
// decider with the same outcome, which is how a response that was lost is retried. A decision
// that arrived after the approval expired is recorded as Expired against its decider, so the
// same decider repeating it is answered as the first call was. Every other case is a conflict
// with a neutral body: a second person's decision, another outcome, and a stale version once
// someone has decided. The store returns a decided approval without checking the version, so
// without this a caller would be told that a decision it did not make succeeded.
func DecisionOutcome(approval api.RuntimeApproval, applied bool, decision, issuer, subject string) *Error {
	if applied {
		return nil
	}
	status := approval.Status
	sameDecider := status.DecidedByIssuer == issuer && status.DecidedBySubject == subject && subject != ""
	if sameDecider && (status.DecisionState == decision || status.DecisionState == api.RuntimeApprovalDecisionExpired) {
		return nil
	}
	return &Error{Kind: KindConflict, Message: "RuntimeApproval conflict"}
}
