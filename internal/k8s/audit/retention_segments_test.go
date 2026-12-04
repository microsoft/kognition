// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package audit

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
)

const hoursPerDay = 24 * time.Hour

func (f *projectorFixture) workspaceWithTTL(namespace, ttl string) {
	f.t.Helper()
	workspace := &k8s.Workspace{ObjectMeta: metav1.ObjectMeta{Name: namespace, Namespace: namespace}}
	if ttl != "" {
		workspace.Spec.Retention = &k8s.RetentionPolicy{AuditLogTTL: ttl}
	}
	if err := f.client.Create(context.Background(), workspace); err != nil {
		f.t.Fatal(err)
	}
}

func (f *projectorFixture) retention(platform time.Duration) *RetentionRunnable {
	runnable := NewRetentionRunnable(f.client, f.ledger, nil, time.Hour).WithPlatformRetention(platform)
	runnable.now = func() time.Time { return f.now }
	return runnable
}

func (f *projectorFixture) ledgerExists(name string) bool {
	err := f.client.Get(context.Background(), client.ObjectKey{Namespace: ledgerNamespace, Name: name}, &corev1.ConfigMap{})
	if err != nil && !apierrors.IsNotFound(err) {
		f.t.Fatal(err)
	}
	return err == nil
}

func sequences(segments []k8s.AuditBatch) []int64 {
	out := make([]int64, len(segments))
	for index := range segments {
		out[index] = segments[index].Spec.Sequence
	}
	return out
}

func equalSequences(left, right []int64) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func TestRetentionDeletesExpiredLedgerBatchesAndSegmentsWithOneCutoff(t *testing.T) {
	f := newProjectorFixture(t)
	f.workspaceWithTTL("team-a", "720h")
	old := f.write("team-a", projectorStart, 1, okDetails)
	fresh := f.write("team-a", projectorStart.Add(40*hoursPerDay), 1, okDetails)
	f.now = projectorStart.Add(41 * hoursPerDay)
	f.run()
	if got := len(f.segments("team-a")); got != 2 {
		t.Fatalf("segments = %d", got)
	}
	f.retention(0).sweep(context.Background())
	if f.ledgerExists(old) || !f.ledgerExists(fresh) {
		t.Fatalf("ledger: old exists=%v, fresh exists=%v", f.ledgerExists(old), f.ledgerExists(fresh))
	}
	if got := sequences(f.segments("team-a")); !equalSequences(got, []int64{2}) {
		t.Fatalf("segments after retention = %v, want only the one holding an unexpired entry", got)
	}
}

func TestRetentionNeverDeletesASegmentThatHoldsAnUnexpiredEntry(t *testing.T) {
	f := newProjectorFixture(t)
	f.workspaceWithTTL("team-a", "720h")
	// One batch of three entries straddles the cutoff: two are expired, one is not.
	first := projectorStart.Add(40 * hoursPerDay)
	name := f.write("team-a", first, 3, okDetails)
	f.now = first.Add(time.Hour)
	f.run()
	f.now = first.Add(30*hoursPerDay + 1500*time.Nanosecond)
	f.retention(0).sweep(context.Background())
	if len(f.segments("team-a")) != 1 || !f.ledgerExists(name) {
		t.Fatalf("a batch or segment with an unexpired entry was deleted: segments=%v ledger=%v", sequences(f.segments("team-a")), f.ledgerExists(name))
	}
}

func TestRetentionDeletesOnlyAContiguousPrefixOfTheChain(t *testing.T) {
	f := newProjectorFixture(t)
	f.workspaceWithTTL("team-a", "720h")
	f.write("team-a", projectorStart.Add(20*hoursPerDay), 1, okDetails)
	f.now = projectorStart.Add(21 * hoursPerDay)
	f.run()
	f.now = projectorStart.Add(60 * hoursPerDay)
	f.write("team-a", projectorStart.Add(55*hoursPerDay), 1, okDetails)
	f.run()
	// A late batch with an old timestamp becomes segment 3, after a newer segment.
	f.write("team-a", projectorStart, 1, okDetails)
	f.run()
	if got := sequences(f.segments("team-a")); len(got) != 3 {
		t.Fatalf("segments = %v", got)
	}
	f.retention(0).sweep(context.Background())
	// Segments 1 and 3 are expired and segment 2 is not. Only a prefix may go, so the
	// chain stays contiguous and no false gap appears.
	got := sequences(f.segments("team-a"))
	if problems := VerifyChain("team-a", f.segments("team-a")); len(problems) != 0 {
		t.Fatalf("retention broke the chain: %v (segments %v)", problems, got)
	}
	if !equalSequences(got, []int64{2, 3}) {
		t.Fatalf("segments after retention = %v, want [2 3]", got)
	}
	if again := f.run().Namespaces["team-a"]; again.Created != 0 || again.Recreated != 0 {
		t.Fatalf("the projector re-created evidence retention removed: %+v", again)
	}
}

