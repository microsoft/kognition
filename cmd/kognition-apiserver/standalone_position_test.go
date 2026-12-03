// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"context"
	"fmt"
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

func TestStandalonePositionIsLoggedWhenAuthenticationIsOn(t *testing.T) {
	tests := []struct {
		name         string
		authEnabled  bool
		groups       []string
		wantLogged   bool
		wantContains []string
	}{
		{name: "authentication off is already warned about", authEnabled: false},
		{name: "any authenticated caller", authEnabled: true, wantLogged: true, wantContains: []string{"single team or trusted group", "any caller who authenticates", "Kubernetes mode"}},
		{name: "group gate", authEnabled: true, groups: []string{"ops", "dev"}, wantLogged: true, wantContains: []string{"single team or trusted group", "any member of the required groups", "ops", "dev"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.InfoLevel)
			logStandalonePosition(zap.New(core), test.authEnabled, test.groups)
			if (logs.Len() > 0) != test.wantLogged {
				t.Fatalf("log entries = %d, want logged: %v", logs.Len(), test.wantLogged)
			}
			if !test.wantLogged {
				return
			}
			entry := logs.All()[0]
			text := strings.ToLower(entry.Message + " " + fmt.Sprint(entry.ContextMap()))
			for _, want := range test.wantContains {
				if !strings.Contains(text, strings.ToLower(want)) {
					t.Errorf("the log %q does not say %q", text, want)
				}
			}
		})
	}
}

func TestRunAPIServerCommandStatesThePositionOnceAuthenticationIsOn(t *testing.T) {
	t.Setenv(runtimeapproval.WorkflowExecutorPrincipalsEnvironmentVariable, "")
	t.Setenv("KOGNITION_AGENT_SERVICE_TOKEN", "")
	t.Setenv("KOGNITION_AUTH_ENABLED", "true")
	t.Setenv("KOGNITION_BOOTSTRAP_TOKEN", "token")
	t.Setenv("KOGNITION_OIDC_ISSUER", "")
	t.Setenv("KOGNITION_OIDC_REQUIRED_GROUPS", "ops")
	core, logs := observer.New(zapcore.InfoLevel)
	_ = runAPIServerCommand(context.Background(), zap.New(core), newCPIRegistry(http.DefaultClient),
		func(context.Context, *zap.Logger, *cpi.Registry, []apiserver.Option) (*apiServerRuntime, error) {
			return nil, context.Canceled
		})
	found := false
	for _, entry := range logs.All() {
		found = found || strings.Contains(entry.Message, "single team or trusted group")
	}
	if !found {
		t.Fatalf("the start did not state the standalone position: %v", logs.All())
	}
}
