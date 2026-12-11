// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionrules

import (
	"context"
	"errors"
	"strings"
	"testing"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
	"github.com/kognition-ai/kognition/internal/store"
)

// recordingAudit is an AuditSink that remembers what it was given and what the store had seen by then.
type recordingAudit struct {
	err     error
	skip    bool // the sink deduplicates: it writes nothing and says so (ErrRecordSkipped)
	records []AuditRecord
	// writesSeen is the number of store writes already made when each record arrived: a write-ahead
	// record must come before every one of them.
	writesSeen []int
	writes     func() int
}

func (a *recordingAudit) RecordApprovalAction(_ context.Context, record AuditRecord) error {
	a.records = append(a.records, record)
	if a.writes != nil {
		a.writesSeen = append(a.writesSeen, a.writes())
	}
	if a.skip {
		return ErrRecordSkipped
	}
	return a.err
}

// A decision is recorded in the platform's audit log before it is written, once the person is
// authorized, with who made it, how it arrived and which approval it concerns. If the record cannot
// be written the decision is not made.
func TestDecideApprovalIsRecordedBeforeItIsWrittenAndFailsClosed(t *testing.T) {
	caller := Caller{Username: "carol", UID: "u-2"}
	approvals := &recordingStore{}
	audit := &recordingAudit{writes: func() int { return approvals.called }}
	facts := &fakeFacts{facts: ApprovalFacts{Owner: Owner{Username: "carol"}}}
	request := validRequest()
	request.Channel = runtimeapproval.ChannelActionAPI
	if _, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithFacts(facts).WithAudit(audit).Decide(context.Background(), caller, request); refusal != nil {
		t.Fatalf("refused: %v", refusal)
	}
	if len(audit.records) != 1 || audit.writesSeen[0] != 0 || approvals.called != 1 {
		t.Fatalf("records %d, writes seen at the record %v, store calls %d: want one record before the one write", len(audit.records), audit.writesSeen, approvals.called)
	}
	want := AuditRecord{Action: AuditActionApprove, Outcome: AuditOutcomeAttempt, Caller: caller, Channel: runtimeapproval.ChannelActionAPI,
		Namespace: "team-a", Name: request.Name, InvocationID: "inv-1", ExpectedResourceVersion: 7, SelfApproved: true}
	if got := audit.records[0]; got.Action != want.Action || got.Outcome != want.Outcome || got.Caller.Username != "carol" || got.Caller.UID != "u-2" || got.Channel != want.Channel ||
		got.Namespace != want.Namespace || got.Name != want.Name || got.InvocationID != want.InvocationID || got.ExpectedResourceVersion != 7 || !got.SelfApproved || got.ReasonCode != "" {
		t.Fatalf("recorded %+v, want %+v", got, want)
	}

	request.Decision = "reject"
	rejected := &recordingAudit{}
	if _, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, &recordingStore{}).WithAudit(rejected).Decide(context.Background(), caller, request); refusal != nil || len(rejected.records) != 1 || rejected.records[0].Action != AuditActionReject {
		t.Fatalf("a rejection: refusal %v, records %+v", refusal, rejected.records)
	}

	failing := &recordingAudit{err: errors.New("audit store down")}
	unwritten := &recordingStore{}
	if _, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, unwritten).WithAudit(failing).Decide(context.Background(), caller, validRequest()); refusal == nil || refusal.Kind != KindUnavailable || unwritten.called != 0 {
		t.Fatalf("a decision whose record could not be written: refusal %+v, store calls %d, want unavailable and no write", refusal, unwritten.called)
	}
}

