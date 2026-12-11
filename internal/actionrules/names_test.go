// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionrules

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

// A name is compared exactly, which only protects the independence rule if a name cannot contain
// something that renders as nothing. unicode.IsPrint alone lets several of those through (a
// combining grapheme joiner, variation selectors, the Hangul filler, the braille blank), so the
// shared validator refuses them as well. A look-alike letter (a Cyrillic "а") cannot be told from
// the real one by any such rule, and the cluster's own comparison of the exact name is what holds.
func TestPrintableTextRefusesNamesThatContainInvisibleOrFormattingCharacters(t *testing.T) {
	// The look-alike letter is a Cyrillic "а": it is accepted, by design.
	accepted := []string{"alice@example.com", "3f2a9c1e-7b64-4c2d-9d51-0a1b2c3d4e5f", "José Ñandú", "Alice Smith", "oidc:team/payroll-approvers", "ticket://INC-42 resolved", "", "аlice", "e\u0301", "ok \U0001F44D"}
	for _, value := range accepted {
		if !PrintableText(value) {
			t.Errorf("%q was refused", value)
		}
	}
	refused := map[string]string{
		"a zero-width space":                 "al\u200Bice",
		"a zero-width joiner":                "al\u200Dice",
		"a soft hyphen":                      "al\u00ADice",
		"a bidirectional override":           "alice\u202E",
		"a bidirectional isolate":            "alice\u2066",
		"a byte order mark":                  "\uFEFFalice",
		"a tab":                              "ali\tce",
		"a newline":                          "alice\n",
		"a null":                             "alice\x00",
		"a non-breaking space":               "al\u00A0ice",
		"an ideographic space":               "al\u3000ice",
		"a combining grapheme joiner":        "al\u034Fice",
		"a variation selector (VS16)":        "alice\uFE0F",
		"a variation selector (VS1)":         "alice\uFE00",
		"a Mongolian variation selector":     "alice\u180B",
		"a supplementary variation selector": "alice\U000E0100",
		"the Hangul filler":                  "alice\u3164",
		"the halfwidth Hangul filler":        "alice\uFFA0",
		"the Hangul choseong filler":         "alice\u115F",
		"the braille blank":                  "alice\u2800",
		"a tag character":                    "alice\U000E0041",
		"an invalid UTF-8 byte":              "alice\xff",
	}
	for name, value := range refused {
		if PrintableText(value) {
			t.Errorf("%s (%q) was accepted", name, value)
		}
	}
}

// Every name the shared rules bound goes through the same validator: the caller, the approval's
// target and the evidence a reconciliation cites (which was bounded in length only).
func TestSharedRulesRefuseInvisibleCharactersInEveryNameTheyBound(t *testing.T) {
	const hidden = "\u034F"
	if validCaller(Caller{Username: "alice", UID: "u-1"}) != true {
		t.Fatal("a plain caller was refused")
	}
	for name, caller := range map[string]Caller{
		"a username": {Username: "al" + hidden + "ice", UID: "u-1"},
		"a UID":      {Username: "alice", UID: "u" + hidden},
	} {
		if validCaller(caller) {
			t.Errorf("a caller with %s holding an invisible character was accepted", name)
		}
	}
	request := validRequest()
	request.Namespace = "team" + hidden
	request.Name = runtimeapproval.CanonicalName(request.Namespace, request.InvocationID)
	if _, refusal := request.Validate(); refusal == nil {
		t.Error("an approval target with an invisible character was accepted")
	}

	reconcile := func(evidence string) *Error {
		return ReconcileRequest{Namespace: "team-a", Name: runtimeapproval.CanonicalName("team-a", "inv-1"), InvocationID: "inv-1",
			Disposition: runtimeapproval.ExecutionDispositionReconciledCompleted, EvidenceRef: evidence, ExpectedResourceVersion: 7,
			Channel: runtimeapproval.ChannelBearerToken}.Validate()
	}
	if refusal := reconcile("ticket://incident-42"); refusal != nil {
		t.Fatalf("a plain evidence reference was refused: %v", refusal)
	}
	for name, evidence := range map[string]string{
		"an invisible character": "ticket://inc" + hidden + "ident-42",
		"a zero-width space":     "ticket://incident\u200B-42",
		"a newline":              "ticket://incident-42\nnext",
		"a bidirectional mark":   "ticket://incident-42\u202E",
		"nothing":                "",
		"too long":               strings.Repeat("a", MaxReconciliationEvidenceRef+1),
	} {
		if refusal := reconcile(evidence); refusal == nil || refusal.Kind != KindInvalid {
			t.Errorf("evidence with %s: refusal = %v, want invalid", name, refusal)
		}
	}
}

type wideReviewer struct {
	admin     bool
	wideErr   error
	innerAns  bool
	innerErr  error
	accesses  []Access
	wideCalls int
}

func (r *wideReviewer) Allowed(_ context.Context, _ Caller, access Access) (bool, error) {
	r.accesses = append(r.accesses, access)
	if access.Verb == "*" {
		r.wideCalls++
		return r.admin, r.wideErr
	}
	return r.innerAns, r.innerErr
}

