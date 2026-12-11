// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/observability"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

type approvalAuditFixture struct {
	audit           *auditStore
	decisions       *recordingRuntimeApprovalDecisionStore
	reconciliations *recordingRuntimeApprovalReconciliationStore
	bearer          *recordingRegistrar
	delegated       *recordingRegistrar
}

// knownOwner serves an approval for an invocation someone else owns, whose class asks for nothing:
// the facts a call is judged against when only its version or its state is being tested.
func knownOwner(approval *k8s.RuntimeApproval) *fakeCluster {
	return &fakeCluster{approval: approval, instance: instanceOwnedBy("inst-uid", map[string]string{actionrules.OwnerAnnotation: "someone-else"}), class: classWith("class-uid", false)}
}

// approvalAuditSetup registers the real endpoints over an audit store, with a reviewer that allows
// (or refuses) everyone and, optionally, an invocation owned by alice whose class requires an
// independent approver.
func approvalAuditSetup(allowed bool, cluster *fakeCluster, auditErr error) approvalAuditFixture {
	audit := &auditStore{err: auditErr}
	return approvalAuditSetupOver(allowed, cluster, audit, audit)
}

// approvalAuditSetupOver is approvalAuditSetup over a backing store the test supplies, so it can
// count what is appended to it. audit is the fake the backing store wraps, which the fixture exposes.
func approvalAuditSetupOver(allowed bool, cluster *fakeCluster, audit *auditStore, backing observability.AuditStore) approvalAuditFixture {
	f := approvalAuditFixture{
		audit:           audit,
		decisions:       &recordingRuntimeApprovalDecisionStore{result: api.RuntimeApproval{Status: api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionApproved}}},
		reconciliations: &recordingRuntimeApprovalReconciliationStore{},
		bearer:          &recordingRegistrar{}, delegated: &recordingRegistrar{},
	}
	configured := &Handler{
		runtimeApprovalDecisionStore: struct {
			*recordingRuntimeApprovalDecisionStore
			*recordingRuntimeApprovalReconciliationStore
		}{f.decisions, f.reconciliations},
		delegatedApprovals: delegatedTestConfig(),
		auditLog:           observability.NewCognitiveAuditLog(backing),
	}
	if cluster == nil {
		approval := approvalFor("chat-1", "inst-uid")
		approval.Status = k8s.RuntimeApprovalStatus{ExecutionState: "Uncertain"}
		cluster = knownOwner(approval)
	}
	configured.approvalFactsReader = cluster
	access := &recordingSubjectAccessReviewer{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allowed}}}
	registerRuntimeApprovalEndpoints(f.bearer, &recordingTokenReviewer{response: authenticatedTokenReview()}, access, configured)
	serverTokens := &recordingTokenReviewer{response: actionServerReview(), withoutAudience: func() (*authenticationv1.TokenReview, error) { return &authenticationv1.TokenReview{}, nil }}
	registerRuntimeApprovalEndpoints(f.delegated, serverTokens, access, configured)
	return f
}

func (f approvalAuditFixture) bearerDecision(t *testing.T, decision string) int {
	return serveRuntimeApprovalDecision(t, f.bearer.paths[RuntimeApprovalDecisionPath], "token", map[string]any{
		"namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", "inv-1"), "invocationID": "inv-1", "decision": decision, "expectedResourceVersion": 7,
	}).Code
}

func (f approvalAuditFixture) delegatedDecision(t *testing.T, person, decision string) int {
	body := delegatedDecisionBody(attestedPerson(person), "inv-1", 7)
	body["decision"] = decision
	return serveDelegated(t, f.delegated.paths[DelegatedRuntimeApprovalDecisionPath], DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, body).Code
}

func (f approvalAuditFixture) bearerReconcile(t *testing.T) int {
	return serveRuntimeApprovalReconciliation(t, f.bearer.paths[RuntimeApprovalReconciliationPath], "token", map[string]any{
		"namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", "inv-1"), "invocationID": "inv-1",
		"disposition": runtimeapproval.ExecutionDispositionReconciledCompleted, "evidenceRef": "ticket://incident-42", "expectedResourceVersion": 7,
	}).Code
}

