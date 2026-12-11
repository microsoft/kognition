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
	"time"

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
	KindRateLimited     Kind = "rate-limited"
	KindUnavailable     Kind = "unavailable"
	KindInternal        Kind = "internal"
)

// Error is a refusal. Message is safe to show the caller: it never carries a cause. Cause is what
// went wrong underneath, kept for the endpoint's log and never put in a response: without it an
// operator sees only "decision failed" and cannot tell an API server that is down from a bug.
type Error struct {
	Kind    Kind
	Message string
	Cause   error
	// RetryAfter is how long a KindRateLimited refusal says to wait, as the limiter reported it.
	RetryAfter time.Duration
}

func (e *Error) Error() string { return string(e.Kind) + ": " + e.Message }

// Unwrap lets errors.Is and errors.As reach the cause. It does not change what Error reports.
func (e *Error) Unwrap() error { return e.Cause }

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
	case KindRateLimited:
		return http.StatusTooManyRequests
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

// ApprovalRequest names the approval to decide, the decision, the version the caller saw and the
// channel the decision arrived by.
type ApprovalRequest struct {
	Namespace               string
	Name                    string
	InvocationID            string
	Decision                string // "approve" or "reject"
	ExpectedResourceVersion int64
	// Channel is how the decision arrived (runtimeapproval.Channel*). Each entry point sets its
	// own; it is recorded with the decision.
	Channel string
}

// Validate checks the request is well formed and returns the stored decision value. It
// reads nothing and decides nothing, so an entry point can call it before it
// authenticates the caller.
func (r ApprovalRequest) Validate() (string, *Error) {
	if !validApprovalTarget(r.Namespace, r.Name, r.InvocationID) || r.ExpectedResourceVersion <= 0 {
		return "", &Error{Kind: KindInvalid, Message: "invalid RuntimeApproval target"}
	}
	if !runtimeapproval.ValidDecisionChannel(r.Channel) {
		return "", &Error{Kind: KindInvalid, Message: "invalid decision channel"}
	}
	switch r.Decision {
	case "approve":
		return api.RuntimeApprovalDecisionApproved, nil
	case "reject":
		return api.RuntimeApprovalDecisionRejected, nil
	}
	return "", &Error{Kind: KindInvalid, Message: "decision must be approve or reject"}
}

// maxInvocationID and maxNamespace bound what a request may name. They are what the platform issues
// (an approval's invocation id is at most 128 bytes, a namespace is a DNS subdomain), and they keep
// a caller from choosing what an audit entry holds. maxUsername and maxUID bound the caller the same
// way, as the store bounds the actor it records.
const (
	maxInvocationID = 128
	maxNamespace    = 253
	maxUsername     = 512
	maxUID          = 256
)

// validCaller reports whether the caller's name and UID are ones the platform could have recorded.
func validCaller(caller Caller) bool {
	return caller.Username != "" && len(caller.Username) <= maxUsername && len(caller.UID) <= maxUID &&
		PrintableText(caller.Username) && PrintableText(caller.UID)
}

// validApprovalTarget reports whether the names identify an approval the platform could have
// issued: bounded, printable, and the canonical name of that namespace and invocation.
func validApprovalTarget(namespace, name, invocationID string) bool {
	return namespace != "" && name != "" && invocationID != "" &&
		len(namespace) <= maxNamespace && len(invocationID) <= maxInvocationID && PrintableText(namespace) && PrintableText(invocationID) &&
		name == runtimeapproval.CanonicalName(namespace, invocationID)
}

// Owner is who the aggregated action API recorded as the owner of an invocation. An empty
// Username means none is recorded.
type Owner struct {
	Username string
	// UID is the person's UID when one was forwarded. It does not take part in IsCaller.
	UID string
}

// IsCaller reports whether the caller is the owner. The usernames must be identical. A UID that
// differs, or is missing, does not make the caller someone else: the rule exists to keep a person
// from approving their own invocation, so a doubt about the account (one deleted and recreated under
// the same name, or an identity provider that does not forward a UID) must refuse, not allow.
func (o Owner) IsCaller(caller Caller) bool {
	return o.Username != "" && o.Username == caller.Username
}