// What is not an authorized decision is not recorded: these endpoints are not API-server requests,
// so a flood of refused calls would otherwise flood the audit log, and a person who may not decide
// has done nothing the platform's evidence needs.
func TestDecideApprovalRecordsNothingForACallThatIsNotAuthorized(t *testing.T) {
	forbidden := "system:serviceaccount:kognition-system:kognition-action-server"
	for name, test := range map[string]struct {
		caller   Caller
		reviewer Reviewer
		mutate   func(*ApprovalRequest)
		facts    *fakeFacts
	}{
		"a malformed request":           {Caller{Username: "carol"}, &recordingReviewer{allowed: true}, func(r *ApprovalRequest) { r.Name = "other" }, nil},
		"no channel":                    {Caller{Username: "carol"}, &recordingReviewer{allowed: true}, func(r *ApprovalRequest) { r.Channel = "" }, nil},
		"no username":                   {Caller{}, &recordingReviewer{allowed: true}, func(*ApprovalRequest) {}, nil},
		"the server's own account":      {Caller{Username: forbidden}, &recordingReviewer{allowed: true}, func(*ApprovalRequest) {}, nil},
		"a person without the right":    {Caller{Username: "carol"}, &recordingReviewer{allowed: false}, func(*ApprovalRequest) {}, nil},
		"an authorization that failed":  {Caller{Username: "carol"}, &recordingReviewer{err: errors.New("down")}, func(*ApprovalRequest) {}, nil},
		"an approval that is not found": {Caller{Username: "carol"}, &recordingReviewer{allowed: true}, func(*ApprovalRequest) {}, &fakeFacts{err: store.ErrNotFound}},
		"a lookup that cannot answer":   {Caller{Username: "carol"}, &recordingReviewer{allowed: true}, func(*ApprovalRequest) {}, &fakeFacts{err: errors.New("down")}},
	} {
		audit, approvals := &recordingAudit{}, &recordingStore{}
		request := validRequest()
		test.mutate(&request)
		decider := NewApprovalDecider(test.reviewer, approvals, forbidden).WithAudit(audit)
		if test.facts != nil {
			decider = decider.WithFacts(test.facts)
		}
		if _, refusal := decider.Decide(context.Background(), test.caller, request); refusal == nil {
			t.Errorf("%s: was not refused", name)
		}
		if len(audit.records) != 0 {
			t.Errorf("%s: %d records for a call that was not authorized", name, len(audit.records))
		}
	}
}

// Where the policy refuses the owner's approval, the attempt is recorded as a refusal with its
// reason, and if that record cannot be written the answer is "unavailable": the evidence of an
// attempt to approve one's own invocation is not dropped.
func TestDecideApprovalRecordsThePolicyRefusalOfAnOwnersApproval(t *testing.T) {
	caller := Caller{Username: "carol", UID: "u-2"}
	facts := &fakeFacts{facts: ApprovalFacts{Owner: Owner{Username: "carol"}}, required: true}
	audit, approvals := &recordingAudit{}, &recordingStore{}
	_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithFacts(facts).WithAudit(audit).Decide(context.Background(), caller, validRequest())
	if refusal == nil || refusal.Kind != KindForbidden || approvals.called != 0 {
		t.Fatalf("refusal %+v, store calls %d", refusal, approvals.called)
	}
	if len(audit.records) != 1 || audit.records[0].Outcome != AuditOutcomeRefused || audit.records[0].ReasonCode != AuditReasonIndependentApproverRequired ||
		audit.records[0].Action != AuditActionApprove || !audit.records[0].SelfApproved || audit.records[0].Caller.Username != "carol" {
		t.Fatalf("records %+v, want one refusal naming the reason", audit.records)
	}

	failing := &recordingAudit{err: errors.New("audit store down")}
	facts = &fakeFacts{facts: ApprovalFacts{Owner: Owner{Username: "carol"}}, required: true}
	if _, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, &recordingStore{}).WithFacts(facts).WithAudit(failing).Decide(context.Background(), caller, validRequest()); refusal == nil || refusal.Kind != KindUnavailable {
		t.Fatalf("a refusal whose record could not be written: %+v, want unavailable", refusal)
	}

	// The owner rejecting is not refused, and is recorded as the attempt it is.
	rejection := validRequest()
	rejection.Decision = "reject"
	rejected := &recordingAudit{}
	facts = &fakeFacts{facts: ApprovalFacts{Owner: Owner{Username: "carol"}}, required: true}
	if _, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, &recordingStore{}).WithFacts(facts).WithAudit(rejected).Decide(context.Background(), caller, rejection); refusal != nil ||
		len(rejected.records) != 1 || rejected.records[0].Outcome != AuditOutcomeAttempt || rejected.records[0].Action != AuditActionReject {
		t.Fatalf("the owner rejecting: refusal %v, records %+v", refusal, rejected.records)
	}
}

