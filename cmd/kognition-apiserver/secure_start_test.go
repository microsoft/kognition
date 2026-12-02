// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/kognition-ai/kognition/internal/apiserver"
	"github.com/kognition-ai/kognition/internal/cpi"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

func TestListenAddressIsLoopbackOnlyWhenEveryInterfaceIsLoopback(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8080": true, "127.0.0.2:80": true, "[::1]:8080": true, "localhost:8080": true, "LOCALHOST:8080": true,
		":8080": false, "0.0.0.0:8080": false, "[::]:8080": false, "10.0.0.5:8080": false, "example.com:8080": false,
		"": false, "8080": false, "127.0.0.1": false, "localhost.evil.example:8080": false,
	} {
		if got := isLoopbackListenAddress(addr); got != want {
			t.Errorf("isLoopbackListenAddress(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestStartRefusesAnUnauthenticatedServerOnANetworkAddress(t *testing.T) {
	tests := []struct {
		name     string
		addr     string
		grpc     string
		auth     bool
		allow    string
		wantFail bool
		wantWarn bool
	}{
		{name: "network address, no authentication", addr: ":8080", wantFail: true},
		{name: "wildcard address, no authentication", addr: "0.0.0.0:8080", wantFail: true},
		{name: "loopback, no authentication", addr: "127.0.0.1:8080"},
		{name: "authentication on, network address", addr: ":8080", auth: true},
		{name: "explicit opt-out is accepted and warned about", addr: ":8080", allow: "true", wantWarn: true},
		{name: "only the exact value true opts out", addr: ":8080", allow: "1", wantFail: true},
		{name: "yes is not true", addr: ":8080", allow: "yes", wantFail: true},
		{name: "opt-out does nothing when authentication is on", addr: ":8080", auth: true, allow: "true"},
		{name: "a network gRPC address is also refused", addr: "127.0.0.1:8080", grpc: ":9000", wantFail: true},
		{name: "a loopback gRPC address is fine", addr: "127.0.0.1:8080", grpc: "127.0.0.1:9000"},
		{name: "opt-out covers gRPC", addr: "127.0.0.1:8080", grpc: ":9000", allow: "true", wantWarn: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			err := requireAuthenticationOnNetwork(zap.New(core), test.addr, test.grpc, test.auth, test.allow)
			if (err != nil) != test.wantFail {
				t.Fatalf("err = %v, wantFail = %v", err, test.wantFail)
			}
			if err != nil {
				for _, want := range []string{"authentication is disabled", "KOGNITION_ALLOW_UNAUTHENTICATED_NON_LOOPBACK", "KOGNITION_AUTH_ENABLED"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("the refusal must say how to fix it; missing %q in %q", want, err)
					}
				}
			}
			if warned := logs.Len() > 0; warned != test.wantWarn {
				t.Fatalf("warnings = %d, want a warning: %v", logs.Len(), test.wantWarn)
			}
		})
	}
}

func TestRunAPIServerCommandRefusesToStartOpenOnANetworkAddress(t *testing.T) {
	t.Setenv(runtimeapproval.WorkflowExecutorPrincipalsEnvironmentVariable, "")
	t.Setenv("KOGNITION_AGENT_SERVICE_TOKEN", "")
	t.Setenv("KOGNITION_AUTH_ENABLED", "")
	t.Setenv("KOGNITION_GRPC_ADDR", "")
	t.Setenv("LISTEN_ADDR", ":8080")
	t.Setenv("KOGNITION_ALLOW_UNAUTHENTICATED_NON_LOOPBACK", "")
	registry := newCPIRegistry(http.DefaultClient)
	factory := func(context.Context, *zap.Logger, *cpi.Registry, []apiserver.Option) (*apiServerRuntime, error) {
		t.Fatal("the runtime must not be created for a refused start")
		return nil, nil
	}
	if err := runAPIServerCommand(context.Background(), zap.NewNop(), registry, factory); err == nil || !strings.Contains(err.Error(), "authentication is disabled") {
		t.Fatalf("err = %v, want a refusal", err)
	}

	// Loopback development is unchanged, and so is the explicit opt-out.
	for name, setup := range map[string]func(){
		"loopback": func() { t.Setenv("LISTEN_ADDR", "127.0.0.1:8080") },
		"opt-out":  func() { t.Setenv("KOGNITION_ALLOW_UNAUTHENTICATED_NON_LOOPBACK", "true") },
	} {
		t.Run(name, func(t *testing.T) {
			setup()
			started := false
			_ = runAPIServerCommand(context.Background(), zap.NewNop(), registry, func(context.Context, *zap.Logger, *cpi.Registry, []apiserver.Option) (*apiServerRuntime, error) {
				started = true
				return nil, context.Canceled
			})
			if !started {
				t.Fatal("the start must reach the runtime")
			}
		})
	}
}
