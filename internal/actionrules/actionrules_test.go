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

type recordingReviewer struct {
	allowed bool
	err     error
	asked   []Access
	callers []Caller
}

func (r *recordingReviewer) Allowed(_ context.Context, caller Caller, access Access) (bool, error) {
	r.asked = append(r.asked, access)
	r.callers = append(r.callers, caller)
	return r.allowed, r.err
}

func TestCheckInvokeNeedsInvokeOnTheNamedAgent(t *testing.T) {
	reviewer := &recordingReviewer{allowed: true}
	caller := Caller{Username: "alice@example.com", UID: "u-1", Groups: []string{"team-a"}, Extra: map[string][]string{"oid": {"o-1"}}}
	if refusal := CheckInvoke(context.Background(), reviewer, caller, "team-a", "assistant"); refusal != nil {
		t.Fatalf("an allowed caller was refused: %v", refusal)
	}
	want := Access{Namespace: "team-a", Group: "kognition.dev", Resource: "agents", Verb: "invoke", Name: "assistant"}
	if len(reviewer.asked) != 1 || reviewer.asked[0] != want {
		t.Fatalf("asked %+v, want exactly %+v", reviewer.asked, want)
	}
	if got := reviewer.callers[0]; got.Username != caller.Username || got.UID != caller.UID || got.Groups[0] != "team-a" || got.Extra["oid"][0] != "o-1" {
		t.Fatalf("the review must be about the caller, with UID, groups and extra: %+v", got)
	}
}

func TestCheckInvokeFailsClosed(t *testing.T) {
	cases := map[string]struct {
		reviewer Reviewer
		caller   Caller
		agent    string
		kind     Kind
		message  string
	}{
		"denied":        {&recordingReviewer{allowed: false}, Caller{Username: "bob"}, "assistant", KindForbidden, "bob may not invoke agents assistant, so it may not start a conversation with it"},
		"review error":  {&recordingReviewer{err: errors.New("down")}, Caller{Username: "bob"}, "assistant", KindUnavailable, "agent invocation authorization is unavailable"},
		"no reviewer":   {nil, Caller{Username: "bob"}, "assistant", KindUnavailable, "agent invocation authorization is unavailable"},
		"anonymous":     {&recordingReviewer{allowed: true}, Caller{Username: "system:anonymous"}, "assistant", KindUnauthenticated, "requires an authenticated user"},
		"no username":   {&recordingReviewer{allowed: true}, Caller{}, "assistant", KindUnauthenticated, "requires an authenticated user"},
		"unnamed agent": {&recordingReviewer{allowed: true}, Caller{Username: "bob"}, "  ", KindInvalid, "must name the Agent"},
		"padded name":   {&recordingReviewer{allowed: false}, Caller{Username: "bob"}, " assistant ", KindForbidden, "may not invoke agents assistant"},
	}
	for name, test := range cases {
		refusal := CheckInvoke(context.Background(), test.reviewer, test.caller, "team-a", test.agent)
		if refusal == nil || refusal.Kind != test.kind || !strings.Contains(refusal.Message, test.message) {
			t.Errorf("%s: got %+v, want kind %s containing %q", name, refusal, test.kind, test.message)
		}
	}
	// An unauthenticated or malformed request must never reach the reviewer.
	reviewer := &recordingReviewer{allowed: true}
	_ = CheckInvoke(context.Background(), reviewer, Caller{Username: "system:anonymous"}, "team-a", "assistant")
	_ = CheckInvoke(context.Background(), reviewer, Caller{Username: "bob"}, "team-a", "")
	if len(reviewer.asked) != 0 {
		t.Fatalf("a refused request reached the reviewer: %+v", reviewer.asked)
	}
}

type recordingStore struct {
	err        error
	called     int
	decision   store.RuntimeApprovalDecision
	result     api.RuntimeApproval
	notApplied bool // the store found the approval already decided, or declined
}

func (s *recordingStore) DecideRuntimeApproval(_ context.Context, _, _ string, decision store.RuntimeApprovalDecision) (api.RuntimeApproval, bool, error) {
	s.called++
	s.decision = decision
	return s.result, s.err == nil && !s.notApplied, s.err
}

func validRequest() ApprovalRequest {
	return ApprovalRequest{Namespace: "team-a", InvocationID: "inv-1", Name: runtimeapproval.CanonicalName("team-a", "inv-1"), Decision: "approve", ExpectedResourceVersion: 7, Channel: runtimeapproval.ChannelBearerToken}
}