// Where nobody can say who owns the invocation, the policy cannot be satisfied: an approval is refused
// when the class requires an independent approver, the attempt is recorded with its reason and with
// the fact that the owner was not known, and nothing is written. Every other decision is recorded
// as an attempt that says the owner was not known.
func TestDecideApprovalRecordsThatTheOwnerWasUnknown(t *testing.T) {
	caller := Caller{Username: "carol", UID: "u-2"}
	unknown := func(required bool) *fakeFacts {
		return &fakeFacts{facts: ApprovalFacts{OwnerUnknown: true}, required: required}
	}
	audit, approvals := &recordingAudit{}, &recordingStore{}
	_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithFacts(unknown(true)).WithAudit(audit).Decide(context.Background(), caller, validRequest())
	if refusal == nil || refusal.Kind != KindForbidden || approvals.called != 0 || !strings.Contains(refusal.Message, "cannot be determined") {
		t.Fatalf("refusal %+v, store calls %d", refusal, approvals.called)
	}
	if len(audit.records) != 1 || audit.records[0].Outcome != AuditOutcomeRefused || audit.records[0].ReasonCode != AuditReasonOwnerUnknown || !audit.records[0].OwnerUnknown || audit.records[0].SelfApproved {
		t.Fatalf("records %+v, want one refusal that names the reason and says the owner was unknown", audit.records)
	}

	attempted := &recordingAudit{}
	if _, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, &recordingStore{}).WithFacts(unknown(false)).WithAudit(attempted).Decide(context.Background(), caller, validRequest()); refusal != nil ||
		len(attempted.records) != 1 || attempted.records[0].Outcome != AuditOutcomeAttempt || !attempted.records[0].OwnerUnknown {
		t.Fatalf("a decision that is allowed: refusal %v, records %+v", refusal, attempted.records)
	}

	known := &recordingAudit{}
	if _, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, &recordingStore{}).WithFacts(ownedBy(Owner{Username: "alice"})).WithAudit(known).Decide(context.Background(), caller, validRequest()); refusal != nil ||
		len(known.records) != 1 || known.records[0].OwnerUnknown {
		t.Fatalf("a decision on an invocation with a known owner: refusal %v, records %+v", refusal, known.records)
	}
}

// A reconciliation is recorded the same way: after the person is authorized, before anything is
// written, naming the disposition and the evidence they gave, and not written without its record.
func TestReconcileIsRecordedBeforeItIsWrittenAndFailsClosed(t *testing.T) {
	caller := Caller{Username: "olga", UID: "u-3"}
	reconciliations := &recordingReconciliationStore{}
	audit := &recordingAudit{writes: func() int { return reconciliations.called }}
	request := validReconcileRequest()
	request.Channel = runtimeapproval.ChannelActionAPI
	if _, refusal := NewApprovalReconciler(&recordingReviewer{allowed: true}, reconciliations).WithAudit(audit).Reconcile(context.Background(), caller, request); refusal != nil {
		t.Fatalf("refused: %v", refusal)
	}
	if len(audit.records) != 1 || audit.writesSeen[0] != 0 || reconciliations.called != 1 {
		t.Fatalf("records %d, writes seen %v, store calls %d: want one record before the one write", len(audit.records), audit.writesSeen, reconciliations.called)
	}
	got := audit.records[0]
	if got.Action != AuditActionReconcile || got.Outcome != AuditOutcomeAttempt || got.Caller.Username != "olga" || got.Caller.UID != "u-3" || got.Channel != runtimeapproval.ChannelActionAPI ||
		got.Namespace != "team-a" || got.Name != request.Name || got.InvocationID != "inv-1" || got.ExpectedResourceVersion != 7 ||
		got.Disposition != runtimeapproval.ExecutionDispositionReconciledCompleted || got.EvidenceRef != "ticket://incident-42" {
		t.Fatalf("recorded %+v", got)
	}

	failing := &recordingAudit{err: errors.New("audit store down")}
	unwritten := &recordingReconciliationStore{}
	if _, refusal := NewApprovalReconciler(&recordingReviewer{allowed: true}, unwritten).WithAudit(failing).Reconcile(context.Background(), caller, validReconcileRequest()); refusal == nil || refusal.Kind != KindUnavailable || unwritten.called != 0 {
		t.Fatalf("a reconciliation whose record could not be written: %+v, store calls %d", refusal, unwritten.called)
	}

	// Nothing is recorded for a call that is not authorized.
	for name, reviewer := range map[string]Reviewer{"without the right": &recordingReviewer{allowed: false}, "when authorization fails": &recordingReviewer{err: errors.New("down")}} {
		quiet := &recordingAudit{}
		if _, refusal := NewApprovalReconciler(reviewer, &recordingReconciliationStore{}).WithAudit(quiet).Reconcile(context.Background(), caller, validReconcileRequest()); refusal == nil || len(quiet.records) != 0 {
			t.Errorf("%s: refusal %v, %d records", name, refusal, len(quiet.records))
		}
	}
}