// A person the action server relays is refused when the cluster would let them do anything at all
// (a cluster-wide wildcard grant: cluster-admin, or a group an identity provider maps onto it). The
// forwarded identity is only as trustworthy as the server that forwards it, so an identity that is
// everything to the cluster cannot be asserted through it; such a person decides through their own
// credential on the bearer-token endpoint. A grant that merely covers this approval, or one
// wildcarded in a single dimension, is not refused. The question is asked before the real one, and
// a failure to ask is an error, never an allow.
func TestWithoutClusterAdministratorsRefusesAnIdentityTheClusterWouldLetDoAnything(t *testing.T) {
	caller := Caller{Username: "alice", UID: "u-1", Groups: []string{"approvers"}}
	real := Access{Namespace: "team-a", Group: apiGroup, Resource: "runtimeapprovals", Subresource: "decision", Verb: "approve", Name: "ra-1"}
	for name, test := range map[string]struct {
		reviewer  *wideReviewer
		want      bool
		wantErr   bool
		wantInner bool // the real question was asked
	}{
		"an ordinary person who may decide":        {&wideReviewer{innerAns: true}, true, false, true},
		"an ordinary person who may not":           {&wideReviewer{innerAns: false}, false, false, true},
		"a cluster administrator":                  {&wideReviewer{admin: true, innerAns: true}, false, false, false},
		"the wildcard question cannot be answered": {&wideReviewer{wideErr: errors.New("down"), innerAns: true}, false, true, false},
		"the real question cannot be answered":     {&wideReviewer{innerErr: errors.New("down")}, false, true, true},
	} {
		got, err := WithoutClusterAdministrators(test.reviewer).Allowed(context.Background(), caller, real)
		if got != test.want || (err != nil) != test.wantErr {
			t.Errorf("%s: allowed %v, error %v; want %v, error %v", name, got, err, test.want, test.wantErr)
		}
		if test.reviewer.wideCalls != 1 {
			t.Errorf("%s: the wildcard question was asked %d times, want once", name, test.reviewer.wideCalls)
		}
		if asked := len(test.reviewer.accesses) == 2; asked != test.wantInner {
			t.Errorf("%s: accesses %+v, want the real question asked = %v", name, test.reviewer.accesses, test.wantInner)
		}
		if len(test.reviewer.accesses) > 0 {
			if first := test.reviewer.accesses[0]; first != (Access{Group: "*", Resource: "*", Verb: "*"}) {
				t.Errorf("%s: the wildcard question was %+v: it must be cluster-wide (no namespace, name or subresource) and wildcard in every dimension", name, first)
			}
		}
		if test.wantInner && test.reviewer.accesses[1] != real {
			t.Errorf("%s: the real question was changed to %+v", name, test.reviewer.accesses[1])
		}
	}
	if WithoutClusterAdministrators(nil) != nil {
		t.Error("a missing reviewer must stay missing, so the callers still answer 'authorization unavailable'")
	}
}

// Through the decider and the reconciler the refusal is the ordinary 403, after the cheaper
// refusals, and nothing is looked up, recorded or written for it.
func TestADecisionOrReconciliationByAClusterAdministratorIsForbiddenAndWritesNothing(t *testing.T) {
	caller := Caller{Username: "alice", UID: "u-1"}
	reviewer := &wideReviewer{admin: true, innerAns: true}
	approvals, audit, facts := &recordingStore{}, &recordingAudit{}, &fakeFacts{}
	_, refusal := NewApprovalDecider(WithoutClusterAdministrators(reviewer), approvals).WithFacts(facts).WithAudit(audit).Decide(context.Background(), caller, validRequest())
	if refusal == nil || refusal.Kind != KindForbidden || approvals.called != 0 || facts.called != 0 || len(audit.records) != 0 {
		t.Fatalf("decision: refusal %v, store %d, facts %d, records %d", refusal, approvals.called, facts.called, len(audit.records))
	}
	reconciliations, reconcileAudit := &recordingReconciliationStore{}, &recordingAudit{}
	_, refusal = NewApprovalReconciler(WithoutClusterAdministrators(reviewer), reconciliations).WithAudit(reconcileAudit).Reconcile(context.Background(), caller, validReconcileRequest())
	if refusal == nil || refusal.Kind != KindForbidden || reconciliations.called != 0 || len(reconcileAudit.records) != 0 {
		t.Fatalf("reconciliation: refusal %v, store %d, records %d", refusal, reconciliations.called, len(reconcileAudit.records))
	}
	// A forbidden subject is refused before the wildcard question is ever asked.
	asked := &wideReviewer{innerAns: true}
	if _, refusal := NewApprovalDecider(WithoutClusterAdministrators(asked), &recordingStore{}, "alice").Decide(context.Background(), caller, validRequest()); refusal == nil || len(asked.accesses) != 0 {
		t.Fatalf("a forbidden subject cost %d reviews, want none", len(asked.accesses))
	}
}