// fakeFacts answers what is known about the invocation an approval was raised for.
type fakeFacts struct {
	facts       ApprovalFacts // the owner; the policy comes from required and policyErr below
	err         error
	called      int
	asked       struct{ namespace, invocationID string }
	required    bool
	policyErr   error
	policyCalls int
}

func (f *fakeFacts) ApprovalFacts(_ context.Context, namespace, invocationID string) (ApprovalFacts, error) {
	f.called++
	f.asked.namespace, f.asked.invocationID = namespace, invocationID
	facts := f.facts
	facts.RequireIndependentApprover = func(context.Context) (bool, error) {
		f.policyCalls++
		return f.required, f.policyErr
	}
	return facts, f.err
}

func ownedBy(owner Owner) *fakeFacts { return &fakeFacts{facts: ApprovalFacts{Owner: owner}} }

// Every decision records how it arrived, and whether the person who made it owns the invocation
// the approval was raised for. The owner is looked up after the person has been authorized, and
// the store only records the answer.
func TestDecideApprovalRecordsTheChannelAndWhetherTheDeciderOwnsTheInvocation(t *testing.T) {
	caller := Caller{Username: "carol", UID: "u-2"}
	for name, test := range map[string]struct {
		owners  *fakeFacts
		channel string
		self    bool
	}{
		"the owner decides":                   {ownedBy(Owner{Username: "carol"}), runtimeapproval.ChannelActionAPI, true},
		"the owner decides, UIDs agree":       {ownedBy(Owner{Username: "carol", UID: "u-2"}), runtimeapproval.ChannelBearerToken, true},
		"another person owns it":              {ownedBy(Owner{Username: "alice"}), runtimeapproval.ChannelActionAPI, false},
		"the owner's name, another UID":       {ownedBy(Owner{Username: "carol", UID: "other"}), runtimeapproval.ChannelActionAPI, true},
		"nobody is recorded as the owner":     {&fakeFacts{}, runtimeapproval.ChannelBearerToken, false},
		"a look-alike name":                   {ownedBy(Owner{Username: "Carol"}), runtimeapproval.ChannelBearerToken, false},
		"no owner lookup is configured (nil)": {nil, runtimeapproval.ChannelStandaloneAPI, false},
	} {
		approvals := &recordingStore{}
		decider := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals)
		if test.owners != nil {
			decider = decider.WithFacts(test.owners)
		}
		request := validRequest()
		request.Channel = test.channel
		if _, refusal := decider.Decide(context.Background(), caller, request); refusal != nil {
			t.Fatalf("%s: refused: %v", name, refusal)
		}
		if got := approvals.decision; got.Channel != test.channel || got.SelfApproved != test.self {
			t.Errorf("%s: recorded channel %q self %v, want %q %v", name, got.Channel, got.SelfApproved, test.channel, test.self)
		}
		if test.owners != nil && (test.owners.asked.namespace != "team-a" || test.owners.asked.invocationID != "inv-1") {
			t.Errorf("%s: the owner was asked for %+v", name, test.owners.asked)
		}
	}
}

