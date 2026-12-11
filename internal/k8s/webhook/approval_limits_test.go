// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/observability"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

// limitedSetup registers the real endpoints over a counting audit store, so a test can see how many
// records a series of calls wrote. The audit store works; the decision store fails with storeErr, the
// way a store whose clock is not ready or whose key was retired fails after the attempt was recorded.
func limitedSetup(t *testing.T, storeErr error) (approvalAuditFixture, *countingAuditStore) {
	t.Helper()
	counted := &countingAuditStore{}
	f := approvalAuditSetupOver(true, nil, &counted.auditStore, counted)
	f.decisions.err = storeErr
	return f, counted
}

func delegatedBody(person string, uid string, version int64) map[string]any {
	identity := attestedPerson(person)
	identity["uid"] = uid
	return delegatedDecisionBody(identity, "inv-1", version)
}

func (f approvalAuditFixture) delegatedCall(t *testing.T, body map[string]any) int {
	t.Helper()
	return serveDelegated(t, f.delegated.paths[DelegatedRuntimeApprovalDecisionPath], DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, body).Code
}

var errStoreNotReady = errors.New("clock not ready")

// An authorized person who repeats a call that keeps failing after the attempt was recorded (the
// decision store's clock is not ready, a binding key was retired) must not write one record per
// retry. A few attempts are allowed, as a retry after a transient failure; after that every call is
// answered 429 with nothing recorded and nothing written, and the answer says when to come back.
func TestRepeatedAttemptsThatKeepFailingAreBoundedAndAnswered429(t *testing.T) {
	f, counted := limitedSetup(t, errStoreNotReady)
	for i := 1; i <= attemptsPerPerson; i++ {
		if status := f.bearerDecision(t, "approve"); status != http.StatusInternalServerError {
			t.Fatalf("attempt %d: status %d, want 500", i, status)
		}
	}
	for i := 0; i < 20; i++ {
		response := serveRuntimeApprovalDecision(t, f.bearer.paths[RuntimeApprovalDecisionPath], "token", decisionBody(7))
		if response.Code != http.StatusTooManyRequests {
			t.Fatalf("attempt over the budget: status %d, want 429", response.Code)
		}
		wait, err := strconv.Atoi(response.Header().Get("Retry-After"))
		if err != nil || wait < 1 || wait > int(attemptWindow.Seconds()) {
			t.Fatalf("Retry-After = %q, want a number of seconds within the window", response.Header().Get("Retry-After"))
		}
		if strings.Contains(response.Body.String(), "alice") || strings.Contains(response.Body.String(), runtimeapproval.CanonicalName("team-a", "inv-1")) {
			t.Fatalf("the refusal names the person or the approval: %q", response.Body.String())
		}
	}
	if counted.appends != attemptsPerPerson || f.decisions.calls != attemptsPerPerson {
		t.Fatalf("appends %d, decisions attempted %d: want exactly %d records and no store call over the bound", counted.appends, f.decisions.calls, attemptsPerPerson)
	}
}

// What is bounded is what is recorded. When the audit store definitely refuses the write (here the
// API server is unavailable) nothing is written, so a person retrying through the outage spends
// nothing, and is not locked out for the window once it recovers.
func TestAnAuditStoreThatIsDefinitelyDownDoesNotSpendTheBudget(t *testing.T) {
	counted := &countingAuditStore{auditStore: auditStore{err: apierrors.NewServiceUnavailable("etcd is unavailable")}}
	f := approvalAuditSetupOver(true, nil, &counted.auditStore, counted)
	for i := 0; i < 5*attemptsPerPerson; i++ {
		if status := f.bearerDecision(t, "approve"); status != http.StatusServiceUnavailable {
			t.Fatalf("attempt %d during the outage: status %d, want 503, never 429", i+1, status)
		}
	}
	if f.decisions.calls != 0 {
		t.Fatalf("a decision was written without its record: %d", f.decisions.calls)
	}
	counted.auditStore.err = nil
	if status := f.bearerDecision(t, "approve"); status != http.StatusOK {
		t.Fatalf("the first call after the audit store recovered: status %d, want 200", status)
	}
}

