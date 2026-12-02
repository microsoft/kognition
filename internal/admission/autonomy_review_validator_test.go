// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kognition-ai/kognition/api/v1alpha1"
)

const (
	reviewController      = "system:serviceaccount:kognition-system:kognition-controller"
	reviewOtherAccount    = "system:serviceaccount:team-a:approver"
	reviewTimestamp       = "2026-01-01T00:00:00Z"
	reviewExpiry          = "2026-01-01T00:05:00Z"
	onlyControllerMessage = "only the controller"
)

func pendingReview() v1alpha1.AutonomyReview {
	return v1alpha1.AutonomyReview{
		Spec: v1alpha1.AutonomyReviewSpec{
			AgentRef:          v1alpha1.LocalObjectReference{Name: "researcher"},
			ActionDescription: "promote researcher",
			TrustProfileRef:   "researcher-trust",
			CurrentClass:      "assisted",
			RequestedClass:    "autonomous",
		},
		Status: v1alpha1.AutonomyReviewStatus{Decision: "Pending"},
	}
}

func validateReviewUpdate(validator *AutonomyReviewValidator, username string, previous, current v1alpha1.AutonomyReview) *Response {
	oldObject, _ := json.Marshal(previous)
	object, _ := json.Marshal(current)
	return validator.Validate(context.Background(), &Request{
		Operation: OperationUpdate,
		Kind:      "AutonomyReview",
		Object:    object,
		OldObject: oldObject,
		UserInfo:  UserInfo{Username: username},
	})
}

func ttlDenial(review *v1alpha1.AutonomyReview) {
	review.Status.Decision = "Denied"
	review.Status.DecidedBy = "system/ttl"
	review.Status.Reason = "TTL expired"
	review.Status.DecidedAt = reviewTimestamp
}