// Where the approval's policy requires an independent approver, the owner of the invocation cannot
// approve it, and nothing is written. Rejecting is always allowed (it is the safe direction), and
// the rule never touches anyone who is not the owner, or an approval whose policy does not ask. The
// policy is resolved only when it can matter (the owner approving), so a class that cannot be read
// never blocks a rejection or another person's approval.
func TestDecideApprovalRefusesTheOwnerWhereThePolicyRequiresAnIndependentApprover(t *testing.T) {
	caller := Caller{Username: "carol", UID: "u-2"}
	required := func(owner Owner) *fakeFacts { return &fakeFacts{facts: ApprovalFacts{Owner: owner}, required: true} }
	unreadable := func(owner Owner) *fakeFacts {
		return &fakeFacts{facts: ApprovalFacts{Owner: owner}, required: true, policyErr: errors.New("class gone")}
	}
	unknownOwner := func(required bool, policyErr error) *fakeFacts {
		return &fakeFacts{facts: ApprovalFacts{OwnerUnknown: true}, required: required, policyErr: policyErr}
	}
	for name, test := range map[string]struct {
		facts       *fakeFacts
		decision    string
		kind        Kind // the refusal, or "" for a decision that is recorded
		self        bool
		policyCalls int
	}{
		"the owner approves":                        {required(Owner{Username: "carol"}), "approve", KindForbidden, false, 1},
		"the owner approves, UIDs agree":            {required(Owner{Username: "carol", UID: "u-2"}), "approve", KindForbidden, false, 1},
		"the owner rejects":                         {required(Owner{Username: "carol"}), "reject", "", true, 0},
		"another person approves":                   {required(Owner{Username: "alice"}), "approve", "", false, 0},
		"the owner's name with another UID":         {required(Owner{Username: "carol", UID: "other"}), "approve", KindForbidden, false, 1},
		"nobody owns the invocation":                {required(Owner{}), "approve", "", false, 0},
		"the owner is unknown":                      {unknownOwner(true, nil), "approve", KindForbidden, false, 1},
		"the owner is unknown, rejecting":           {unknownOwner(true, nil), "reject", "", false, 0},
		"the owner is unknown, the policy is off":   {unknownOwner(false, nil), "approve", "", false, 1},
		"the owner is unknown, the policy is lost":  {unknownOwner(true, errors.New("class gone")), "approve", KindUnavailable, false, 1},
		"the owner approves, the policy is off":     {ownedBy(Owner{Username: "carol"}), "approve", "", true, 1},
		"the owner rejects, the policy is off":      {ownedBy(Owner{Username: "carol"}), "reject", "", true, 0},
		"the owner approves, the policy is unknown": {unreadable(Owner{Username: "carol"}), "approve", KindUnavailable, false, 1},
		"the owner rejects, the policy is unknown":  {unreadable(Owner{Username: "carol"}), "reject", "", true, 0},
		"another approves, the policy is unknown":   {unreadable(Owner{Username: "alice"}), "approve", "", false, 0},
	} {
		approvals := &recordingStore{}
		request := validRequest()
		request.Decision = test.decision
		_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithFacts(test.facts).Decide(context.Background(), caller, request)
		if test.facts.policyCalls != test.policyCalls {
			t.Errorf("%s: the policy was resolved %d times, want %d", name, test.facts.policyCalls, test.policyCalls)
		}
		if test.kind != "" {
			if refusal == nil || refusal.Kind != test.kind || approvals.called != 0 {
				t.Errorf("%s: got %+v, store calls %d, want %s and no write", name, refusal, approvals.called, test.kind)
			}
			if test.kind == KindForbidden && !strings.Contains(refusal.Message, "other than the invocation's owner") {
				t.Errorf("%s: the refusal does not say why: %q", name, refusal.Message)
			}
			continue
		}
		if refusal != nil || approvals.called != 1 || approvals.decision.SelfApproved != test.self {
			t.Errorf("%s: got %+v, store calls %d, self %v, want a decision recorded with self %v", name, refusal, approvals.called, approvals.decision.SelfApproved, test.self)
		}
	}
}

// The policy is judged for a decision that would be new. A person repeating, after a lost response,
// the decision the store already recorded for them is answered from the record, whatever the policy
// says now (it may have been turned on, or its class deleted, since): refusing it would contradict a
// decision that was legitimately made.
func TestDecideApprovalPolicyDoesNotRefuseTheRetryOfADecisionAlreadyRecorded(t *testing.T) {
	caller := Caller{Username: "carol", UID: "u-2"}
	decided := func(state, by string) api.RuntimeApprovalStatus {
		return api.RuntimeApprovalStatus{DecisionState: state, DecidedByIssuer: TokenReviewIssuer, DecidedBySubject: by}
	}
	for name, test := range map[string]struct {
		current   api.RuntimeApprovalStatus
		policyErr error
		kind      Kind // the refusal, or "" for an answer from the record
		calls     int
	}{
		"the owner repeats their approval, the policy is on now":  {decided(api.RuntimeApprovalDecisionApproved, "carol"), nil, "", 0},
		"the owner repeats their approval, the class is gone now": {decided(api.RuntimeApprovalDecisionApproved, "carol"), errors.New("class gone"), "", 0},
		"the owner's approval had expired at decision time":       {decided(api.RuntimeApprovalDecisionExpired, "carol"), nil, "", 0},
		"another person approved first":                           {decided(api.RuntimeApprovalDecisionApproved, "alice"), nil, KindForbidden, 1},
		"the owner rejected first, then approves":                 {decided(api.RuntimeApprovalDecisionRejected, "carol"), nil, KindForbidden, 1},
		"the approval is still pending":                           {api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionPending}, nil, KindForbidden, 1},
	} {
		facts := &fakeFacts{facts: ApprovalFacts{Owner: Owner{Username: "carol"}, Current: test.current}, required: true, policyErr: test.policyErr}
		approvals := &recordingStore{notApplied: true, result: api.RuntimeApproval{Status: test.current}}
		_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithFacts(facts).Decide(context.Background(), caller, validRequest())
		if facts.policyCalls != test.calls {
			t.Errorf("%s: the policy was resolved %d times, want %d", name, facts.policyCalls, test.calls)
		}
		if test.kind == "" && (refusal != nil || approvals.called != 1) {
			t.Errorf("%s: got %+v, store calls %d, want the recorded answer", name, refusal, approvals.called)
		}
		if test.kind != "" && (refusal == nil || refusal.Kind != test.kind || approvals.called != 0) {
			t.Errorf("%s: got %+v, store calls %d, want %s and no store call", name, refusal, approvals.called, test.kind)
		}
	}
}

