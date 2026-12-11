// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionrules

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
	"github.com/kognition-ai/kognition/internal/store"
)

type recordingLimiter struct {
	allow   bool
	retry   time.Duration
	keys    [][2]string
	refunds [][2]string
}

func (l *recordingLimiter) Allow(approval, person string) (bool, time.Duration) {
	l.keys = append(l.keys, [2]string{approval, person})
	return l.allow, l.retry
}

func (l *recordingLimiter) Refund(approval, person string) {
	l.refunds = append(l.refunds, [2]string{approval, person})
}

// The bound is on what is recorded, so a call that wrote nothing gives its place back: a store that
// is down (every retry fails before anything is written) must not lock the person out for the
// window once it recovers, and a refusal the sink deduplicates is not a record either. A call that
// was recorded keeps its place. The refusal says when to come back, as the limiter reported.
func TestAnAttemptIsGivenBackWhenNothingWasRecorded(t *testing.T) {
	caller := Caller{Username: "carol", UID: "u-2"}
	boom := errors.New("audit store down")
	notWritten := fmt.Errorf("%w: %w", ErrRecordNotWritten, boom)
	for name, test := range map[string]struct {
		audit       *recordingAudit
		wantRefusal Kind // "" for a call that goes on
		wantRefunds int
	}{
		"the record was written":                      {&recordingAudit{}, "", 0},
		"the sink knows nothing was written":          {&recordingAudit{err: notWritten}, KindUnavailable, 1},
		"the sink deduplicated it":                    {&recordingAudit{skip: true}, "", 1},
		"the write failed and may have landed":        {&recordingAudit{err: boom}, KindUnavailable, 0},
		"the write was cut short and may have landed": {&recordingAudit{err: context.DeadlineExceeded}, KindUnavailable, 0},
	} {
		limiter, approvals := &recordingLimiter{allow: true}, &recordingStore{}
		_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithAudit(test.audit).WithAttemptLimit(limiter).Decide(context.Background(), caller, validRequest())
		if (test.wantRefusal == "") != (refusal == nil) || (refusal != nil && refusal.Kind != test.wantRefusal) {
			t.Errorf("%s: refusal %+v, want %q", name, refusal, test.wantRefusal)
		}
		if len(limiter.refunds) != test.wantRefunds {
			t.Errorf("%s: %d places given back, want %d", name, len(limiter.refunds), test.wantRefunds)
		}
		if test.wantRefunds == 1 && len(limiter.keys) == 1 && limiter.refunds[0] != limiter.keys[0] {
			t.Errorf("%s: gave back %q, took %q", name, limiter.refunds[0], limiter.keys[0])
		}
		wantWrites := 1
		if test.wantRefusal != "" {
			wantWrites = 0
		}
		if approvals.called != wantWrites {
			t.Errorf("%s: store called %d times, want %d", name, approvals.called, wantWrites)
		}
	}
	// The same for a reconciliation.
	limiter := &recordingLimiter{allow: true}
	_, refusal := NewApprovalReconciler(&recordingReviewer{allowed: true}, &recordingReconciliationStore{}).WithAudit(&recordingAudit{err: notWritten}).WithAttemptLimit(limiter).Reconcile(context.Background(), Caller{Username: "olga", UID: "u-3"}, validReconcileRequest())
	if refusal == nil || refusal.Kind != KindUnavailable || len(limiter.refunds) != 1 {
		t.Errorf("a reconciliation whose record was not written: refusal %+v, %d places given back", refusal, len(limiter.refunds))
	}
}

// A call over the limit is told how long to wait, as the limiter reported, so a client does not wait
// the whole window when little of it is left.
func TestRateLimitedRefusalCarriesHowLongToWait(t *testing.T) {
	limiter := &recordingLimiter{allow: false, retry: 90 * time.Second}
	_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, &recordingStore{}).WithAudit(&recordingAudit{}).WithAttemptLimit(limiter).Decide(context.Background(), Caller{Username: "carol"}, validRequest())
	if refusal == nil || refusal.Kind != KindRateLimited || refusal.RetryAfter != 90*time.Second {
		t.Fatalf("refusal %+v, want rate-limited with a 90s wait", refusal)
	}
	if len(limiter.refunds) != 0 {
		t.Errorf("a call that was refused gave back a place it never took")
	}
}

