// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package audit

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/observability"
)

// Why a ledger batch is not projected.
const (
	ReasonContent   = "content"
	ReasonMalformed = "malformed"
	ReasonTooLarge  = "too-large"
)

const (
	defaultProjectionWindow   = 5 * time.Minute
	defaultProjectionSettle   = 30 * time.Second
	defaultMaxSegmentBytes    = 256 * 1024
	defaultMaxSegmentsPerRun  = 50
	defaultProjectionInterval = time.Minute
	defaultLagThreshold       = 30 * time.Minute
	defaultVerifyInterval     = time.Hour
	maxSegmentEntries         = 4096
	statusRefresh             = 5 * time.Minute
	// ledgerMetadataPageSize is large because a ledger holds one object per event
	// and a pass lists only metadata: round trips, not bytes, are the cost.
	ledgerMetadataPageSize = 2000
)

// ProjectorConfig configures the projector (ADR-0033, decisions 3 and 6).
type ProjectorConfig struct {
	// Client reads and writes AuditBatch, ConfigMap (the ledger) and Workspace
	// status. It may be cache backed, and its AuditBatch copies may have their
	// entries stripped: the projector then checks links only.
	Client client.Client
	// Reader reads segments with their entries for the full chain verification.
	Reader          client.Reader
	LedgerNamespace string
	// ManagedNamespaces are the namespaces the controller holds a Role in.
	ManagedNamespaces []string
	Window            time.Duration
	// Settle is how long after a window closes it is sealed, so entries written
	// at its edge are in it.
	Settle            time.Duration
	MaxSegmentBytes   int
	MaxSegmentsPerRun int
	LagThreshold      time.Duration
	Interval          time.Duration
	// VerifyInterval is how often the chain is recomputed from the stored entries.
	// Zero verifies on every run.
	VerifyInterval time.Duration
	Now            func() time.Time
	Recorder       events.EventRecorder
	Registerer     prometheus.Registerer
	Logger         *zap.Logger
	// Lock, when set, is held for each pass so retention never runs inside one.
	Lock sync.Locker
}

// Projector builds sealed, hash-chained AuditBatch segments from the ConfigMap
// ledger. The ledger stays the system of record; a failure here never affects an
// append and shows up as lag, a condition and a metric.
type Projector struct {
	cfg     ProjectorConfig
	managed map[string]bool
	metrics *projectorMetrics
	logger  *zap.Logger

	mu             sync.Mutex
	heads          map[string]chainHead
	lastVerified   map[string]time.Time
	reported       map[string]string
	statusAt       map[string]statusSnapshot
	unmanagedNames map[string]string
}

type chainHead struct {
	Sequence int64
	Digest   string
}

type statusSnapshot struct {
	head    chainHead
	pending int32
	lagging bool
	at      time.Time
}

// NewProjector validates the configuration and applies defaults.
func NewProjector(cfg ProjectorConfig) (*Projector, error) {
	if cfg.Client == nil {
		return nil, errors.New("audit projector requires a client")
	}
	if cfg.LedgerNamespace == "" {
		return nil, errors.New("audit projector requires the ledger namespace")
	}
	if cfg.Reader == nil {
		cfg.Reader = cfg.Client
	}
	if cfg.Window <= 0 {
		cfg.Window = defaultProjectionWindow
	}
	if cfg.Settle < 0 {
		cfg.Settle = 0
	} else if cfg.Settle == 0 {
		cfg.Settle = defaultProjectionSettle
	}
	if cfg.MaxSegmentBytes <= 0 {
		cfg.MaxSegmentBytes = defaultMaxSegmentBytes
	}
	if cfg.MaxSegmentsPerRun <= 0 {
		cfg.MaxSegmentsPerRun = defaultMaxSegmentsPerRun
	}
	if cfg.LagThreshold <= 0 {
		cfg.LagThreshold = defaultLagThreshold
	}
	if cfg.Interval <= 0 {
		cfg.Interval = defaultProjectionInterval
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = zap.NewNop()
	}
	managed := map[string]bool{cfg.LedgerNamespace: true}
	for _, namespace := range cfg.ManagedNamespaces {
		managed[namespace] = true
	}
	return &Projector{
		cfg: cfg, managed: managed, metrics: newProjectorMetrics(cfg.Registerer), logger: cfg.Logger.Named("audit-projector"),
		heads: map[string]chainHead{}, lastVerified: map[string]time.Time{}, reported: map[string]string{}, statusAt: map[string]statusSnapshot{}, unmanagedNames: map[string]string{},
	}, nil
}

