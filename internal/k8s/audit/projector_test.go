// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/observability"
)

const ledgerNamespace = "kognition-system"

var projectorStart = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

type projectorFixture struct {
	t        *testing.T
	client   client.Client
	ledger   *ConfigMapStore
	now      time.Time
	recorder *events.FakeRecorder
	// cached, when set, is what the projector reads segments through, as it does behind the manager.
	cached    client.Client
	projector *Projector
}

func newProjectorFixture(t *testing.T, managed ...string) *projectorFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := k8s.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&k8s.Workspace{}).Build()
	ledger, err := NewConfigMapStore(cl, ledgerNamespace)
	if err != nil {
		t.Fatal(err)
	}
	f := &projectorFixture{t: t, client: cl, ledger: ledger, now: projectorStart.Add(time.Hour), recorder: events.NewFakeRecorder(256)}
	if len(managed) == 0 {
		managed = []string{"team-a", "team-b"}
	}
	f.projector = f.newProjector(managed)
	return f
}

func (f *projectorFixture) newProjector(managed []string) *Projector {
	segmentClient := f.client
	if f.cached != nil {
		segmentClient = f.cached
	}
	projector, err := NewProjector(ProjectorConfig{
		Client: segmentClient, Reader: f.client, LedgerNamespace: ledgerNamespace,
		ManagedNamespaces: append([]string{ledgerNamespace}, managed...),
		Window:            5 * time.Minute, Settle: 30 * time.Second, MaxSegmentBytes: 256 * 1024,
		LagThreshold: 30 * time.Minute, Now: func() time.Time { return f.now },
		Recorder: f.recorder, Registerer: prometheus.NewRegistry(), Logger: zap.NewNop(),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return projector
}

// write appends one ledger batch of count entries for workspace at the given time.
func (f *projectorFixture) write(workspace string, at time.Time, count int, details string) string {
	f.t.Helper()
	entries := make([]observability.AuditEntry, count)
	for index := range entries {
		entries[index] = observability.AuditEntry{
			ID: fmt.Sprintf("%s-%d-%d", workspace, at.UnixNano(), index), Timestamp: at.Add(time.Duration(index) * time.Microsecond),
			AgentIdentity: "alice", Workspace: workspace, EventType: observability.AuditToolCall,
			SubjectKind: "Tool", SubjectRef: workspace + "/search", Verb: "invoke", Details: json.RawMessage(details),
		}
	}
	if err := f.ledger.AppendBatch(context.Background(), entries); err != nil {
		f.t.Fatal(err)
	}
	return auditBatchConfigMapName(entries)
}

func (f *projectorFixture) run() ProjectionReport {
	f.t.Helper()
	report, err := f.projector.Run(context.Background())
	if err != nil {
		f.t.Fatalf("Run: %v", err)
	}
	return report
}

func (f *projectorFixture) segments(namespace string) []k8s.AuditBatch {
	f.t.Helper()
	var list k8s.AuditBatchList
	if err := f.client.List(context.Background(), &list, client.InNamespace(namespace)); err != nil {
		f.t.Fatal(err)
	}
	return list.Items
}

func (f *projectorFixture) segmentEntries(namespace string) int {
	total := 0
	for _, segment := range f.segments(namespace) {
		total += len(segment.Spec.Entries)
	}
	return total
}

const okDetails = `{"phase":"admission","outcome":"attempt"}`

// cacheListClient lists AuditBatch the way the manager's cache does (controller-runtime
// cache_reader.go): a Continue option is refused, a Limit silently truncates, and every list comes back
// carrying a sentinel continue token that is not a real page token. The manager serves AuditBatch from
// its cache, with the entries stripped, so a projector that pages through it fails on every pass.
type cacheListClient struct{ client.Client }

func (c cacheListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, isSegments := list.(*k8s.AuditBatchList); !isSegments {
		return c.Client.List(ctx, list, opts...)
	}
	var options client.ListOptions
	options.ApplyOptions(opts)
	if options.Continue != "" {
		return fmt.Errorf("continue list option is not supported by the cache")
	}
	options.Limit = 0
	if err := c.Client.List(ctx, list, &options); err != nil {
		return err
	}
	segments := list.(*k8s.AuditBatchList)
	var limit client.ListOptions
	limit.ApplyOptions(opts)
	if limit.Limit > 0 && int64(len(segments.Items)) > limit.Limit {
		segments.Items = segments.Items[:limit.Limit]
	}
	segments.Continue = "continue-not-supported"
	return nil
}

// The projector's segment reads are the only paginated lists that go through the cache. Against the real
// cache they failed with "continue list option is not supported by the cache" once a minute, so on a
// cluster the projector never sealed a segment.
func TestProjectorReadsSegmentsThroughTheManagersCache(t *testing.T) {
	f := newProjectorFixture(t)
	f.cached = cacheListClient{f.client}
	f.projector = f.newProjector([]string{"team-a", "team-b"})
	f.write("team-a", projectorStart, 2, okDetails)
	f.write("team-a", projectorStart.Add(6*time.Minute), 1, okDetails)

	f.run()
	if segments := f.segments("team-a"); len(segments) != 2 {
		t.Fatalf("want 2 segments, got %d", len(segments))
	}
	// A second pass reads the existing segments back to learn what they cover, and to chain the next one.
	f.write("team-a", projectorStart.Add(12*time.Minute), 1, okDetails)
	f.run()
	segments := f.segments("team-a")
	if len(segments) != 3 {
		t.Fatalf("want 3 segments after the second pass, got %d", len(segments))
	}
	if problems := VerifyChain("team-a", segments); len(problems) != 0 {
		t.Fatalf("chain does not verify: %v", problems)
	}
}

func TestProjectorSealsClosedWindowsIntoAChainAndIsIdempotent(t *testing.T) {
	f := newProjectorFixture(t)
	f.write("team-a", projectorStart, 2, okDetails)
	f.write("team-a", projectorStart.Add(time.Minute), 1, okDetails)
	f.write("team-a", projectorStart.Add(6*time.Minute), 1, okDetails)
	// The current window is still open and is not sealed.
	f.write("team-a", f.now.Add(-time.Minute), 1, okDetails)

	report := f.run()
	segments := f.segments("team-a")
	if len(segments) != 2 {
		t.Fatalf("want 2 segments for the two closed windows, got %d", len(segments))
	}
	if f.segmentEntries("team-a") != 4 {
		t.Fatalf("segments hold %d entries, want the 4 of the closed windows", f.segmentEntries("team-a"))
	}
	if problems := VerifyChain("team-a", segments); len(problems) != 0 {
		t.Fatalf("chain does not verify: %v", problems)
	}
	if got := report.Namespaces["team-a"]; got.Created != 2 || got.PendingBatches != 1 || got.HeadSequence != 2 {
		t.Fatalf("report = %+v", got)
	}

	again := f.run()
	if got := again.Namespaces["team-a"]; got.Created != 0 || len(f.segments("team-a")) != 2 {
		t.Fatalf("a second run must create nothing: %+v", got)
	}
}

func TestProjectorPutsALateBatchInTheNextSegmentWithItsOriginalTimestamps(t *testing.T) {
	f := newProjectorFixture(t)
	f.write("team-a", projectorStart, 1, okDetails)
	f.run()
	f.write("team-a", projectorStart.Add(time.Second), 1, okDetails)
	f.run()
	segments := f.segments("team-a")
	if len(segments) != 2 || segments[1].Spec.Entries[0].Timestamp == "" {
		t.Fatalf("segments = %d", len(segments))
	}
	if problems := VerifyChain("team-a", segments); len(problems) != 0 {
		t.Fatalf("chain does not verify: %v", problems)
	}
	if !strings.HasPrefix(segments[1].Spec.Entries[0].Timestamp, "2026-12-03T10:00:01") {
		t.Fatalf("late entry lost its timestamp: %s", segments[1].Spec.Entries[0].Timestamp)
	}
}

func TestProjectorProjectsEachNamespaceIntoItsOwnChainAndClusterEntriesIntoTheLedgerNamespace(t *testing.T) {
	f := newProjectorFixture(t)
	f.write("team-a", projectorStart, 1, okDetails)
	f.write("team-b", projectorStart, 1, okDetails)
	f.write("cluster", projectorStart, 1, okDetails)
	f.run()
	for _, namespace := range []string{"team-a", "team-b", ledgerNamespace} {
		segments := f.segments(namespace)
		if len(segments) != 1 || segments[0].Spec.Sequence != 1 || len(segments[0].Spec.Entries) != 1 {
			t.Fatalf("%s: segments = %+v", namespace, segments)
		}
		if segments[0].Spec.Entries[0].Workspace == "team-a" && namespace != "team-a" {
			t.Fatalf("entries of team-a leaked into %s", namespace)
		}
	}
}

func TestProjectorReportsBatchesInNamespacesItDoesNotManage(t *testing.T) {
	f := newProjectorFixture(t)
	f.write("stranger", projectorStart, 2, okDetails)
	report := f.run()
	if report.Unmanaged["stranger"] != 1 {
		t.Fatalf("unmanaged = %v", report.Unmanaged)
	}
	if len(f.segments("stranger")) != 0 {
		t.Fatal("a namespace the controller does not manage was projected")
	}
}

func TestProjectorDoesNotProjectBatchesThatCarryContentAndReportsThem(t *testing.T) {
	f := newProjectorFixture(t)
	f.write("team-a", projectorStart, 1, okDetails)
	leaky := f.write("team-a", projectorStart.Add(time.Second), 1, `{"prompt":"summarize the contract"}`)
	report := f.run()
	if f.segmentEntries("team-a") != 1 {
		t.Fatalf("segments hold %d entries; the batch with content must not be copied", f.segmentEntries("team-a"))
	}
	found := false
	for _, item := range report.Unprojectable {
		if item.Batch == leaky && item.Reason == ReasonContent {
			found = true
		}
	}
	if !found {
		t.Fatalf("the batch with content was not reported: %+v", report.Unprojectable)
	}
	// The ledger is never modified.
	var configMap corev1.ConfigMap
	if err := f.client.Get(context.Background(), client.ObjectKey{Namespace: ledgerNamespace, Name: leaky}, &configMap); err != nil {
		t.Fatalf("the ledger batch was removed: %v", err)
	}
}

func TestProjectorRefusesALedgerBatchWhoseNameDoesNotMatchItsEntries(t *testing.T) {
	f := newProjectorFixture(t)
	name := f.write("team-a", projectorStart, 2, okDetails)
	var configMap corev1.ConfigMap
	if err := f.client.Get(context.Background(), client.ObjectKey{Namespace: ledgerNamespace, Name: name}, &configMap); err != nil {
		t.Fatal(err)
	}
	// A batch with an entry removed no longer matches the IDs its name was derived from.
	var entries []observability.AuditEntry
	if err := json.Unmarshal(configMap.BinaryData[entriesDataKey], &entries); err != nil {
		t.Fatal(err)
	}
	configMap.BinaryData[entriesDataKey], _ = json.Marshal(entries[:1])
	if err := f.client.Update(context.Background(), &configMap); err != nil {
		t.Fatal(err)
	}
	report := f.run()
	if len(f.segments("team-a")) != 0 || len(report.Unprojectable) != 1 || report.Unprojectable[0].Reason != ReasonMalformed {
		t.Fatalf("segments=%d unprojectable=%+v", len(f.segments("team-a")), report.Unprojectable)
	}
}

func TestProjectorSplitsSegmentsBySizeAndResumesABackfillAcrossRuns(t *testing.T) {
	f := newProjectorFixture(t)
	f.projector.cfg.MaxSegmentBytes = 1500
	f.projector.cfg.MaxSegmentsPerRun = 2
	for index := 0; index < 6; index++ {
		f.write("team-a", projectorStart.Add(time.Duration(index)*time.Second), 3, okDetails)
	}
	first := f.run()
	if got := first.Namespaces["team-a"]; got.Created != 2 || got.PendingBatches == 0 {
		t.Fatalf("a run must stop at its per-namespace cap: %+v", got)
	}
	for attempt := 0; attempt < 10 && f.run().Namespaces["team-a"].PendingBatches > 0; attempt++ {
	}
	if f.segmentEntries("team-a") != 18 || len(f.segments("team-a")) < 3 {
		t.Fatalf("entries=%d segments=%d", f.segmentEntries("team-a"), len(f.segments("team-a")))
	}
	if problems := VerifyChain("team-a", f.segments("team-a")); len(problems) != 0 {
		t.Fatalf("chain does not verify: %v", problems)
	}
}

func TestTwoProjectorsProduceOneChain(t *testing.T) {
	f := newProjectorFixture(t)
	other := f.newProjector([]string{"team-a", "team-b"})
	for index := 0; index < 8; index++ {
		f.write("team-a", projectorStart.Add(time.Duration(index)*6*time.Minute), 2, okDetails)
	}
	f.now = projectorStart.Add(3 * time.Hour)
	var wait sync.WaitGroup
	for _, projector := range []*Projector{f.projector, other} {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for attempt := 0; attempt < 12; attempt++ {
				_, _ = projector.Run(context.Background())
			}
		}()
	}
	wait.Wait()
	segments := f.segments("team-a")
	if problems := VerifyChain("team-a", segments); len(problems) != 0 {
		t.Fatalf("two projectors forked the chain: %v", problems)
	}
	if f.segmentEntries("team-a") != 16 {
		t.Fatalf("entries across segments = %d, want 16 with none duplicated", f.segmentEntries("team-a"))
	}
}

func TestProjectorRecreatesADeletedSegmentWithTheSameDigest(t *testing.T) {
	f := newProjectorFixture(t)
	for index := 0; index < 4; index++ {
		f.write("team-a", projectorStart.Add(time.Duration(index)*6*time.Minute), 1, okDetails)
	}
	f.now = projectorStart.Add(3 * time.Hour)
	f.run()
	before := f.segments("team-a")
	if len(before) != 4 {
		t.Fatalf("segments = %d", len(before))
	}
	victim := before[1]
	if err := f.client.Delete(context.Background(), &victim); err != nil {
		t.Fatal(err)
	}
	report := f.run()
	after := f.segments("team-a")
	if len(after) != 4 || after[1].Spec.Digest != victim.Spec.Digest {
		t.Fatalf("the deleted segment was not rebuilt identically: %d segments", len(after))
	}
	if report.Namespaces["team-a"].Recreated != 1 {
		t.Fatalf("report = %+v", report.Namespaces["team-a"])
	}
	if problems := VerifyChain("team-a", after); len(problems) != 0 {
		t.Fatalf("chain does not verify after the rebuild: %v", problems)
	}
}

func TestProjectorDetectsAndRecreatesADeletedNewestSegment(t *testing.T) {
	f := newProjectorFixture(t)
	for index := 0; index < 3; index++ {
		f.write("team-a", projectorStart.Add(time.Duration(index)*6*time.Minute), 1, okDetails)
	}
	f.now = projectorStart.Add(3 * time.Hour)
	f.run()
	segments := f.segments("team-a")
	newest := segments[len(segments)-1]
	if err := f.client.Delete(context.Background(), &newest); err != nil {
		t.Fatal(err)
	}
	// A restarted projector learns the head from the Workspace status.
	restarted := f.newProjector([]string{"team-a", "team-b"})
	f.projector = restarted
	f.run()
	after := f.segments("team-a")
	if len(after) != 3 || after[2].Spec.Digest != newest.Spec.Digest {
		t.Fatalf("the deleted newest segment was not detected and rebuilt: %d segments", len(after))
	}
}

// A late batch that falls in the window of a deleted segment makes a rebuild differ
// from what was sealed. The projector must refuse to invent a segment, not guess.
func TestProjectorDoesNotCreateARebuiltSegmentThatMissesTheRecordedDigest(t *testing.T) {
	f := newProjectorFixture(t)
	for index := 0; index < 3; index++ {
		f.write("team-a", projectorStart.Add(time.Duration(index)*6*time.Minute), 1, okDetails)
	}
	f.now = projectorStart.Add(3 * time.Hour)
	f.run()
	victim := f.segments("team-a")[1]
	if err := f.client.Delete(context.Background(), &victim); err != nil {
		t.Fatal(err)
	}
	f.write("team-a", projectorStart.Add(6*time.Minute+time.Second), 1, okDetails)
	report := f.run()
	got := report.Namespaces["team-a"]
	if got.Recreated != 0 {
		t.Fatalf("a segment that cannot match the recorded digest was created: %+v", got)
	}
	for _, segment := range f.segments("team-a") {
		if segment.Spec.Sequence == 2 {
			t.Fatal("sequence 2 was re-created with different content")
		}
	}
	if len(got.Problems) == 0 || got.Problems[0].Kind != ProblemGap {
		t.Fatalf("the gap must stay reported: %+v", got)
	}
}

func TestProjectorReportsAGapItCannotRebuild(t *testing.T) {
	f := newProjectorFixture(t)
	names := make([]string, 3)
	for index := range names {
		names[index] = f.write("team-a", projectorStart.Add(time.Duration(index)*6*time.Minute), 1, okDetails)
	}
	f.now = projectorStart.Add(3 * time.Hour)
	f.run()
	segments := f.segments("team-a")
	victim := segments[1]
	if err := f.client.Delete(context.Background(), &victim); err != nil {
		t.Fatal(err)
	}
	// The ledger batch the segment was built from is gone, so a rebuild cannot match.
	if err := f.client.Delete(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ledgerNamespace, Name: names[1]}}); err != nil {
		t.Fatal(err)
	}
	report := f.run()
	got := report.Namespaces["team-a"]
	if got.Recreated != 0 || len(got.Problems) == 0 || got.Problems[0].Kind != ProblemGap {
		t.Fatalf("the gap must stay reported: %+v", got)
	}
	if len(f.segments("team-a")) != 2 {
		t.Fatal("a segment that does not match the recorded digest was created")
	}
}