func TestAutonomyReviewValidatorProtectsSpecAndDecisionIdentity(t *testing.T) {
	validator := NewAutonomyReviewValidator(reviewController)
	tests := []struct {
		name     string
		username string
		fresh    bool // the stored review has no status yet
		previous func(*v1alpha1.AutonomyReview)
		mutate   func(*v1alpha1.AutonomyReview)
		allowed  bool
		reason   string
	}{
		{name: "verified approval", username: "alice", allowed: true, mutate: func(review *v1alpha1.AutonomyReview) {
			review.Status.Decision = "Approved"
			review.Status.DecidedBy = "alice"
			review.Status.DecidedAt = reviewTimestamp
		}},
		{name: "verified denial with a reason", username: "alice", allowed: true, mutate: func(review *v1alpha1.AutonomyReview) {
			review.Status.Decision = "Denied"
			review.Status.DecidedBy = "alice"
			review.Status.Reason = "not yet"
			review.Status.DecidedAt = reviewTimestamp
		}},
		{name: "forged reviewer", username: "alice", reason: "must match the authenticated reviewer", mutate: func(review *v1alpha1.AutonomyReview) {
			review.Status.Decision = "Approved"
			review.Status.DecidedBy = "mallory"
			review.Status.DecidedAt = reviewTimestamp
		}},
		{name: "decision without an authenticated user", username: "", reason: "authenticated reviewer identity is required", mutate: func(review *v1alpha1.AutonomyReview) {
			review.Status.Decision = "Approved"
			review.Status.DecidedBy = ""
			review.Status.DecidedAt = reviewTimestamp
		}},
		{name: "decision without a timestamp", username: "alice", reason: "requires status.decidedAt", mutate: func(review *v1alpha1.AutonomyReview) {
			review.Status.Decision = "Approved"
			review.Status.DecidedBy = "alice"
		}},
		{name: "decided review cannot transition again", username: reviewController, reason: "cannot transition again",
			previous: func(review *v1alpha1.AutonomyReview) {
				review.Status.Decision = "Approved"
				review.Status.DecidedBy = "alice"
				review.Status.DecidedAt = reviewTimestamp
			},
			mutate: ttlDenial,
		},
		{name: "retargeted spec", username: "alice", reason: "immutable", mutate: func(review *v1alpha1.AutonomyReview) {
			review.Spec.TrustProfileRef = "other-trust"
		}},
		{name: "terminal metadata rewrite", username: "alice", reason: "cannot mutate status fields", mutate: func(review *v1alpha1.AutonomyReview) {
			review.Status.Reason = "rewritten"
		}},

		// TTL denial is the platform's own record of an expiry, so only the
		// controller identity may write it.
		{name: "controller TTL denial", username: reviewController, allowed: true, mutate: ttlDenial},
		{name: "TTL denial from another ServiceAccount", username: reviewOtherAccount, reason: onlyControllerMessage, mutate: ttlDenial},
		{name: "TTL denial from a person", username: "alice", reason: onlyControllerMessage, mutate: ttlDenial},
		{name: "TTL denial from a person naming themselves", username: "alice", reason: onlyControllerMessage, mutate: func(review *v1alpha1.AutonomyReview) {
			ttlDenial(review)
			review.Status.DecidedBy = "alice"
		}},
		{name: "controller TTL denial attributed to someone else", username: reviewController, reason: onlyControllerMessage, mutate: func(review *v1alpha1.AutonomyReview) {
			ttlDenial(review)
			review.Status.DecidedBy = "alice"
		}},
		{name: "approval claiming to be the TTL expiry", username: reviewOtherAccount, reason: "must match the authenticated reviewer", mutate: func(review *v1alpha1.AutonomyReview) {
			review.Status.Decision = "Approved"
			review.Status.DecidedBy = "system/ttl"
			review.Status.DecidedAt = reviewTimestamp
		}},
		{name: "controller approval claiming to be the TTL expiry", username: reviewController, reason: "must match the authenticated reviewer", mutate: func(review *v1alpha1.AutonomyReview) {
			review.Status.Decision = "Approved"
			review.Status.DecidedBy = "system/ttl"
			review.Status.DecidedAt = reviewTimestamp
		}},
		{name: "controller TTL denial without a timestamp", username: reviewController, reason: "requires status.decidedAt", mutate: func(review *v1alpha1.AutonomyReview) {
			ttlDenial(review)
			review.Status.DecidedAt = ""
		}},

		// The expiry deadline is set once, by the controller, together with the
		// first Pending decision of a review that has no status yet.
		{name: "controller initializes the expiry", username: reviewController, allowed: true, fresh: true, mutate: func(review *v1alpha1.AutonomyReview) {
			review.Status.ExpiresAt = reviewExpiry
		}},
		{name: "another ServiceAccount initializes the expiry", username: reviewOtherAccount, reason: onlyControllerMessage, fresh: true, mutate: func(review *v1alpha1.AutonomyReview) {
			review.Status.ExpiresAt = reviewExpiry
		}},
		{name: "a person initializes the expiry", username: "alice", reason: onlyControllerMessage, fresh: true, mutate: func(review *v1alpha1.AutonomyReview) {
			review.Status.ExpiresAt = reviewExpiry
		}},
		{name: "controller initializes a malformed expiry", username: reviewController, reason: "RFC3339", fresh: true, mutate: func(review *v1alpha1.AutonomyReview) {
			review.Status.ExpiresAt = "tomorrow"
		}},
		{name: "controller adds an expiry to a review that is already Pending", username: reviewController, reason: "cannot mutate status fields", mutate: func(review *v1alpha1.AutonomyReview) {
			review.Status.ExpiresAt = reviewExpiry
		}},
		{name: "controller moves the expiry", username: reviewController, reason: "immutable after initialization",
			previous: func(review *v1alpha1.AutonomyReview) { review.Status.ExpiresAt = reviewExpiry },
			mutate:   func(review *v1alpha1.AutonomyReview) { review.Status.ExpiresAt = "2027-01-01T00:00:00Z" },
		},
		{name: "a person moves the expiry", username: "alice", reason: "immutable after initialization",
			previous: func(review *v1alpha1.AutonomyReview) { review.Status.ExpiresAt = reviewExpiry },
			mutate:   func(review *v1alpha1.AutonomyReview) { review.Status.ExpiresAt = "2027-01-01T00:00:00Z" },
		},
		{name: "a person decides a review whose expiry is set", username: "alice", allowed: true,
			previous: func(review *v1alpha1.AutonomyReview) { review.Status.ExpiresAt = reviewExpiry },
			mutate: func(review *v1alpha1.AutonomyReview) {
				review.Status.ExpiresAt = reviewExpiry
				review.Status.Decision = "Approved"
				review.Status.DecidedBy = "alice"
				review.Status.DecidedAt = reviewTimestamp
			},
		},
		{name: "controller TTL denial of a review whose expiry is set", username: reviewController, allowed: true,
			previous: func(review *v1alpha1.AutonomyReview) { review.Status.ExpiresAt = reviewExpiry },
			mutate: func(review *v1alpha1.AutonomyReview) {
				review.Status.ExpiresAt = reviewExpiry
				ttlDenial(review)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			previous, current := pendingReview(), pendingReview()
			if test.previous != nil {
				test.previous(&previous)
				test.previous(&current)
			}
			test.mutate(&current)
			if test.fresh {
				previous.Status = v1alpha1.AutonomyReviewStatus{}
			}
			response := validateReviewUpdate(validator, test.username, previous, current)
			if response.Allowed != test.allowed {
				t.Fatalf("Allowed = %v, reason = %q, want %v", response.Allowed, response.Reason, test.allowed)
			}
			if !test.allowed && !strings.Contains(response.Reason, test.reason) {
				t.Fatalf("reason = %q, want it to contain %q", response.Reason, test.reason)
			}
		})
	}
}