// A write whose outcome is unknown keeps its place. A cancelled context or a timeout can fail a
// write the API server has already committed, and a record that exists must be counted: a caller
// that times a disconnect against the write cannot add records without spending budget.
func TestAnAuditWriteOfUnknownOutcomeKeepsItsPlace(t *testing.T) {
	for name, outcome := range map[string]error{
		"a deadline":       context.DeadlineExceeded,
		"a cancellation":   context.Canceled,
		"a reset":          &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET},
		"an unknown error": errors.New("audit store down"),
	} {
		counted := &countingAuditStore{auditStore: auditStore{err: outcome}}
		f := approvalAuditSetupOver(true, nil, &counted.auditStore, counted)
		statuses := map[int]int{}
		for i := 0; i < attemptsPerPerson+10; i++ {
			statuses[f.bearerDecision(t, "approve")]++
		}
		if statuses[http.StatusServiceUnavailable] != attemptsPerPerson || statuses[http.StatusTooManyRequests] != 10 || counted.appends != attemptsPerPerson {
			t.Errorf("%s: statuses %v, appends %d: a write of unknown outcome must keep its place", name, statuses, counted.appends)
		}
	}
}

// A refusal the sink deduplicates writes nothing either, so repeating it spends nothing: the log
// holds the one entry, and the person keeps getting the same 403, not a 429.
func TestADeduplicatedRefusalDoesNotSpendTheBudget(t *testing.T) {
	counted := &countingAuditStore{}
	cluster := &fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", map[string]string{actionrules.OwnerAnnotation: "alice"}), class: classWith("class-uid", true)}
	f := approvalAuditSetupOver(true, cluster, &counted.auditStore, counted)
	for i := 0; i < 5*attemptsPerPerson; i++ {
		if status := f.bearerDecision(t, "approve"); status != http.StatusForbidden {
			t.Fatalf("repeat %d of the owner's refused approval: status %d, want 403", i+1, status)
		}
	}
	if counted.appends != 1 {
		t.Fatalf("%d records for one refusal repeated, want 1", counted.appends)
	}
}

// The budget is the person's on the approval. A caller cannot buy a new one by varying what it picks:
// the UID, the version it names or the channel.
func TestVaryingWhatTheCallerPicksBuysNoNewBudget(t *testing.T) {
	f, counted := limitedSetup(t, errStoreNotReady)
	statuses := map[int]int{}
	for i := 0; i < attemptsPerPerson+10; i++ {
		statuses[f.delegatedCall(t, delegatedBody("alice", fmt.Sprintf("uid-%d", i), int64(100+i)))]++
	}
	if statuses[http.StatusInternalServerError] != attemptsPerPerson || statuses[http.StatusTooManyRequests] != 10 || counted.appends != attemptsPerPerson {
		t.Fatalf("statuses %v, appends %d: varying the UID and the version made new budget", statuses, counted.appends)
	}

	// The same person through the other channel is the same budget. In production one registration
	// serves every endpoint, so they share one limiter: register once, with a reviewer that tells the
	// bearer credential from the action server's.
	counted2 := &countingAuditStore{}
	registrar := &recordingRegistrar{}
	decisions := &recordingRuntimeApprovalDecisionStore{err: errStoreNotReady}
	configured := &Handler{
		runtimeApprovalDecisionStore: struct {
			*recordingRuntimeApprovalDecisionStore
			*recordingRuntimeApprovalReconciliationStore
		}{decisions, &recordingRuntimeApprovalReconciliationStore{}},
		delegatedApprovals:  delegatedTestConfig(),
		auditLog:            observability.NewCognitiveAuditLog(counted2),
		approvalFactsReader: knownOwner(approvalFor("chat-1", "inst-uid")),
	}
	registerRuntimeApprovalEndpoints(registrar, splitTokenReviewer{}, &recordingSubjectAccessReviewer{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}}, configured)
	bearer := func() int {
		return serveRuntimeApprovalDecision(t, registrar.paths[RuntimeApprovalDecisionPath], "token", decisionBody(7)).Code
	}
	relayed := func() int {
		return serveDelegated(t, registrar.paths[DelegatedRuntimeApprovalDecisionPath], DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, delegatedBody("alice", "uid", 7)).Code
	}
	for i := 0; i < 3; i++ {
		bearer()
	}
	for i := 0; i < 2; i++ {
		relayed()
	}
	if status := bearer(); status != http.StatusTooManyRequests {
		t.Fatalf("the sixth attempt across both channels: status %d, want 429", status)
	}
	if status := relayed(); status != http.StatusTooManyRequests || counted2.appends != attemptsPerPerson {
		t.Fatalf("a delegated attempt after the budget: status %d, appends %d", status, counted2.appends)
	}
}

