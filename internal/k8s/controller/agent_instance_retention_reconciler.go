// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
)

const (
	// DefaultAgentInvocationRetention is how long a finished invocation made through the action API
	// is kept before the controller deletes it.
	DefaultAgentInvocationRetention = 24 * time.Hour
	// MinimumAgentInvocationRetention keeps a result around long enough for a client to fetch it.
	MinimumAgentInvocationRetention = 5 * time.Minute
)

// AgentInvocationRetention parses the retention window for finished action API invocations. Empty
// means the default. A window shorter than a client may take to poll, or one that does not parse or
// is not positive (which would turn retention off), is refused.
func AgentInvocationRetention(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return DefaultAgentInvocationRetention, nil
	}
	retention, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("parse AgentInvocation retention: %w", err)
	}
	if retention < MinimumAgentInvocationRetention {
		return 0, fmt.Errorf("AgentInvocation retention must be at least %s", MinimumAgentInvocationRetention)
	}
	return retention, nil
}

// AgentInstanceRetentionReconciler deletes a finished AgentInstance that the aggregated action API
// created, once the retention window has passed (ADR-0035, decision 9). Such an instance holds a
// person's prompt and the agent's answer, and without this nothing ever removes it, so results
// accumulate and every in-flight count grows with them.
//
// It touches only an instance that carries the owner annotation, which admission lets nobody but the
// action server set: a replica, an AgentJob's instance and one a person created directly through the CRD
// path are never removed. Ready and Failed are the finished phases, as for the in-flight count.
//
// An AgentInstance has no completion time, so the window starts when this reconciler first sees the
// instance finished, and it records that in an annotation under the reserved prefix. The annotation is
// the controller's alone (admission refuses it from every other account), survives a restart, and a
// value in the future or one that does not parse is replaced, so it cannot extend the window.
type AgentInstanceRetentionReconciler struct {
	client    client.Client
	retention time.Duration
	logger    *zap.Logger
	now       func() time.Time
}

// NewAgentInstanceRetentionReconciler builds the reconciler. A non-positive retention is a
// programming error and is replaced by the default, never by "keep forever".
func NewAgentInstanceRetentionReconciler(c client.Client, retention time.Duration, logger *zap.Logger) *AgentInstanceRetentionReconciler {
	if logger == nil {
		logger = zap.NewNop()
	}
	if retention <= 0 {
		retention = DefaultAgentInvocationRetention
	}
	return &AgentInstanceRetentionReconciler{client: c, retention: retention, logger: logger.Named("agent-instance-retention"), now: time.Now}
}

func finishedPhase(phase string) bool { return phase == "Ready" || phase == "Failed" }

func (r *AgentInstanceRetentionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	instance := &k8s.AgentInstance{}
	if err := r.client.Get(ctx, req.NamespacedName, instance); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !instance.DeletionTimestamp.IsZero() || instance.Annotations[actionrules.OwnerAnnotation] == "" || !finishedPhase(instance.Status.Phase) {
		return ctrl.Result{}, nil
	}
	now := r.now().UTC()
	completed, err := time.Parse(time.RFC3339, instance.Annotations[actionrules.CompletedAtAnnotation])
	if err != nil || completed.After(now) {
		// Not seen finished before, or a value that cannot be right (it does not parse, or it is in
		// the future, which a clock that jumped back would leave): the window starts now, and the
		// value is written again so it is the one the next reconcile reads.
		base := instance.DeepCopy()
		if instance.Annotations == nil {
			instance.Annotations = map[string]string{}
		}
		instance.Annotations[actionrules.CompletedAtAnnotation] = now.Format(time.RFC3339)
		if err := r.client.Patch(ctx, instance, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsNotFound(err) {
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, fmt.Errorf("record when AgentInstance %s/%s finished: %w", instance.Namespace, instance.Name, err)
		}
		return ctrl.Result{RequeueAfter: r.retention}, nil
	}
	if remaining := completed.Add(r.retention).Sub(now); remaining > 0 {
		return ctrl.Result{RequeueAfter: remaining}, nil
	}
	uid := instance.UID
	if err := r.client.Delete(ctx, instance, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("delete expired AgentInstance %s/%s: %w", instance.Namespace, instance.Name, err)
	}
	r.logger.Info("deleted an expired invocation", zap.String("namespace", instance.Namespace), zap.String("name", instance.Name))
	return ctrl.Result{}, nil
}

// SetupWithManager registers the retention reconciler beside the lifecycle one.
func (r *AgentInstanceRetentionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("agentinstance-retention").
		For(&k8s.AgentInstance{}).
		Complete(r)
}
