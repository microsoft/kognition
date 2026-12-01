// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

package webhook

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8sapi "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	intadmission "github.com/kognition-ai/kognition/internal/admission"
)

const (
	envtestController   = "system:serviceaccount:kognition-system:kognition-controller"
	envtestOtherAccount = "system:serviceaccount:team-a:approver"
)

// asUser returns a client that the API server authenticates as the given user. The
// system:masters group only bypasses RBAC, which is not what these tests check; the
// webhook sees the impersonated username.
func asUser(t *testing.T, username string) client.Client {
	t.Helper()
	cfg := rest.CopyConfig(envState.cfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: username, Groups: []string{"system:masters"}}
	impersonated, err := client.New(cfg, client.Options{Scheme: scheme()})
	if err != nil {
		t.Fatal(err)
	}
	return impersonated
}

func newEnvtestAutonomyReview(t *testing.T, ctx context.Context, name string) *k8sapi.AutonomyReview {
	t.Helper()
	review := &k8sapi.AutonomyReview{
		TypeMeta:   metav1.TypeMeta{Kind: "AutonomyReview", APIVersion: "kognition.dev/v1alpha1"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: k8sapi.AutonomyReviewSpec{
			AgentRef:          k8sapi.LocalObjectReference{Name: "researcher"},
			ActionDescription: "promote researcher",
		},
	}
	if err := envState.ctrlClient.Create(ctx, review); err != nil {
		t.Fatalf("create AutonomyReview %s: %v", name, err)
	}
	t.Cleanup(func() { _ = envState.ctrlClient.Delete(context.Background(), review) })
	return review
}

func updateReviewStatus(ctx context.Context, user client.Client, key client.ObjectKey, change func(*k8sapi.AutonomyReviewStatus)) error {
	review := &k8sapi.AutonomyReview{}
	if err := user.Get(ctx, key, review); err != nil {
		return err
	}
	change(&review.Status)
	return user.Status().Update(ctx, review)
}

func expectRefusedFor(t *testing.T, what string, err error, want string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s was admitted", what)
		return
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("%s was refused for the wrong reason: %v (want %q)", what, err, want)
	}
}

// The expiry and the TTL denial are platform-owned: through a real API server and
// the real HTTP admission path, only the controller's authenticated username may
// write them, whatever ServiceAccount or person asks.
func TestEnvtest_AutonomyReviewExpiryAndTTLDenialAreControllerOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	waitForWebhookReady(t, ctx)
	installHooks(nil, []intadmission.ValidatingHook{intadmission.NewAutonomyReviewValidator(envtestController)})
	t.Cleanup(func() { installHooks(nil, nil) })

	controller, other, alice := asUser(t, envtestController), asUser(t, envtestOtherAccount), asUser(t, "alice")
	timestamp := time.Now().UTC().Format(time.RFC3339)
	expiry := time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339)
	initialize := func(status *k8sapi.AutonomyReviewStatus) {
		status.Decision = "Pending"
		status.ExpiresAt = expiry
	}
	ttlDenial := func(status *k8sapi.AutonomyReviewStatus) {
		status.Decision, status.DecidedBy, status.Reason, status.DecidedAt = "Denied", "system/ttl", "TTL expired", timestamp
	}

	t.Run("the expiry is initialized only by the controller", func(t *testing.T) {
		review := newEnvtestAutonomyReview(t, ctx, "expiry-owner")
		key := client.ObjectKeyFromObject(review)
		expectRefusedFor(t, "an expiry set by another ServiceAccount", updateReviewStatus(ctx, other, key, initialize), "only the controller may initialize status.expiresAt")
		expectRefusedFor(t, "an expiry set by a person", updateReviewStatus(ctx, alice, key, initialize), "only the controller may initialize status.expiresAt")
		if err := updateReviewStatus(ctx, controller, key, initialize); err != nil {
			t.Fatalf("the controller could not initialize the expiry: %v", err)
		}
		stored := &k8sapi.AutonomyReview{}
		if err := envState.ctrlClient.Get(ctx, key, stored); err != nil {
			t.Fatal(err)
		}
		if stored.Status.ExpiresAt != expiry || stored.Status.Decision != "Pending" {
			t.Fatalf("stored status = %#v", stored.Status)
		}
		expectRefusedFor(t, "an expiry moved by the controller", updateReviewStatus(ctx, controller, key, func(status *k8sapi.AutonomyReviewStatus) {
			status.ExpiresAt = time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
		}), "immutable after initialization")
	})

	t.Run("a TTL denial is accepted only from the controller", func(t *testing.T) {
		review := newEnvtestAutonomyReview(t, ctx, "ttl-owner")
		key := client.ObjectKeyFromObject(review)
		if err := updateReviewStatus(ctx, controller, key, initialize); err != nil {
			t.Fatalf("the controller could not initialize the expiry: %v", err)
		}
		expectRefusedFor(t, "a TTL denial from another ServiceAccount", updateReviewStatus(ctx, other, key, ttlDenial), "only the controller may apply a TTL denial")
		expectRefusedFor(t, "a TTL denial from a person", updateReviewStatus(ctx, alice, key, ttlDenial), "only the controller may apply a TTL denial")
		if err := updateReviewStatus(ctx, controller, key, ttlDenial); err != nil {
			t.Fatalf("the controller's TTL denial was refused: %v", err)
		}
		stored := &k8sapi.AutonomyReview{}
		if err := envState.ctrlClient.Get(ctx, key, stored); err != nil {
			t.Fatal(err)
		}
		if stored.Status.Decision != "Denied" || stored.Status.DecidedBy != "system/ttl" || stored.Status.Reason != "TTL expired" {
			t.Fatalf("stored status = %#v", stored.Status)
		}
		expectRefusedFor(t, "a decision after the TTL denial", updateReviewStatus(ctx, alice, key, func(status *k8sapi.AutonomyReviewStatus) {
			status.Decision, status.DecidedBy, status.Reason, status.DecidedAt = "Approved", "alice", "", timestamp
		}), "cannot transition again")
	})

	t.Run("a person still decides in their own name", func(t *testing.T) {
		review := newEnvtestAutonomyReview(t, ctx, "person-decision")
		key := client.ObjectKeyFromObject(review)
		if err := updateReviewStatus(ctx, controller, key, initialize); err != nil {
			t.Fatalf("the controller could not initialize the expiry: %v", err)
		}
		approve := func(by string) func(*k8sapi.AutonomyReviewStatus) {
			return func(status *k8sapi.AutonomyReviewStatus) {
				status.Decision, status.DecidedBy, status.DecidedAt = "Approved", by, timestamp
			}
		}
		expectRefusedFor(t, "a decision in another person's name", updateReviewStatus(ctx, alice, key, approve("bob")), "must match the authenticated reviewer")
		expectRefusedFor(t, "an approval claiming to be the platform's TTL expiry", updateReviewStatus(ctx, other, key, approve("system/ttl")), "must match the authenticated reviewer")
		if err := updateReviewStatus(ctx, alice, key, approve("alice")); err != nil {
			t.Fatalf("a person's own decision was refused: %v", err)
		}
	})
}