// Start runs a pass now and then on every interval until the manager stops.
func (p *Projector) Start(ctx context.Context) error {
	p.runLogged(ctx)
	ticker := time.NewTicker(p.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			p.runLogged(ctx)
		}
	}
}

// NeedLeaderElection keeps one projector sequencing the chains. A second one is
// still safe, because creating a segment is a compare-and-swap on its name.
func (*Projector) NeedLeaderElection() bool { return true }

func (p *Projector) runLogged(ctx context.Context) {
	if _, err := p.Run(ctx); err != nil && ctx.Err() == nil {
		p.logger.Error("audit projection pass failed", zap.Error(err))
	}
}

// Unprojectable is a ledger batch that was left in the ledger and reported.
type Unprojectable struct {
	Batch  string
	Reason string
	Detail string
}

// NamespaceReport is the outcome of one pass for one namespace.
type NamespaceReport struct {
	Created        int
	Recreated      int
	PendingBatches int
	HeadSequence   int64
	HeadDigest     string
	CompleteThru   time.Time
	Lag            time.Duration
	Lagging        bool
	Problems       []ChainProblem
}

// ProjectionReport is the outcome of one pass.
type ProjectionReport struct {
	Namespaces    map[string]NamespaceReport
	Unmanaged     map[string]int
	Unprojectable []Unprojectable
}

type ledgerEntry struct {
	LedgerBatch
	size     int
	min, max time.Time
}

