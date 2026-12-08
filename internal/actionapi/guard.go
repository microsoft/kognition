// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/authenticatorfactory"
	"k8s.io/apiserver/pkg/authentication/request/headerrequest"
	"k8s.io/apiserver/pkg/server/dynamiccertificates"
	"k8s.io/client-go/kubernetes"
)

const (
	defaultPollInterval = 10 * time.Second
	defaultReadTimeout  = 10 * time.Second
)

// ConfigMapSource reads the ConfigMap in which the platform publishes the aggregation layer's trust.
type ConfigMapSource interface {
	Get(ctx context.Context, namespace, name string) (*corev1.ConfigMap, error)
}

type clientConfigMaps struct{ client kubernetes.Interface }

// NewClientConfigMapSource reads ConfigMaps through a Kubernetes client.
func NewClientConfigMapSource(client kubernetes.Interface) ConfigMapSource {
	return clientConfigMaps{client: client}
}

func (c clientConfigMaps) Get(ctx context.Context, namespace, name string) (*corev1.ConfigMap, error) {
	return c.client.CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
}

// GuardOptions tunes a Guard.
type GuardOptions struct {
	// PollInterval is how often the ConfigMap is read. Zero means ten seconds.
	PollInterval time.Duration
	// ReadTimeout bounds each read of the ConfigMap, so a stalled connection to the API server
	// fails the guard closed instead of leaving the last trust in place. Zero means ten seconds.
	ReadTimeout time.Duration
	// Logger receives the guard's own messages. Nil logs nothing.
	Logger *zap.Logger
}

// guardState is one immutable answer: either a trust with the authenticator built for exactly
// that trust, or the reason there is none. A request is judged against a single state, loaded
// once, so it never sees the CA of one platform answer and the names of another.
type guardState struct {
	trust *Trust
	auth  authenticator.Request
	err   error
}

// Guard owns the server's trust in the aggregation layer. It reads the platform's ConfigMap
// itself and keeps only the latest answer, so the server fails closed the moment the ConfigMap
// is deleted, loses its request-header CA, or stops being readable. The library's dynamic
// request-header authenticator does not: it keeps the old CA and names in memory when the
// ConfigMap is deleted (kubernetes/kubernetes#140130). The library still does what it does
// well: it verifies the certificate chain and the name, and reads the forwarded headers.
type Guard struct {
	source      ConfigMapSource
	settings    Settings
	interval    time.Duration
	readTimeout time.Duration
	logger      *zap.Logger

	state         atomic.Pointer[guardState]
	authenticator authenticator.Request
	namedOnce     sync.Once
}

// NewGuard builds a guard. It is not ready until Refresh or Run has loaded a trusted platform.
func NewGuard(source ConfigMapSource, settings Settings, options GuardOptions) (*Guard, error) {
	if source == nil {
		return nil, errors.New("a guard needs a ConfigMap source")
	}
	if err := settings.Validate(); err != nil {
		return nil, err
	}
	if options.PollInterval < 0 || options.ReadTimeout < 0 {
		return nil, fmt.Errorf("the poll interval %s and the read timeout %s must not be negative", options.PollInterval, options.ReadTimeout)
	}
	if options.PollInterval == 0 {
		options.PollInterval = defaultPollInterval
	}
	if options.ReadTimeout == 0 {
		options.ReadTimeout = defaultReadTimeout
	}
	if options.Logger == nil {
		options.Logger = zap.NewNop()
	}
	guard := &Guard{source: source, settings: settings, interval: options.PollInterval, readTimeout: options.ReadTimeout, logger: options.Logger}
	guard.state.Store(&guardState{err: errors.New("the platform authentication ConfigMap is not loaded yet")})
	guard.authenticator = authenticator.RequestFunc(guard.authenticate)
	return guard, nil
}

// authenticate judges a request against one state. It reads identity headers only from a request
// whose client certificate chains to the request-header CA with an allowed name, and it removes
// every X-Remote-* header from a request it authenticates, so nothing later in the request's
// life can mistake a forwarded or forged header for an identity.
func (g *Guard) authenticate(req *http.Request) (*authenticator.Response, bool, error) {
	state := g.state.Load()
	if state.err != nil {
		return nil, false, state.err
	}
	if req.TLS != nil {
		if err := state.trust.RefuseClientCAChain(req.TLS.PeerCertificates); err != nil {
			return nil, false, err
		}
	}
	response, ok, err := state.auth.AuthenticateRequest(req)
	if err != nil || !ok {
		return response, ok, err
	}
	g.noteAggregatorName(req, state.trust)
	removeRemoteHeaders(req.Header)
	return response, true, nil
}

func removeRemoteHeaders(header http.Header) {
	for name := range header {
		if strings.HasPrefix(strings.ToLower(name), "x-remote-") {
			delete(header, name)
		}
	}
}