func TestReconcileRequiresAKnownChannel(t *testing.T) {
	for name, channel := range map[string]string{"none": "", "unknown": "grpc", "padded": "action-api "} {
		request := validReconcileRequest()
		request.Channel = channel
		reconciliations := &recordingReconciliationStore{}
		if _, refusal := NewApprovalReconciler(&recordingReviewer{allowed: true}, reconciliations).Reconcile(context.Background(), Caller{Username: "olga"}, request); refusal == nil || refusal.Kind != KindInvalid || reconciliations.called != 0 {
			t.Errorf("%s: got %+v, store calls %d, want an invalid request and no write", name, refusal, reconciliations.called)
		}
	}
}

// The audit log holds what a person did to an approval, so it is written only for a call that can
// still change one: an approval that is already decided cannot be decided again (the retry of a
// recorded decision is answered from the record), and an approval that does not exist cannot be
// decided at all. Without that, anyone who may decide could fill the log by varying the invocation.
func TestDecideApprovalRecordsOnlyACallThatCanStillChangeTheApproval(t *testing.T) {
	caller := Caller{Username: "carol", UID: "u-2"}
	status := func(state string) api.RuntimeApprovalStatus { return api.RuntimeApprovalStatus{DecisionState: state} }
	for name, test := range map[string]struct {
		current  api.RuntimeApprovalStatus
		recorded bool
	}{
		"still pending":          {status(api.RuntimeApprovalDecisionPending), true},
		"waiting for its status": {status(""), true},
		"already approved":       {status(api.RuntimeApprovalDecisionApproved), false},
		"already rejected":       {status(api.RuntimeApprovalDecisionRejected), false},
		"expired":                {status(api.RuntimeApprovalDecisionExpired), false},
		"never needed a human":   {status(api.RuntimeApprovalDecisionNotRequired), false},
	} {
		audit, approvals := &recordingAudit{}, &recordingStore{notApplied: true, result: api.RuntimeApproval{Status: test.current}}
		facts := &fakeFacts{facts: ApprovalFacts{Owner: Owner{Username: "carol"}, Current: test.current}, required: true}
		_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithFacts(facts).WithAudit(audit).Decide(context.Background(), caller, validRequest())
		if (len(audit.records) != 0) != test.recorded {
			t.Errorf("%s: %d records, want recorded = %v", name, len(audit.records), test.recorded)
		}
		// An owner under the policy is refused whatever the state, and the refusal of a call that
		// could change nothing is not recorded either.
		if refusal == nil || refusal.Kind != KindForbidden {
			t.Errorf("%s: refusal %+v, want the owner refused by the policy", name, refusal)
		}
	}

	// A call on a decided approval that the policy does not refuse reaches the store, which answers
	// from the record, and writes no entry.
	audit, approvals := &recordingAudit{}, &recordingStore{notApplied: true, result: api.RuntimeApproval{Status: api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionApproved, DecidedByIssuer: TokenReviewIssuer, DecidedBySubject: "carol"}}}
	facts := &fakeFacts{facts: ApprovalFacts{Current: approvals.result.Status}}
	if _, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithFacts(facts).WithAudit(audit).Decide(context.Background(), caller, validRequest()); refusal != nil || approvals.called != 1 || len(audit.records) != 0 {
		t.Fatalf("a repeat of a recorded decision: refusal %v, store calls %d, records %d", refusal, approvals.called, len(audit.records))
	}

	// An approval that does not exist is a 404 and leaves nothing.
	audit, approvals = &recordingAudit{}, &recordingStore{}
	if _, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithFacts(&fakeFacts{err: store.ErrNotFound}).WithAudit(audit).Decide(context.Background(), caller, validRequest()); refusal == nil || refusal.Kind != KindNotFound || len(audit.records) != 0 || approvals.called != 0 {
		t.Fatalf("an approval that does not exist: refusal %+v, records %d, store calls %d", refusal, len(audit.records), approvals.called)
	}
}

