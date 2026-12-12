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
	actions  *prometheus.CounterVec
}

// NewMetrics creates the metrics on a registry of their own.
func NewMetrics() *Metrics {
	registry := prometheus.NewRegistry()
	refused := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "kognition_action_api_requests_refused_total",
		Help: "Requests the action API refused before they reached an action, by reason.",
	}, []string{"reason"})
	registry.MustRegister(refused)
	actions := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "kognition_action_api_actions_total",
		Help: "Action requests that reached a handler, by resource, verb and result (ok, or the kind of refusal).",
	}, []string{"resource", "verb", "result"})
	registry.MustRegister(actions)
	for _, reason := range []string{refusedNotReady, refusedUnauthenticated, refusedForbidden, refusedAuthorizationUnavailable} {
		refused.WithLabelValues(reason).Add(0)
	}
	return &Metrics{registry: registry, refused: refused, actions: actions}
}

// action counts an action request by its result. It is safe on a nil Metrics.
func (m *Metrics) action(resource, verb, result string) {
	if m != nil {
		m.actions.WithLabelValues(resource, verb, result).Inc()
	}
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