// ApprovalFacts is what a decision needs to know about the invocation an approval was raised for.
// The zero value is "nothing known": no owner, and no policy asking for an independent approver.
type ApprovalFacts struct {
	// Owner is who the aggregated action API, or admission for an instance a person created, recorded
	// as the owner of the invocation.
	Owner Owner
	// OwnerUnknown is true when the approval was raised for an agent invocation that no person is
	// recorded as the owner of, and the platform did not create it either: it was created before the
	// platform recorded its creator, or it is gone, or it is not the incarnation the approval pinned.
	// An approval whose policy requires an independent approver cannot be satisfied then, so it is
	// refused. An invocation the platform itself started has no person to separate and is not this.
	OwnerUnknown bool
	// Initiator is who initiated the workflow run an approval was raised for, if it was: that person
	// cannot decide it, and the store refuses them. Empty for an approval an agent raised.
	Initiator Initiator
	// ResourceVersion is the approval's version as last read, 0 when it is not known. A call that
	// names another version cannot change an approval that is still pending (or waiting for its
	// status), and is refused before it is recorded.
	ResourceVersion int64
	// Current is the approval's decision as last read, the zero value when it is not known. A person
	// repeating a decision already recorded for them is answered from the record, so a policy that
	// changed since is not applied to it.
	Current api.RuntimeApprovalStatus
	// RequireIndependentApprover reports whether the approval's autonomy class requires that the
	// owner of the invocation does not approve it (ADR-0035, OD-7s). It is a function, and nil means
	// no policy applies, because resolving it can fail (the class may be gone) and the decision asks
	// only when it can matter: the owner approving. A rejection, or another person's approval, never
	// depends on it.
	RequireIndependentApprover func(ctx context.Context) (bool, error)
}

// Initiator is the identity that initiated a workflow run, as the approval records it.
type Initiator struct {
	Issuer  string
	Subject string
}

// IsCaller reports whether the caller is the initiator, as the store's own rule does: both fields
// must be present and equal to the issuer every channel records and the caller's username.
func (i Initiator) IsCaller(caller Caller) bool {
	return i.Issuer != "" && i.Subject != "" && i.Issuer == TokenReviewIssuer && i.Subject == caller.Username
}

// ApprovalFactsLookup finds the facts about the invocation an approval was raised for. It returns
// the zero facts for an approval that was not raised for an owned invocation, store.ErrNotFound
// for an approval that does not exist, and any other error for a lookup that cannot be answered.
type ApprovalFactsLookup interface {
	ApprovalFacts(ctx context.Context, namespace, invocationID string) (ApprovalFacts, error)
}

// AttemptLimiter bounds how many calls one person may have recorded against one approval. A call is
// recorded in the platform's audit log before it changes anything, so without a bound an authorized
// person can multiply those records by repeating a call that keeps failing after the prechecks (a
// store that is down, a clock that is not ready, a cache that lags): each retry writes one more
// entry. The limit is on the person and the approval, and deliberately not on anything the caller
// chooses (the UID, the version, the channel), so varying those buys nothing.
//
// What is bounded is what is recorded, so only a call that wrote a record keeps its place.
// Allow takes a place for one more call, if there is one: both keys are always given, approval names
// the approval ("namespace/name") and person names the person's calls of one kind on it, and a
// limiter may bound either or both. Over the limit it reports how long until a place frees up, and
// the call is refused with KindRateLimited, with nothing recorded or written. An allowed call gets a
// refund, which gives its place back, for a call that then certainly wrote nothing (the sink skipped
// it, or knows it was not persisted: ErrRecordSkipped, ErrRecordNotWritten), so a store that is down
// does not lock the person out for the window once it recovers. The refund belongs to the place that
// was taken: if its window has ended by the time it runs, it must not touch the next window's count,
// and calling it twice gives back one place. A write whose outcome is unknown keeps its place.
type AttemptLimiter interface {
	Allow(approval, person string) (allowed bool, retryAfter time.Duration, refund func())
}

// rateLimited is the refusal for a call over the limit. It names neither the person nor the approval.
func rateLimited(retryAfter time.Duration) *Error {
	return &Error{Kind: KindRateLimited, Message: "too many attempts on this approval; try again later", RetryAfter: retryAfter}
}