// Run performs one pass over the ledger and every namespace it holds evidence for.
func (p *Projector) Run(ctx context.Context) (ProjectionReport, error) {
	if p.cfg.Lock != nil {
		p.cfg.Lock.Lock()
		defer p.cfg.Lock.Unlock()
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	report := ProjectionReport{Namespaces: map[string]NamespaceReport{}, Unmanaged: map[string]int{}}
	state, err := p.readSegmentState(ctx)
	if err != nil {
		return report, err
	}
	byNamespace, err := p.readLedger(ctx, state, &report)
	if err != nil {
		return report, err
	}
	now := p.cfg.Now().UTC()
	// A namespace with segments but no new ledger batches still needs its chain checked.
	wanted := map[string]bool{}
	for namespace := range byNamespace {
		wanted[namespace] = true
	}
	for namespace := range state.namespaces {
		wanted[namespace] = true
	}
	for namespace := range p.heads {
		wanted[namespace] = true
	}
	namespaces := make([]string, 0, len(wanted))
	for namespace := range wanted {
		if p.managed[namespace] {
			namespaces = append(namespaces, namespace)
		}
	}
	sort.Strings(namespaces)
	for _, namespace := range namespaces {
		report.Namespaces[namespace] = p.projectNamespace(ctx, namespace, byNamespace[namespace], now)
	}
	p.metrics.observeReport(report)
	p.reportProblems(report)
	return report, nil
}

// segmentState is what the existing segments say about the ledger.
type segmentState struct {
	covered    map[string]bool
	namespaces map[string]bool
}

// readSegmentState lists every segment of every managed namespace once. The list
// may come from a cache that strips entries, which is all this needs: it reads
// only the sources each segment covers.
func (p *Projector) readSegmentState(ctx context.Context) (segmentState, error) {
	state := segmentState{covered: map[string]bool{}, namespaces: map[string]bool{}}
	continueToken := ""
	for {
		var list k8s.AuditBatchList
		options := []client.ListOption{client.Limit(queryPageSize)}
		if continueToken != "" {
			options = append(options, client.Continue(continueToken))
		}
		if err := p.cfg.Client.List(ctx, &list, options...); err != nil {
			return state, fmt.Errorf("list audit segments: %w", err)
		}
		for index := range list.Items {
			state.namespaces[list.Items[index].Namespace] = true
			for _, source := range list.Items[index].Spec.Sources {
				state.covered[source.Name] = true
			}
		}
		continueToken = list.Continue
		if continueToken == "" {
			return state, nil
		}
	}
}

// readLedger finds the ledger batches no segment covers and groups the valid ones
// by the namespace they project into. It lists metadata only, so a pass costs
// the names of the ledger, and fetches a payload only for a batch that still has
// to be projected. A batch that fails a check stays in the ledger and is reported.
func (p *Projector) readLedger(ctx context.Context, state segmentState, report *ProjectionReport) (map[string][]ledgerEntry, error) {
	byNamespace := map[string][]ledgerEntry{}
	namespaceOfHash := map[string]string{workspaceHash(ClusterWorkspace): p.cfg.LedgerNamespace}
	for namespace := range p.managed {
		namespaceOfHash[workspaceHash(namespace)] = namespace
	}
	unmanagedSeen := map[string]int{}
	continueToken := ""
	for {
		var metas metav1.PartialObjectMetadataList
		metas.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("ConfigMapList"))
		options := []client.ListOption{client.InNamespace(p.cfg.LedgerNamespace), client.MatchingLabels{managedLabel: "true"}, client.Limit(ledgerMetadataPageSize)}
		if continueToken != "" {
			options = append(options, client.Continue(continueToken))
		}
		if err := p.cfg.Client.List(ctx, &metas, options...); err != nil {
			return nil, fmt.Errorf("list the audit ledger: %w", err)
		}
		for index := range metas.Items {
			meta := &metas.Items[index]
			if strings.HasPrefix(meta.Name, indexMarkerPrefix) || state.covered[meta.Name] {
				continue
			}
			hash := meta.Labels[workspaceHashLabel]
			namespace, managed := namespaceOfHash[hash]
			if hash == "" {
				report.Unprojectable = append(report.Unprojectable, Unprojectable{Batch: meta.Name, Reason: ReasonMalformed, Detail: "no workspace label"})
				continue
			}
			if !managed {
				unmanagedSeen[hash]++
				if _, named := p.unmanagedNames[hash]; !named {
					p.unmanagedNames[hash] = p.nameUnmanaged(ctx, meta.Name)
				}
				continue
			}
			var configMap corev1.ConfigMap
			if err := p.cfg.Client.Get(ctx, client.ObjectKey{Namespace: p.cfg.LedgerNamespace, Name: meta.Name}, &configMap); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return nil, fmt.Errorf("read audit ledger batch %s: %w", meta.Name, err)
			}
			batch, reason, detail := p.checkLedgerBatch(&configMap)
			if reason == "" {
				workspace := batch.Entries[0].Workspace
				if workspaceHash(workspace) != hash {
					reason, detail = ReasonMalformed, "its workspace label does not match its entries"
				}
			}
			if reason != "" {
				report.Unprojectable = append(report.Unprojectable, Unprojectable{Batch: meta.Name, Reason: reason, Detail: detail})
				continue
			}
			byNamespace[namespace] = append(byNamespace[namespace], batch)
		}
		continueToken = metas.Continue
		if continueToken == "" {
			break
		}
	}
	for hash, count := range unmanagedSeen {
		report.Unmanaged[p.unmanagedNames[hash]] += count
	}
	return byNamespace, nil
}

// nameUnmanaged reads one batch to learn the workspace a label hash stands for, so
// a report can name it. The answer is remembered; the hash never changes.
func (p *Projector) nameUnmanaged(ctx context.Context, batch string) string {
	var configMap corev1.ConfigMap
	if err := p.cfg.Client.Get(ctx, client.ObjectKey{Namespace: p.cfg.LedgerNamespace, Name: batch}, &configMap); err != nil {
		return "(unknown)"
	}
	if entries, err := decodeEntries(&configMap); err == nil && len(entries) > 0 {
		return entries[0].Workspace
	}
	return "(unknown)"
}

