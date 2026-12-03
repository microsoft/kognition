// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package audit

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/observability"
)

const (
	segmentPageSize     = 20
	maxSegmentPages     = 500
	maxQueryDays        = 400
	segmentWriteRefusal = "the evidence reader never writes"
)

// ErrEvidenceChainBroken is returned when the segments read do not verify. A
// reader must not present evidence that fails its own check as complete.
var ErrEvidenceChainBroken = errors.New("audit evidence failed verification")

// SegmentQueryStore reads sealed AuditBatch segments with the caller's own
// credentials (ADR-0033, decision 7). It only lists and gets: it never writes,
// never touches a ledger ConfigMap and never runs the identity-index step the
// ConfigMap store needs, so a read-only evidence role is enough. A caller without
// the role gets the API server's Forbidden.
type SegmentQueryStore struct {
	reader          client.Reader
	ledgerNamespace string
}

var _ observability.AuditQueryStore = (*SegmentQueryStore)(nil)
var _ observability.EvidenceCoverage = (*SegmentQueryStore)(nil)

// NewSegmentQueryStore reads through reader, which should be the caller's own
// client. ledgerNamespace is where entries recorded as "cluster" are projected.
func NewSegmentQueryStore(reader client.Reader, ledgerNamespace string) (*SegmentQueryStore, error) {
	if reader == nil {
		return nil, errors.New("audit evidence reader requires a client")
	}
	if ledgerNamespace == "" {
		return nil, errors.New("audit evidence reader requires the ledger namespace")
	}
	return &SegmentQueryStore{reader: reader, ledgerNamespace: ledgerNamespace}, nil
}

// EvidenceResult is what a read found and how far to trust it.
type EvidenceResult struct {
	Entries  []observability.AuditEntry
	Segments int
	Problems []ChainProblem
	// CompleteThrough and Lagging come from the Workspace status when the caller
	// may read it. Evidence is projected asynchronously, so entries after
	// CompleteThrough may not be visible yet.
	CompleteThrough *time.Time
	Lagging         bool
}

// Query returns matching entries in chronological order, or an error that wraps
// ErrEvidenceChainBroken when the segments it read do not verify.
func (s *SegmentQueryStore) Query(ctx context.Context, filter observability.AuditFilter) ([]observability.AuditEntry, error) {
	result, err := s.QueryEvidence(ctx, filter)
	if err != nil {
		return nil, err
	}
	if len(result.Problems) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrEvidenceChainBroken, FormatProblems(result.Problems))
	}
	return result.Entries, nil
}

// QueryEvidence is Query with the verification outcome and the coverage time
// returned instead of folded into an error.
func (s *SegmentQueryStore) QueryEvidence(ctx context.Context, filter observability.AuditFilter) (EvidenceResult, error) {
	if filter.Limit <= 0 {
		return EvidenceResult{}, errors.New("audit evidence queries require a positive limit")
	}
	if filter.Workspace == "" {
		return EvidenceResult{}, errors.New("audit evidence queries require a workspace: evidence is read per namespace")
	}
	namespace := filter.Workspace
	if namespace == ClusterWorkspace {
		namespace = s.ledgerNamespace
	}
	segments, whole, err := s.readSegments(ctx, namespace, filter)
	if err != nil {
		return EvidenceResult{}, err
	}
	result := EvidenceResult{Segments: len(segments)}
	if whole {
		result.Problems = VerifyChain(namespace, segments)
	} else {
		result.Problems = verifyRead(namespace, segments)
	}
	for index := range segments {
		for _, stored := range segments[index].Spec.Entries {
			entry, err := EntryFromSegment(stored)
			if err != nil {
				return EvidenceResult{}, err
			}
			matches, err := matchesFilter(entry, filter)
			if err != nil {
				return EvidenceResult{}, err
			}
			if matches {
				result.Entries = append(result.Entries, entry)
			}
		}
	}
	sortEntries(result.Entries, filter.Descending)
	if len(result.Entries) > filter.Limit {
		result.Entries = result.Entries[:filter.Limit]
	}
	s.attachCoverage(ctx, namespace, &result)
	return result, nil
}