// With no controller identity configured (a standalone API server, or a
// deployment that did not set it) nobody may write platform-owned status, so a
// forged TTL denial or expiry cannot be admitted by naming any ServiceAccount.
func TestAutonomyReviewValidatorWithoutControllerIdentityRefusesPlatformStatus(t *testing.T) {
	for _, validator := range []*AutonomyReviewValidator{NewAutonomyReviewValidator(""), {}} {
		for _, username := range []string{reviewController, reviewOtherAccount, "alice", ""} {
			previous, denial, expiry := pendingReview(), pendingReview(), pendingReview()
			ttlDenial(&denial)
			expiry.Status.ExpiresAt = reviewExpiry
			if response := validateReviewUpdate(validator, username, previous, denial); response.Allowed {
				t.Errorf("TTL denial by %q was admitted without a configured controller identity", username)
			}
			if response := validateReviewUpdate(validator, username, previous, expiry); response.Allowed {
				t.Errorf("expiry initialization by %q was admitted without a configured controller identity", username)
			}
		}
	}
}

func TestAutonomyReviewValidatorStillDecidesForPeopleWithoutControllerIdentity(t *testing.T) {
	validator := NewAutonomyReviewValidator("")
	previous, current := pendingReview(), pendingReview()
	current.Status.Decision = "Approved"
	current.Status.DecidedBy = "alice"
	current.Status.DecidedAt = reviewTimestamp
	if response := validateReviewUpdate(validator, "alice", previous, current); !response.Allowed {
		t.Fatalf("a person's own decision was refused: %s", response.Reason)
	}
}

func TestAutonomyReviewValidatorCreate(t *testing.T) {
	validator := NewAutonomyReviewValidator(reviewController)
	create := func(mutate func(*v1alpha1.AutonomyReview)) *Response {
		review := pendingReview()
		mutate(&review)
		object, _ := json.Marshal(review)
		return validator.Validate(context.Background(), &Request{Operation: OperationCreate, Kind: "AutonomyReview", Object: object, UserInfo: UserInfo{Username: "alice"}})
	}
	if response := create(func(*v1alpha1.AutonomyReview) {}); !response.Allowed {
		t.Fatalf("a Pending review was refused: %s", response.Reason)
	}
	if response := create(func(review *v1alpha1.AutonomyReview) { review.Status.Decision = "" }); !response.Allowed {
		t.Fatalf("a review without a decision was refused: %s", response.Reason)
	}
	for _, decision := range []string{"Approved", "Denied"} {
		if response := create(func(review *v1alpha1.AutonomyReview) { review.Status.Decision = decision }); response.Allowed {
			t.Errorf("a review created already %s was admitted", decision)
		}
	}
}

func TestProductionHooksGiveTheAutonomyReviewValidatorTheControllerIdentity(t *testing.T) {
	validatorFor := func(usernames ...string) *AutonomyReviewValidator {
		t.Helper()
		_, validating := ProductionHooks(nil, nil, usernames...)
		for _, hook := range validating {
			if validator, ok := hook.(*AutonomyReviewValidator); ok {
				return validator
			}
		}
		t.Fatal("ProductionHooks does not include the AutonomyReview validator")
		return nil
	}
	denial := pendingReview()
	ttlDenial(&denial)

	configured := validatorFor(reviewController, "system:serviceaccount:kognition-system:tool-gateway")
	if response := validateReviewUpdate(configured, reviewController, pendingReview(), denial); !response.Allowed {
		t.Errorf("the controller's TTL denial was refused: %s", response.Reason)
	}
	// Only the first username is the controller; the others are RuntimeApproval writers.
	if response := validateReviewUpdate(configured, "system:serviceaccount:kognition-system:tool-gateway", pendingReview(), denial); response.Allowed {
		t.Error("a RuntimeApproval writer ServiceAccount applied a TTL denial")
	}
	if response := validateReviewUpdate(configured, reviewOtherAccount, pendingReview(), denial); response.Allowed {
		t.Error("an unrelated ServiceAccount applied a TTL denial")
	}
	if response := validateReviewUpdate(validatorFor(), reviewController, pendingReview(), denial); response.Allowed {
		t.Error("a TTL denial was admitted although no controller identity was configured")
	}
}