func (f approvalAuditFixture) delegatedReconcile(t *testing.T, person string) int {
	return serveDelegated(t, f.delegated.paths[DelegatedRuntimeApprovalReconciliationPath], DelegatedRuntimeApprovalReconciliationPath, "", actionServerBearer,
		delegatedReconcileBody(attestedPerson(person), "inv-1", 7)).Code
}

func entryDetails(t *testing.T, entry observability.AuditEntry) map[string]any {
	t.Helper()
	var details map[string]any
	if err := json.Unmarshal(entry.Details, &details); err != nil {
		t.Fatalf("details %q: %v", entry.Details, err)
	}
	return details
}

// A decision or reconciliation by an authorized person leaves one entry in the platform's audit log
// naming that person, whichever endpoint it came through; a delegated one also names the action
// server's account as the actor. The entries are identifiers and references only (the evidence class
// must never carry content), and they do not claim the trust-decision contract.
func TestApprovalEndpointsRecordThePersonWhoDecidedOrReconciled(t *testing.T) {
	name := runtimeapproval.CanonicalName("team-a", "inv-1")
	f := approvalAuditSetup(true, nil, nil)
	for step, call := range []func() int{
		func() int { return f.bearerDecision(t, "approve") },
		func() int { return f.delegatedDecision(t, "carol", "reject") },
		func() int { return f.bearerReconcile(t) },
		func() int { return f.delegatedReconcile(t, "olga") },
	} {
		if status := call(); status != http.StatusOK {
			t.Fatalf("step %d: status %d", step, status)
		}
	}
	if len(f.audit.entries) != 4 {
		t.Fatalf("entries = %d, want 4: %+v", len(f.audit.entries), f.audit.entries)
	}
	type want struct {
		event                 observability.AuditEventType
		who, verb, channel    string
		actor, disposition    string
		selfApproved, hasSelf bool
	}
	for index, w := range []want{
		{observability.AuditApprovalDecision, "alice", "attempt_approve", runtimeapproval.ChannelBearerToken, "", "", false, true},
		{observability.AuditApprovalDecision, "carol", "attempt_reject", runtimeapproval.ChannelActionAPI, delegatedUsername, "", false, true},
		{observability.AuditApprovalReconciliation, "alice", "attempt_reconcile", runtimeapproval.ChannelBearerToken, "", runtimeapproval.ExecutionDispositionReconciledCompleted, false, false},
		{observability.AuditApprovalReconciliation, "olga", "attempt_reconcile", runtimeapproval.ChannelActionAPI, delegatedUsername, runtimeapproval.ExecutionDispositionReconciledCompleted, false, false},
	} {
		entry := f.audit.entries[index]
		if entry.EventType != w.event || entry.AgentIdentity != w.who || entry.Verb != w.verb || entry.Workspace != "team-a" || entry.SubjectKind != "RuntimeApproval" || entry.SubjectRef != "team-a/"+name {
			t.Errorf("entry %d = %+v", index, entry)
		}
		details := entryDetails(t, entry)
		if details["phase"] != "approval-endpoint" || details["outcome"] != "attempt" || details["channel"] != w.channel || details["issuer"] != actionrules.TokenReviewIssuer ||
			details["invocationID"] != "inv-1" || details["expectedResourceVersion"] != float64(7) {
			t.Errorf("entry %d details = %v", index, details)
		}
		if got, _ := details["actor"].(string); got != w.actor {
			t.Errorf("entry %d actor = %q, want %q", index, got, w.actor)
		}
		if _, claimed := details["schemaVersion"]; claimed {
			t.Errorf("entry %d claims the trust-decision contract: %v", index, details)
		}
		if got, _ := details["disposition"].(string); got != w.disposition {
			t.Errorf("entry %d disposition = %q, want %q", index, got, w.disposition)
		}
		if _, ok := details["selfApproved"]; ok != w.hasSelf {
			t.Errorf("entry %d selfApproved present = %v, want %v: %v", index, ok, w.hasSelf, details)
		}
		if w.disposition != "" && details["evidenceRef"] != "ticket://incident-42" {
			t.Errorf("entry %d evidenceRef = %v", index, details["evidenceRef"])
		}
		if err := observability.CheckAuditEntryContent(entry); err != nil {
			t.Errorf("entry %d carries content: %v", index, err)
		}
	}
}

