// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"testing"
	"time"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
	"github.com/kognition-ai/kognition/internal/store"
)

// The channel and whether the decider owns the invocation are written with the decision, into its
// outbox, which is frozen with it, and are what a later reader of the approval sees.
func TestKubernetesDecideRuntimeApprovalRecordsTheChannelAndSelfApprovalInTheOutbox(t *testing.T) {
	ctx := context.Background()
	adapter := newRuntimeApprovalTestStore(t, newFakeClient(t))
	adapter.ConfigureRuntimeApprovalBindingKeys(kubernetesRuntimeApprovalTestKeys(t))
	create := func(invocationID string, ttl time.Duration) api.RuntimeApproval {
		_, approval, err := adapter.CreateOrGetRuntimeApproval(ctx, kubernetesRuntimeApprovalFixture(t, invocationID, api.RuntimeApprovalDecisionPending), kubernetesRuntimeApprovalPayload, ttl)
		if err != nil {
			t.Fatal(err)
		}
		return approval
	}
	decision := func(approval api.RuntimeApproval, mutate func(*store.RuntimeApprovalDecision)) store.RuntimeApprovalDecision {
		d := store.RuntimeApprovalDecision{
			Decision: api.RuntimeApprovalDecisionApproved, ExpectedResourceVersion: approval.ResourceVersion,
			Issuer: "kubernetes.io/tokenreview", Subject: "alice", Channel: runtimeapproval.ChannelActionAPI, SelfApproved: true,
		}
		if mutate != nil {
			mutate(&d)
		}
		return d
	}

	approval := create("evidence-a", time.Hour)
	approved, applied, err := adapter.DecideRuntimeApproval(ctx, "team-a", "evidence-a", decision(approval, nil))
	if err != nil || !applied {
		t.Fatalf("decide: applied=%v err=%v", applied, err)
	}
	payload := approved.Status.DecisionAudit.Payload
	if payload.Channel != runtimeapproval.ChannelActionAPI || !payload.SelfApproved || payload.Subject != "alice" {
		t.Fatalf("outbox = %+v, want channel action-api, self-approved, subject alice", payload)
	}
	persisted, err := adapter.GetRuntimeApprovalByInvocation(ctx, "team-a", "evidence-a")
	if err != nil || persisted.Status.DecisionAudit.Payload.Channel != runtimeapproval.ChannelActionAPI || !persisted.Status.DecisionAudit.Payload.SelfApproved {
		t.Fatalf("what was stored = %+v, err %v", persisted.Status.DecisionAudit, err)
	}

	other := create("evidence-b", time.Hour)
	bearer, _, err := adapter.DecideRuntimeApproval(ctx, "team-a", "evidence-b", decision(other, func(d *store.RuntimeApprovalDecision) {
		d.Channel, d.SelfApproved = runtimeapproval.ChannelBearerToken, false
	}))
	if err != nil || bearer.Status.DecisionAudit.Payload.Channel != runtimeapproval.ChannelBearerToken || bearer.Status.DecisionAudit.Payload.SelfApproved {
		t.Fatalf("outbox = %+v, err %v", bearer.Status.DecisionAudit, err)
	}

	legacyApproval := create("evidence-c", time.Hour)
	legacy, _, err := adapter.DecideRuntimeApproval(ctx, "team-a", "evidence-c", decision(legacyApproval, func(d *store.RuntimeApprovalDecision) { d.Channel, d.SelfApproved = "", false }))
	if err != nil || legacy.Status.DecisionAudit.Payload.Channel != "" || legacy.Status.DecisionAudit.Payload.SelfApproved {
		t.Fatalf("outbox = %+v, err %v", legacy.Status.DecisionAudit, err)
	}

	refused := create("evidence-d", time.Hour)
	if _, applied, err := adapter.DecideRuntimeApproval(ctx, "team-a", "evidence-d", decision(refused, func(d *store.RuntimeApprovalDecision) { d.Channel = "grpc" })); err == nil || applied {
		t.Fatalf("an unknown channel was accepted: applied=%v err=%v", applied, err)
	}
	untouched, err := adapter.GetRuntimeApprovalByInvocation(ctx, "team-a", "evidence-d")
	if err != nil || untouched.Status.DecisionState != api.RuntimeApprovalDecisionPending {
		t.Fatalf("a refused decision changed the approval: %+v, err %v", untouched.Status, err)
	}

	// A decision that arrives after expiry is still a person's: the evidence is recorded.
	expiring := create("evidence-e", 29*time.Second)
	expired, _, err := adapter.DecideRuntimeApproval(ctx, "team-a", "evidence-e", decision(expiring, nil))
	if err != nil || expired.Status.DecisionState != api.RuntimeApprovalDecisionExpired || expired.Status.DecisionAudit.Payload.Channel != runtimeapproval.ChannelActionAPI || !expired.Status.DecisionAudit.Payload.SelfApproved {
		t.Fatalf("expired decision = %+v, err %v", expired.Status.DecisionAudit, err)
	}

	// A second decider changes nothing: the evidence of the first stands.
	second := create("evidence-f", time.Hour)
	if _, _, err := adapter.DecideRuntimeApproval(ctx, "team-a", "evidence-f", decision(second, func(d *store.RuntimeApprovalDecision) {
		d.Channel, d.SelfApproved = runtimeapproval.ChannelBearerToken, false
	})); err != nil {
		t.Fatal(err)
	}
	again, appliedAgain, err := adapter.DecideRuntimeApproval(ctx, "team-a", "evidence-f", decision(second, func(d *store.RuntimeApprovalDecision) { d.Subject = "bob" }))
	if err != nil || appliedAgain || again.Status.DecisionAudit.Payload.Channel != runtimeapproval.ChannelBearerToken || again.Status.DecisionAudit.Payload.SelfApproved || again.Status.DecidedBySubject != "alice" {
		t.Fatalf("a second decision changed the evidence: applied=%v %+v err %v", appliedAgain, again.Status.DecisionAudit, err)
	}
}
