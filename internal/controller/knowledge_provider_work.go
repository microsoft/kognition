// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/lifecycle"
	"github.com/kognition-ai/kognition/internal/store"
)

// conditionProviderWorkStarted is set on a KnowledgeBase, before the first call that could reach its
// provider, so that deleting the KnowledgeBase can tell "provider work never started" (nothing to
// clean up) from "provider work may have written something" (clean up, or hold).
//
// A missing status.backendBinding cannot tell them apart. The binding comes from the ingestion Job's
// summary and is recorded after the Job has written to the provider, so a controller that stops in
// between leaves data behind and no binding.
const conditionProviderWorkStarted lifecycle.ConditionType = "ProviderWorkStarted"

const providerWorkStartedReason = "ProviderIngestRequested"

// KnowledgeBaseEventRecorder publishes a Kubernetes Event about a KnowledgeBase. It is optional:
// without one the reconciler only logs.
type KnowledgeBaseEventRecorder interface {
	Event(kb *v1alpha1.KnowledgeBase, eventType, reason, message string)
}

const (
	knowledgeBaseEventNormal = "Normal"

	// reasonProviderCleanupNotNeeded is the Event reason for a provider-backed KnowledgeBase released
	// on delete because provider work never started.
	reasonProviderCleanupNotNeeded = "ProviderCleanupNotNeeded"
)

func providerWorkStarted(kb *v1alpha1.KnowledgeBase) bool {
	condition := findConditionByType(kb.Status.Conditions, string(conditionProviderWorkStarted))
	return condition != nil && condition.Status == string(lifecycle.ConditionTrue)
}

// mayReachProvider is whether launching ingestion for this class can write to a provider. A class that
// cannot be read is treated as one that can.
func mayReachProvider(kbc *v1alpha1.KnowledgeBaseClass) bool {
	return kbc == nil || kbc.Spec.BackendRef != nil
}

// recordProviderWorkStarted makes the marker durable and refreshes kb from the store, so the caller's
// later writes carry the new resource version. A launch must not happen unless this returns nil.
func recordProviderWorkStarted(ctx context.Context, s store.Store, kb *v1alpha1.KnowledgeBase) error {
	if providerWorkStarted(kb) {
		return nil
	}
	updated := *kb
	conditions := apiToLifecycleConditions(kb.Status.Conditions)
	conditions = lifecycle.SetCondition(conditions, conditionProviderWorkStarted, lifecycle.ConditionTrue, providerWorkStartedReason,
		"provider ingestion was requested for this KnowledgeBase, so its backend may hold data that has no recorded binding yet")
	updated.Status.Conditions = lifecycleToAPIConditions(conditions)
	data, err := json.Marshal(updated)
	if err != nil {
		return fmt.Errorf("marshal knowledgebase: %w", err)
	}
	namespace, name := kb.ObjectMeta.Namespace, kb.ObjectMeta.Name
	if err := s.Update(ctx, knowledgeBaseKind, namespace, name, data, kb.ObjectMeta.ResourceVersion); err != nil {
		return fmt.Errorf("record that provider work started: %w", err)
	}
	raw, err := s.Get(ctx, knowledgeBaseKind, namespace, name)
	if err != nil {
		return fmt.Errorf("reread knowledgebase after recording provider work: %w", err)
	}
	var fresh v1alpha1.KnowledgeBase
	if err := json.Unmarshal(raw, &fresh); err != nil {
		return fmt.Errorf("unmarshal knowledgebase: %w", err)
	}
	*kb = fresh
	return nil
}