// A call is limited where it would be recorded, because a record is what an authorized person could
// otherwise multiply (a store that fails after the prechecks lets them repeat the call and write one
// ConfigMap each time). Over the limit nothing is recorded and nothing is written, and the answer
// is 429. The budget is the person's on this approval, whichever UID, version or channel the call
// carries, so varying those buys nothing; and a call that is not recorded (a conflict, a decided
// approval, a refusal before authorization) spends none.
func TestDecideApprovalIsLimitedWhereItWouldBeRecorded(t *testing.T) {
	caller := Caller{Username: "carol", UID: "u-2"}
	name := runtimeapproval.CanonicalName("team-a", "inv-1")

	limiter, audit, approvals := &recordingLimiter{allow: false}, &recordingAudit{}, &recordingStore{}
	_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithAudit(audit).WithAttemptLimit(limiter).Decide(context.Background(), caller, validRequest())
	if refusal == nil || refusal.Kind != KindRateLimited || approvals.called != 0 || len(audit.records) != 0 {
		t.Fatalf("over the limit: refusal %+v, store %d, records %d, want 429, nothing written or recorded", refusal, approvals.called, len(audit.records))
	}
	if strings.Contains(refusal.Message, "carol") || strings.Contains(refusal.Message, name) {
		t.Errorf("the refusal names the person or the approval: %q", refusal.Message)
	}

	// Under the limit the call goes on, and the limiter was asked once, about this approval and this
	// person's decisions on it.
	limiter, audit, approvals = &recordingLimiter{allow: true}, &recordingAudit{}, &recordingStore{}
	if _, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithAudit(audit).WithAttemptLimit(limiter).Decide(context.Background(), caller, validRequest()); refusal != nil {
		t.Fatalf("under the limit: %v", refusal)
	}
	if len(limiter.keys) != 1 || limiter.keys[0][0] != "team-a/"+name || !strings.Contains(limiter.keys[0][1], "carol") {
		t.Fatalf("limiter asked %q, want one question about team-a/%s and carol", limiter.keys, name)
	}

	// Another UID, version or channel is the same person on the same approval; another action
	// category, or another person, is not.
	keyFor := func(mutate func(*Caller, *ApprovalRequest)) string {
		who, request := caller, validRequest()
		mutate(&who, &request)
		l := &recordingLimiter{allow: true}
		_, _ = NewApprovalDecider(&recordingReviewer{allowed: true}, &recordingStore{}).WithAudit(&recordingAudit{}).WithAttemptLimit(l).Decide(context.Background(), who, request)
		if len(l.keys) != 1 {
			t.Fatalf("the limiter was asked %d times", len(l.keys))
		}
		return l.keys[0][1]
	}
	base := keyFor(func(*Caller, *ApprovalRequest) {})
	for name, mutate := range map[string]func(*Caller, *ApprovalRequest){
		"another UID":     func(c *Caller, _ *ApprovalRequest) { c.UID = "u-9" },
		"another version": func(_ *Caller, r *ApprovalRequest) { r.ExpectedResourceVersion = 99 },
		"another channel": func(_ *Caller, r *ApprovalRequest) { r.Channel = runtimeapproval.ChannelActionAPI },
		"a rejection":     func(_ *Caller, r *ApprovalRequest) { r.Decision = "reject" },
	} {
		if got := keyFor(mutate); got != base {
			t.Errorf("%s changed the person's key (%q, was %q): it must not buy a new budget", name, got, base)
		}
	}
	if got := keyFor(func(c *Caller, _ *ApprovalRequest) { c.Username = "dave" }); got == base {
		t.Error("another person shares the first person's key")
	}
}