// A reconciliation changes an approval only while its execution is Uncertain, so only then is it
// recorded and written. Any other state is refused here as a conflict, without reaching the store:
// the store would refuse it too, but a state that changed between this read and the store's write
// would otherwise let a reconciliation land with no record.
func TestReconcileRecordsAndWritesOnlyWhileTheExecutionIsUncertain(t *testing.T) {
	caller := Caller{Username: "olga", UID: "u-3"}
	withState := func(state string) *fakeFacts {
		return &fakeFacts{facts: ApprovalFacts{Current: api.RuntimeApprovalStatus{ExecutionState: state}}}
	}
	for name, test := range map[string]struct {
		facts    *fakeFacts
		kind     Kind // the refusal, "" when it is recorded and written
		recorded bool
	}{
		"uncertain":                     {withState(api.RuntimeApprovalExecutionUncertain), "", true},
		"not started":                   {withState(api.RuntimeApprovalExecutionNotStarted), KindConflict, false},
		"already completed":             {withState(api.RuntimeApprovalExecutionCompleted), KindConflict, false},
		"an approval that is not there": {&fakeFacts{err: store.ErrNotFound}, KindNotFound, false},
		"a lookup that cannot answer":   {&fakeFacts{err: errors.New("down")}, KindUnavailable, false},
	} {
		audit, reconciliations := &recordingAudit{}, &recordingReconciliationStore{}
		_, refusal := NewApprovalReconciler(&recordingReviewer{allowed: true}, reconciliations).WithFacts(test.facts).WithAudit(audit).Reconcile(context.Background(), caller, validReconcileRequest())
		if test.kind == "" {
			if refusal != nil || len(audit.records) != 1 || reconciliations.called != 1 {
				t.Errorf("%s: refusal %v, records %d, store calls %d, want one record and one write", name, refusal, len(audit.records), reconciliations.called)
			}
			continue
		}
		if refusal == nil || refusal.Kind != test.kind || len(audit.records) != 0 || reconciliations.called != 0 {
			t.Errorf("%s: refusal %+v, records %d, store calls %d, want %s and nothing recorded or written", name, refusal, len(audit.records), reconciliations.called, test.kind)
		}
	}
}

// A version the approval has already moved past can only be refused, and refusing it again and again
// must not fill the audit log: a known mismatch is a conflict answered before anything is recorded or
// written, while the store keeps enforcing the version itself. The check is made wherever the call
// could otherwise change the approval, a pending one and one still waiting for its initial status (the
// store compares the version before it recovers that status, so it answers the same), and not for a
// decided one, whose retry after a lost response legitimately carries the version from before the
// decision.
func TestADecisionOrReconciliationAtAStaleVersionIsAConflictBeforeItIsRecorded(t *testing.T) {
	caller := Caller{Username: "carol", UID: "u-2"}
	pending := func(version int64) *fakeFacts {
		return &fakeFacts{facts: ApprovalFacts{ResourceVersion: version, Current: api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionPending}}}
	}
	for name, test := range map[string]struct {
		facts    *fakeFacts
		conflict bool
	}{
		"a stale version":                                 {pending(9), true},
		"the current version":                             {pending(7), false},
		"a version that is not known":                     {pending(0), false},
		"an approval waiting for status, a stale version": {&fakeFacts{facts: ApprovalFacts{ResourceVersion: 9}}, true},
		"an approval waiting for status, the current":     {&fakeFacts{facts: ApprovalFacts{ResourceVersion: 7}}, false},
		"an approval already decided":                     {&fakeFacts{facts: ApprovalFacts{ResourceVersion: 9, Current: api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionApproved}}}, false},
	} {
		audit, approvals := &recordingAudit{}, &recordingStore{notApplied: true}
		_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithFacts(test.facts).WithAudit(audit).Decide(context.Background(), caller, validRequest())
		if test.conflict {
			if refusal == nil || refusal.Kind != KindConflict || len(audit.records) != 0 || approvals.called != 0 {
				t.Errorf("decision, %s: refusal %+v, records %d, store calls %d, want a conflict and nothing recorded or written", name, refusal, len(audit.records), approvals.called)
			}
			continue
		}
		if approvals.called != 1 {
			t.Errorf("decision, %s: store calls %d, want the store to answer", name, approvals.called)
		}
	}

	uncertain := func(version int64) *fakeFacts {
		return &fakeFacts{facts: ApprovalFacts{ResourceVersion: version, Current: api.RuntimeApprovalStatus{ExecutionState: api.RuntimeApprovalExecutionUncertain}}}
	}
	for name, test := range map[string]struct {
		facts    *fakeFacts
		conflict bool
	}{
		"a stale version":             {uncertain(9), true},
		"the current version":         {uncertain(7), false},
		"a version that is not known": {uncertain(0), false},
	} {
		audit, reconciliations := &recordingAudit{}, &recordingReconciliationStore{}
		_, refusal := NewApprovalReconciler(&recordingReviewer{allowed: true}, reconciliations).WithFacts(test.facts).WithAudit(audit).Reconcile(context.Background(), Caller{Username: "olga"}, validReconcileRequest())
		if test.conflict {
			if refusal == nil || refusal.Kind != KindConflict || len(audit.records) != 0 || reconciliations.called != 0 {
				t.Errorf("reconcile, %s: refusal %+v, records %d, store calls %d, want a conflict and nothing recorded or written", name, refusal, len(audit.records), reconciliations.called)
			}
			continue
		}
		if refusal != nil || len(audit.records) != 1 || reconciliations.called != 1 {
			t.Errorf("reconcile, %s: refusal %v, records %d, store calls %d, want one record and one write", name, refusal, len(audit.records), reconciliations.called)
		}
	}
}