func (p *Projector) checkLedgerBatch(configMap *corev1.ConfigMap) (ledgerEntry, string, string) {
	entries, err := decodeEntries(configMap)
	if err != nil {
		return ledgerEntry{}, ReasonMalformed, err.Error()
	}
	if len(entries) == 0 || len(entries) > maxSegmentEntries {
		return ledgerEntry{}, ReasonMalformed, fmt.Sprintf("%d entries", len(entries))
	}
	if name := auditBatchConfigMapName(entries); name != configMap.Name {
		return ledgerEntry{}, ReasonMalformed, fmt.Sprintf("named %s but its entry IDs derive %s", configMap.Name, name)
	}
	for index := range entries {
		if entries[index].Workspace == "" || entries[index].Workspace != entries[0].Workspace {
			return ledgerEntry{}, ReasonMalformed, "entries do not share one workspace"
		}
		if entries[index].Timestamp.IsZero() || entries[index].ID == "" || entries[index].EventType == "" {
			return ledgerEntry{}, ReasonMalformed, fmt.Sprintf("entry %d lacks an id, a timestamp or an event type", index)
		}
		if err := observability.CheckAuditEntryContent(entries[index]); err != nil {
			return ledgerEntry{}, ReasonContent, err.Error()
		}
	}
	size := len(configMap.BinaryData[entriesDataKey])
	if size > p.cfg.MaxSegmentBytes*4 {
		return ledgerEntry{}, ReasonTooLarge, fmt.Sprintf("%d bytes", size)
	}
	batch := ledgerEntry{LedgerBatch: LedgerBatch{Name: configMap.Name, Entries: entries}, size: size, min: entries[0].Timestamp.UTC(), max: entries[0].Timestamp.UTC()}
	for _, entry := range entries[1:] {
		if entry.Timestamp.Before(batch.min) {
			batch.min = entry.Timestamp.UTC()
		}
		if entry.Timestamp.After(batch.max) {
			batch.max = entry.Timestamp.UTC()
		}
	}
	return batch, "", ""
}

// groupBatches cuts batches into segments. It is deterministic in its input, which
// is what lets a deleted segment be rebuilt and checked against the digest the next
// segment recorded.
func (p *Projector) groupBatches(batches []ledgerEntry) [][]ledgerEntry {
	ordered := append([]ledgerEntry(nil), batches...)
	sort.Slice(ordered, func(left, right int) bool {
		if !ordered[left].min.Equal(ordered[right].min) {
			return ordered[left].min.Before(ordered[right].min)
		}
		return ordered[left].Name < ordered[right].Name
	})
	var groups [][]ledgerEntry
	var current []ledgerEntry
	var currentKey time.Time
	currentBytes, currentEntries := 0, 0
	for _, batch := range ordered {
		key := batch.min.Truncate(p.cfg.Window)
		if len(current) > 0 && (!key.Equal(currentKey) || currentBytes+batch.size > p.cfg.MaxSegmentBytes ||
			currentEntries+len(batch.Entries) > maxSegmentEntries || len(current)+1 > maxSegmentEntries) {
			groups = append(groups, current)
			current, currentBytes, currentEntries = nil, 0, 0
		}
		if len(current) == 0 {
			currentKey = key
		}
		current = append(current, batch)
		currentBytes += batch.size
		currentEntries += len(batch.Entries)
	}
	if len(current) > 0 {
		groups = append(groups, current)
	}
	return groups
}

// groupWindowEnd is when the window of a group closes.
func (p *Projector) groupWindowEnd(group []ledgerEntry) time.Time {
	return group[0].min.Truncate(p.cfg.Window).Add(p.cfg.Window)
}

func ledgerBatches(group []ledgerEntry) []LedgerBatch {
	out := make([]LedgerBatch, len(group))
	for index := range group {
		out[index] = group[index].LedgerBatch
	}
	return out
}