// The record comes first and the change needs it: with the audit store down, every endpoint answers
// "unavailable" and nothing is written.
func TestApprovalEndpointsDoNothingWithoutTheirAuditRecord(t *testing.T) {
	f := approvalAuditSetup(true, nil, errors.New("audit store down"))
	for name, status := range map[string]int{
		"bearer decision":     f.bearerDecision(t, "approve"),
		"delegated decision":  f.delegatedDecision(t, "carol", "approve"),
		"bearer reconcile":    f.bearerReconcile(t),
		"delegated reconcile": f.delegatedReconcile(t, "olga"),
	} {
		if status != http.StatusServiceUnavailable {
			t.Errorf("%s: status %d, want 503", name, status)
		}
	}
	if f.decisions.calls != 0 || f.reconciliations.calls != 0 {
		t.Fatalf("a change was written without its record: decisions %d, reconciliations %d", f.decisions.calls, f.reconciliations.calls)
	}
}

// Nothing is recorded for a person who may not decide: these are not API-server requests, so a
// stream of refused calls would otherwise fill the audit log.
func TestApprovalEndpointsRecordNothingForACallerWithoutTheRight(t *testing.T) {
	f := approvalAuditSetup(false, nil, nil)
	for name, status := range map[string]int{
		"bearer decision":     f.bearerDecision(t, "approve"),
		"delegated decision":  f.delegatedDecision(t, "carol", "approve"),
		"bearer reconcile":    f.bearerReconcile(t),
		"delegated reconcile": f.delegatedReconcile(t, "olga"),
	} {
		if status != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", name, status)
		}
	}
	if len(f.audit.entries) != 0 {
		t.Fatalf("entries for refused callers: %+v", f.audit.entries)
	}
}

// An owner's approval refused by the class's policy is recorded as a refusal with its reason, on both
// channels, and the person who may still reject is recorded as the attempt that it is.
func TestApprovalEndpointsRecordTheRefusalOfAnOwnersApproval(t *testing.T) {
	cluster := &fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", map[string]string{actionrules.OwnerAnnotation: "alice"}), class: classWith("class-uid", true)}
	f := approvalAuditSetup(true, cluster, nil)
	if status := f.bearerDecision(t, "approve"); status != http.StatusForbidden {
		t.Fatalf("the owner approving through the bearer endpoint: status %d", status)
	}
	if status := f.delegatedDecision(t, "alice", "approve"); status != http.StatusForbidden {
		t.Fatalf("the owner approving through the action API: status %d", status)
	}
	if status := f.delegatedDecision(t, "alice", "reject"); status != http.StatusOK {
		t.Fatalf("the owner rejecting: status %d", status)
	}
	if len(f.audit.entries) != 3 || f.decisions.calls != 1 {
		t.Fatalf("entries %d, store calls %d, want 3 entries and one decision", len(f.audit.entries), f.decisions.calls)
	}
	for index, channel := range []string{runtimeapproval.ChannelBearerToken, runtimeapproval.ChannelActionAPI} {
		entry := f.audit.entries[index]
		details := entryDetails(t, entry)
		if entry.AgentIdentity != "alice" || entry.Verb != "refuse_approve" || details["outcome"] != "refused" || details["reasonCode"] != actionrules.AuditReasonIndependentApproverRequired ||
			details["channel"] != channel || details["selfApproved"] != true {
			t.Errorf("refusal %d = %+v, details %v", index, entry, details)
		}
	}
	if entry := f.audit.entries[2]; entry.Verb != "attempt_reject" || entryDetails(t, entry)["selfApproved"] != true {
		t.Errorf("the owner's rejection = %+v", entry)
	}
}