// newTrustAuthenticator builds the library's delegating authenticator for one trust, reduced to
// request-header authentication: no token review client, no client-certificate CA and no
// anonymous setting, so there is exactly one way in. With nothing configured the library returns
// an error and not an open server. Every provider is static, so the authenticator cannot drift
// from the trust it was built for.
func newTrustAuthenticator(trust *Trust) (authenticator.Request, error) {
	config := authenticatorfactory.DelegatingAuthenticatorConfig{RequestHeaderConfig: &authenticatorfactory.RequestHeaderConfig{
		CAContentProvider:   trustCA{trust},
		AllowedClientNames:  headerrequest.StaticStringSlice(trust.AllowedNames),
		UsernameHeaders:     headerrequest.StaticStringSlice(trust.UsernameHeaders),
		UIDHeaders:          headerrequest.StaticStringSlice(trust.UIDHeaders),
		GroupHeaders:        headerrequest.StaticStringSlice(trust.GroupHeaders),
		ExtraHeaderPrefixes: headerrequest.StaticStringSlice(trust.ExtraHeaderPrefixes),
	}}
	delegated, _, err := config.New()
	if err != nil {
		return nil, fmt.Errorf("build the request-header authenticator: %w", err)
	}
	return delegated, nil
}

// Authenticator returns the request authenticator. It authenticates only a request whose
// client certificate chains to the request-header CA with an allowed name, and it reads
// identity headers only from such a request.
func (g *Guard) Authenticator() authenticator.Request { return g.authenticator }

// Ready returns nil when the platform's trust is loaded and usable, and the reason when it is not.
func (g *Guard) Ready() error { return g.state.Load().err }

// Refresh reads the ConfigMap once and replaces the guard's state with what it finds. It
// returns the refusal when the platform may not be trusted, and the guard is then not ready.
// The read has a deadline, and a read that misses it is a failure like any other. A refresh
// that is cut short because ctx ended (the server is shutting down) says nothing about the
// platform and leaves the state as it was.
func (g *Guard) Refresh(ctx context.Context) error {
	readCtx, cancel := context.WithTimeout(ctx, g.readTimeout)
	defer cancel()
	cm, err := g.source.Get(readCtx, AuthenticationConfigMapNamespace, AuthenticationConfigMapName)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var trust *Trust
	var auth authenticator.Request
	switch {
	case err != nil:
		err = fmt.Errorf("read the %s/%s ConfigMap: %w", AuthenticationConfigMapNamespace, AuthenticationConfigMapName, err)
	default:
		if trust, err = EvaluateTrust(cm, g.settings); err == nil {
			auth, err = newTrustAuthenticator(trust)
		}
	}
	previous := g.state.Load()
	if err != nil {
		g.state.Store(&guardState{err: err})
		if previous.err == nil || previous.err.Error() != err.Error() {
			g.logger.Warn("the action API no longer trusts the platform's aggregation layer", zap.Error(err))
		}
		return err
	}
	g.state.Store(&guardState{trust: trust, auth: auth})
	switch {
	case previous.err != nil:
		g.logger.Info("the action API trusts the platform's aggregation layer", zap.String("requestHeaderCAFingerprint", trust.CAFingerprint))
	case previous.trust != nil && previous.trust.CAFingerprint != trust.CAFingerprint:
		g.logger.Info("the platform rotated the request-header CA", zap.String("requestHeaderCAFingerprint", trust.CAFingerprint))
	}
	return nil
}

// Run refreshes until ctx is cancelled.
func (g *Guard) Run(ctx context.Context) {
	ticker := time.NewTicker(g.interval)
	defer ticker.Stop()
	for {
		_ = g.Refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// WaitReady blocks until the guard is ready or ctx ends. When ctx ends it returns the reason
// the platform is not trusted, so the operator reads the cause and not only a timeout.
func (g *Guard) WaitReady(ctx context.Context) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := g.Ready()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the platform's aggregation layer was not trusted: %w", err)
		case <-ticker.C:
		}
	}
}

// noteAggregatorName logs, once, the certificate name of the first verified aggregator
// connection when any name is accepted, so the operator can pin it and turn that setting off.
// It logs the name of a certificate, never a value from an identity header.
func (g *Guard) noteAggregatorName(req *http.Request, trust *Trust) {
	if trust == nil || !trust.AcceptAnyName || req.TLS == nil || len(req.TLS.PeerCertificates) == 0 {
		return
	}
	g.namedOnce.Do(func() {
		name := req.TLS.PeerCertificates[0].Subject.CommonName
		g.logger.Warn("accepting an aggregator certificate by any name; pin its name in aggregatorCommonNames and turn acceptAnyAggregatorName off",
			zap.String("aggregatorCommonName", name))
	})
}

// trustCA gives the library the request-header CA of one trust.
type trustCA struct{ trust *Trust }

var _ dynamiccertificates.CAContentProvider = trustCA{}

func (trustCA) Name() string { return "action-api-request-header-ca" }

func (c trustCA) CurrentCABundleContent() []byte { return c.trust.CABundle }

// VerifyOptions accepts only a client certificate that chains to the trust's CA.
func (c trustCA) VerifyOptions() (x509.VerifyOptions, bool) {
	return x509.VerifyOptions{Roots: c.trust.Roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, true
}

func (trustCA) AddListener(dynamiccertificates.Listener) {}
