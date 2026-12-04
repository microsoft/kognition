// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package audit

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/observability"
)

func ledgerBatch(name, workspace string, at time.Time, identities ...string) LedgerBatch {
	batch := LedgerBatch{Name: name}
	for index, identity := range identities {
		batch.Entries = append(batch.Entries, observability.AuditEntry{
			ID: name + "-" + string(rune('a'+index)), Timestamp: at.Add(time.Duration(index) * time.Millisecond),
			AgentIdentity: identity, Workspace: workspace, EventType: observability.AuditToolCall,
			SubjectKind: "Tool", SubjectRef: workspace + "/search", Verb: "invoke",
			Details: json.RawMessage(`{ "outcome": "allow",  "count": 12345678901234567890, "ratio": 1.0 }`),
		})
	}
	return batch
}

func buildChain(t *testing.T, namespace string, count int) []k8s.AuditBatch {
	t.Helper()
	base := time.Date(2026, 12, 3, 10, 0, 0, 123456789, time.UTC)
	var chain []k8s.AuditBatch
	previous := ""
	for sequence := int64(1); sequence <= int64(count); sequence++ {
		batch := ledgerBatch("ledger-"+string(rune('0'+sequence)), namespace, base.Add(time.Duration(sequence)*time.Minute), "alice", "bob")
		segment, err := BuildSegment(namespace, sequence, previous, []LedgerBatch{batch})
		if err != nil {
			t.Fatalf("BuildSegment(%d): %v", sequence, err)
		}
		chain = append(chain, *segment)
		previous = segment.Spec.Digest
	}
	return chain
}

func TestSegmentEntryRoundTripKeepsEntriesExact(t *testing.T) {
	original := ledgerBatch("ledger-1", "team-a", time.Date(2026, 12, 3, 10, 0, 0, 987654321, time.UTC), "alice").Entries[0]
	stored, err := SegmentEntry(original)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(stored.Details, " \n") && !strings.Contains(stored.Details, `"outcome":"allow"`) {
		t.Fatalf("details were not compacted: %q", stored.Details)
	}
	back, err := EntryFromSegment(stored)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Timestamp.Equal(original.Timestamp) {
		t.Fatalf("timestamp lost precision: %v != %v", back.Timestamp, original.Timestamp)
	}
	if string(back.Details) != `{"outcome":"allow","count":12345678901234567890,"ratio":1.0}` {
		t.Fatalf("details changed: %s", back.Details)
	}
	if back.ID != original.ID || back.AgentIdentity != "alice" || back.SubjectRef != original.SubjectRef {
		t.Fatalf("entry changed: %+v", back)
	}
}

func TestBuildSegmentIsDeterministicAndOrdersEntries(t *testing.T) {
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	late := ledgerBatch("ledger-late", "team-a", at.Add(time.Minute), "bob")
	early := ledgerBatch("ledger-early", "team-a", at, "alice")
	first, err := BuildSegment("team-a", 7, "sha256:"+strings.Repeat("a", 64), []LedgerBatch{early, late})
	if err != nil {
		t.Fatal(err)
	}
	second, err := BuildSegment("team-a", 7, "sha256:"+strings.Repeat("a", 64), []LedgerBatch{early, late})
	if err != nil {
		t.Fatal(err)
	}
	if first.Spec.Digest != second.Spec.Digest || first.Name != "kognition-audit-segment-000000000007" {
		t.Fatalf("segment is not reproducible: %s %s", first.Name, first.Spec.Digest)
	}
	if first.Spec.Entries[0].AgentIdentity != "alice" || first.Spec.Entries[1].AgentIdentity != "bob" {
		t.Fatalf("entries are not in timestamp order: %+v", first.Spec.Entries)
	}
	if first.Labels[k8s.AuditBatchDayLabel] != "2026-12-03" || first.Labels[AgentLabel("alice")] != "true" || first.Labels[AgentLabel("bob")] != "true" {
		t.Fatalf("labels do not select the segment: %v", first.Labels)
	}
	if _, spans := first.Labels[SpanLabel]; spans {
		t.Fatalf("a one-day segment is marked as spanning: %v", first.Labels)
	}
	if problems := VerifySegment("team-a", first); len(problems) != 0 {
		t.Fatalf("a freshly built segment does not verify: %v", problems)
	}
}