// The person who initiated a workflow run cannot decide the approval it raised, and the store refuses
// it. That refusal is repeatable at the current version and changes nothing, so it is made here, before
// anything is recorded, and recorded as the refusal it is (the sink limits how often); the store still
// enforces it. Any decision is refused, as the store does, and only while the approval can still change.
func TestTheInitiatorOfAWorkflowApprovalIsRefusedBeforeItIsRecordedAsAnAttempt(t *testing.T) {
	initiator := Caller{Username: "carol", UID: "u-2"}
	pending := api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionPending}
	facts := func(status api.RuntimeApprovalStatus) *fakeFacts {
		return &fakeFacts{facts: ApprovalFacts{Initiator: Initiator{Issuer: TokenReviewIssuer, Subject: "carol"}, Current: status}}
	}
	for _, decision := range []string{"approve", "reject"} {
		audit, approvals := &recordingAudit{}, &recordingStore{}
		request := validRequest()
		request.Decision = decision
		_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithFacts(facts(pending)).WithAudit(audit).Decide(context.Background(), initiator, request)
		if refusal == nil || refusal.Kind != KindForbidden || refusal.Message != "forbidden" || approvals.called != 0 {
			t.Fatalf("%s by the initiator: refusal %+v, store calls %d", decision, refusal, approvals.called)
		}
		if len(audit.records) != 1 || audit.records[0].Outcome != AuditOutcomeRefused || audit.records[0].ReasonCode != AuditReasonInitiatorCannotDecide || audit.records[0].Action != map[string]string{"approve": AuditActionApprove, "reject": AuditActionReject}[decision] {
			t.Fatalf("%s by the initiator: records %+v, want one refusal naming the reason", decision, audit.records)
		}
	}

	// Somebody else, an approval that is no longer pending, and one with no initiator are not refused here.
	for name, test := range map[string]struct {
		caller Caller
		facts  *fakeFacts
	}{
		"another person":      {Caller{Username: "dave"}, facts(pending)},
		"an approval decided": {initiator, facts(api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionApproved})},
		"no initiator":        {initiator, &fakeFacts{facts: ApprovalFacts{Current: pending}}},
		"another issuer":      {initiator, &fakeFacts{facts: ApprovalFacts{Initiator: Initiator{Issuer: "https://issuer.example", Subject: "carol"}, Current: pending}}},
	} {
		approvals := &recordingStore{notApplied: true}
		if _, _ = NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithFacts(test.facts).Decide(context.Background(), test.caller, validRequest()); approvals.called != 1 {
			t.Errorf("%s: the store was called %d times, want it to answer", name, approvals.called)
		}
	}

	// A refusal whose record cannot be written is unavailable, like the policy's.
	failing := &recordingAudit{err: errors.New("audit store down")}
	if _, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, &recordingStore{}).WithFacts(facts(pending)).WithAudit(failing).Decide(context.Background(), initiator, validRequest()); refusal == nil || refusal.Kind != KindUnavailable {
		t.Fatalf("a refusal whose record could not be written: %+v, want unavailable", refusal)
	}
}

