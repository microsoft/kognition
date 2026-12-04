// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package audit

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

// projectorMetrics expose how far the evidence is complete and the head of each
// chain. Operators export the head digest to a write-once store or a signed log,
// which is what turns the chain into tamper evidence (ADR-0033, decision 9).
type projectorMetrics struct {
	lag         *prometheus.GaugeVec
	pending     *prometheus.GaugeVec
	headSeq     *prometheus.GaugeVec
	headInfo    *prometheus.GaugeVec
	problems    *prometheus.GaugeVec
	unprojected *prometheus.GaugeVec
	created     *prometheus.CounterVec
	headDigests map[string]string
}

func newProjectorMetrics(registerer prometheus.Registerer) *projectorMetrics {
	metrics := &projectorMetrics{
		lag: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kognition_audit_projection_lag_seconds",
			Help: "Age of the oldest ledger batch not yet projected into an AuditBatch segment, per namespace."}, []string{"namespace"}),
		pending: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kognition_audit_projection_pending_batches",
			Help: "Ledger batches not yet projected, per namespace."}, []string{"namespace"}),
		headSeq: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kognition_audit_chain_head_sequence",
			Help: "Sequence of the newest AuditBatch segment, per namespace."}, []string{"namespace"}),
		headInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kognition_audit_chain_head_info",
			Help: "Digest of the newest AuditBatch segment, per namespace. The value is the sequence. Export it to anchor the chain outside the cluster."}, []string{"namespace", "digest"}),
		problems: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kognition_audit_chain_problems",
			Help: "Defects found in the AuditBatch chain (alteration, gap, broken link, missing newest segment), per namespace."}, []string{"namespace"}),
		unprojected: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kognition_audit_unprojected_batches",
			Help: "Ledger batches left out of the projection, by reason: content, malformed, too-large or unmanaged."}, []string{"reason"}),
		created: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kognition_audit_segments_created_total",
			Help: "AuditBatch segments created, by whether they were new or rebuilt after a deletion."}, []string{"kind"}),
		headDigests: map[string]string{},
	}
	if registerer != nil {
		for _, collector := range []prometheus.Collector{metrics.lag, metrics.pending, metrics.headSeq, metrics.headInfo, metrics.problems, metrics.unprojected, metrics.created} {
			// A second projector in one process shares the first one's collectors.
			if err := registerer.Register(collector); err != nil && !errors.As(err, &prometheus.AlreadyRegisteredError{}) {
				panic(err)
			}
		}
	}
	return metrics
}

func (m *projectorMetrics) observeReport(report ProjectionReport) {
	reasons := map[string]float64{ReasonContent: 0, ReasonMalformed: 0, ReasonTooLarge: 0, "unmanaged": 0}
	for _, item := range report.Unprojectable {
		reasons[item.Reason]++
	}
	for _, count := range report.Unmanaged {
		reasons["unmanaged"] += float64(count)
	}
	for reason, value := range reasons {
		m.unprojected.WithLabelValues(reason).Set(value)
	}
	for namespace, result := range report.Namespaces {
		m.lag.WithLabelValues(namespace).Set(result.Lag.Seconds())
		m.pending.WithLabelValues(namespace).Set(float64(result.PendingBatches))
		m.headSeq.WithLabelValues(namespace).Set(float64(result.HeadSequence))
		m.problems.WithLabelValues(namespace).Set(float64(len(result.Problems)))
		m.created.WithLabelValues("new").Add(float64(result.Created))
		m.created.WithLabelValues("rebuilt").Add(float64(result.Recreated))
		if previous, ok := m.headDigests[namespace]; ok && previous != result.HeadDigest {
			m.headInfo.DeleteLabelValues(namespace, previous)
		}
		if result.HeadDigest != "" {
			m.headInfo.WithLabelValues(namespace, result.HeadDigest).Set(float64(result.HeadSequence))
			m.headDigests[namespace] = result.HeadDigest
		}
	}
}
