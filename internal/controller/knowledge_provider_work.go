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

// ProviderReachChecker is optionally implemented by an IngesterLauncher. It reports, before Ensure runs,
// whether Ensure could write to a provider: false when it cannot create a provider Job (the provider is
// not configured here) and none exists. A launcher that does not implement it is assumed able to.
type ProviderReachChecker interface {
	IngestMayReachProvider(ctx context.Context, kb *v1alpha1.KnowledgeBase, kbc *v1alpha1.KnowledgeBaseClass) (bool, error)
}

// IndexRunProviderReachChecker is ProviderReachChecker for an IndexRunLauncher's LaunchRun. kbc is nil
// when the class has been deleted; the launcher then answers from the run's existing Job.
type IndexRunProviderReachChecker interface {
	IndexRunMayReachProvider(ctx context.Context, kb *v1alpha1.KnowledgeBase, kbc *v1alpha1.KnowledgeBaseClass, run *v1alpha1.KnowledgeBaseIndexRun) (bool, error)
}

// recordProviderWorkIfReachable records the marker before a launch that may reach a provider. A class
// without a backendRef cannot. mayReach is the launcher's answer; nil means it gives none, and a launch
// that cannot be ruled out is treated as one that may reach the provider, including when the class is
// gone.
//
// Recording for a launch that cannot reach the provider would hold the KnowledgeBase on delete for
// nothing: no Job exists to write, so no binding would ever arrive.
func recordProviderWorkIfReachable(ctx context.Context, s store.Store, kb *v1alpha1.KnowledgeBase, kbc *v1alpha1.KnowledgeBaseClass, mayReach func(context.Context) (bool, error)) error {
	if providerWorkStarted(kb) || (kbc != nil && kbc.Spec.BackendRef == nil) {
		return nil
	}
	if mayReach != nil {
		reachable, err := mayReach(ctx)
		if err != nil {
			return fmt.Errorf("check whether provider work could start: %w", err)
		}
		if !reachable {
			return nil
		}
	}
	return recordProviderWorkStarted(ctx, s, kb)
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
