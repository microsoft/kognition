// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"context"
	"encoding/json"
	"testing"

	"go.uber.org/zap"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	intadmission "github.com/kognition-ai/kognition/internal/admission"
	"github.com/kognition-ai/kognition/internal/cpi"
	k8sctrl "github.com/kognition-ai/kognition/internal/k8s/controller"
	"github.com/kognition-ai/kognition/internal/k8s/dispatcher"
	"github.com/kognition-ai/kognition/internal/opa"
)

func autonomyReviewValidatorOf(t *testing.T) *intadmission.AutonomyReviewValidator {
	t.Helper()
	assembly := newControllerAssembly(nil, nil, nil, dispatcher.NewK8sDispatcher(nil, nil, zap.NewNop(), dispatcher.Config{}), nil, zap.NewNop(), cpi.NewRegistry(), opa.NewEngine(), k8sctrl.KBIngesterOptions{}, nil, nil, nil)
	for _, hook := range assembly.validating {
		if validator, ok := hook.(*intadmission.AutonomyReviewValidator); ok {
			return validator
		}
	}
	t.Fatal("the controller assembly has no AutonomyReview validator")
	return nil
}

func ttlDenialAllowedFor(t *testing.T, validator *intadmission.AutonomyReviewValidator, username string) bool {
	t.Helper()
	review := api.AutonomyReview{
		Spec: api.AutonomyReviewSpec{AgentRef: api.LocalObjectReference{Name: "researcher"}, ActionDescription: "promote"},
	}
	review.Status.Decision = "Pending"
	previous, _ := json.Marshal(review)
	review.Status = api.AutonomyReviewStatus{Decision: "Denied", DecidedBy: "system/ttl", Reason: "TTL expired", DecidedAt: "2026-01-01T00:00:00Z"}
	current, _ := json.Marshal(review)
	response := validator.Validate(context.Background(), &intadmission.Request{
		Operation: intadmission.OperationUpdate, Kind: "AutonomyReview", Object: current, OldObject: previous,
		UserInfo: intadmission.UserInfo{Username: username},
	})
	return response.Allowed
}

// The webhook learns who the controller is from the same environment the chart
// sets on its Deployment. A TTL denial is the controller's alone: another
// ServiceAccount, including one the chart lets write RuntimeApprovals, is refused.
func TestControllerAssemblyGivesTheAutonomyReviewValidatorTheControllerIdentityFromTheEnvironment(t *testing.T) {
	t.Setenv("KOGNITION_CONTROLLER_NAMESPACE", "kognition-system")
	t.Setenv("KOGNITION_CONTROLLER_SERVICE_ACCOUNT", "kognition-controller")
	t.Setenv("KOGNITION_RUNTIME_APPROVAL_WRITER_SERVICE_ACCOUNTS", "kognition-tool-gateway")
	validator := autonomyReviewValidatorOf(t)
	for username, want := range map[string]bool{
		"system:serviceaccount:kognition-system:kognition-controller":   true,
		"system:serviceaccount:kognition-system:kognition-tool-gateway": false,
		"system:serviceaccount:team-a:approver":                         false,
		"system:serviceaccount:team-a:kognition-controller":             false,
		"alice": false,
	} {
		if got := ttlDenialAllowedFor(t, validator, username); got != want {
			t.Errorf("TTL denial by %q allowed = %v, want %v", username, got, want)
		}
	}
}

// Without the controller's service account in the environment nobody is the
// controller, so a TTL denial is refused rather than open to every ServiceAccount.
func TestControllerAssemblyRefusesAutonomyReviewTTLDenialWithoutAControllerIdentity(t *testing.T) {
	t.Setenv("KOGNITION_CONTROLLER_NAMESPACE", "kognition-system")
	t.Setenv("KOGNITION_CONTROLLER_SERVICE_ACCOUNT", "")
	validator := autonomyReviewValidatorOf(t)
	for _, username := range []string{"system:serviceaccount:kognition-system:kognition-controller", "system:serviceaccount:team-a:approver", "alice"} {
		if ttlDenialAllowedFor(t, validator, username) {
			t.Errorf("TTL denial by %q was admitted without a configured controller identity", username)
		}
	}
}