// The owner is looked up only for a person who has been authorized, and a lookup that cannot be
// answered refuses the decision: the evidence must not be guessed.
func TestDecideApprovalOwnerLookupFailsClosedAndComesAfterAuthorization(t *testing.T) {
	for name, test := range map[string]struct {
		err  error
		kind Kind
	}{
		"the lookup fails":              {errors.New("down"), KindUnavailable},
		"the approval is not found":     {store.ErrNotFound, KindNotFound},
		"the lookup reports a conflict": {store.ErrConflict, KindUnavailable},
	} {
		owners, approvals := &fakeFacts{err: test.err}, &recordingStore{}
		_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).WithFacts(owners).Decide(context.Background(), Caller{Username: "carol"}, validRequest())
		if refusal == nil || refusal.Kind != test.kind {
			t.Errorf("%s: got %+v, want %s", name, refusal, test.kind)
		}
		if approvals.called != 0 {
			t.Errorf("%s: a decision was written without its evidence", name)
		}
	}
	for name, test := range map[string]struct {
		reviewer Reviewer
		caller   Caller
	}{
		"not allowed":  {&recordingReviewer{allowed: false}, Caller{Username: "carol"}},
		"review error": {&recordingReviewer{err: errors.New("down")}, Caller{Username: "carol"}},
		"forbidden":    {&recordingReviewer{allowed: true}, Caller{Username: "system:serviceaccount:kognition-system:kognition-action-server"}},
		"no username":  {&recordingReviewer{allowed: true}, Caller{}},
	} {
		owners := &fakeFacts{}
		_, _ = NewApprovalDecider(test.reviewer, &recordingStore{}, "system:serviceaccount:kognition-system:kognition-action-server").WithFacts(owners).Decide(context.Background(), test.caller, validRequest())
		if owners.called != 0 {
			t.Errorf("%s: the owner was looked up for a caller who was refused", name)
		}
	}
}

func TestDecideApprovalRequiresAKnownChannel(t *testing.T) {
	for name, channel := range map[string]string{"none": "", "unknown": "grpc", "padded": "action-api ", "wrong case": "Action-API"} {
		request := validRequest()
		request.Channel = channel
		approvals := &recordingStore{}
		_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, approvals).Decide(context.Background(), Caller{Username: "carol"}, request)
		if refusal == nil || refusal.Kind != KindInvalid || approvals.called != 0 {
			t.Errorf("%s: got %+v, store calls %d, want an invalid request and no write", name, refusal, approvals.called)
		}
	}
}

func TestDecideApprovalReviewsTheCallerForTheDecisionSubresourceThenWrites(t *testing.T) {
	reviewer := &recordingReviewer{allowed: true}
	approvals := &recordingStore{}
	decider := NewApprovalDecider(reviewer, approvals)
	caller := Caller{Username: "carol", UID: "u-2", Groups: []string{"approvers"}}
	if _, refusal := decider.Decide(context.Background(), caller, validRequest()); refusal != nil {
		t.Fatalf("refused: %v", refusal)
	}
	want := Access{Namespace: "team-a", Group: "kognition.dev", Resource: "runtimeapprovals", Subresource: "decision", Verb: "approve", Name: validRequest().Name}
	if len(reviewer.asked) != 1 || reviewer.asked[0] != want {
		t.Fatalf("asked %+v, want %+v", reviewer.asked, want)
	}
	got := approvals.decision
	if got.Decision != api.RuntimeApprovalDecisionApproved || got.ExpectedResourceVersion != 7 || got.Issuer != TokenReviewIssuer || got.Subject != "carol" {
		t.Fatalf("the decision must be recorded with the token-review issuer and the person's username, so the independence rule still matches: %+v", got)
	}

	reject := validRequest()
	reject.Decision = "reject"
	if _, refusal := decider.Decide(context.Background(), caller, reject); refusal != nil || approvals.decision.Decision != api.RuntimeApprovalDecisionRejected || reviewer.asked[1].Verb != "reject" {
		t.Fatalf("reject: %v %+v %+v", refusal, approvals.decision, reviewer.asked)
	}
}

