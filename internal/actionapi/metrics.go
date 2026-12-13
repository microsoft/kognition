// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"net/http"
	"sync"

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
	trust    sync.Once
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

// observePlatformTrust reports whether the guard currently trusts the aggregation layer, read at
// every scrape: 1 while it does, 0 while it does not. A replica that does not is not ready, so the
// aggregator stops routing to it and no request counts the refusal; this is the only signal that the
// condition persists. It registers once, whatever the number of listeners built on the same metrics.
func (m *Metrics) observePlatformTrust(guard *Guard) {
	if m == nil || guard == nil {
		return
	}
	m.trust.Do(func() {
		m.registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "kognition_action_api_platform_trusted",
			Help: "1 while the server trusts the kube-apiserver's aggregation layer, 0 while it does not (and so is not ready).",
		}, func() float64 {
			if guard.Ready() != nil {
				return 0
			}
			return 1
		}))
	})
}

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}