// A caller whose name or UID the platform could never have recorded is not authenticated as far as
// these rules go: the entry would carry a value the evidence cannot hold, and the store would refuse
// the actor anyway. Nothing is recorded or written for one.
func TestACallerTheAuditLogCouldNotNameIsUnauthenticated(t *testing.T) {
	for name, caller := range map[string]Caller{
		"an over-long username":     {Username: strings.Repeat("a", 513)},
		"an over-long UID":          {Username: "carol", UID: strings.Repeat("u", 257)},
		"a username with a newline": {Username: "car\nol"},
		"a zero-width username":     {Username: "car\u200bol"},
		"a UID with a control byte": {Username: "carol", UID: "u\x00"},
	} {
		audit := &recordingAudit{}
		approvals, reconciliations := &recordingStore{}, &recordingReconciliationStore{}
		if _, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithAudit(audit).Decide(context.Background(), caller, validRequest()); refusal == nil || refusal.Kind != KindUnauthenticated || approvals.called != 0 {
			t.Errorf("decision, %s: refusal %+v, store calls %d", name, refusal, approvals.called)
		}
		if _, refusal := NewApprovalReconciler(&recordingReviewer{allowed: true}, reconciliations).WithAudit(audit).Reconcile(context.Background(), caller, validReconcileRequest()); refusal == nil || refusal.Kind != KindUnauthenticated || reconciliations.called != 0 {
			t.Errorf("reconcile, %s: refusal %+v, store calls %d", name, refusal, reconciliations.called)
		}
		if len(audit.records) != 0 {
			t.Errorf("%s: %d records", name, len(audit.records))
		}
	}
}

// What goes into the audit log is bounded before anything is recorded: an invocation id or a namespace
// the platform could never have issued is an invalid target, so a caller cannot choose what an entry
// holds, and an entry never exceeds what the evidence class will project.
func TestAnApprovalTargetTheAuditLogCouldNotHoldIsInvalid(t *testing.T) {
	long := strings.Repeat("i", 129)
	for name, mutate := range map[string]func(namespace, invocation *string){
		"an over-long invocation id":      func(_, invocation *string) { *invocation = long },
		"an invocation id with a newline": func(_, invocation *string) { *invocation = "inv\n1" },
		"a zero-width invocation id":      func(_, invocation *string) { *invocation = "inv\u200b1" },
		"an over-long namespace":          func(namespace, _ *string) { *namespace = strings.Repeat("n", 254) },
		"a namespace with a control byte": func(namespace, _ *string) { *namespace = "team\x00a" },
	} {
		namespace, invocation := "team-a", "inv-1"
		mutate(&namespace, &invocation)
		name := name
		decision := validRequest()
		decision.Namespace, decision.InvocationID, decision.Name = namespace, invocation, runtimeapproval.CanonicalName(namespace, invocation)
		audit, approvals := &recordingAudit{}, &recordingStore{}
		if _, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithAudit(audit).Decide(context.Background(), Caller{Username: "carol"}, decision); refusal == nil || refusal.Kind != KindInvalid || len(audit.records) != 0 || approvals.called != 0 {
			t.Errorf("decision, %s: refusal %+v, records %d, store calls %d", name, refusal, len(audit.records), approvals.called)
		}
		reconcile := validReconcileRequest()
		reconcile.Namespace, reconcile.InvocationID, reconcile.Name = namespace, invocation, runtimeapproval.CanonicalName(namespace, invocation)
		reconciliations := &recordingReconciliationStore{}
		if _, refusal := NewApprovalReconciler(&recordingReviewer{allowed: true}, reconciliations).WithAudit(audit).Reconcile(context.Background(), Caller{Username: "olga"}, reconcile); refusal == nil || refusal.Kind != KindInvalid || len(audit.records) != 0 || reconciliations.called != 0 {
			t.Errorf("reconcile, %s: refusal %+v, records %d, store calls %d", name, refusal, len(audit.records), reconciliations.called)
		}
	}
}