// limitedRecord is where a call is bounded: just before it would be recorded. A call that is not
// recorded (a conflict, an approval already decided, a refusal before authorization) writes nothing,
// so it spends no budget and the person can try again; and one that was counted but then certainly
// wrote nothing gives its place back. With no sink nothing is recorded and there is nothing to bound.
func limitedRecord(ctx context.Context, sink AuditSink, limiter AttemptLimiter, record AuditRecord) *Error {
	if sink == nil {
		return nil
	}
	var refund func()
	if limiter != nil {
		kind := "decide"
		if record.Action == AuditActionReconcile {
			kind = "reconcile"
		}
		approval := record.Namespace + "/" + record.Name
		person := approval + "\x00" + kind + "\x00" + record.Caller.Username
		allowed, retryAfter, give := limiter.Allow(approval, person)
		if !allowed {
			return rateLimited(retryAfter)
		}
		refund = give
	}
	err := sink.RecordApprovalAction(ctx, record)
	if err == nil {
		return nil
	}
	skipped := errors.Is(err, ErrRecordSkipped)
	// Only a call that certainly wrote nothing gives its place back.
	if refund != nil && (skipped || errors.Is(err, ErrRecordNotWritten)) {
		refund()
	}
	if skipped {
		return nil
	}
	return &Error{Kind: KindUnavailable, Message: "audit unavailable", Cause: err}
}