// What costs no record costs no budget, so a person who is told 409 or 404 can try again.
func TestDecideApprovalSpendsNoBudgetOnACallThatIsNotRecorded(t *testing.T) {
	caller := Caller{Username: "carol", UID: "u-2"}
	for name, test := range map[string]struct {
		reviewer Reviewer
		facts    *fakeFacts
		who      Caller
		mutate   func(*ApprovalRequest)
	}{
		"a malformed request":   {&recordingReviewer{allowed: true}, nil, caller, func(r *ApprovalRequest) { r.Name = "other" }},
		"no username":           {&recordingReviewer{allowed: true}, nil, Caller{}, func(*ApprovalRequest) {}},
		"not authorized":        {&recordingReviewer{allowed: false}, nil, caller, func(*ApprovalRequest) {}},
		"an approval not found": {&recordingReviewer{allowed: true}, &fakeFacts{err: store.ErrNotFound}, caller, func(*ApprovalRequest) {}},
		"a stale version": {&recordingReviewer{allowed: true}, &fakeFacts{facts: ApprovalFacts{ResourceVersion: 12, Current: api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionPending}}},
			caller, func(*ApprovalRequest) {}},
		"an approval already decided": {&recordingReviewer{allowed: true}, &fakeFacts{facts: ApprovalFacts{Current: api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionApproved, DecidedByIssuer: TokenReviewIssuer, DecidedBySubject: "carol"}}},
			caller, func(*ApprovalRequest) {}},
	} {
		limiter := &recordingLimiter{allow: true}
		decider := NewApprovalDecider(test.reviewer, &recordingStore{notApplied: true, result: api.RuntimeApproval{Status: api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionApproved, DecidedByIssuer: TokenReviewIssuer, DecidedBySubject: "carol"}}}).
			WithAudit(&recordingAudit{}).WithAttemptLimit(limiter)
		if test.facts != nil {
			decider = decider.WithFacts(test.facts)
		}
		request := validRequest()
		test.mutate(&request)
		_, _ = decider.Decide(context.Background(), test.who, request)
		if len(limiter.keys) != 0 {
			t.Errorf("%s spent budget: %q", name, limiter.keys)
		}
	}
}

// A refusal that is recorded (the initiator of a workflow run, an owner under the policy, nobody who
// can be named) is a call like any other: it is counted, and over the limit it is a 429 that records
// nothing, so a person repeating a refused call cannot fill the log either.
func TestDecideApprovalCountsAndLimitsARecordedRefusal(t *testing.T) {
	caller := Caller{Username: "carol", UID: "u-2"}
	required := &fakeFacts{facts: ApprovalFacts{Owner: Owner{Username: "carol"}}, required: true}
	for _, allow := range []bool{true, false} {
		limiter, audit, approvals := &recordingLimiter{allow: allow}, &recordingAudit{}, &recordingStore{}
		_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithFacts(required).WithAudit(audit).WithAttemptLimit(limiter).Decide(context.Background(), caller, validRequest())
		wantKind, wantRecords := KindForbidden, 1
		if !allow {
			wantKind, wantRecords = KindRateLimited, 0
		}
		if refusal == nil || refusal.Kind != wantKind || len(limiter.keys) != 1 || len(audit.records) != wantRecords || approvals.called != 0 {
			t.Errorf("allow=%v: refusal %+v, limiter %d, records %d, store %d", allow, refusal, len(limiter.keys), len(audit.records), approvals.called)
		}
	}
}