func (p *Projector) listSegments(ctx context.Context, reader client.Reader, namespace string) ([]k8s.AuditBatch, error) {
	var segments []k8s.AuditBatch
	continueToken := ""
	for {
		var list k8s.AuditBatchList
		options := []client.ListOption{client.InNamespace(namespace), client.Limit(queryPageSize)}
		if continueToken != "" {
			options = append(options, client.Continue(continueToken))
		}
		if err := reader.List(ctx, &list, options...); err != nil {
			return nil, err
		}
		segments = append(segments, list.Items...)
		continueToken = list.Continue
		if continueToken == "" {
			break
		}
	}
	sort.Slice(segments, func(left, right int) bool { return segments[left].Spec.Sequence < segments[right].Spec.Sequence })
	return segments, nil
}

func (p *Projector) projectNamespace(ctx context.Context, namespace string, uncovered []ledgerEntry, now time.Time) NamespaceReport {
	result := NamespaceReport{}
	known := p.knownHead(ctx, namespace)
	segments, err := p.listSegments(ctx, p.cfg.Client, namespace)
	if err != nil {
		p.logger.Warn("cannot list audit segments", zap.String("namespace", namespace), zap.Error(err))
		return p.finishNamespace(ctx, namespace, result, uncovered, nil, now, known)
	}
	// Work on a local view: a cached client may not show a segment created a moment
	// ago, and a stale view must never make the projector re-project its sources.
	uncovered = withoutCovered(uncovered, segments)
	rebuilt := p.rebuildMissing(ctx, namespace, segments, known, uncovered)
	result.Recreated = len(rebuilt)
	segments, uncovered = mergeSegments(segments, rebuilt), withoutSources(uncovered, rebuilt)
	sealed := p.sealClosedWindows(ctx, namespace, segments, uncovered, now)
	result.Created = len(sealed)
	segments, uncovered = mergeSegments(segments, sealed), withoutSources(uncovered, sealed)

	verifier := NewLinkVerifier(namespace)
	for index := range segments {
		verifier.Add(&segments[index])
	}
	result.Problems = verifier.Problems()
	if p.verifyDue(namespace, now) {
		result.Problems = append(result.Problems, p.fullVerify(ctx, namespace)...)
	}
	return p.finishNamespace(ctx, namespace, result, uncovered, segments, now, known)
}

// withoutCovered drops the batches a listed segment already covers. The coverage
// read at the start of a pass can be older than this namespace's listing, for
// example when another projector sealed a segment in between.
func withoutCovered(batches []ledgerEntry, segments []k8s.AuditBatch) []ledgerEntry {
	covered := map[string]bool{}
	for index := range segments {
		for _, source := range segments[index].Spec.Sources {
			covered[source.Name] = true
		}
	}
	var remaining []ledgerEntry
	for _, batch := range batches {
		if !covered[batch.Name] {
			remaining = append(remaining, batch)
		}
	}
	return remaining
}

func mergeSegments(existing []k8s.AuditBatch, created []*k8s.AuditBatch) []k8s.AuditBatch {
	if len(created) == 0 {
		return existing
	}
	merged := append([]k8s.AuditBatch(nil), existing...)
	for _, segment := range created {
		merged = append(merged, *segment)
	}
	sort.Slice(merged, func(left, right int) bool { return merged[left].Spec.Sequence < merged[right].Spec.Sequence })
	return merged
}

func withoutSources(batches []ledgerEntry, created []*k8s.AuditBatch) []ledgerEntry {
	if len(created) == 0 {
		return batches
	}
	covered := map[string]bool{}
	for _, segment := range created {
		for _, source := range segment.Spec.Sources {
			covered[source.Name] = true
		}
	}
	var remaining []ledgerEntry
	for _, batch := range batches {
		if !covered[batch.Name] {
			remaining = append(remaining, batch)
		}
	}
	return remaining
}

func (p *Projector) verifyDue(namespace string, now time.Time) bool {
	interval := p.cfg.VerifyInterval
	if interval == 0 {
		return true
	}
	if last, ok := p.lastVerified[namespace]; ok && now.Sub(last) < interval {
		return false
	}
	p.lastVerified[namespace] = now
	return true
}

