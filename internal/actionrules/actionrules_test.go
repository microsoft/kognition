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
	err      error
	called   int
	decision store.RuntimeApprovalDecision
	result   api.RuntimeApproval
}

func (s *recordingStore) DecideRuntimeApproval(_ context.Context, _, _ string, decision store.RuntimeApprovalDecision) (api.RuntimeApproval, error) {
	s.called++
	s.decision = decision
	return s.result, s.err
}

func validRequest() ApprovalRequest {
	return ApprovalRequest{Namespace: "team-a", InvocationID: "inv-1", Name: runtimeapproval.CanonicalName("team-a", "inv-1"), Decision: "approve", ExpectedResourceVersion: 7}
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
	want := map[Kind]int{KindInvalid: 400, KindUnauthenticated: 401, KindForbidden: 403, KindNotFound: 404, KindConflict: 409, KindInternal: 500, KindUnavailable: 503}
	for kind, status := range want {
		if got := (&Error{Kind: kind}).HTTPStatus(); got != status {
			t.Errorf("%s = %d, want %d", kind, got, status)
		}
	}
}