// Where nobody can be named as the owner (an instance created before the platform recorded its
// creator, or one that is gone), an approval the class requires an independent approver for is refused
// for that reason, the record says so, and the person may still reject.
func TestApprovalEndpointsRecordTheRefusalWhereTheOwnerIsUnknown(t *testing.T) {
	cluster := &fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", map[string]string{"note": "x"}), class: classWith("class-uid", true)}
	f := approvalAuditSetup(true, cluster, nil)
	if status := f.delegatedDecision(t, "alice", "approve"); status != http.StatusForbidden {
		t.Fatalf("an approval where the owner is unknown: status %d", status)
	}
	if status := f.delegatedDecision(t, "alice", "reject"); status != http.StatusOK {
		t.Fatalf("a rejection where the owner is unknown: status %d", status)
	}
	if len(f.audit.entries) != 2 || f.decisions.calls != 1 {
		t.Fatalf("entries %d, store calls %d, want 2 entries and one decision", len(f.audit.entries), f.decisions.calls)
	}
	refusal := entryDetails(t, f.audit.entries[0])
	if f.audit.entries[0].Verb != "refuse_approve" || refusal["reasonCode"] != actionrules.AuditReasonOwnerUnknown || refusal["ownerUnknown"] != true || refusal["selfApproved"] != false {
		t.Errorf("refusal = %+v, details %v", f.audit.entries[0], refusal)
	}
	if rejection := entryDetails(t, f.audit.entries[1]); f.audit.entries[1].Verb != "attempt_reject" || rejection["ownerUnknown"] != true {
		t.Errorf("rejection = %+v, details %v", f.audit.entries[1], rejection)
	}
}

// Only a call that can still change an approval is recorded or written, and an approval that is not
// there is a 404: an authorized person cannot fill the audit log by varying the invocation, whether
// the approval exists or not. A reconciliation of anything but an Uncertain execution is a conflict
// answered without reaching the store.
func TestApprovalEndpointsRecordNothingForACallThatCannotChangeAnApproval(t *testing.T) {
	// An approval that does not exist.
	missing := approvalAuditSetup(true, &fakeCluster{}, nil)
	for name, status := range map[string]int{
		"bearer decision":     missing.bearerDecision(t, "approve"),
		"delegated decision":  missing.delegatedDecision(t, "carol", "reject"),
		"bearer reconcile":    missing.bearerReconcile(t),
		"delegated reconcile": missing.delegatedReconcile(t, "olga"),
	} {
		if status != http.StatusNotFound {
			t.Errorf("%s of an approval that is not there: status %d, want 404", name, status)
		}
	}
	if len(missing.audit.entries) != 0 || missing.decisions.calls != 0 || missing.reconciliations.calls != 0 {
		t.Fatalf("for an approval that is not there: %d entries, %d decisions, %d reconciliations", len(missing.audit.entries), missing.decisions.calls, missing.reconciliations.calls)
	}

	// An approval that is already decided cannot be decided again: the call is answered from the
	// record (a conflict for a second person) and leaves no entry.
	decided := approvalFor("chat-1", "inst-uid")
	decided.Status = k8s.RuntimeApprovalStatus{DecisionState: "Approved", DecidedByIssuer: actionrules.TokenReviewIssuer, DecidedBySubject: "dave"}
	closed := approvalAuditSetup(true, knownOwner(decided), nil)
	closed.decisions.notApplied = true
	closed.decisions.result = api.RuntimeApproval{Status: api.RuntimeApprovalStatus{DecisionState: "Approved", DecidedByIssuer: actionrules.TokenReviewIssuer, DecidedBySubject: "dave"}}
	if status := closed.bearerDecision(t, "approve"); status != http.StatusConflict || len(closed.audit.entries) != 0 {
		t.Fatalf("a second decision on a decided approval: status %d, %d entries", status, len(closed.audit.entries))
	}

	// Only an Uncertain execution can be reconciled.
	for state, want := range map[string]int{"": http.StatusConflict, "Claimed": http.StatusConflict, "Completed": http.StatusConflict, "Uncertain": http.StatusOK} {
		approval := approvalFor("chat-1", "inst-uid")
		approval.Status = k8s.RuntimeApprovalStatus{DecisionState: "Approved", ExecutionState: state}
		f := approvalAuditSetup(true, knownOwner(approval), nil)
		if status := f.bearerReconcile(t); status != want {
			t.Errorf("reconciling an execution that is %q: status %d, want %d", state, status, want)
		}
		wantEntries := 0
		if want == http.StatusOK {
			wantEntries = 1
		}
		if len(f.audit.entries) != wantEntries || f.reconciliations.calls != wantEntries {
			t.Errorf("reconciling an execution that is %q: %d entries, %d writes, want %d of each", state, len(f.audit.entries), f.reconciliations.calls, wantEntries)
		}
	}
}

