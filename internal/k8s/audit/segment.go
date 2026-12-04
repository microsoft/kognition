// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package audit

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/observability"
)

const (
	// segmentHeader starts every digest, so the digest binds the format version.
	segmentHeader = "kognition-audit-segment-v1"
	digestPrefix  = "sha256:"
	// ClusterWorkspace is the workspace value of entries recorded without a
	// namespace. They project into the controller namespace.
	ClusterWorkspace = "cluster"
	dayLayout        = "2006-01-02"
	// SpanLabel marks a segment whose entries cover more than one UTC day. Readers
	// that select by day also list these, because their day label names only the
	// first day.
	SpanLabel = "kognition.dev/audit-span"
)

// LedgerBatch is one ledger ConfigMap and the entries it holds.
type LedgerBatch struct {
	Name    string
	Entries []observability.AuditEntry
}

// SegmentName is the name of the segment with the given sequence. Naming a segment
// by its sequence makes creating it a compare-and-swap: a second projector gets
// AlreadyExists instead of forking the chain.
func SegmentName(sequence int64) string {
	return fmt.Sprintf("kognition-audit-segment-%012d", sequence)
}

// SegmentEntry converts a ledger entry into its stored form. Details is compacted
// JSON text, so the entry reads back exactly as written.
func SegmentEntry(entry observability.AuditEntry) (k8s.AuditBatchEntry, error) {
	details := ""
	if len(entry.Details) > 0 {
		var compact bytes.Buffer
		if err := json.Compact(&compact, entry.Details); err != nil {
			return k8s.AuditBatchEntry{}, fmt.Errorf("audit entry %q details are not JSON: %w", entry.ID, err)
		}
		details = compact.String()
	}
	return k8s.AuditBatchEntry{
		ID: entry.ID, Timestamp: entry.Timestamp.UTC().Format(time.RFC3339Nano),
		AgentIdentity: entry.AgentIdentity, Workspace: entry.Workspace,
		Solution: entry.Solution, SolutionRevision: entry.SolutionRev, SessionID: entry.SessionID,
		EventType: string(entry.EventType), SubjectKind: entry.SubjectKind, SubjectRef: entry.SubjectRef,
		Verb: entry.Verb, Details: details, TraceID: entry.TraceID, SpanID: entry.SpanID,
	}, nil
}

// EntryFromSegment converts a stored entry back to the ledger form.
func EntryFromSegment(entry k8s.AuditBatchEntry) (observability.AuditEntry, error) {
	timestamp, err := time.Parse(time.RFC3339Nano, entry.Timestamp)
	if err != nil {
		return observability.AuditEntry{}, fmt.Errorf("audit entry %q has an invalid timestamp: %w", entry.ID, err)
	}
	out := observability.AuditEntry{
		ID: entry.ID, Timestamp: timestamp.UTC(), AgentIdentity: entry.AgentIdentity, Workspace: entry.Workspace,
		Solution: entry.Solution, SolutionRev: entry.SolutionRevision, SessionID: entry.SessionID,
		EventType: observability.AuditEventType(entry.EventType), SubjectKind: entry.SubjectKind, SubjectRef: entry.SubjectRef,
		Verb: entry.Verb, TraceID: entry.TraceID, SpanID: entry.SpanID,
	}
	if entry.Details != "" {
		out.Details = json.RawMessage(entry.Details)
	}
	return out, nil
}

// SegmentDigest is the digest of a segment: SHA-256 over a header line naming the
// format, the namespace, the sequence and the previous digest, then each entry as
// compact JSON (struct field order) followed by a newline. Binding the namespace
// and sequence stops a segment being moved to another chain or position.
func SegmentDigest(namespace string, sequence int64, previousDigest string, entries []k8s.AuditBatchEntry) (string, error) {
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "%s\n%s\n%d\n%s\n", segmentHeader, namespace, sequence, previousDigest)
	for index := range entries {
		encoded, err := json.Marshal(entries[index])
		if err != nil {
			return "", fmt.Errorf("encode audit entry %q: %w", entries[index].ID, err)
		}
		_, _ = hash.Write(encoded)
		_, _ = hash.Write([]byte{'\n'})
	}
	return fmt.Sprintf("%s%x", digestPrefix, hash.Sum(nil)), nil
}

