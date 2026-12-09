// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Reasons a request is refused before it reaches an action.
const (
	refusedNotReady                 = "not_ready"
	refusedUnauthenticated          = "unauthenticated"
	refusedForbidden                = "forbidden"
	refusedAuthorizationUnavailable = "authorization_unavailable"
)

// Metrics are the action server's own metrics. They carry no caller identity.
type Metrics struct {
	registry *prometheus.Registry
	refused  *prometheus.CounterVec
}

// NewMetrics creates the metrics on a registry of their own.
func NewMetrics() *Metrics {
	registry := prometheus.NewRegistry()
	refused := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "kognition_action_api_requests_refused_total",
		Help: "Requests the action API refused before they reached an action, by reason.",
	}, []string{"reason"})
	registry.MustRegister(refused)
	for _, reason := range []string{refusedNotReady, refusedUnauthenticated, refusedForbidden, refusedAuthorizationUnavailable} {
		refused.WithLabelValues(reason).Add(0)
	}
	return &Metrics{registry: registry, refused: refused}
}

// refuse counts a refused request. It is safe on a nil Metrics.
func (m *Metrics) refuse(reason string) {
	if m != nil {
		m.refused.WithLabelValues(reason).Inc()
	}
}

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}