// What is written to the audit log never exceeds what the evidence class will project: an entry
// the projector would refuse is not appended at all (the decision then answers "unavailable"), so a
// value that slipped past request validation cannot make an entry that is stored and then hidden.
// A refusal changes nothing, so repeating it must not fill the audit log: the same refusal (the same
// person, channel, action, reason and approval at the same version) is recorded once per window, while
// every attempt that goes on to the store is recorded each time, because an attempt cannot be skipped
// before it is known not to change anything. A refusal whose record failed is tried again.
func TestApprovalAuditSinkRecordsARepeatedRefusalOncePerWindow(t *testing.T) {
	store := &countingAuditStore{}
	limiter := newRefusalLimiter(10*time.Minute, 100)
	sink := newApprovalAuditSink(observability.NewCognitiveAuditLog(store), "", limiter)
	base := actionrules.AuditRecord{Action: actionrules.AuditActionApprove, Outcome: actionrules.AuditOutcomeRefused, ReasonCode: actionrules.AuditReasonIndependentApproverRequired,
		Caller: actionrules.Caller{Username: "alice"}, Channel: runtimeapproval.ChannelBearerToken, Namespace: "team-a", Name: runtimeapproval.CanonicalName("team-a", "inv-1"),
		InvocationID: "inv-1", ExpectedResourceVersion: 7}
	for i := 0; i < 5; i++ {
		err := sink.RecordApprovalAction(context.Background(), base)
		// The first is written; each identical one after it is skipped, and the sink says so, because
		// nothing was recorded and the attempt limit must not count it.
		if (i == 0 && err != nil) || (i > 0 && !errors.Is(err, actionrules.ErrRecordSkipped)) {
			t.Fatalf("identical refusal %d: error %v", i+1, err)
		}
	}
	if store.appends != 1 {
		t.Fatalf("five identical refusals made %d entries, want 1", store.appends)
	}
	for name, change := range map[string]func(*actionrules.AuditRecord){
		"another channel": func(r *actionrules.AuditRecord) { r.Channel = runtimeapproval.ChannelActionAPI },
		"another person":  func(r *actionrules.AuditRecord) { r.Caller.Username = "bob" },
		"another version": func(r *actionrules.AuditRecord) { r.ExpectedResourceVersion = 8 },
		"another reason":  func(r *actionrules.AuditRecord) { r.ReasonCode = actionrules.AuditReasonInitiatorCannotDecide },
		"another action":  func(r *actionrules.AuditRecord) { r.Action = actionrules.AuditActionReject },
		"another approval": func(r *actionrules.AuditRecord) {
			r.Name, r.InvocationID = runtimeapproval.CanonicalName("team-a", "inv-2"), "inv-2"
		},
	} {
		before := store.appends
		other := base
		change(&other)
		if err := sink.RecordApprovalAction(context.Background(), other); err != nil || store.appends != before+1 {
			t.Errorf("%s: error %v, appends %d -> %d, want a new entry", name, err, before, store.appends)
		}
	}
	// The UID is the one thing the key leaves out of the person: it is forwarded, so a compromised
	// action server could vary it to make every refusal look new. The same person with another UID is
	// the same refusal.
	before := store.appends
	otherUID := base
	otherUID.Caller.UID = "u-2"
	if err := sink.RecordApprovalAction(context.Background(), otherUID); !errors.Is(err, actionrules.ErrRecordSkipped) || store.appends != before {
		t.Errorf("another UID: error %v, appends %d -> %d, want the refusal to count as already recorded", err, before, store.appends)
	}

	attempts := &countingAuditStore{}
	attemptSink := newApprovalAuditSink(observability.NewCognitiveAuditLog(attempts), "", limiter)
	attempt := base
	attempt.Outcome, attempt.ReasonCode = actionrules.AuditOutcomeAttempt, ""
	for i := 0; i < 3; i++ {
		if err := attemptSink.RecordApprovalAction(context.Background(), attempt); err != nil {
			t.Fatal(err)
		}
	}
	if attempts.appends != 3 {
		t.Fatalf("three identical attempts made %d entries, want 3: an attempt is never skipped", attempts.appends)
	}

	failing := &countingAuditStore{auditStore: auditStore{err: errors.New("audit store down")}}
	retrying := newApprovalAuditSink(observability.NewCognitiveAuditLog(failing), "", newRefusalLimiter(10*time.Minute, 100))
	for i := 0; i < 2; i++ {
		if err := retrying.RecordApprovalAction(context.Background(), base); err == nil {
			t.Fatal("a refusal whose record could not be written reported success")
		}
	}
	if failing.appends != 2 {
		t.Fatalf("a refusal whose record failed was tried %d times, want 2", failing.appends)
	}
}