// BuildSegment seals the given ledger batches as segment number sequence of
// namespace's chain. The result depends only on its inputs, so a missing segment
// can be rebuilt byte for byte from the same ledger batches.
func BuildSegment(namespace string, sequence int64, previousDigest string, batches []LedgerBatch) (*k8s.AuditBatch, error) {
	if len(batches) == 0 {
		return nil, errors.New("a segment needs at least one ledger batch")
	}
	var entries []k8s.AuditBatchEntry
	var sources []k8s.AuditBatchSource
	for _, batch := range batches {
		sources = append(sources, k8s.AuditBatchSource{Name: batch.Name, Entries: int32(len(batch.Entries))})
		for _, entry := range batch.Entries {
			converted, err := SegmentEntry(entry)
			if err != nil {
				return nil, err
			}
			entries = append(entries, converted)
		}
	}
	if len(entries) == 0 {
		return nil, errors.New("a segment needs at least one entry")
	}
	sortSegmentEntries(entries)
	from, err := time.Parse(time.RFC3339Nano, entries[0].Timestamp)
	if err != nil {
		return nil, fmt.Errorf("audit entry %q has an invalid timestamp: %w", entries[0].ID, err)
	}
	to, err := time.Parse(time.RFC3339Nano, entries[len(entries)-1].Timestamp)
	if err != nil {
		return nil, fmt.Errorf("audit entry %q has an invalid timestamp: %w", entries[len(entries)-1].ID, err)
	}
	digest, err := SegmentDigest(namespace, sequence, previousDigest, entries)
	if err != nil {
		return nil, err
	}
	segment := &k8s.AuditBatch{
		TypeMeta:   metav1.TypeMeta{APIVersion: k8s.GroupVersion.String(), Kind: "AuditBatch"},
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: SegmentName(sequence), Labels: segmentLabels(entries)},
		Spec: k8s.AuditBatchSpec{
			Sequence: sequence, PreviousDigest: previousDigest, Digest: digest,
			From: metav1.NewTime(from.UTC().Truncate(time.Second)), To: metav1.NewTime(to.UTC().Truncate(time.Second)),
			Sources: sources, Entries: entries,
		},
	}
	return segment, nil
}

func sortSegmentEntries(entries []k8s.AuditBatchEntry) {
	sort.SliceStable(entries, func(left, right int) bool {
		leftTime, _ := time.Parse(time.RFC3339Nano, entries[left].Timestamp)
		rightTime, _ := time.Parse(time.RFC3339Nano, entries[right].Timestamp)
		if !leftTime.Equal(rightTime) {
			return leftTime.Before(rightTime)
		}
		return entries[left].ID < entries[right].ID
	})
}

// segmentLabels select a segment server-side: the UTC day of its first entry, one
// label per agent identity it mentions (the same labels the ledger uses), and a
// marker when it spans more than one day.
func segmentLabels(entries []k8s.AuditBatchEntry) map[string]string {
	labels := map[string]string{}
	days := map[string]bool{}
	for _, entry := range entries {
		if timestamp, err := time.Parse(time.RFC3339Nano, entry.Timestamp); err == nil {
			days[timestamp.UTC().Format(dayLayout)] = true
		}
		if entry.AgentIdentity != "" {
			labels[agentIdentityLabel(entry.AgentIdentity)] = "true"
		}
	}
	if first, err := time.Parse(time.RFC3339Nano, entries[0].Timestamp); err == nil {
		labels[k8s.AuditBatchDayLabel] = first.UTC().Format(dayLayout)
	}
	if len(days) > 1 {
		labels[SpanLabel] = "true"
	}
	return labels
}

// DayLabelValue is the value of the day label for a UTC day.
func DayLabelValue(day time.Time) string { return day.UTC().Format(dayLayout) }

// AgentLabel is the label a segment carries for an agent identity.
func AgentLabel(identity string) string { return agentIdentityLabel(identity) }

// ChainProblem is one defect found while verifying a segment or a chain.
type ChainProblem struct {
	Sequence int64
	Kind     string
	Detail   string
}

func (p ChainProblem) String() string {
	return fmt.Sprintf("segment %d: %s: %s", p.Sequence, p.Kind, p.Detail)
}

// Problem kinds.
const (
	ProblemAltered   = "altered"
	ProblemGap       = "sequence-gap"
	ProblemChainLink = "previous-digest-mismatch"
	ProblemMalformed = "malformed"
	// ProblemMissingTail is a newest segment the projector sealed and that is gone.
	ProblemMissingTail = "missing-newest-segment"
)

// VerifyOptions choose how much of a segment is checked.
type VerifyOptions struct {
	// SkipEntries checks the links and names only. A cache that strips entries to
	// save memory cannot be checked against the digest.
	SkipEntries bool
}

// VerifySegment recomputes everything derivable from the segment itself.
func VerifySegment(namespace string, segment *k8s.AuditBatch) []ChainProblem {
	return verifySegment(namespace, segment, VerifyOptions{})
}

