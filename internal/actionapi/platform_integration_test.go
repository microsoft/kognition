// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

package actionapi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// These tests read the ConfigMap a real kube-apiserver publishes, which the unit tests only
// imitate. Run them with KUBEBUILDER_ASSETS set, as the access-control suite does:
//
//	$env:KUBEBUILDER_ASSETS = (setup-envtest use 1.30.x -p path)
//	go test -tags integration ./internal/actionapi
func startAPIServer(t *testing.T, flags map[string]string) *kubernetes.Clientset {
	t.Helper()
	client, _ := startAPIServerWithConfig(t, flags)
	return client
}

func startAPIServerWithConfig(t *testing.T, flags map[string]string) (*kubernetes.Clientset, *rest.Config) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set; skipping the real kube-apiserver test")
	}
	env := &envtest.Environment{}
	apiServer := env.ControlPlane.GetAPIServer()
	for name, value := range flags {
		apiServer.Configure().Set(name, value)
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start the kube-apiserver: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return client, cfg
}

func refreshOnce(t *testing.T, client *kubernetes.Clientset, settings Settings) error {
	t.Helper()
	guard, err := NewGuard(NewClientConfigMapSource(client), settings, GuardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		err := guard.Refresh(ctx)
		if err == nil || !strings.Contains(err.Error(), "not found") || ctx.Err() != nil {
			return err
		}
		time.Sleep(200 * time.Millisecond) // the API server publishes the ConfigMap shortly after it starts
	}
}

// An API server started without the --requestheader-* flags publishes no request-header CA, which
// means the aggregation layer is off. This was verified on a default API server, and the guard
// must refuse and say so.
func TestRealAPIServerWithoutRequestHeaderFlagsIsRefused(t *testing.T) {
	client := startAPIServer(t, nil)
	err := refreshOnce(t, client, Settings{})
	if err == nil {
		t.Fatal("a platform with the aggregation layer off was trusted")
	}
	if !strings.Contains(err.Error(), keyRequestHeaderCA) {
		t.Fatalf("the refusal must name the missing key, got %v", err)
	}
}

// With the flags a platform sets, the published ConfigMap is accepted: the lists parse, the two
// CAs differ, and the guard becomes ready with the platform's own names and headers.
func TestRealAPIServerWithRequestHeaderFlagsIsTrusted(t *testing.T) {
	proxy := newTestCA(t, "front-proxy-ca")
	dir := t.TempDir()
	caFile := filepath.Join(dir, "requestheader-ca.crt")
	if err := os.WriteFile(caFile, proxy.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	client := startAPIServer(t, map[string]string{
		"requestheader-client-ca-file":       caFile,
		"requestheader-allowed-names":        "front-proxy-client",
		"requestheader-username-headers":     "X-Remote-User",
		"requestheader-group-headers":        "X-Remote-Group",
		"requestheader-extra-headers-prefix": "X-Remote-Extra-",
	})
	if err := refreshOnce(t, client, Settings{}); err != nil {
		t.Fatalf("a platform with the aggregation layer on was refused: %v", err)
	}

	guard, err := NewGuard(NewClientConfigMapSource(client), Settings{}, GuardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := guard.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	trust := guard.state.Load().trust
	if got := strings.Join(trust.AllowedNames, ","); got != "front-proxy-client" {
		t.Errorf("allowed names = %q", got)
	}
	if got := strings.Join(trust.UsernameHeaders, ","); got != "X-Remote-User" {
		t.Errorf("username headers = %q", got)
	}
	if trust.AcceptAnyName {
		t.Error("a published name must pin the aggregator")
	}
}
