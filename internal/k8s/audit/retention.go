// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package audit

import (
	"context"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
)

// RetentionRunnable deletes expired audit evidence. One cutoff applies to a
// workspace's ledger batches and to its AuditBatch segments, and a platform
// retention covers evidence no live Workspace governs (ADR-0033, decision 10).
type RetentionRunnable struct {
	client   client.Client
	store    *ConfigMapStore
	logger   *zap.Logger
	interval time.Duration
	now      func() time.Time
	platform time.Duration
	lock     sync.Locker
}

// NewRetentionRunnable constructs the leader-elected Kubernetes audit retention worker.
func NewRetentionRunnable(client client.Client, store *ConfigMapStore, logger *zap.Logger, interval time.Duration) *RetentionRunnable {
	if logger == nil {
		logger = zap.NewNop()
	}
	if interval <= 0 {
		interval = time.Hour
	}
	return &RetentionRunnable{client: client, store: store, logger: logger.Named("audit-retention"), interval: interval, now: time.Now}
}

// WithPlatformRetention sets how long evidence is kept when no live Workspace
// governs it: a Workspace with no audit TTL, a deleted Workspace, and entries
// recorded as "cluster". Zero keeps such evidence until an operator removes it.
func (r *RetentionRunnable) WithPlatformRetention(retention time.Duration) *RetentionRunnable {
	r.platform = retention
	return r
}

// WithLock makes each sweep hold lock, so it never runs inside a projection pass:
// the projector would otherwise see a ledger batch whose segment was just deleted
// and project it again.
func (r *RetentionRunnable) WithLock(lock sync.Locker) *RetentionRunnable {
	r.lock = lock
	return r
}

// Start runs an initial sweep, then sweeps until the manager stops.
func (r *RetentionRunnable) Start(ctx context.Context) error {
	r.sweep(ctx)
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			r.sweep(ctx)
		}
	}
}

// NeedLeaderElection ensures only one controller replica deletes audit records.
func (*RetentionRunnable) NeedLeaderElection() bool { return true }

func (r *RetentionRunnable) sweep(ctx context.Context) {
	if r.client == nil || r.store == nil {
		r.logger.Error("audit retention is not configured")
		return
	}
	if r.lock != nil {
		r.lock.Lock()
		defer r.lock.Unlock()
	}
	var workspaces k8s.WorkspaceList
	if err := r.client.List(ctx, &workspaces); err != nil {
		r.logger.Error("list workspaces for audit retention", zap.Error(err))
		return
	}
	now := r.now().UTC()
	// cutoffs holds the cutoff of every namespace a Workspace governs. A Workspace
	// with an invalid TTL is protected: nothing of it is deleted, by it or by the
	// platform retention, until the TTL is fixed.
	cutoffs := map[string]time.Time{}
	protected := map[string]bool{}
	for index := range workspaces.Items {
		workspace := workspaces.Items[index]
		policy := workspace.Spec.Retention
		if policy == nil || policy.AuditLogTTL == "" {
			continue
		}
		workspaceName := workspaceNamespace(&workspace)
		ttl, err := time.ParseDuration(policy.AuditLogTTL)
		if err != nil || ttl <= 0 {
			r.logger.Warn("skip invalid audit retention TTL", zap.String("workspace", workspaceName), zap.String("ttl", policy.AuditLogTTL), zap.Error(err))
			protected[workspaceName] = true
			continue
		}
		cutoffs[workspaceName] = now.Add(-ttl)
		deleted, err := r.store.DeleteAuditLogsBefore(ctx, workspaceName, cutoffs[workspaceName])
		if err != nil {
			r.logger.Error("delete expired audit records", zap.String("workspace", workspaceName), zap.Error(err))
			delete(cutoffs, workspaceName)
			protected[workspaceName] = true
			continue
		}
		if deleted > 0 {
			r.logger.Info("deleted expired audit records", zap.String("workspace", workspaceName), zap.Int64("entries", deleted))
		}
	}
	if r.platform > 0 {
		platformCutoff := now.Add(-r.platform)
		deleted, err := r.store.DeleteUngovernedBefore(ctx, func(workspace string) bool {
			_, governed := cutoffs[workspace]
			return governed || protected[workspace]
		}, platformCutoff)
		if err != nil {
			r.logger.Error("delete expired ungoverned audit records", zap.Error(err))
		} else if deleted > 0 {
			r.logger.Info("deleted expired audit records no Workspace governs", zap.Int64("entries", deleted))
		}
	}
	r.sweepSegments(ctx, now, cutoffs, protected)
}

// sweepSegments deletes expired AuditBatch segments, after the ledger batches
// they were built from. It deletes only a contiguous prefix of each chain and
// never the newest segment, so the chain stays unbroken and keeps its anchor, and
// a segment is deleted only when every entry in it is past the cutoff.
func (r *RetentionRunnable) sweepSegments(ctx context.Context, now time.Time, cutoffs map[string]time.Time, protected map[string]bool) {
	var segments k8s.AuditBatchList
	if err := r.client.List(ctx, &segments); err != nil {
		r.logger.Error("list audit segments for retention", zap.Error(err))
		return
	}
	byNamespace := map[string][]k8s.AuditBatch{}
	for index := range segments.Items {
		byNamespace[segments.Items[index].Namespace] = append(byNamespace[segments.Items[index].Namespace], segments.Items[index])
	}
	for namespace, chain := range byNamespace {
		if protected[namespace] {
			continue
		}
		cutoff, governed := cutoffs[namespace]
		if !governed {
			if r.platform <= 0 {
				continue
			}
			cutoff = now.Add(-r.platform)
		}
		sort.Slice(chain, func(left, right int) bool { return chain[left].Spec.Sequence < chain[right].Spec.Sequence })
		var deleted int
		for index := 0; index < len(chain)-1; index++ {
			// To is truncated to the second, so the latest entry is before To plus one second.
			if chain[index].Spec.To.Time.Add(time.Second).After(cutoff) {
				break
			}
			if err := r.client.Delete(ctx, &chain[index]); err != nil && !apierrors.IsNotFound(err) {
				r.logger.Error("delete expired audit segment", zap.String("namespace", namespace), zap.String("name", chain[index].Name), zap.Error(err))
				break
			}
			deleted++
		}
		if deleted > 0 {
			r.logger.Info("deleted expired audit segments", zap.String("namespace", namespace), zap.Int("segments", deleted))
		}
	}
}

func workspaceNamespace(workspace *k8s.Workspace) string {
	if workspace.Namespace != "" {
		return workspace.Namespace
	}
	return workspace.Name
}