func verifySegment(namespace string, segment *k8s.AuditBatch, options VerifyOptions) []ChainProblem {
	spec := segment.Spec
	var problems []ChainProblem
	add := func(kind, format string, args ...any) {
		problems = append(problems, ChainProblem{Sequence: spec.Sequence, Kind: kind, Detail: fmt.Sprintf(format, args...)})
	}
	if segment.Name != SegmentName(spec.Sequence) {
		add(ProblemMalformed, "named %q, expected %q", segment.Name, SegmentName(spec.Sequence))
	}
	if options.SkipEntries {
		return problems
	}
	if len(spec.Entries) == 0 {
		add(ProblemMalformed, "no entries")
		return problems
	}
	total := 0
	for _, source := range spec.Sources {
		total += int(source.Entries)
	}
	if total != len(spec.Entries) {
		add(ProblemMalformed, "sources list %d entries, the segment holds %d", total, len(spec.Entries))
	}
	digest, err := SegmentDigest(namespace, spec.Sequence, spec.PreviousDigest, spec.Entries)
	if err != nil {
		add(ProblemMalformed, "%v", err)
		return problems
	}
	if digest != spec.Digest {
		add(ProblemAltered, "digest is %s, the entries hash to %s", spec.Digest, digest)
	}
	return problems
}

// ChainVerifier checks segments one at a time, in sequence order, so a reader or the
// projector can verify a long chain while it pages through it.
type ChainVerifier struct {
	namespace string
	options   VerifyOptions
	previous  *segmentSummary
	problems  []ChainProblem
}

type segmentSummary struct {
	sequence int64
	digest   string
}

// NewChainVerifier starts verifying the chain of one namespace, entries included.
func NewChainVerifier(namespace string) *ChainVerifier { return &ChainVerifier{namespace: namespace} }

// NewLinkVerifier checks only names and the links between segments, for segments
// whose entries were stripped from a cache.
func NewLinkVerifier(namespace string) *ChainVerifier {
	return &ChainVerifier{namespace: namespace, options: VerifyOptions{SkipEntries: true}}
}

// Add verifies segment and its link to the one added before it. Segments must be
// added in ascending sequence order.
func (v *ChainVerifier) Add(segment *k8s.AuditBatch) {
	v.problems = append(v.problems, verifySegment(v.namespace, segment, v.options)...)
	sequence := segment.Spec.Sequence
	if v.previous == nil {
		if sequence == 1 && segment.Spec.PreviousDigest != "" {
			v.problems = append(v.problems, ChainProblem{Sequence: 1, Kind: ProblemChainLink, Detail: "the first segment names a previous digest"})
		}
	} else {
		switch {
		case sequence == v.previous.sequence:
			v.problems = append(v.problems, ChainProblem{Sequence: sequence, Kind: ProblemMalformed, Detail: "sequence appears twice"})
		case sequence != v.previous.sequence+1:
			v.problems = append(v.problems, ChainProblem{Sequence: sequence, Kind: ProblemGap, Detail: fmt.Sprintf("follows segment %d", v.previous.sequence)})
		case segment.Spec.PreviousDigest != v.previous.digest:
			v.problems = append(v.problems, ChainProblem{Sequence: sequence, Kind: ProblemChainLink, Detail: fmt.Sprintf("names %q, segment %d has digest %q", segment.Spec.PreviousDigest, v.previous.sequence, v.previous.digest)})
		}
	}
	v.previous = &segmentSummary{sequence: sequence, digest: segment.Spec.Digest}
}

// Problems returns everything found so far.
func (v *ChainVerifier) Problems() []ChainProblem { return v.problems }

// VerifyChain verifies each segment of one namespace and the links between them.
// A chain may start above sequence 1, because retention deletes the oldest
// segments; the first segment found is then the start, and only later links are
// checked.
func VerifyChain(namespace string, segments []k8s.AuditBatch) []ChainProblem {
	ordered := append([]k8s.AuditBatch(nil), segments...)
	sort.Slice(ordered, func(left, right int) bool { return ordered[left].Spec.Sequence < ordered[right].Spec.Sequence })
	verifier := NewChainVerifier(namespace)
	for index := range ordered {
		verifier.Add(&ordered[index])
	}
	return verifier.Problems()
}

// FormatProblems joins problems for a log line or an error.
func FormatProblems(problems []ChainProblem) string {
	parts := make([]string, len(problems))
	for index, problem := range problems {
		parts[index] = problem.String()
	}
	return strings.Join(parts, "; ")
}
