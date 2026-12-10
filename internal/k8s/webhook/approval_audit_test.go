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

// approvalAuditSetup registers the real endpoints over an audit store, with a reviewer that allows
// (or refuses) everyone and, optionally, an invocation owned by alice whose class requires an
// independent approver.
func approvalAuditSetup(allowed bool, cluster *fakeCluster, auditErr error) approvalAuditFixture {
	f := approvalAuditFixture{
		audit:           &auditStore{err: auditErr},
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
		auditLog:           observability.NewCognitiveAuditLog(f.audit),
	}
	if cluster != nil {
		configured.approvalFactsReader = cluster
	}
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
	closed := approvalAuditSetup(true, &fakeCluster{approval: decided}, nil)
	closed.decisions.notApplied = true
	closed.decisions.result = api.RuntimeApproval{Status: api.RuntimeApprovalStatus{DecisionState: "Approved", DecidedByIssuer: actionrules.TokenReviewIssuer, DecidedBySubject: "dave"}}
	if status := closed.bearerDecision(t, "approve"); status != http.StatusConflict || len(closed.audit.entries) != 0 {
		t.Fatalf("a second decision on a decided approval: status %d, %d entries", status, len(closed.audit.entries))
	}

	// Only an Uncertain execution can be reconciled.
	for state, want := range map[string]int{"": http.StatusConflict, "Claimed": http.StatusConflict, "Completed": http.StatusConflict, "Uncertain": http.StatusOK} {
		approval := approvalFor("chat-1", "inst-uid")
		approval.Status = k8s.RuntimeApprovalStatus{DecisionState: "Approved", ExecutionState: state}
		f := approvalAuditSetup(true, &fakeCluster{approval: approval}, nil)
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
func TestApprovalAuditSinkWritesNothingTheEvidenceClassWouldRefuse(t *testing.T) {
	store := &countingAuditStore{}
	sink := newApprovalAuditSink(observability.NewCognitiveAuditLog(store), "")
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
		if err := sink.RecordApprovalAction(context.Background(), bad); err == nil || store.appends != before {
			t.Errorf("%s: error %v, appends %d -> %d, want an error and nothing appended", name, err, before, store.appends)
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

// The delegated endpoints can relay a person's decision, so they exist only where the platform can
// record it: without an audit log they are not registered at all, while the bearer endpoints, which
// never depended on one, keep working as they did.
func TestDelegatedEndpointsNeedAnAuditLog(t *testing.T) {
	configured := &Handler{
		runtimeApprovalDecisionStore: struct {
			*recordingRuntimeApprovalDecisionStore
			*recordingRuntimeApprovalReconciliationStore
		}{&recordingRuntimeApprovalDecisionStore{}, &recordingRuntimeApprovalReconciliationStore{}},
		delegatedApprovals: delegatedTestConfig(),
	}
	registrar := &recordingRegistrar{}
	registerRuntimeApprovalEndpoints(registrar, &recordingTokenReviewer{response: actionServerReview()}, &recordingSubjectAccessReviewer{}, configured)
	if len(registrar.paths) != 2 || registrar.paths[RuntimeApprovalDecisionPath] == nil || registrar.paths[RuntimeApprovalReconciliationPath] == nil {
		t.Fatalf("registered %v, want only the two bearer-token endpoints", registrar.paths)
	}
}