func TestDecideApprovalRefusesBeforeAnyWrite(t *testing.T) {
	forbidden := "system:serviceaccount:kognition-system:kognition-action-server"
	cases := map[string]struct {
		request  func(*ApprovalRequest)
		caller   Caller
		reviewer Reviewer
		kind     Kind
	}{
		"bad target":       {func(r *ApprovalRequest) { r.Name = "other" }, Caller{Username: "carol"}, &recordingReviewer{allowed: true}, KindInvalid},
		"no invocation":    {func(r *ApprovalRequest) { r.InvocationID = "" }, Caller{Username: "carol"}, &recordingReviewer{allowed: true}, KindInvalid},
		"no namespace":     {func(r *ApprovalRequest) { r.Namespace = "" }, Caller{Username: "carol"}, &recordingReviewer{allowed: true}, KindInvalid},
		"no version":       {func(r *ApprovalRequest) { r.ExpectedResourceVersion = 0 }, Caller{Username: "carol"}, &recordingReviewer{allowed: true}, KindInvalid},
		"negative version": {func(r *ApprovalRequest) { r.ExpectedResourceVersion = -1 }, Caller{Username: "carol"}, &recordingReviewer{allowed: true}, KindInvalid},
		"unknown verb":     {func(r *ApprovalRequest) { r.Decision = "delete" }, Caller{Username: "carol"}, &recordingReviewer{allowed: true}, KindInvalid},
		"forbidden caller": {func(*ApprovalRequest) {}, Caller{Username: forbidden}, &recordingReviewer{allowed: true}, KindForbidden},
		"not allowed":      {func(*ApprovalRequest) {}, Caller{Username: "carol"}, &recordingReviewer{allowed: false}, KindForbidden},
		"review error":     {func(*ApprovalRequest) {}, Caller{Username: "carol"}, &recordingReviewer{err: errors.New("down")}, KindUnavailable},
		"no reviewer":      {func(*ApprovalRequest) {}, Caller{Username: "carol"}, nil, KindUnavailable},
		"no username":      {func(*ApprovalRequest) {}, Caller{}, &recordingReviewer{allowed: true}, KindUnauthenticated},
	}
	for name, test := range cases {
		approvals := &recordingStore{}
		request := validRequest()
		test.request(&request)
		_, refusal := NewApprovalDecider(test.reviewer, approvals, forbidden).Decide(context.Background(), test.caller, request)
		if refusal == nil || refusal.Kind != test.kind {
			t.Errorf("%s: got %+v, want kind %s", name, refusal, test.kind)
		}
		if approvals.called != 0 {
			t.Errorf("%s: a refused request reached the store", name)
		}
	}

	// A forbidden caller (the action server's own account) is refused before the cluster is even asked.
	reviewer := &recordingReviewer{allowed: true}
	_, _ = NewApprovalDecider(reviewer, &recordingStore{}, forbidden).Decide(context.Background(), Caller{Username: forbidden}, validRequest())
	if len(reviewer.asked) != 0 {
		t.Fatal("the forbidden-subject check must come before the authorization review")
	}
}

