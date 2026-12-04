// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package audit

import (
	"context"
	"errors"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/observability"
)

func objectMeta(namespace, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: namespace, Name: name}
}

// writeGuard fails any write, so a test proves a reader never changes anything.
func writeGuard(t *testing.T, base client.WithWatch) client.Client {
	t.Helper()
	fail := func(op string) error {
		t.Errorf("a reader attempted a write: %s", op)
		return errors.New("writes are not allowed")
	}
	return interceptor.NewClient(base, interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return fail("create")
		},
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			return fail("update")
		},
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return fail("patch")
		},
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return fail("delete")
		},
		DeleteAllOf: func(context.Context, client.WithWatch, client.Object, ...client.DeleteAllOfOption) error {
			return fail("deleteAllOf")
		},
	})
}

func projectedFixture(t *testing.T) *projectorFixture {
	t.Helper()
	f := newProjectorFixture(t)
	for day := 0; day < 4; day++ {
		base := projectorStart.Add(time.Duration(day) * 24 * time.Hour)
		f.write("team-a", base, 2, okDetails)
		f.write("team-a", base.Add(time.Hour), 1, okDetails)
		f.write("team-b", base, 1, okDetails)
	}
	f.now = projectorStart.Add(6 * 24 * time.Hour)
	f.run()
	return f
}