func TestProjectorReportsAnAlteredSegmentAndDoesNotRepairIt(t *testing.T) {
	f := newProjectorFixture(t)
	f.write("team-a", projectorStart, 2, okDetails)
	f.now = projectorStart.Add(time.Hour)
	f.run()
	segment := f.segments("team-a")[0]
	segment.Spec.Entries[0].Verb = "delete"
	if err := f.client.Update(context.Background(), &segment); err != nil {
		t.Fatal(err)
	}
	report := f.run()
	got := report.Namespaces["team-a"]
	if len(got.Problems) == 0 || got.Problems[0].Kind != ProblemAltered {
		t.Fatalf("the altered segment was not reported: %+v", got)
	}
	if f.segments("team-a")[0].Spec.Entries[0].Verb != "delete" {
		t.Fatal("the projector rewrote evidence instead of reporting it")
	}
}

func drainEvents(recorder *events.FakeRecorder) []string {
	var out []string
	for {
		select {
		case event := <-recorder.Events:
			out = append(out, event)
		default:
			return out
		}
	}
}

func TestProjectorRaisesEachFindingOnceAndAgainWhenItChanges(t *testing.T) {
	f := newProjectorFixture(t)
	f.write("team-a", projectorStart, 1, `{"prompt":"summarize the contract"}`)
	f.run()
	f.run()
	got := drainEvents(f.recorder)
	if len(got) != 1 || !strings.Contains(got[0], "AuditBatchNotProjected") || !strings.Contains(got[0], ReasonContent) {
		t.Fatalf("a content finding must raise one event, not one per pass: %v", got)
	}

	f.write("team-a", projectorStart.Add(time.Hour), 2, okDetails)
	f.now = projectorStart.Add(3 * time.Hour)
	f.run()
	segment := f.segments("team-a")[0]
	segment.Spec.Entries[0].Verb = "delete"
	if err := f.client.Update(context.Background(), &segment); err != nil {
		t.Fatal(err)
	}
	f.run()
	f.run()
	got = drainEvents(f.recorder)
	broken := 0
	for _, event := range got {
		if strings.Contains(event, "AuditChainBroken") {
			broken++
		}
	}
	if broken != 1 {
		t.Fatalf("an altered segment must raise one AuditChainBroken event, got %d in %v", broken, got)
	}
}