func TestReconcileIsLimitedWhereItWouldBeRecorded(t *testing.T) {
	caller := Caller{Username: "olga", UID: "u-3"}
	for _, allow := range []bool{true, false} {
		limiter, audit, written := &recordingLimiter{allow: allow}, &recordingAudit{}, &recordingReconciliationStore{}
		_, refusal := NewApprovalReconciler(&recordingReviewer{allowed: true}, written).WithAudit(audit).WithAttemptLimit(limiter).Reconcile(context.Background(), caller, validReconcileRequest())
		if len(limiter.keys) != 1 || !strings.Contains(limiter.keys[0][1], "olga") {
			t.Fatalf("allow=%v: limiter asked %q", allow, limiter.keys)
		}
		if allow && (refusal != nil || len(audit.records) != 1 || written.called != 1) {
			t.Errorf("under the limit: refusal %v, records %d, store %d", refusal, len(audit.records), written.called)
		}
		if !allow && (refusal == nil || refusal.Kind != KindRateLimited || len(audit.records) != 0 || written.called != 0) {
			t.Errorf("over the limit: refusal %+v, records %d, store %d", refusal, len(audit.records), written.called)
		}
	}
	// A reconciliation and a decision by the same person on the same approval are separate budgets.
	decide, reconcile := &recordingLimiter{allow: true}, &recordingLimiter{allow: true}
	_, _ = NewApprovalDecider(&recordingReviewer{allowed: true}, &recordingStore{}).WithAudit(&recordingAudit{}).WithAttemptLimit(decide).Decide(context.Background(), caller, validRequest())
	_, _ = NewApprovalReconciler(&recordingReviewer{allowed: true}, &recordingReconciliationStore{}).WithAudit(&recordingAudit{}).WithAttemptLimit(reconcile).Reconcile(context.Background(), caller, validReconcileRequest())
	if len(decide.keys) != 1 || len(reconcile.keys) != 1 || decide.keys[0][1] == reconcile.keys[0][1] {
		t.Errorf("a decision and a reconciliation share a budget: %q and %q", decide.keys, reconcile.keys)
	}
	// Without a record there is nothing to bound, so the limiter is not consulted.
	none := &recordingLimiter{allow: false}
	if _, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, &recordingStore{}).WithAttemptLimit(none).Decide(context.Background(), caller, validRequest()); refusal != nil || len(none.keys) != 0 {
		t.Errorf("without an audit sink: refusal %v, limiter asked %d times", refusal, len(none.keys))
	}
}

// What a caller is told never carries a cause. The cause is kept on the refusal so the endpoint can
// log it: without it an operator sees only "decision failed" and cannot tell a down API server from
// a bug.
func TestRefusalsKeepTheirCauseForTheLogAndNeverShowIt(t *testing.T) {
	boom := errors.New("secret internal detail: connection refused to 10.0.0.7")
	caller := Caller{Username: "carol", UID: "u-2"}
	for name, run := range map[string]func() *Error{
		"the store failed": func() *Error {
			_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, &recordingStore{err: boom}).Decide(context.Background(), caller, validRequest())
			return refusal
		},
		"the review failed": func() *Error {
			_, refusal := NewApprovalDecider(&recordingReviewer{err: boom}, &recordingStore{}).Decide(context.Background(), caller, validRequest())
			return refusal
		},
		"the lookup failed": func() *Error {
			_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, &recordingStore{}).WithFacts(&fakeFacts{err: boom}).Decide(context.Background(), caller, validRequest())
			return refusal
		},
		"the audit store failed": func() *Error {
			_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, &recordingStore{}).WithAudit(&recordingAudit{err: boom}).Decide(context.Background(), caller, validRequest())
			return refusal
		},
		"the reconciliation review failed": func() *Error {
			_, refusal := NewApprovalReconciler(&recordingReviewer{err: boom}, &recordingReconciliationStore{}).Reconcile(context.Background(), caller, validReconcileRequest())
			return refusal
		},
		"the reconciliation store failed": func() *Error {
			_, refusal := NewApprovalReconciler(&recordingReviewer{allowed: true}, &recordingReconciliationStore{err: boom}).Reconcile(context.Background(), caller, validReconcileRequest())
			return refusal
		},
	} {
		refusal := run()
		if refusal == nil || !errors.Is(refusal, boom) {
			t.Errorf("%s: refusal %+v does not carry its cause", name, refusal)
			continue
		}
		if strings.Contains(refusal.Message, "secret") || strings.Contains(refusal.Message, "10.0.0.7") || strings.Contains(refusal.Error(), "secret") {
			t.Errorf("%s: the cause leaked into what the caller sees: %q / %q", name, refusal.Message, refusal.Error())
		}
	}
}