// fullVerify recomputes every digest from the stored entries, streaming through the
// chain so a long one is never held in memory.
func (p *Projector) fullVerify(ctx context.Context, namespace string) []ChainProblem {
	verifier := NewChainVerifier(namespace)
	continueToken := ""
	for {
		var list k8s.AuditBatchList
		options := []client.ListOption{client.InNamespace(namespace), client.Limit(20)}
		if continueToken != "" {
			options = append(options, client.Continue(continueToken))
		}
		if err := p.cfg.Reader.List(ctx, &list, options...); err != nil {
			p.logger.Warn("cannot verify the audit chain", zap.String("namespace", namespace), zap.Error(err))
			return nil
		}
		sort.Slice(list.Items, func(left, right int) bool { return list.Items[left].Spec.Sequence < list.Items[right].Spec.Sequence })
		for index := range list.Items {
			verifier.Add(&list.Items[index])
		}
		continueToken = list.Continue
		if continueToken == "" {
			break
		}
	}
	return onlyDigestProblems(verifier.Problems())
}

// onlyDigestProblems keeps the alterations: the link problems were already found
// by the cheaper pass and would be reported twice.
func onlyDigestProblems(problems []ChainProblem) []ChainProblem {
	var out []ChainProblem
	for _, problem := range problems {
		if problem.Kind == ProblemAltered {
			out = append(out, problem)
		}
	}
	return out
}

// sealClosedWindows creates the next segments from batches no segment covers.
func (p *Projector) sealClosedWindows(ctx context.Context, namespace string, segments []k8s.AuditBatch, uncovered []ledgerEntry, now time.Time) []*k8s.AuditBatch {
	head := chainHead{}
	if len(segments) > 0 {
		last := segments[len(segments)-1]
		head = chainHead{Sequence: last.Spec.Sequence, Digest: last.Spec.Digest}
	}
	var created []*k8s.AuditBatch
	for _, group := range p.groupBatches(uncovered) {
		if len(created) >= p.cfg.MaxSegmentsPerRun {
			break
		}
		if now.Before(p.groupWindowEnd(group).Add(p.cfg.Settle)) {
			break
		}
		segment, err := BuildSegment(namespace, head.Sequence+1, head.Digest, ledgerBatches(group))
		if err != nil {
			p.logger.Error("cannot seal an audit segment", zap.String("namespace", namespace), zap.Error(err))
			break
		}
		if err := p.cfg.Client.Create(ctx, segment); err != nil {
			switch {
			case apierrors.IsAlreadyExists(err):
				// Another projector advanced the chain. Re-read on the next pass.
			case apierrors.IsNotFound(err), apierrors.IsForbidden(err):
				p.logger.Info("audit segments cannot be created in the namespace now", zap.String("namespace", namespace), zap.Error(err))
			default:
				p.logger.Warn("cannot create an audit segment", zap.String("namespace", namespace), zap.Error(err))
			}
			break
		}
		head = chainHead{Sequence: segment.Spec.Sequence, Digest: segment.Spec.Digest}
		created = append(created, segment)
	}
	return created
}