// The store returns an approval that was already decided without an error, and before it looks at
// the version. A decider that took that for success would tell a second person that their
// decision was recorded (and a stale version would never be refused). It answers 200 only for a
// decision this call applied, or for the same person repeating the same outcome, which is how a
// lost response is retried; every other case is a conflict with a neutral body.
func TestDecideApprovalDoesNotReportSomeoneElsesDecisionAsTheCallers(t *testing.T) {
	decided := func(state, issuer, subject string) api.RuntimeApproval {
		approval := api.RuntimeApproval{}
		approval.Status.DecisionState, approval.Status.DecidedByIssuer, approval.Status.DecidedBySubject = state, issuer, subject
		return approval
	}
	caller := Caller{Username: "carol"}
	for name, test := range map[string]struct {
		store    *recordingStore
		request  func(*ApprovalRequest)
		wantKind Kind // empty means success
	}{
		"applied by this call":                     {&recordingStore{result: decided(api.RuntimeApprovalDecisionApproved, TokenReviewIssuer, "carol")}, nil, ""},
		"applied, found already expired":           {&recordingStore{result: decided(api.RuntimeApprovalDecisionExpired, TokenReviewIssuer, "carol")}, nil, ""},
		"decided by another person, same outcome":  {&recordingStore{notApplied: true, result: decided(api.RuntimeApprovalDecisionApproved, TokenReviewIssuer, "dave")}, nil, KindConflict},
		"decided by another person, other outcome": {&recordingStore{notApplied: true, result: decided(api.RuntimeApprovalDecisionRejected, TokenReviewIssuer, "dave")}, nil, KindConflict},
		"a stale version after someone decided":    {&recordingStore{notApplied: true, result: decided(api.RuntimeApprovalDecisionApproved, TokenReviewIssuer, "dave")}, func(r *ApprovalRequest) { r.ExpectedResourceVersion = 1 }, KindConflict},
		"another person's decision, at the version the approval is at": {&recordingStore{notApplied: true, result: func() api.RuntimeApproval {
			approval := decided(api.RuntimeApprovalDecisionApproved, TokenReviewIssuer, "dave")
			approval.ResourceVersion = validRequest().ExpectedResourceVersion
			return approval
		}()}, nil, KindConflict},
		"the same person repeating the outcome":                      {&recordingStore{notApplied: true, result: decided(api.RuntimeApprovalDecisionApproved, TokenReviewIssuer, "carol")}, nil, ""},
		"the same person changing their mind":                        {&recordingStore{notApplied: true, result: decided(api.RuntimeApprovalDecisionRejected, TokenReviewIssuer, "carol")}, nil, KindConflict},
		"the same name from another issuer":                          {&recordingStore{notApplied: true, result: decided(api.RuntimeApprovalDecisionApproved, "https://other.example", "carol")}, nil, KindConflict},
		"decided as expired by someone":                              {&recordingStore{notApplied: true, result: decided(api.RuntimeApprovalDecisionExpired, TokenReviewIssuer, "dave")}, nil, KindConflict},
		"the same person's decision that landed as expired, retried": {&recordingStore{notApplied: true, result: decided(api.RuntimeApprovalDecisionExpired, TokenReviewIssuer, "carol")}, nil, ""},
		"expired by the system, with no decider":                     {&recordingStore{notApplied: true, result: decided(api.RuntimeApprovalDecisionExpired, "", "")}, nil, KindConflict},
		"not applied and still pending":                              {&recordingStore{notApplied: true, result: decided(api.RuntimeApprovalDecisionPending, "", "")}, nil, KindConflict},
	} {
		request := validRequest()
		if test.request != nil {
			test.request(&request)
		}
		approval, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, test.store).Decide(context.Background(), caller, request)
		switch {
		case test.wantKind == "" && refusal != nil:
			t.Errorf("%s: refused: %v", name, refusal)
		case test.wantKind == "" && approval.Status.DecisionState != test.store.result.Status.DecisionState:
			t.Errorf("%s: the stored approval was not returned: %+v", name, approval)
		case test.wantKind != "" && (refusal == nil || refusal.Kind != test.wantKind || refusal.Message != "RuntimeApproval conflict"):
			t.Errorf("%s: got %+v, want a neutral %s", name, refusal, test.wantKind)
		case test.wantKind != "" && approval.Status.DecidedBySubject != "":
			t.Errorf("%s: a refusal must not return the approval (it names who decided): %+v", name, approval)
		}
	}
}

func TestDecisionOutcomeIsDecidedByWhoActedAndWhatWasDone(t *testing.T) {
	approval := api.RuntimeApproval{}
	approval.Status.DecisionState, approval.Status.DecidedByIssuer, approval.Status.DecidedBySubject = api.RuntimeApprovalDecisionRejected, "https://issuer.example", "carol"
	for name, test := range map[string]struct {
		applied                bool
		decision, issuer, user string
		conflict               bool
	}{
		"applied":                             {true, api.RuntimeApprovalDecisionApproved, "x", "y", false},
		"the same decider, retried":           {false, api.RuntimeApprovalDecisionRejected, "https://issuer.example", "carol", false},
		"another person":                      {false, api.RuntimeApprovalDecisionRejected, "https://issuer.example", "dave", true},
		"another outcome":                     {false, api.RuntimeApprovalDecisionApproved, "https://issuer.example", "carol", true},
		"another issuer":                      {false, api.RuntimeApprovalDecisionRejected, "https://other.example", "carol", true},
		"no decider known":                    {false, api.RuntimeApprovalDecisionRejected, "", "", true},
		"the same decider, landed as expired": {false, api.RuntimeApprovalDecisionRejected, "https://issuer.example", "carol", false},
	} {
		subject := approval
		if name == "the same decider, landed as expired" {
			subject.Status.DecisionState = api.RuntimeApprovalDecisionExpired
		}
		refusal := DecisionOutcome(subject, test.applied, test.decision, test.issuer, test.user)
		if (refusal != nil) != test.conflict || (refusal != nil && refusal.Kind != KindConflict) {
			t.Errorf("%s: got %+v, want conflict=%v", name, refusal, test.conflict)
		}
	}
	// An approval decided by no recorded person must not match a caller with no name.
	unattributed := api.RuntimeApproval{}
	unattributed.Status.DecisionState = api.RuntimeApprovalDecisionRejected
	if refusal := DecisionOutcome(unattributed, false, api.RuntimeApprovalDecisionRejected, "", ""); refusal == nil {
		t.Error("an empty decider matched an empty caller")
	}
}