func TestApprovalAuditSinkWritesNothingTheEvidenceClassWouldRefuse(t *testing.T) {
	store := &countingAuditStore{}
	sink := newApprovalAuditSink(observability.NewCognitiveAuditLog(store), "", nil)
	record := actionrules.AuditRecord{Action: actionrules.AuditActionApprove, Outcome: actionrules.AuditOutcomeAttempt, Caller: actionrules.Caller{Username: "alice"},
		Channel: runtimeapproval.ChannelBearerToken, Namespace: "team-a", Name: runtimeapproval.CanonicalName("team-a", "inv-1"), InvocationID: "inv-1", ExpectedResourceVersion: 7}
	if err := sink.RecordApprovalAction(context.Background(), record); err != nil || store.appends != 1 {
		t.Fatalf("a well-formed record: error %v, appends %d", err, store.appends)
	}
	for name, mutate := range map[string]func(*actionrules.AuditRecord){
		"an over-long username": func(r *actionrules.AuditRecord) { r.Caller.Username = strings.Repeat("a", 3000) },
		"an over-long UID":      func(r *actionrules.AuditRecord) { r.Caller.UID = strings.Repeat("u", 3000) },
		"an over-long evidence ref": func(r *actionrules.AuditRecord) {
			r.Action, r.EvidenceRef = actionrules.AuditActionReconcile, strings.Repeat("e", 3000)
		},
		"an over-long invocation id": func(r *actionrules.AuditRecord) { r.InvocationID = strings.Repeat("i", 3000) },
	} {
		before := store.appends
		bad := record
		mutate(&bad)
		err := sink.RecordApprovalAction(context.Background(), bad)
		if err == nil || store.appends != before {
			t.Errorf("%s: error %v, appends %d -> %d, want an error and nothing appended", name, err, before, store.appends)
		}
		// Refused before any write was attempted, so nothing was persisted for certain: the attempt
		// limit may give the call's place back.
		if !errors.Is(err, actionrules.ErrRecordNotWritten) {
			t.Errorf("%s: the refusal is not marked as certain not to have been written: %v", name, err)
		}
	}
}

// countingAuditStore counts what reaches the store, which the plain test store cannot tell apart from
// an append it rejected itself.
type countingAuditStore struct {
	auditStore
	appends int
}

func (s *countingAuditStore) Append(ctx context.Context, entry observability.AuditEntry) error {
	s.appends++
	return s.auditStore.Append(ctx, entry)
}