// rebuildMissing re-creates segments that are gone. It replays the sealing over
// the batches no segment covers and creates the result only if it reproduces the
// digest the surviving chain (or the recorded head) expects. Anything else is
// reported, never invented.
func (p *Projector) rebuildMissing(ctx context.Context, namespace string, segments []k8s.AuditBatch, known chainHead, uncovered []ledgerEntry) []*k8s.AuditBatch {
	type run struct {
		first, last    int64
		previous       string
		expectedDigest string
	}
	var runs []run
	for index := 1; index < len(segments); index++ {
		previous, current := segments[index-1], segments[index]
		if current.Spec.Sequence > previous.Spec.Sequence+1 {
			runs = append(runs, run{first: previous.Spec.Sequence + 1, last: current.Spec.Sequence - 1, previous: previous.Spec.Digest, expectedDigest: current.Spec.PreviousDigest})
		}
	}
	headSequence, headDigest := int64(0), ""
	if len(segments) > 0 {
		headSequence, headDigest = segments[len(segments)-1].Spec.Sequence, segments[len(segments)-1].Spec.Digest
	}
	if known.Sequence > headSequence && known.Digest != "" {
		runs = append(runs, run{first: headSequence + 1, last: known.Sequence, previous: headDigest, expectedDigest: known.Digest})
	}
	if len(runs) == 0 {
		return nil
	}
	groups := p.groupBatches(uncovered)
	consumed := 0
	var recreated []*k8s.AuditBatch
	for _, missing := range runs {
		count := int(missing.last-missing.first) + 1
		if consumed+count > len(groups) {
			p.noteUnrecoverable(namespace, missing.first, missing.last, "the ledger no longer holds the batches the segments were built from")
			continue
		}
		var rebuilt []*k8s.AuditBatch
		previous := missing.previous
		for offset := 0; offset < count; offset++ {
			segment, err := BuildSegment(namespace, missing.first+int64(offset), previous, ledgerBatches(groups[consumed+offset]))
			if err != nil {
				break
			}
			rebuilt = append(rebuilt, segment)
			previous = segment.Spec.Digest
		}
		if len(rebuilt) != count || previous != missing.expectedDigest {
			p.noteUnrecoverable(namespace, missing.first, missing.last, "a rebuild from the ledger does not reproduce the recorded digest")
			continue
		}
		for _, segment := range rebuilt {
			err := p.cfg.Client.Create(ctx, segment)
			if apierrors.IsAlreadyExists(err) {
				// It is there after all, so a cache was stale; nothing was recreated.
				continue
			}
			if err != nil {
				p.logger.Warn("cannot re-create an audit segment", zap.String("namespace", namespace), zap.Int64("sequence", segment.Spec.Sequence), zap.Error(err))
				return recreated
			}
			recreated = append(recreated, segment)
		}
		consumed += count
	}
	return recreated
}

func (p *Projector) noteUnrecoverable(namespace string, first, last int64, reason string) {
	key := fmt.Sprintf("unrecoverable/%s/%d-%d", namespace, first, last)
	if p.reported[key] == reason {
		return
	}
	p.reported[key] = reason
	p.logger.Error("audit segments are missing and cannot be rebuilt", zap.String("namespace", namespace), zap.Int64("first", first), zap.Int64("last", last), zap.String("reason", reason))
}

// knownHead is the newest segment this projector or an earlier one sealed.
func (p *Projector) knownHead(ctx context.Context, namespace string) chainHead {
	if head, ok := p.heads[namespace]; ok {
		return head
	}
	var workspaces k8s.WorkspaceList
	if err := p.cfg.Client.List(ctx, &workspaces, client.InNamespace(namespace)); err == nil {
		for index := range workspaces.Items {
			if status := workspaces.Items[index].Status.AuditEvidence; status != nil && status.HeadSequence > 0 {
				head := chainHead{Sequence: status.HeadSequence, Digest: status.HeadDigest}
				p.heads[namespace] = head
				return head
			}
		}
	}
	return chainHead{}
}

func (p *Projector) finishNamespace(ctx context.Context, namespace string, result NamespaceReport, pending []ledgerEntry, segments []k8s.AuditBatch, now time.Time, known chainHead) NamespaceReport {
	head := known
	if len(segments) > 0 {
		last := segments[len(segments)-1]
		if last.Spec.Sequence >= head.Sequence {
			head = chainHead{Sequence: last.Spec.Sequence, Digest: last.Spec.Digest}
		}
	}
	if head.Sequence > known.Sequence || head.Digest != known.Digest {
		p.heads[namespace] = head
	}
	if len(segments) > 0 && segments[len(segments)-1].Spec.Sequence < known.Sequence {
		result.Problems = append(result.Problems, ChainProblem{Sequence: known.Sequence, Kind: ProblemMissingTail, Detail: fmt.Sprintf("the newest segment sealed was %d, the newest found is %d", known.Sequence, segments[len(segments)-1].Spec.Sequence)})
	}
	result.HeadSequence, result.HeadDigest = head.Sequence, head.Digest
	result.PendingBatches = len(pending)
	result.CompleteThru = now
	for _, batch := range pending {
		if batch.min.Before(result.CompleteThru) {
			result.CompleteThru = batch.min
		}
	}
	if len(pending) > 0 {
		result.Lag = now.Sub(result.CompleteThru)
	}
	result.Lagging = result.Lag > p.cfg.LagThreshold
	p.writeStatus(ctx, namespace, result, now)
	return result
}