type recordingReconciliationStore struct {
	err    error
	called int
	got    struct {
		namespace, invocationID                string
		expectedResourceVersion                int64
		disposition, evidenceRef, issuer, user string
	}
}

func (s *recordingReconciliationStore) ReconcileRuntimeApprovalExecution(_ context.Context, namespace, invocationID string, expectedResourceVersion int64, disposition, evidenceRef, issuer, subject string) (api.RuntimeApproval, error) {
	s.called++
	s.got.namespace, s.got.invocationID, s.got.expectedResourceVersion = namespace, invocationID, expectedResourceVersion
	s.got.disposition, s.got.evidenceRef, s.got.issuer, s.got.user = disposition, evidenceRef, issuer, subject
	return api.RuntimeApproval{}, s.err
}

func validReconcileRequest() ReconcileRequest {
	return ReconcileRequest{
		Namespace: "team-a", InvocationID: "inv-1", Name: runtimeapproval.CanonicalName("team-a", "inv-1"), Channel: runtimeapproval.ChannelBearerToken,
		Disposition: runtimeapproval.ExecutionDispositionReconciledCompleted, EvidenceRef: "ticket://incident-42", ExpectedResourceVersion: 7,
	}
}

// Reconciliation is the operator's evidence-bound resolution of an Uncertain execution. It is
// reviewed for its own verb on its own subresource, recorded with the token-review issuer and the
// person's username, and refused for the accounts that may never decide.
func TestReconcileReviewsTheCallerForTheReconcileVerbThenWrites(t *testing.T) {
	reviewer := &recordingReviewer{allowed: true}
	reconciliations := &recordingReconciliationStore{}
	caller := Caller{Username: "olga", UID: "u-3", Groups: []string{"operators"}}
	if _, refusal := NewApprovalReconciler(reviewer, reconciliations).Reconcile(context.Background(), caller, validReconcileRequest()); refusal != nil {
		t.Fatalf("refused: %v", refusal)
	}
	want := Access{Namespace: "team-a", Group: "kognition.dev", Resource: "runtimeapprovals", Subresource: "reconcile", Verb: "reconcile", Name: validReconcileRequest().Name}
	if len(reviewer.asked) != 1 || reviewer.asked[0] != want || reviewer.callers[0].UID != "u-3" || reviewer.callers[0].Groups[0] != "operators" {
		t.Fatalf("asked %+v for %+v, want %+v about the whole caller", reviewer.asked, reviewer.callers, want)
	}
	got := reconciliations.got
	if got.namespace != "team-a" || got.invocationID != "inv-1" || got.expectedResourceVersion != 7 || got.disposition != runtimeapproval.ExecutionDispositionReconciledCompleted ||
		got.evidenceRef != "ticket://incident-42" || got.issuer != TokenReviewIssuer || got.user != "olga" {
		t.Fatalf("recorded %+v", got)
	}
}

