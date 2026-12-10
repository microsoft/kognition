// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package postgres

import (
	"context"
	"testing"
	"time"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
	"github.com/kognition-ai/kognition/internal/store"
)

// The channel and whether the decider owns the invocation are written in the same transaction as
// the decision, into its outbox, and are what a later reader of the approval sees.
func TestDecideRuntimeApprovalRecordsTheChannelAndSelfApprovalInTheOutbox(t *testing.T) {
	st := newTestStore(t)
	st.ConfigureRuntimeApprovalBindingKeys(runtimeApprovalTestKeys(t))
	ctx := context.Background()
	decide := func(invocationID string, mutate func(*store.RuntimeApprovalDecision)) (api.RuntimeApproval, bool, error) {
		_, approval, err := st.CreateOrGetRuntimeApproval(ctx, runtimeApprovalFixture(t, invocationID, api.RuntimeApprovalDecisionPending), runtimeApprovalPayload, 15*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		decision := store.RuntimeApprovalDecision{
			Decision: api.RuntimeApprovalDecisionApproved, ExpectedResourceVersion: approval.ResourceVersion,
			Issuer: "kubernetes.io/tokenreview", Subject: "alice", Channel: runtimeapproval.ChannelActionAPI, SelfApproved: true,
		}
		if mutate != nil {
			mutate(&decision)
		}
		return st.DecideRuntimeApproval(ctx, "team-a", invocationID, decision)
	}

	approved, applied, err := decide("evidence-a", nil)
	if err != nil || !applied {
		t.Fatalf("decide: applied=%v err=%v", applied, err)
	}
	payload := approved.Status.DecisionAudit.Payload
	if payload.Channel != runtimeapproval.ChannelActionAPI || !payload.SelfApproved || payload.Subject != "alice" {
		t.Fatalf("outbox = %+v, want channel action-api, self-approved, subject alice", payload)
	}
	persisted, err := st.GetRuntimeApprovalByInvocation(ctx, "team-a", "evidence-a")
	if err != nil || persisted.Status.DecisionAudit.Payload.Channel != runtimeapproval.ChannelActionAPI || !persisted.Status.DecisionAudit.Payload.SelfApproved {
		t.Fatalf("what was stored = %+v, err %v", persisted.Status.DecisionAudit, err)
	}

	// Not self-approved, another channel.
	other, _, err := decide("evidence-b", func(d *store.RuntimeApprovalDecision) {
		d.Channel, d.SelfApproved = runtimeapproval.ChannelBearerToken, false
	})
	if err != nil || other.Status.DecisionAudit.Payload.Channel != runtimeapproval.ChannelBearerToken || other.Status.DecisionAudit.Payload.SelfApproved {
		t.Fatalf("outbox = %+v, err %v", other.Status.DecisionAudit, err)
	}

	// A caller that records no channel (a test, an older writer) records none.
	legacy, _, err := decide("evidence-c", func(d *store.RuntimeApprovalDecision) { d.Channel, d.SelfApproved = "", false })
	if err != nil || legacy.Status.DecisionAudit.Payload.Channel != "" || legacy.Status.DecisionAudit.Payload.SelfApproved {
		t.Fatalf("outbox = %+v, err %v", legacy.Status.DecisionAudit, err)
	}

	// A value that is not a channel is refused, and nothing is written.
	if _, applied, err := decide("evidence-d", func(d *store.RuntimeApprovalDecision) { d.Channel = "grpc" }); err == nil || applied {
		t.Fatalf("an unknown channel was accepted: applied=%v err=%v", applied, err)
	}
	untouched, err := st.GetRuntimeApprovalByInvocation(ctx, "team-a", "evidence-d")
	if err != nil || untouched.Status.DecisionState != api.RuntimeApprovalDecisionPending {
		t.Fatalf("a refused decision changed the approval: %+v, err %v", untouched.Status, err)
	}

	// A decision that arrives after expiry is still a person's: the evidence is recorded.
	_, expiring, err := st.CreateOrGetRuntimeApproval(ctx, runtimeApprovalFixture(t, "evidence-e", api.RuntimeApprovalDecisionPending), runtimeApprovalPayload, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(ctx, `UPDATE runtime_approvals SET expires_at = transaction_timestamp(), data = jsonb_set(data, '{spec,expiresAt}', to_jsonb(transaction_timestamp())) WHERE workspace = 'team-a' AND invocation_id = 'evidence-e'`); err != nil {
		t.Fatal(err)
	}
	expired, _, err := st.DecideRuntimeApproval(ctx, "team-a", "evidence-e", store.RuntimeApprovalDecision{
		Decision: api.RuntimeApprovalDecisionApproved, ExpectedResourceVersion: expiring.ResourceVersion,
		Issuer: "kubernetes.io/tokenreview", Subject: "alice", Channel: runtimeapproval.ChannelActionAPI, SelfApproved: true,
	})
	if err != nil || expired.Status.DecisionState != api.RuntimeApprovalDecisionExpired || expired.Status.DecisionAudit.Payload.Channel != runtimeapproval.ChannelActionAPI || !expired.Status.DecisionAudit.Payload.SelfApproved {
		t.Fatalf("expired decision = %+v, err %v", expired.Status.DecisionAudit, err)
	}

	// A second decider changes nothing: the evidence of the first stands.
	_, second, err := st.CreateOrGetRuntimeApproval(ctx, runtimeApprovalFixture(t, "evidence-f", api.RuntimeApprovalDecisionPending), runtimeApprovalPayload, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.DecideRuntimeApproval(ctx, "team-a", "evidence-f", store.RuntimeApprovalDecision{
		Decision: api.RuntimeApprovalDecisionApproved, ExpectedResourceVersion: second.ResourceVersion,
		Issuer: "kubernetes.io/tokenreview", Subject: "alice", Channel: runtimeapproval.ChannelBearerToken,
	}); err != nil {
		t.Fatal(err)
	}
	again, appliedAgain, err := st.DecideRuntimeApproval(ctx, "team-a", "evidence-f", store.RuntimeApprovalDecision{
		Decision: api.RuntimeApprovalDecisionApproved, ExpectedResourceVersion: second.ResourceVersion,
		Issuer: "kubernetes.io/tokenreview", Subject: "bob", Channel: runtimeapproval.ChannelActionAPI, SelfApproved: true,
	})
	if err != nil || appliedAgain || again.Status.DecisionAudit.Payload.Channel != runtimeapproval.ChannelBearerToken || again.Status.DecisionAudit.Payload.SelfApproved || again.Status.DecidedBySubject != "alice" {
		t.Fatalf("a second decision changed the evidence: applied=%v %+v err %v", appliedAgain, again.Status.DecisionAudit, err)
	}
}