func TestRetentionKeepsTheNewestSegmentAsTheChainAnchor(t *testing.T) {
	f := newProjectorFixture(t)
	f.workspaceWithTTL("team-a", "24h")
	f.write("team-a", projectorStart, 1, okDetails)
	f.now = projectorStart.Add(time.Hour)
	f.run()
	f.now = projectorStart.Add(100 * hoursPerDay)
	f.retention(0).sweep(context.Background())
	if got := sequences(f.segments("team-a")); !equalSequences(got, []int64{1}) {
		t.Fatalf("the newest segment was deleted: %v", got)
	}
}

func TestPlatformRetentionCoversBatchesNoWorkspaceGoverns(t *testing.T) {
	f := newProjectorFixture(t)
	f.workspaceWithTTL("team-a", "")
	orphanOld := f.write("team-b", projectorStart, 1, okDetails)
	orphanFresh := f.write("team-b", projectorStart.Add(300*hoursPerDay), 1, okDetails)
	noTTLOld := f.write("team-a", projectorStart, 1, okDetails)
	clusterOld := f.write("cluster", projectorStart, 1, okDetails)
	f.now = projectorStart.Add(400 * hoursPerDay)
	f.retention(365 * hoursPerDay).sweep(context.Background())
	if f.ledgerExists(orphanOld) || f.ledgerExists(noTTLOld) || f.ledgerExists(clusterOld) {
		t.Fatal("an expired batch no Workspace governs was kept past the platform retention")
	}
	if !f.ledgerExists(orphanFresh) {
		t.Fatal("a batch inside the platform retention was deleted")
	}
}

func TestPlatformRetentionIsOffUntilConfigured(t *testing.T) {
	f := newProjectorFixture(t)
	orphan := f.write("team-b", projectorStart, 1, okDetails)
	f.now = projectorStart.Add(4000 * hoursPerDay)
	f.retention(0).sweep(context.Background())
	if !f.ledgerExists(orphan) {
		t.Fatal("a batch was deleted with no retention configured")
	}
}

func TestPlatformRetentionAlsoRemovesSegmentsOfUngovernedNamespaces(t *testing.T) {
	f := newProjectorFixture(t)
	f.write("team-b", projectorStart, 1, okDetails)
	f.write("team-b", projectorStart.Add(300*hoursPerDay), 1, okDetails)
	f.now = projectorStart.Add(301 * hoursPerDay)
	f.run()
	f.now = projectorStart.Add(400 * hoursPerDay)
	f.retention(365 * hoursPerDay).sweep(context.Background())
	if got := sequences(f.segments("team-b")); !equalSequences(got, []int64{2}) {
		t.Fatalf("segments = %v, want only the unexpired one", got)
	}
}

func TestRetentionDoesNotRunInsideAProjectionPass(t *testing.T) {
	f := newProjectorFixture(t)
	lock := &countingLock{}
	f.projector.cfg.Lock = lock
	f.write("team-b", projectorStart, 1, okDetails)
	f.run()
	runnable := f.retention(365 * hoursPerDay).WithLock(lock)
	runnable.sweep(context.Background())
	if lock.locks != 2 || lock.unlocks != 2 {
		t.Fatalf("the projection pass and the sweep must each hold the shared lock: %+v", lock)
	}
}

type countingLock struct{ locks, unlocks int }

func (l *countingLock) Lock()   { l.locks++ }
func (l *countingLock) Unlock() { l.unlocks++ }
