// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

package accesscontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	k8saudit "github.com/kognition-ai/kognition/internal/k8s/audit"
	"github.com/kognition-ai/kognition/internal/observability"

	"go.uber.org/zap"
)

func envInt(name string, fallback int) int {
	if value, err := strconv.Atoi(os.Getenv(name)); err == nil && value > 0 {
		return value
	}
	return fallback
}

// TestAuditProjectionLoad measures what ADR-0033 asks to be measured before the
// projection is enabled by default: objects, stored size, projection time and the
// cost of a range read, against a real kube-apiserver. It is skipped unless
// KOGNITION_AUDIT_LOAD is set, because it writes tens of thousands of objects.
//
//	$env:KOGNITION_AUDIT_LOAD = "1"; $env:KOGNITION_AUDIT_LOAD_EVENTS = "20000"
//	go test -tags integration -run TestAuditProjectionLoad -v ./internal/k8s/accesscontrol
func TestAuditProjectionLoad(t *testing.T) {
	if os.Getenv("KOGNITION_AUDIT_LOAD") == "" {
		t.Skip("set KOGNITION_AUDIT_LOAD=1 to run the projection load test")
	}
	events, days := envInt("KOGNITION_AUDIT_LOAD_EVENTS", 20000), envInt("KOGNITION_AUDIT_LOAD_DAYS", 3)
	ctx := context.Background()
	admin := clientFor(t, h.admin)
	const namespace = "load-a"
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}); err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "load-ledger"}}); err != nil {
		t.Fatal(err)
	}
	ledger, err := k8saudit.NewConfigMapStore(admin, "load-ledger")
	if err != nil {
		t.Fatal(err)
	}

	// One ledger object per event, as the writers record today (ADR-0033, constraint 4).
	start := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour).Truncate(time.Hour)
	span := time.Duration(days) * 24 * time.Hour
	began := time.Now()
	var wait sync.WaitGroup
	jobs := make(chan int)
	var failure error
	var failureOnce sync.Once
	for worker := 0; worker < 16; worker++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for index := range jobs {
				entry := observability.AuditEntry{
					ID: fmt.Sprintf("load-%d", index), Timestamp: start.Add(time.Duration(int64(span) / int64(events) * int64(index))),
					AgentIdentity: fmt.Sprintf("agent-%d", index%20), Workspace: namespace, EventType: observability.AuditToolCall,
					SubjectKind: "Tool", SubjectRef: namespace + "/search", Verb: "invoke",
					Details: json.RawMessage(`{"schemaVersion":1,"plane":"tool","outcome":"allowed","reasonCode":"authorized","request":{"operation":"invoke","targetRef":{"kind":"Tool","name":"search"}},"authorization":{"identity":"allowed","role":"allowed","grant":"allowed","policy":"allowed"},"execution":{"status":"completed"}}`),
				}
				if err := ledger.Append(ctx, entry); err != nil {
					failureOnce.Do(func() { failure = err })
				}
			}
		}()
	}
	for index := 0; index < events; index++ {
		jobs <- index
	}
	close(jobs)
	wait.Wait()
	if failure != nil {
		t.Fatal(failure)
	}
	t.Logf("ledger: wrote %d one-entry ConfigMaps in %s", events, time.Since(began).Round(time.Second))

	var configMaps corev1.ConfigMapList
	if err := admin.List(ctx, &configMaps, client.InNamespace("load-ledger")); err != nil {
		t.Fatal(err)
	}
	ledgerBytes := 0
	for index := range configMaps.Items {
		encoded, _ := json.Marshal(&configMaps.Items[index])
		ledgerBytes += len(encoded)
	}

	projector, err := k8saudit.NewProjector(k8saudit.ProjectorConfig{
		Client: admin, Reader: admin, LedgerNamespace: "load-ledger", ManagedNamespaces: []string{namespace},
		Window: 5 * time.Minute, MaxSegmentsPerRun: 100000, VerifyInterval: time.Hour, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}
	began = time.Now()
	passes := 0
	for {
		report, err := projector.Run(ctx)
		if err != nil {
			t.Fatal(err)
		}
		passes++
		if report.Namespaces[namespace].PendingBatches == 0 || passes > 20 {
			break
		}
	}
	projectDuration := time.Since(began)

	var segments k8s.AuditBatchList
	if err := admin.List(ctx, &segments, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	segmentBytes, maxSegment, entriesHeld := 0, 0, 0
	for index := range segments.Items {
		encoded, _ := json.Marshal(&segments.Items[index])
		segmentBytes += len(encoded)
		if len(encoded) > maxSegment {
			maxSegment = len(encoded)
		}
		entriesHeld += len(segments.Items[index].Spec.Entries)
	}
	t.Logf("projection: %d passes, %s to project the whole ledger (a backfill, not steady state)", passes, projectDuration.Round(time.Millisecond))
	t.Logf("objects: %d ledger ConfigMaps -> %d AuditBatch segments (%.1f%% of the ledger count); %d entries projected",
		len(configMaps.Items), len(segments.Items), 100*float64(len(segments.Items))/float64(len(configMaps.Items)), entriesHeld)
	t.Logf("stored size (JSON): ledger %.1f MiB, segments %.1f MiB (largest %.0f KiB)", float64(ledgerBytes)/(1<<20), float64(segmentBytes)/(1<<20), float64(maxSegment)/1024)

	// Where does a selector read spend its time? Raw page walks, no verification.
	listTimes := func(name string, selector map[string]string) {
		began := time.Now()
		pages, items, continueToken := 0, 0, ""
		for {
			var list k8s.AuditBatchList
			options := []client.ListOption{client.InNamespace(namespace), client.Limit(20)}
			if selector != nil {
				options = append(options, client.MatchingLabels(selector))
			}
			if continueToken != "" {
				options = append(options, client.Continue(continueToken))
			}
			if err := admin.List(ctx, &list, options...); err != nil {
				t.Fatal(err)
			}
			pages++
			items += len(list.Items)
			if continueToken = list.Continue; continueToken == "" {
				break
			}
		}
		t.Logf("raw list %-22s %4d items in %3d pages: %s", name, items, pages, time.Since(began).Round(time.Millisecond))
	}
	listTimes("no selector", nil)
	listTimes("agent label", map[string]string{k8saudit.AgentLabel("agent-3"): "true"})
	listTimes("day label", map[string]string{k8s.AuditBatchDayLabel: k8saudit.DayLabelValue(start.Add(24 * time.Hour))})

	// Steady state: one more window of events, then one pass.
	reader, err := k8saudit.NewSegmentQueryStore(admin, "load-ledger")
	if err != nil {
		t.Fatal(err)
	}
	day := start.Add(24 * time.Hour)
	began = time.Now()
	result, err := reader.QueryEvidence(ctx, observability.AuditFilter{Workspace: namespace, Since: day, Until: day.Add(23 * time.Hour), Limit: 100000})
	if err != nil || len(result.Problems) != 0 {
		t.Fatalf("day read: %v %v", err, result.Problems)
	}
	t.Logf("range read, one day (%d entries from %d segments, verified): %s", len(result.Entries), result.Segments, time.Since(began).Round(time.Millisecond))
	began = time.Now()
	agent, err := reader.QueryEvidence(ctx, observability.AuditFilter{Workspace: namespace, AgentIdentity: "agent-3", Limit: 100000})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("range read, one agent over %d days (%d entries from %d segments, verified): %s", days, len(agent.Entries), agent.Segments, time.Since(began).Round(time.Millisecond))
	began = time.Now()
	whole, err := reader.QueryEvidence(ctx, observability.AuditFilter{Workspace: namespace, Limit: 100000})
	if err != nil || len(whole.Problems) != 0 {
		t.Fatalf("full read: %v %v", err, whole.Problems)
	}
	t.Logf("full read, whole chain (%d entries from %d segments, chain verified): %s", len(whole.Entries), whole.Segments, time.Since(began).Round(time.Millisecond))

	began = time.Now()
	if _, err := projector.Run(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("idle pass over the fully projected ledger (metadata list, no payload reads): %s", time.Since(began).Round(time.Millisecond))
}
