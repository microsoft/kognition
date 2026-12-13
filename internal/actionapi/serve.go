// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"go.uber.org/zap"
	"k8s.io/apiserver/pkg/authorization/authorizer"
)

const (
	defaultReadyTimeout = 2 * time.Minute
	shutdownGrace       = 15 * time.Second
)

// NewProbeHandler returns the handler for the probe and metrics listener. It serves nothing
// else: with every other way in disabled, a kubelet probe or a scrape cannot authenticate to
// the main listener, so this second, cluster-internal listener exists for them. /livez does
// not depend on the platform, so a refused platform never makes the kubelet restart the pod
// in a loop; /readyz does, and says why.
func NewProbeHandler(guard *Guard, metrics *Metrics) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if err := guard.Ready(); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("not ready: " + err.Error()))
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	if metrics != nil {
		metrics.observePlatformTrust(guard)
		mux.Handle("GET /metrics", metrics.Handler())
	}
	return mux
}

// newProbeServer builds the probe server. It has no authentication, so it bounds what a host with
// a network path can hold open: headers, a request, and an idle connection.
func newProbeServer(guard *Guard, metrics *Metrics) *http.Server {
	return &http.Server{
		Handler:           NewProbeHandler(guard, metrics),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
}

// ServeConfig configures Serve.
type ServeConfig struct {
	// ListenSecure binds the main listener. Serve calls it only once the platform is trusted, so
	// until then the main port is closed and a connection to it is refused.
	ListenSecure func() (net.Listener, error)
	// ProbeListener serves the probes and metrics. It is bound at once, so the kubelet can see the
	// pod while it waits for the platform. Serve closes it.
	ProbeListener net.Listener
	// Certificate is called for every TLS handshake, so a renewed serving certificate is used
	// without a restart.
	Certificate func(*tls.ClientHelloInfo) (*tls.Certificate, error)
	Guard       *Guard
	// Authorizer decides whether the authenticated caller may do what they asked. It is required.
	Authorizer authorizer.Authorizer
	Logger     *zap.Logger
	Metrics    *Metrics
	// Resources handles authenticated requests for the action resources; see ServerOptions.
	Resources http.Handler
	// ReadyTimeout is how long to wait for the platform's trust before refusing to start.
	// Zero means two minutes.
	ReadyTimeout time.Duration
	// ShutdownGrace is how long in-flight requests may take to finish after the shutdown signal
	// before their connections are closed. Zero means fifteen seconds.
	ShutdownGrace time.Duration
}

// Serve runs the guard, the probe listener and the main listener until ctx is cancelled.
// The probe listener comes first, so the kubelet sees the pod while it waits. The main
// listener is bound only once the platform is trusted, and Serve returns an error, which says
// why, if that does not happen within ReadyTimeout: a server that carried on would have
// nothing to authenticate against. After that the handler refuses requests whenever the
// trust is lost.
//
// The guard keeps polling until the main server has drained, so a request still in flight during
// shutdown is judged on a current trust, and a poll cut short by the shutdown cannot refuse it.
func Serve(ctx context.Context, cfg ServeConfig) error {
	if cfg.ListenSecure == nil || cfg.ProbeListener == nil || cfg.Guard == nil || cfg.Authorizer == nil || cfg.Certificate == nil {
		if cfg.ProbeListener != nil {
			_ = cfg.ProbeListener.Close() // Serve owns the probe listener from the moment it is handed over
		}
		return errors.New("a server needs a main listener, a probe listener, a guard and a certificate source")
	}
	defer func() { _ = cfg.ProbeListener.Close() }()
	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	timeout := cfg.ReadyTimeout
	if timeout == 0 {
		timeout = defaultReadyTimeout
	}
	grace := cfg.ShutdownGrace
	if grace == 0 {
		grace = shutdownGrace
	}

	// Registered first, so it runs last: after both servers have shut down. Serve waits for the
	// guard to stop, so nothing it started outlives it.
	guardCtx, stopGuard := context.WithCancel(context.WithoutCancel(ctx))
	guardDone := make(chan struct{})
	go func() {
		cfg.Guard.Run(guardCtx)
		close(guardDone)
	}()
	defer func() {
		stopGuard()
		<-guardDone
	}()

	probe := newProbeServer(cfg.Guard, cfg.Metrics)
	probeDone := serveAsync(func() error { return probe.Serve(cfg.ProbeListener) })
	defer shutdown(probe, grace)

	waitCtx, waitCancel := context.WithTimeout(ctx, timeout)
	defer waitCancel()
	if err := cfg.Guard.WaitReady(waitCtx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("refusing to start: %w", err)
	}

	listener, err := cfg.ListenSecure()
	if err != nil {
		return fmt.Errorf("listen for the action API: %w", err)
	}
	secure := &http.Server{
		Handler: NewHandler(ServerOptions{Guard: cfg.Guard, Authorizer: cfg.Authorizer, Logger: logger, Metrics: cfg.Metrics, Resources: cfg.Resources}),
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			// The certificate is requested and not verified here: the authenticator verifies it against
			// the request-header CA the guard currently trusts, so a rotated CA needs no new listener.
			ClientAuth:     tls.RequestClientCert,
			GetCertificate: cfg.Certificate,
		},
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
	secureDone := serveAsync(func() error { return secure.ServeTLS(listener, "", "") })
	defer shutdown(secure, grace)
	logger.Info("the action API is serving", zap.String("address", listener.Addr().String()))

	select {
	case <-ctx.Done():
		return nil
	case err := <-secureDone:
		return fmt.Errorf("the main listener stopped: %w", err)
	case err := <-probeDone:
		return fmt.Errorf("the probe listener stopped: %w", err)
	}
}

// serveAsync runs serve and reports its error unless it is a normal shutdown.
func serveAsync(serve func() error) <-chan error {
	done := make(chan error, 1)
	go func() {
		if err := serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			done <- err
		}
	}()
	return done
}

// shutdown drains the server for up to grace. A request that outlasts it (a slow client can hold
// one for the whole read timeout) makes Shutdown return an error and leaves the connection open, so
// the server is then closed, which ends the connections and cancels their requests. Nothing is
// left running behind a Serve that has returned.
func shutdown(server *http.Server, grace time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		_ = server.Close()
	}
}