func TestProjectorReportsLagAndWritesTheWorkspaceStatus(t *testing.T) {
	f := newProjectorFixture(t)
	workspace := &k8s.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: "team-a"}}
	if err := f.client.Create(context.Background(), workspace); err != nil {
		t.Fatal(err)
	}
	f.write("team-a", projectorStart, 1, okDetails)
	// The segment cannot be created because the projector is cut off from the namespace.
	f.projector.cfg.Client = failingCreateClient{Client: f.client}
	f.now = projectorStart.Add(45 * time.Minute)
	report := f.run()
	got := report.Namespaces["team-a"]
	if !got.Lagging || got.Lag < 40*time.Minute || got.PendingBatches != 1 {
		t.Fatalf("lag was not reported: %+v", got)
	}
	var current k8s.Workspace
	if err := f.client.Get(context.Background(), client.ObjectKeyFromObject(workspace), &current); err != nil {
		t.Fatal(err)
	}
	status := current.Status.AuditEvidence
	if status == nil || !status.Lagging || status.PendingBatches != 1 || status.CompleteThrough == nil || !status.CompleteThrough.Time.Equal(projectorStart) {
		t.Fatalf("workspace status = %+v", status)
	}
}

type failingCreateClient struct{ client.Client }

func (c failingCreateClient) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	return apierrors.NewForbidden(k8s.GroupVersion.WithResource("auditbatches").GroupResource(), obj.GetName(), fmt.Errorf("namespace is terminating"))
}

func TestStoppedProjectorLeavesTheLedgerWritable(t *testing.T) {
	f := newProjectorFixture(t)
	f.projector.cfg.Client = failingCreateClient{Client: f.client}
	f.write("team-a", projectorStart, 1, okDetails)
	f.run()
	f.write("team-a", projectorStart.Add(time.Minute), 1, okDetails)
}