func newReader(t *testing.T, f *projectorFixture) *SegmentQueryStore {
	t.Helper()
	reader, err := NewSegmentQueryStore(writeGuard(t, f.client.(client.WithWatch)), ledgerNamespace)
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

func TestSegmentQueryStoreReturnsTheLedgerEntriesOfOneNamespace(t *testing.T) {
	f := projectedFixture(t)
	reader := newReader(t, f)
	ledgerEntries, err := f.ledger.Query(context.Background(), observability.AuditFilter{Workspace: "team-a", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	got, err := reader.Query(context.Background(), observability.AuditFilter{Workspace: "team-a", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(ledgerEntries) || len(got) != 12 {
		t.Fatalf("auditor query returned %d entries, the ledger holds %d", len(got), len(ledgerEntries))
	}
	for index := range got {
		if got[index].ID != ledgerEntries[index].ID || !got[index].Timestamp.Equal(ledgerEntries[index].Timestamp) || string(got[index].Details) != string(ledgerEntries[index].Details) {
			t.Fatalf("entry %d differs: %+v vs %+v", index, got[index], ledgerEntries[index])
		}
		if got[index].Workspace != "team-a" {
			t.Fatalf("an entry of another namespace was returned: %+v", got[index])
		}
	}
}

func TestSegmentQueryStoreSelectsByDayAndWidensTheRangeByOneDay(t *testing.T) {
	f := projectedFixture(t)
	reader := newReader(t, f)
	day := projectorStart.Add(24 * time.Hour)
	result, err := reader.QueryEvidence(context.Background(), observability.AuditFilter{
		Workspace: "team-a", Since: day, Until: day.Add(12 * time.Hour), Limit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Entries) != 3 {
		t.Fatalf("entries = %d, want the 3 of that day", len(result.Entries))
	}
	if total := len(f.segments("team-a")); result.Segments >= total || result.Segments != 4 {
		t.Fatalf("the read listed %d of %d segments; selecting by day label should read the day and the one before it (4)", result.Segments, total)
	}
}

func TestSegmentQueryStoreSelectsByAgentLabel(t *testing.T) {
	f := projectedFixture(t)
	reader := newReader(t, f)
	got, err := reader.Query(context.Background(), observability.AuditFilter{Workspace: "team-a", AgentIdentity: "alice", Limit: 100})
	if err != nil || len(got) != 12 {
		t.Fatalf("alice entries = %d, err = %v", len(got), err)
	}
	none, err := reader.Query(context.Background(), observability.AuditFilter{Workspace: "team-a", AgentIdentity: "mallory", Limit: 100})
	if err != nil || len(none) != 0 {
		t.Fatalf("an agent with no entries returned %d, err = %v", len(none), err)
	}
}

func TestSegmentQueryStoreReadsClusterEntriesFromTheLedgerNamespace(t *testing.T) {
	f := newProjectorFixture(t)
	f.write("cluster", projectorStart, 2, okDetails)
	f.now = projectorStart.Add(time.Hour)
	f.run()
	got, err := newReader(t, f).Query(context.Background(), observability.AuditFilter{Workspace: "cluster", Limit: 10})
	if err != nil || len(got) != 2 {
		t.Fatalf("cluster entries = %d, err = %v", len(got), err)
	}
}

func TestSegmentQueryStoreRequiresANamespaceAndALimit(t *testing.T) {
	reader := newReader(t, newProjectorFixture(t))
	if _, err := reader.Query(context.Background(), observability.AuditFilter{Limit: 10}); err == nil {
		t.Fatal("a query with no workspace was accepted")
	}
	if _, err := reader.Query(context.Background(), observability.AuditFilter{Workspace: "team-a"}); err == nil {
		t.Fatal("a query with no limit was accepted")
	}
}

func TestSegmentQueryStoreFailsClosedOnAnAlteredSegment(t *testing.T) {
	f := projectedFixture(t)
	segment := f.segments("team-a")[0]
	segment.Spec.Entries[0].Verb = "delete"
	if err := f.client.Update(context.Background(), &segment); err != nil {
		t.Fatal(err)
	}
	reader := newReader(t, f)
	if _, err := reader.Query(context.Background(), observability.AuditFilter{Workspace: "team-a", Limit: 100}); !errors.Is(err, ErrEvidenceChainBroken) {
		t.Fatalf("an altered segment must fail the query, got %v", err)
	}
	result, err := reader.QueryEvidence(context.Background(), observability.AuditFilter{Workspace: "team-a", Limit: 100})
	if err != nil || len(result.Problems) == 0 || result.Problems[0].Kind != ProblemAltered {
		t.Fatalf("the break was not reported: %+v, err = %v", result.Problems, err)
	}
}

func TestSegmentQueryStoreDetectsAGapOnAFullRead(t *testing.T) {
	f := projectedFixture(t)
	victim := f.segments("team-a")[2]
	if err := f.client.Delete(context.Background(), &victim); err != nil {
		t.Fatal(err)
	}
	result, err := newReader(t, f).QueryEvidence(context.Background(), observability.AuditFilter{Workspace: "team-a", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, problem := range result.Problems {
		found = found || problem.Kind == ProblemGap
	}
	if !found {
		t.Fatalf("a deleted segment was not reported: %+v", result.Problems)
	}
}

func TestSegmentQueryStoreReportsHowCompleteTheEvidenceIs(t *testing.T) {
	f := newProjectorFixture(t)
	if err := f.client.Create(context.Background(), &k8s.Workspace{ObjectMeta: objectMeta("team-a", "team-a")}); err != nil {
		t.Fatal(err)
	}
	f.write("team-a", projectorStart, 1, okDetails)
	f.now = projectorStart.Add(time.Hour)
	f.run()
	result, err := newReader(t, f).QueryEvidence(context.Background(), observability.AuditFilter{Workspace: "team-a", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if result.CompleteThrough == nil || result.CompleteThrough.Before(projectorStart) || result.Lagging {
		t.Fatalf("coverage = %+v", result)
	}
}

func TestSegmentQueryStoreForbiddenIsReturnedAsForbidden(t *testing.T) {
	f := projectedFixture(t)
	denied := interceptor.NewClient(f.client.(client.WithWatch), interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return apierrors.NewForbidden(k8s.GroupVersion.WithResource("auditbatches").GroupResource(), "", errors.New("no auditor role"))
		},
	})
	reader, err := NewSegmentQueryStore(denied, ledgerNamespace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Query(context.Background(), observability.AuditFilter{Workspace: "team-a", Limit: 10}); !apierrors.IsForbidden(err) {
		t.Fatalf("a caller without the role must see Forbidden, got %v", err)
	}
}
