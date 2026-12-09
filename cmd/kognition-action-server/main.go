// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Command kognition-action-server serves the aggregated action API (ADR-0035) in the
// actions.kognition.dev group. It authenticates only what the kube-apiserver's aggregation
// layer proxies, refuses to start without a trustworthy aggregation layer, and serves probes
// and metrics on a separate, cluster-internal listener.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"go.uber.org/zap"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/kognition-ai/kognition/internal/actionapi"
	"github.com/kognition-ai/kognition/pkg/pluginsdk"
)

func main() {
	logger, err := zap.NewProduction()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer func() { _ = logger.Sync() }()
	if err := run(logger); err != nil {
		logger.Error("the action server exited", zap.Error(err))
		os.Exit(1)
	}
}

func run(logger *zap.Logger) error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	restConfig, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("load the Kubernetes client configuration: %w", err)
	}
	client, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("create the Kubernetes client: %w", err)
	}
	guard, err := actionapi.NewGuard(actionapi.NewClientConfigMapSource(client), cfg.settings, actionapi.GuardOptions{PollInterval: cfg.pollInterval, Logger: logger})
	if err != nil {
		return err
	}
	authz, err := actionapi.NewAccessAuthorizer(actionapi.AccessConfig{Client: client.AuthorizationV1(), ReadAllowTTL: cfg.readAllowTTL, ReadDenyTTL: cfg.readDenyTTL})
	if err != nil {
		return err
	}
	// The serving certificate is read for every handshake, so a renewal is used without a restart.
	certificate, err := pluginsdk.NewFileCertificateGetter(cfg.certificateFile, cfg.privateKeyFile, func(err error) {
		logger.Warn("the serving certificate could not be reloaded; the previous one stays in use", zap.Error(err))
	})
	if err != nil {
		return fmt.Errorf("serving certificate: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var listenConfig net.ListenConfig

	// The probe port is bound at once so the kubelet can see the pod. The main port is bound by
	// Serve only once the platform is trusted.
	probe, err := listenConfig.Listen(ctx, "tcp", cfg.probeAddress)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.probeAddress, err)
	}
	return actionapi.Serve(ctx, actionapi.ServeConfig{
		ListenSecure:  func() (net.Listener, error) { return listenConfig.Listen(ctx, "tcp", cfg.secureAddress) },
		ProbeListener: probe, Certificate: certificate,
		Guard: guard, Authorizer: authz, Logger: logger, Metrics: actionapi.NewMetrics(), ReadyTimeout: cfg.readyTimeout,
	})
}