// ApprovalDecider decides a RuntimeApproval for a Caller. It is the one decision function
// that every channel calls; the webhook stays the only writer because only it constructs one
// with a store.
type ApprovalDecider struct {
	reviewer  Reviewer
	store     ApprovalStore
	forbidden map[string]struct{}
	facts     ApprovalFactsLookup
	audit     AuditSink
	attempts  AttemptLimiter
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

// WithFacts lets the decider record, with each decision, whether the person who made it owns the
// invocation the approval was raised for, and refuse the owner where the approval's policy requires
// an independent approver. Without it nobody is recorded as the owner and no such policy applies.
func (d *ApprovalDecider) WithFacts(facts ApprovalFactsLookup) *ApprovalDecider {
	d.facts = facts
	return d
}

// WithAudit makes the decider record each authorized decision, and each refusal of one, in the
// platform's audit log before anything is written. Without it nothing is recorded (the standalone
// server has no such log in this path).
func (d *ApprovalDecider) WithAudit(audit AuditSink) *ApprovalDecider {
	d.audit = audit
	return d
}

// WithAttemptLimit bounds how many calls one person may have recorded against one approval, per
// window (see AttemptLimiter). It has an effect only with an audit sink: without one nothing is
// recorded.
func (d *ApprovalDecider) WithAttemptLimit(limiter AttemptLimiter) *ApprovalDecider {
	d.attempts = limiter
	return d
}

// record writes an audit record when a sink is configured, after the attempt limit. A record that
// cannot be written stops the request: the answer is "unavailable" and nothing has been changed.
func (d *ApprovalDecider) record(ctx context.Context, record AuditRecord) *Error {
	return limitedRecord(ctx, d.audit, d.attempts, record)
}

// Decide validates the request, refuses a forbidden subject, asks the cluster whether the
// caller holds the verb on the approval's `decision` subresource, and records the decision
// with the token-review issuer, the caller's username, the channel, and whether the caller owns
// the invocation. Nothing is written unless every check passed. The facts are looked up only for
// a caller who has been authorized, and a lookup that cannot be answered refuses the decision.
// Where the approval's policy requires an independent approver, the owner cannot approve (rejecting
// stays allowed: it is the safe direction).
func (d *ApprovalDecider) Decide(ctx context.Context, caller Caller, request ApprovalRequest) (api.RuntimeApproval, *Error) {
	decision, refusal := request.Validate()
	if refusal != nil {
		return api.RuntimeApproval{}, refusal
	}
	if !validCaller(caller) {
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
		return api.RuntimeApproval{}, &Error{Kind: KindUnavailable, Message: "authorization unavailable", Cause: err}
	}
	if !allowed {
		return api.RuntimeApproval{}, &Error{Kind: KindForbidden, Message: "forbidden"}
	}
	selfApproved := false
	ownerUnknown := false
	// changeable is whether this call can still change the approval. Only such a call is recorded: an
	// approval that is already decided cannot be decided again (a terminal state never reverts, so
	// this read cannot go stale), and recording the rest would let anyone who may decide fill the log.
	changeable := true
	if d.facts != nil {
		facts, err := d.facts.ApprovalFacts(ctx, request.Namespace, request.InvocationID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return api.RuntimeApproval{}, &Error{Kind: KindNotFound, Message: "RuntimeApproval not found"}
		case err != nil:
			return api.RuntimeApproval{}, &Error{Kind: KindUnavailable, Message: "approval policy lookup unavailable", Cause: err}
		}
		changeable = facts.Current.DecisionState == "" || facts.Current.DecisionState == api.RuntimeApprovalDecisionPending
		// A pending approval, or one still waiting for its initial status, is decided at its current
		// version only. A call at another is a conflict here, before it is recorded, so repeating it
		// cannot fill the audit log; the store answers the same, as it compares the version before it
		// recovers that status, and enforces it too. A decided approval keeps the answer from its
		// record: the retry of a decision carries the version from before it.
		if changeable && facts.ResourceVersion > 0 && request.ExpectedResourceVersion != facts.ResourceVersion {
			return api.RuntimeApproval{}, &Error{Kind: KindConflict, Message: "RuntimeApproval conflict"}
		}
		// The initiator of a workflow run cannot decide its approval; the store refuses it with
		// nothing changed, and so does this, before the call is recorded as an attempt.
		if changeable && facts.Initiator.IsCaller(caller) {
			if refusal := d.record(ctx, AuditRecord{Action: decisionAuditAction(decision), Outcome: AuditOutcomeRefused, ReasonCode: AuditReasonInitiatorCannotDecide,
				Caller: caller, Channel: request.Channel, Namespace: request.Namespace, Name: request.Name, InvocationID: request.InvocationID,
				ExpectedResourceVersion: request.ExpectedResourceVersion}); refusal != nil {
				return api.RuntimeApproval{}, refusal
			}
			return api.RuntimeApproval{}, &Error{Kind: KindForbidden, Message: "forbidden"}
		}
		selfApproved = facts.Owner.IsCaller(caller)
		ownerUnknown = facts.OwnerUnknown
		// A repeat of a decision the store already holds for this person is answered from the record
		// below, so the policy, which may have changed since, is judged only for a decision that
		// would be new.
		repeat := DecisionOutcome(api.RuntimeApproval{Status: facts.Current}, false, decision, TokenReviewIssuer, caller.Username) == nil
		if (selfApproved || ownerUnknown) && !repeat && decision == api.RuntimeApprovalDecisionApproved && facts.RequireIndependentApprover != nil {
			required, err := facts.RequireIndependentApprover(ctx)
			if err != nil {
				return api.RuntimeApproval{}, &Error{Kind: KindUnavailable, Message: "approval policy lookup unavailable", Cause: err}
			}
			if required {
				reason, message := AuditReasonIndependentApproverRequired, "this approval's policy requires an approver other than the invocation's owner"
				if ownerUnknown {
					reason, message = AuditReasonOwnerUnknown, message+", and who owns the invocation cannot be determined"
				}
				if changeable {
					if refusal := d.record(ctx, AuditRecord{Action: AuditActionApprove, Outcome: AuditOutcomeRefused, ReasonCode: reason,
						Caller: caller, Channel: request.Channel, Namespace: request.Namespace, Name: request.Name, InvocationID: request.InvocationID,
						ExpectedResourceVersion: request.ExpectedResourceVersion, SelfApproved: selfApproved, OwnerUnknown: ownerUnknown}); refusal != nil {
						return api.RuntimeApproval{}, refusal
					}
				}
				return api.RuntimeApproval{}, &Error{Kind: KindForbidden, Message: message}
			}
		}
	}
	// The decision is recorded before it is written, and not made if the record cannot be.
	action := decisionAuditAction(decision)
	if changeable {
		if refusal := d.record(ctx, AuditRecord{Action: action, Outcome: AuditOutcomeAttempt, Caller: caller, Channel: request.Channel,
			Namespace: request.Namespace, Name: request.Name, InvocationID: request.InvocationID,
			ExpectedResourceVersion: request.ExpectedResourceVersion, SelfApproved: selfApproved, OwnerUnknown: ownerUnknown}); refusal != nil {
			return api.RuntimeApproval{}, refusal
		}
	}
	approval, applied, err := d.store.DecideRuntimeApproval(ctx, request.Namespace, request.InvocationID, store.RuntimeApprovalDecision{
		Decision: decision, ExpectedResourceVersion: request.ExpectedResourceVersion, Issuer: TokenReviewIssuer, Subject: caller.Username,
		Channel: request.Channel, SelfApproved: selfApproved,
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
		return api.RuntimeApproval{}, &Error{Kind: KindInternal, Message: "decision failed", Cause: err}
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