func TestReconcileRefusesBeforeAnyWrite(t *testing.T) {
	forbidden := "system:serviceaccount:kognition-system:kognition-action-server"
	cases := map[string]struct {
		request  func(*ReconcileRequest)
		caller   Caller
		reviewer Reviewer
		kind     Kind
		message  string
	}{
		"bad target":       {func(r *ReconcileRequest) { r.Name = "other" }, Caller{Username: "olga"}, &recordingReviewer{allowed: true}, KindInvalid, "invalid RuntimeApproval target"},
		"no version":       {func(r *ReconcileRequest) { r.ExpectedResourceVersion = 0 }, Caller{Username: "olga"}, &recordingReviewer{allowed: true}, KindInvalid, "invalid RuntimeApproval target"},
		"no invocation":    {func(r *ReconcileRequest) { r.InvocationID = "" }, Caller{Username: "olga"}, &recordingReviewer{allowed: true}, KindInvalid, "invalid RuntimeApproval target"},
		"bad disposition":  {func(r *ReconcileRequest) { r.Disposition = "Whatever" }, Caller{Username: "olga"}, &recordingReviewer{allowed: true}, KindInvalid, "invalid reconciliation disposition"},
		"no evidence":      {func(r *ReconcileRequest) { r.EvidenceRef = "" }, Caller{Username: "olga"}, &recordingReviewer{allowed: true}, KindInvalid, "invalid reconciliation evidence reference"},
		"long evidence":    {func(r *ReconcileRequest) { r.EvidenceRef = strings.Repeat("x", 513) }, Caller{Username: "olga"}, &recordingReviewer{allowed: true}, KindInvalid, "invalid reconciliation evidence reference"},
		"forbidden caller": {func(*ReconcileRequest) {}, Caller{Username: forbidden}, &recordingReviewer{allowed: true}, KindForbidden, "forbidden"},
		"not allowed":      {func(*ReconcileRequest) {}, Caller{Username: "olga"}, &recordingReviewer{allowed: false}, KindForbidden, "forbidden"},
		"review error":     {func(*ReconcileRequest) {}, Caller{Username: "olga"}, &recordingReviewer{err: errors.New("down")}, KindUnavailable, "authorization unavailable"},
		"no reviewer":      {func(*ReconcileRequest) {}, Caller{Username: "olga"}, nil, KindUnavailable, "authorization unavailable"},
		"no username":      {func(*ReconcileRequest) {}, Caller{}, &recordingReviewer{allowed: true}, KindUnauthenticated, "invalid credentials"},
	}
	for name, test := range cases {
		reconciliations := &recordingReconciliationStore{}
		request := validReconcileRequest()
		test.request(&request)
		_, refusal := NewApprovalReconciler(test.reviewer, reconciliations, forbidden).Reconcile(context.Background(), test.caller, request)
		if refusal == nil || refusal.Kind != test.kind || refusal.Message != test.message {
			t.Errorf("%s: got %+v, want %s %q", name, refusal, test.kind, test.message)
		}
		if reconciliations.called != 0 {
			t.Errorf("%s: a refused request reached the store", name)
		}
	}
	reviewer := &recordingReviewer{allowed: true}
	_, _ = NewApprovalReconciler(reviewer, &recordingReconciliationStore{}, forbidden).Reconcile(context.Background(), Caller{Username: forbidden}, validReconcileRequest())
	if len(reviewer.asked) != 0 {
		t.Fatal("the forbidden-subject check must come before the authorization review")
	}
}

func TestReconcileMapsStoreErrors(t *testing.T) {
	for name, test := range map[string]struct {
		err  error
		kind Kind
		text string
	}{
		"not found": {store.ErrNotFound, KindNotFound, "RuntimeApproval not found"},
		"conflict":  {store.ErrConflict, KindConflict, "RuntimeApproval conflict"},
		"other":     {errors.New("database exploded: password=secret"), KindInternal, "reconciliation failed"},
	} {
		_, refusal := NewApprovalReconciler(&recordingReviewer{allowed: true}, &recordingReconciliationStore{err: test.err}).Reconcile(context.Background(), Caller{Username: "olga"}, validReconcileRequest())
		if refusal == nil || refusal.Kind != test.kind || refusal.Message != test.text {
			t.Errorf("%s: got %+v, want %s %q", name, refusal, test.kind, test.text)
		}
	}
}

func TestDecideApprovalMapsStoreErrors(t *testing.T) {
	cases := map[string]struct {
		err  error
		kind Kind
		text string
	}{
		"self approval": {store.ErrSelfApproval, KindForbidden, "forbidden"},
		"not found":     {store.ErrNotFound, KindNotFound, "RuntimeApproval not found"},
		"conflict":      {store.ErrConflict, KindConflict, "RuntimeApproval conflict"},
		"other":         {errors.New("database exploded: password=secret"), KindInternal, "decision failed"},
	}
	for name, test := range cases {
		_, refusal := NewApprovalDecider(&recordingReviewer{allowed: true}, &recordingStore{err: test.err}).Decide(context.Background(), Caller{Username: "carol"}, validRequest())
		if refusal == nil || refusal.Kind != test.kind || refusal.Message != test.text {
			t.Errorf("%s: got %+v, want %s %q", name, refusal, test.kind, test.text)
		}
	}
}

func TestErrorKindsHaveStableHTTPStatuses(t *testing.T) {
	want := map[Kind]int{KindInvalid: 400, KindUnauthenticated: 401, KindForbidden: 403, KindNotFound: 404, KindConflict: 409, KindRateLimited: 429, KindInternal: 500, KindUnavailable: 503}
	for kind, status := range want {
		if got := (&Error{Kind: kind}).HTTPStatus(); got != status {
			t.Errorf("%s = %d, want %d", kind, got, status)
		}
	}
}