// readSegments lists the segments a filter can match. It selects by the day label,
// widened by one day because the label names the day of a segment's first entry,
// and by the agent label. whole reports that nothing narrowed the read, so the
// chain's gaps can be judged as well as its links.
func (s *SegmentQueryStore) readSegments(ctx context.Context, namespace string, filter observability.AuditFilter) ([]k8s.AuditBatch, bool, error) {
	requirements := labels.NewSelector()
	whole := true
	if filter.AgentIdentity != "" {
		requirement, err := labels.NewRequirement(AgentLabel(filter.AgentIdentity), selection.Equals, []string{"true"})
		if err != nil {
			return nil, false, err
		}
		requirements = requirements.Add(*requirement)
		whole = false
	}
	if days := queryDays(filter); days != nil {
		requirement, err := labels.NewRequirement(k8s.AuditBatchDayLabel, selection.In, days)
		if err != nil {
			return nil, false, err
		}
		requirements = requirements.Add(*requirement)
		whole = false
	}
	segments := map[string]k8s.AuditBatch{}
	selectors := []labels.Selector{requirements}
	if !whole && queryDays(filter) != nil {
		// A segment that spans days names only its first day; list those too.
		span, err := labels.NewRequirement(SpanLabel, selection.Equals, []string{"true"})
		if err != nil {
			return nil, false, err
		}
		withAgent := labels.NewSelector()
		if filter.AgentIdentity != "" {
			agent, _ := labels.NewRequirement(AgentLabel(filter.AgentIdentity), selection.Equals, []string{"true"})
			withAgent = withAgent.Add(*agent)
		}
		selectors = append(selectors, withAgent.Add(*span))
	}
	for _, selector := range selectors {
		continueToken := ""
		for page := 0; ; page++ {
			if page >= maxSegmentPages {
				return nil, false, fmt.Errorf("%w (%d pages); narrow the filter", ErrQueryPageLimit, maxSegmentPages)
			}
			var list k8s.AuditBatchList
			options := []client.ListOption{client.InNamespace(namespace), client.MatchingLabelsSelector{Selector: selector}, client.Limit(segmentPageSize)}
			if continueToken != "" {
				options = append(options, client.Continue(continueToken))
			}
			if err := s.reader.List(ctx, &list, options...); err != nil {
				return nil, false, err
			}
			for index := range list.Items {
				segments[list.Items[index].Name] = list.Items[index]
			}
			continueToken = list.Continue
			if continueToken == "" {
				break
			}
		}
	}
	out := make([]k8s.AuditBatch, 0, len(segments))
	for _, segment := range segments {
		out = append(out, segment)
	}
	sort.Slice(out, func(left, right int) bool { return out[left].Spec.Sequence < out[right].Spec.Sequence })
	return out, whole, nil
}

// queryDays are the UTC days a filter can touch. The range is widened by one day
// at its start only, because a segment is labeled with the day of its first entry
// and holds nothing earlier.
func queryDays(filter observability.AuditFilter) []string {
	if filter.Since.IsZero() && filter.Until.IsZero() {
		return nil
	}
	since, until := filter.Since, filter.Until
	if since.IsZero() {
		since = until.AddDate(0, 0, -maxQueryDays)
	}
	if until.IsZero() {
		until = time.Now().UTC()
	}
	first := since.UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	// A segment's entries are never earlier than the first, so a segment labeled
	// after the last day of the range cannot hold anything in it: only the start of
	// the range needs widening, for a segment that began the day before.
	last := until.UTC().Truncate(24 * time.Hour)
	var days []string
	for day := first; !day.After(last) && len(days) <= maxQueryDays; day = day.AddDate(0, 0, 1) {
		days = append(days, DayLabelValue(day))
	}
	return days
}

// verifyRead checks every digest and the links between segments that follow each
// other. A read that skipped segments cannot tell a gap from a skip, so it does
// not report gaps; the projector reports those.
func verifyRead(namespace string, segments []k8s.AuditBatch) []ChainProblem {
	var problems []ChainProblem
	for index := range segments {
		problems = append(problems, VerifySegment(namespace, &segments[index])...)
		if index == 0 {
			continue
		}
		previous := &segments[index-1]
		if segments[index].Spec.Sequence == previous.Spec.Sequence+1 && segments[index].Spec.PreviousDigest != previous.Spec.Digest {
			problems = append(problems, ChainProblem{Sequence: segments[index].Spec.Sequence, Kind: ProblemChainLink,
				Detail: fmt.Sprintf("names %q, segment %d has digest %q", segments[index].Spec.PreviousDigest, previous.Spec.Sequence, previous.Spec.Digest)})
		}
	}
	return problems
}

func (s *SegmentQueryStore) attachCoverage(ctx context.Context, namespace string, result *EvidenceResult) {
	result.CompleteThrough, result.Lagging = s.coverage(ctx, namespace)
}

// Coverage reports how far the namespace's evidence is complete, from the
// Workspace status the projector keeps. It is best effort: a caller who may not
// read the Workspace, or a namespace with none, gets no coverage rather than an
// error, and the evidence itself is unaffected.
func (s *SegmentQueryStore) Coverage(ctx context.Context, workspace string) (*time.Time, bool) {
	namespace := workspace
	if namespace == ClusterWorkspace {
		namespace = s.ledgerNamespace
	}
	return s.coverage(ctx, namespace)
}

func (s *SegmentQueryStore) coverage(ctx context.Context, namespace string) (*time.Time, bool) {
	var workspaces k8s.WorkspaceList
	if err := s.reader.List(ctx, &workspaces, client.InNamespace(namespace), client.Limit(1)); err != nil || len(workspaces.Items) == 0 {
		return nil, false
	}
	status := workspaces.Items[0].Status.AuditEvidence
	if status == nil {
		return nil, false
	}
	var through *time.Time
	if status.CompleteThrough != nil {
		value := status.CompleteThrough.Time
		through = &value
	}
	return through, status.Lagging
}

func sortEntries(entries []observability.AuditEntry, descending bool) {
	sort.Slice(entries, func(left, right int) bool {
		if entries[left].Timestamp.Equal(entries[right].Timestamp) {
			if descending {
				return entries[left].ID > entries[right].ID
			}
			return entries[left].ID < entries[right].ID
		}
		if descending {
			return entries[left].Timestamp.After(entries[right].Timestamp)
		}
		return entries[left].Timestamp.Before(entries[right].Timestamp)
	})
}