// splitTokenReviewer answers as the API server would for the two credentials that reach one
// registration: the action server's projected token (valid for its own audience only) and an
// ordinary bearer token for alice.
type splitTokenReviewer struct{}

func (splitTokenReviewer) Create(_ context.Context, review *authenticationv1.TokenReview, _ metav1.CreateOptions) (*authenticationv1.TokenReview, error) {
	if review.Spec.Token == "projected-token" {
		if len(review.Spec.Audiences) > 0 {
			return actionServerReview(), nil
		}
		return &authenticationv1.TokenReview{}, nil
	}
	return authenticatedTokenReview(), nil
}

// A caller that can name any person (the action server, if compromised) gets a new person-budget for
// every name it invents. The approval's own budget is what bounds that: after it, nobody is recorded.
func TestInventingPeopleIsBoundedByTheApprovalsBudget(t *testing.T) {
	f, counted := limitedSetup(t, nil)
	statuses := map[int]int{}
	for i := 0; i < attemptsPerApproval+10; i++ {
		statuses[f.delegatedCall(t, delegatedBody(fmt.Sprintf("invented-%d", i), "uid", 7))]++
	}
	if statuses[http.StatusOK] != attemptsPerApproval || statuses[http.StatusTooManyRequests] != 10 || counted.appends != attemptsPerApproval {
		t.Fatalf("statuses %v, appends %d: want %d recorded and the rest 429", statuses, counted.appends, attemptsPerApproval)
	}
}

// What is not recorded costs no budget: a person who is told 409 can try again at the right version,
// so a stale client does not lock itself out.
func TestACallThatIsNotRecordedSpendsNoBudget(t *testing.T) {
	counted := &countingAuditStore{}
	cluster := knownOwner(approvalFor("chat-1", "inst-uid"))
	cluster.approval.ResourceVersion = "7"
	g := approvalAuditSetupOver(true, cluster, &counted.auditStore, counted)
	for i := 0; i < 3*attemptsPerPerson; i++ {
		if status := g.delegatedCall(t, delegatedBody("alice", "uid", 99)); status != http.StatusConflict {
			t.Fatalf("a stale call: status %d, want 409", status)
		}
	}
	if counted.appends != 0 {
		t.Fatalf("stale calls were recorded: %d", counted.appends)
	}
	if status := g.delegatedCall(t, delegatedBody("alice", "uid", 7)); status != http.StatusOK {
		t.Fatalf("the call at the right version after many stale ones: status %d, want 200", status)
	}
}

// A decision and a reconciliation are different budgets: a person who has used theirs on failing
// decisions can still reconcile.
func TestDecisionsAndReconciliationsHaveSeparateBudgets(t *testing.T) {
	f, _ := limitedSetup(t, errStoreNotReady)
	for i := 0; i < attemptsPerPerson; i++ {
		f.bearerDecision(t, "approve")
	}
	if status := f.bearerDecision(t, "approve"); status != http.StatusTooManyRequests {
		t.Fatalf("decisions over the budget: status %d, want 429", status)
	}
	if status := f.bearerReconcile(t); status != http.StatusOK {
		t.Fatalf("a reconciliation after the decision budget was spent: status %d, want 200 (its own budget)", status)
	}
}