// writeStatus tells readers how far the evidence is complete. It is best effort:
// a namespace with no Workspace has nowhere to put it.
func (p *Projector) writeStatus(ctx context.Context, namespace string, result NamespaceReport, now time.Time) {
	snapshot := statusSnapshot{head: chainHead{Sequence: result.HeadSequence, Digest: result.HeadDigest}, pending: int32(result.PendingBatches), lagging: result.Lagging, at: now}
	if previous, ok := p.statusAt[namespace]; ok && previous.head == snapshot.head && previous.pending == snapshot.pending && previous.lagging == snapshot.lagging && now.Sub(previous.at) < statusRefresh {
		return
	}
	var workspaces k8s.WorkspaceList
	if err := p.cfg.Client.List(ctx, &workspaces, client.InNamespace(namespace)); err != nil || len(workspaces.Items) == 0 {
		return
	}
	workspace := &workspaces.Items[0]
	base := workspace.DeepCopy()
	completeThrough := metav1.NewTime(result.CompleteThru)
	observed := metav1.NewTime(now)
	workspace.Status.AuditEvidence = &k8s.AuditEvidenceStatus{
		CompleteThrough: &completeThrough, PendingBatches: snapshot.pending, Lagging: snapshot.lagging, ObservedAt: &observed,
		HeadSequence: result.HeadSequence, HeadDigest: result.HeadDigest,
	}
	if err := p.cfg.Client.Status().Patch(ctx, workspace, client.MergeFrom(base)); err != nil {
		p.logger.Debug("cannot record audit evidence status", zap.String("namespace", namespace), zap.Error(err))
		return
	}
	p.statusAt[namespace] = snapshot
}

// reportProblems raises an event and a log line once per distinct finding.
func (p *Projector) reportProblems(report ProjectionReport) {
	seen := map[string]bool{}
	note := func(key, detail string, event func()) {
		seen[key] = true
		if p.reported[key] == detail {
			return
		}
		p.reported[key] = detail
		p.logger.Warn("audit evidence finding", zap.String("finding", key), zap.String("detail", detail))
		if event != nil && p.cfg.Recorder != nil {
			event()
		}
	}
	for _, item := range report.Unprojectable {
		configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: p.cfg.LedgerNamespace, Name: item.Batch}}
		note("batch/"+item.Batch, item.Reason+": "+item.Detail, func() {
			p.cfg.Recorder.Eventf(configMap, nil, corev1.EventTypeWarning, "AuditBatchNotProjected", "Project", "%s: %s", item.Reason, item.Detail)
		})
	}
	for namespace, count := range report.Unmanaged {
		note("unmanaged/"+namespace, fmt.Sprintf("%d ledger batches", count), nil)
	}
	for namespace, result := range report.Namespaces {
		for _, problem := range result.Problems {
			key := fmt.Sprintf("chain/%s/%d/%s", namespace, problem.Sequence, problem.Kind)
			segment := &k8s.AuditBatch{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: SegmentName(problem.Sequence)}}
			note(key, problem.Detail, func() {
				p.cfg.Recorder.Eventf(segment, nil, corev1.EventTypeWarning, "AuditChainBroken", "Verify", "%s", problem.String())
			})
		}
	}
	for key := range p.reported {
		if !seen[key] && !strings.HasPrefix(key, "unrecoverable/") {
			delete(p.reported, key)
		}
	}
}