// A call that can only be refused again must not fill the audit log, however often an authorized
// person repeats it: a version the approval has moved past is a conflict that is never recorded, and
// the same refusal (an owner under the policy, a workflow's initiator) is recorded once per window.
// Every call below is repeated; what the log holds is what happened, not how often it was tried.
func TestRepeatedCallsThatCanOnlyBeRefusedDoNotFillTheAuditLog(t *testing.T) {
	// A pending approval at version 12, and a person who keeps naming another.
	pending := approvalFor("chat-1", "inst-uid")
	pending.ResourceVersion = "12"
	pending.Status = k8s.RuntimeApprovalStatus{DecisionState: "Pending"}
	stale := approvalAuditSetup(true, knownOwner(pending), nil)
	for i := 0; i < 5; i++ {
		if status := stale.bearerDecision(t, "approve"); status != http.StatusConflict {
			t.Fatalf("a stale version, call %d: status %d, want 409", i, status)
		}
		if status := stale.delegatedDecision(t, "carol", "reject"); status != http.StatusConflict {
			t.Fatalf("a stale version through the action API, call %d: status %d, want 409", i, status)
		}
	}
	if len(stale.audit.entries) != 0 || stale.decisions.calls != 0 {
		t.Fatalf("stale versions made %d entries and %d store calls, want none", len(stale.audit.entries), stale.decisions.calls)
	}
	// The same call at the version the approval has is recorded and reaches the store.
	pending.ResourceVersion = "7"
	current := approvalAuditSetup(true, knownOwner(pending), nil)
	if status := current.bearerDecision(t, "approve"); status != http.StatusOK || len(current.audit.entries) != 1 || current.decisions.calls != 1 {
		t.Fatalf("the current version: status %d, %d entries, %d store calls", status, len(current.audit.entries), current.decisions.calls)
	}

	// An uncertain execution at version 12, reconciled at 7.
	uncertain := approvalFor("chat-1", "inst-uid")
	uncertain.ResourceVersion = "12"
	uncertain.Status = k8s.RuntimeApprovalStatus{DecisionState: "Approved", ExecutionState: "Uncertain"}
	reconcile := approvalAuditSetup(true, knownOwner(uncertain), nil)
	for i := 0; i < 5; i++ {
		if status := reconcile.bearerReconcile(t); status != http.StatusConflict {
			t.Fatalf("a stale reconciliation, call %d: status %d, want 409", i, status)
		}
	}
	if len(reconcile.audit.entries) != 0 || reconcile.reconciliations.calls != 0 {
		t.Fatalf("stale reconciliations made %d entries and %d writes, want none", len(reconcile.audit.entries), reconcile.reconciliations.calls)
	}

	// An owner under the policy, repeating the call at the current version: refused every time,
	// recorded once per channel.
	owned := approvalFor("chat-1", "inst-uid")
	owned.ResourceVersion = "7"
	owned.Status = k8s.RuntimeApprovalStatus{DecisionState: "Pending"}
	strict := approvalAuditSetup(true, &fakeCluster{approval: owned, instance: instanceOwnedBy("inst-uid", map[string]string{actionrules.OwnerAnnotation: "alice"}), class: classWith("class-uid", true)}, nil)
	for i := 0; i < 5; i++ {
		if status := strict.bearerDecision(t, "approve"); status != http.StatusForbidden {
			t.Fatalf("the owner under the policy, call %d: status %d, want 403", i, status)
		}
	}
	if len(strict.audit.entries) != 1 || strict.audit.entries[0].Verb != "refuse_approve" {
		t.Fatalf("five identical refusals made %d entries: %+v", len(strict.audit.entries), strict.audit.entries)
	}
	if status := strict.delegatedDecision(t, "alice", "approve"); status != http.StatusForbidden || len(strict.audit.entries) != 2 {
		t.Fatalf("the same refusal through the action API: status %d, %d entries, want a second entry (another channel)", status, len(strict.audit.entries))
	}
	if strict.decisions.calls != 0 {
		t.Fatalf("a refused call reached the store %d times", strict.decisions.calls)
	}

	// The initiator of a workflow run, refused by the store as well: made here, and recorded once.
	workflow := approvalFor("", "")
	workflow.ResourceVersion = "7"
	workflow.Status = k8s.RuntimeApprovalStatus{DecisionState: "Pending"}
	workflow.Spec.ExecutorAction = &k8s.WorkflowExecutorActionReference{Initiator: k8s.WorkflowExecutorPrincipal{Method: "token", Issuer: actionrules.TokenReviewIssuer, Subject: "alice"}}
	initiator := approvalAuditSetup(true, &fakeCluster{approval: workflow}, nil)
	for i := 0; i < 5; i++ {
		if status := initiator.bearerDecision(t, "approve"); status != http.StatusForbidden {
			t.Fatalf("the initiator, call %d: status %d, want 403", i, status)
		}
	}
	if len(initiator.audit.entries) != 1 || initiator.decisions.calls != 0 {
		t.Fatalf("five calls by the initiator made %d entries and %d store calls, want 1 and 0", len(initiator.audit.entries), initiator.decisions.calls)
	}
	if details := entryDetails(t, initiator.audit.entries[0]); details["reasonCode"] != actionrules.AuditReasonInitiatorCannotDecide || details["outcome"] != "refused" {
		t.Fatalf("the initiator's refusal details = %v", details)
	}
}