func TestSegmentDigestBindsNamespaceAndSequence(t *testing.T) {
	segment, err := BuildSegment("team-a", 3, "sha256:"+strings.Repeat("b", 64), []LedgerBatch{ledgerBatch("l", "team-a", time.Now(), "alice")})
	if err != nil {
		t.Fatal(err)
	}
	if problems := VerifySegment("team-b", segment); len(problems) == 0 {
		t.Fatal("a segment verified in another namespace")
	}
	moved := segment.DeepCopy()
	moved.Spec.Sequence = 4
	moved.Name = SegmentName(4)
	if problems := VerifySegment("team-a", moved); len(problems) == 0 {
		t.Fatal("a segment verified at another sequence")
	}
}

func TestBuildSegmentMarksSegmentsThatSpanDays(t *testing.T) {
	midnight := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	batch := ledgerBatch("ledger-span", "team-a", midnight.Add(-time.Millisecond), "alice", "bob", "carol")
	batch.Entries[2].Timestamp = midnight.Add(time.Second)
	segment, err := BuildSegment("team-a", 1, "", []LedgerBatch{batch})
	if err != nil {
		t.Fatal(err)
	}
	if segment.Labels[SpanLabel] != "true" || segment.Labels[k8s.AuditBatchDayLabel] != "2026-12-03" {
		t.Fatalf("a segment across midnight must carry the span marker and its first day: %v", segment.Labels)
	}
}

func TestVerifyChainAcceptsAnIntactChainAndOneThatStartsAfterRetention(t *testing.T) {
	chain := buildChain(t, "team-a", 4)
	if problems := VerifyChain("team-a", chain); len(problems) != 0 {
		t.Fatalf("intact chain reported %v", problems)
	}
	if problems := VerifyChain("team-a", chain[2:]); len(problems) != 0 {
		t.Fatalf("a chain trimmed by retention reported %v", problems)
	}
}

func TestVerifyChainDetectsEveryTamperingKind(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(chain []k8s.AuditBatch) []k8s.AuditBatch
		want   string
	}{
		{"altered entry", func(c []k8s.AuditBatch) []k8s.AuditBatch {
			c[1].Spec.Entries[0].Verb = "delete"
			return c
		}, ProblemAltered},
		{"removed entry", func(c []k8s.AuditBatch) []k8s.AuditBatch {
			c[1].Spec.Entries = c[1].Spec.Entries[1:]
			return c
		}, ProblemAltered},
		{"deleted middle segment", func(c []k8s.AuditBatch) []k8s.AuditBatch {
			return append(c[:1:1], c[2:]...)
		}, ProblemGap},
		{"previous digest rewritten", func(c []k8s.AuditBatch) []k8s.AuditBatch {
			c[2].Spec.PreviousDigest = "sha256:" + strings.Repeat("0", 64)
			return c
		}, ProblemChainLink},
		{"segment replaced by a consistent forgery", func(c []k8s.AuditBatch) []k8s.AuditBatch {
			forged := c[1].DeepCopy()
			forged.Spec.Entries[0].Verb = "delete"
			digest, _ := SegmentDigest("team-a", 2, forged.Spec.PreviousDigest, forged.Spec.Entries)
			forged.Spec.Digest = digest
			c[1] = *forged
			return c
		}, ProblemChainLink},
		{"wrong name", func(c []k8s.AuditBatch) []k8s.AuditBatch {
			c[0].Name = "kognition-audit-segment-000000000009"
			return c
		}, ProblemMalformed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			problems := VerifyChain("team-a", test.mutate(buildChain(t, "team-a", 4)))
			for _, problem := range problems {
				if problem.Kind == test.want {
					return
				}
			}
			t.Fatalf("expected a %q problem, got %v", test.want, problems)
		})
	}
}
