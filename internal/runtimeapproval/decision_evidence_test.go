// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package runtimeapproval

import (
	"testing"
	"time"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
)

func decidedApproval() api.RuntimeApproval {
	decidedAt := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	approval := api.RuntimeApproval{
		ObjectMeta: api.ObjectMeta{Name: "ra-1", UID: "uid-1"},
		Spec:       api.RuntimeApprovalSpec{Workspace: "team-a", InvocationID: "inv-1"},
		Status: api.RuntimeApprovalStatus{
			DecisionState: api.RuntimeApprovalDecisionApproved, DecidedAt: &decidedAt,
			DecidedByIssuer: "kubernetes.io/tokenreview", DecidedBySubject: "alice",
		},
	}
	PopulateDecisionAudit(&approval)
	return approval
}

// How a decision arrived, and whether the person who made it owns the invocation it is about, are
// recorded in the decision's outbox evidence: atomically with the decision, and frozen with it.
func TestSetDecisionEvidenceRecordsTheChannelAndWhetherTheDeciderOwnsTheInvocation(t *testing.T) {
	for _, channel := range []string{ChannelBearerToken, ChannelActionAPI, ChannelStandaloneAPI} {
		for _, self := range []bool{false, true} {
			approval := decidedApproval()
			id := approval.Status.DecisionAudit.ID
			SetDecisionEvidence(&approval, channel, self)
			payload := approval.Status.DecisionAudit.Payload
			if payload.Channel != channel || payload.SelfApproved != self {
				t.Errorf("channel %q, self %v: payload = %+v", channel, self, payload)
			}
			if approval.Status.DecisionAudit.ID != id {
				t.Errorf("the outbox id changed with the evidence: %q -> %q", id, approval.Status.DecisionAudit.ID)
			}
			if payload.Subject != "alice" || payload.Issuer != "kubernetes.io/tokenreview" || payload.Decision != api.RuntimeApprovalDecisionApproved {
				t.Errorf("the rest of the payload changed: %+v", payload)
			}
		}
	}

	// Nothing to record on without an outbox (a Pending approval): no panic, no outbox invented.
	pending := api.RuntimeApproval{}
	SetDecisionEvidence(&pending, ChannelBearerToken, true)
	if pending.Status.DecisionAudit != nil {
		t.Fatal("evidence invented an outbox for an undecided approval")
	}
	SetDecisionEvidence(nil, ChannelBearerToken, true)
}

func TestValidDecisionChannel(t *testing.T) {
	for channel, want := range map[string]bool{
		ChannelBearerToken: true, ChannelActionAPI: true, ChannelStandaloneAPI: true,
		"": false, "Bearer-Token": false, "action-api ": false, "grpc": false,
	} {
		if got := ValidDecisionChannel(channel); got != want {
			t.Errorf("ValidDecisionChannel(%q) = %v, want %v", channel, got, want)
		}
	}
}