// What a decision needs to know about an approval's version and initiator comes from the approval
// itself, read with the rest of the facts and not guessed: a version that does not parse is "not known"
// (0), never a number that would make every call a conflict.
func TestApprovalFactsCarryTheVersionAndTheInitiator(t *testing.T) {
	for name, test := range map[string]struct {
		version string
		want    int64
	}{"a version": {"12", 12}, "no version": {"", 0}, "a version that does not parse": {"abc", 0}, "a negative version": {"-3", 0}} {
		approval := approvalFor("chat-1", "inst-uid")
		approval.ResourceVersion = test.version
		approval.Spec.ExecutorAction = &k8s.WorkflowExecutorActionReference{Initiator: k8s.WorkflowExecutorPrincipal{Issuer: "issuer-a", Subject: "alice"}}
		facts, err := NewApprovalFactsLookup(&fakeCluster{approval: approval}, nil, delegatedUsername).ApprovalFacts(context.Background(), "team-a", "inv-1")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if facts.ResourceVersion != test.want || facts.Initiator.Issuer != "issuer-a" || facts.Initiator.Subject != "alice" {
			t.Errorf("%s: version %d, initiator %+v, want %d and issuer-a/alice", name, facts.ResourceVersion, facts.Initiator, test.want)
		}
	}
}

// The delegated endpoints can relay a person's decision, so they exist only where the platform can
// record it and can tell who owns the invocation: without an audit log, or without the reader that
// finds the owner, they are not registered at all, while the bearer endpoints, which never depended
// on either, keep working as they did. A relayed decision that could not be checked against the
// owner would let anyone approve their own.
func TestDelegatedEndpointsNeedAnAuditLogAndTheFactsReader(t *testing.T) {
	for name, test := range map[string]struct {
		audit  bool
		reader bool
	}{"neither": {false, false}, "no facts reader": {true, false}, "no audit log": {false, true}} {
		configured := &Handler{
			runtimeApprovalDecisionStore: struct {
				*recordingRuntimeApprovalDecisionStore
				*recordingRuntimeApprovalReconciliationStore
			}{&recordingRuntimeApprovalDecisionStore{}, &recordingRuntimeApprovalReconciliationStore{}},
			delegatedApprovals: delegatedTestConfig(),
		}
		if test.audit {
			configured.auditLog = observability.NewCognitiveAuditLog(&auditStore{})
		}
		if test.reader {
			configured.approvalFactsReader = &fakeCluster{}
		}
		registrar := &recordingRegistrar{}
		registerRuntimeApprovalEndpoints(registrar, &recordingTokenReviewer{response: actionServerReview()}, &recordingSubjectAccessReviewer{}, configured)
		if len(registrar.paths) != 2 || registrar.paths[RuntimeApprovalDecisionPath] == nil || registrar.paths[RuntimeApprovalReconciliationPath] == nil {
			t.Errorf("%s: registered %v, want only the two bearer-token endpoints", name, registrar.paths)
		}
	}
}
