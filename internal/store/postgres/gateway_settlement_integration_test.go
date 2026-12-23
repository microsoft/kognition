// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package postgres_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap/zaptest"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/agentgateway"
	"github.com/kognition-ai/kognition/internal/gatewaybackend"
	"github.com/kognition-ai/kognition/internal/runtime"
	"github.com/kognition-ai/kognition/internal/runtimeauth"
	"github.com/kognition-ai/kognition/internal/toolgateway"
)

type allowAllAuthorizer struct{}

func (allowAllAuthorizer) AuthorizeTool(context.Context, string, string, string, v1alpha1.ToolGrantVerb) (toolgateway.AuthorizationDecision, error) {
	return toolgateway.AuthorizationDecision{}, nil
}

func (allowAllAuthorizer) AuthorizeToolInvocation(context.Context, string, string, string, map[string]any) (toolgateway.AuthorizationDecision, error) {
	return toolgateway.AuthorizationDecision{}, nil
}

func (allowAllAuthorizer) EvaluateDispatch(context.Context, string, string, string) (bool, error) {
	return true, nil
}

func (allowAllAuthorizer) EvaluateCrossWorkspaceDispatch(context.Context, string, string, string, string) (bool, error) {
	return true, nil
}

type executorFunc func(context.Context, runtime.ToolExecutionRequest) (runtime.ToolExecutionResult, error)

func (f executorFunc) Execute(ctx context.Context, request runtime.ToolExecutionRequest) (runtime.ToolExecutionResult, error) {
	return f(ctx, request)
}

// openSettlementBackend returns a fresh connection pool, standing in for a
// restarted gateway replica.
func openSettlementBackend(t *testing.T) *gatewaybackend.Backend {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	config := gatewaybackend.Config{Mode: "standalone", DatabaseURL: "postgres://postgres:postgres@localhost:15432/postgres?sslmode=disable"}
	backend, err := gatewaybackend.Open(ctx, config, zaptest.NewLogger(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(backend.Close)
	return backend
}

func createResource(t *testing.T, backend *gatewaybackend.Backend, kind, namespace, name string, resource any) {
	t.Helper()
	data, err := json.Marshal(resource)
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.Store.Create(context.Background(), kind, namespace, name, data); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Store.Delete(context.Background(), kind, namespace, name) })
}

func TestToolSettlementPersistsAfterCallerDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name     string
		returned bool
	}{
		{name: "returned result replays", returned: true},
		{name: "interrupted call stays claimed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := openSettlementBackend(t)
			namespace := "settle-" + uuid.NewString()
			createResource(t, backend, "Tool", namespace, "crm-update", v1alpha1.Tool{ObjectMeta: v1alpha1.ObjectMeta{Name: "crm-update", Namespace: namespace}})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			executor := executorFunc(func(execCtx context.Context, _ runtime.ToolExecutionRequest) (runtime.ToolExecutionResult, error) {
				calls++
				cancel()
				if tc.returned {
					return runtime.ToolExecutionResult{Output: map[string]any{"updated": true}}, nil
				}
				return runtime.ToolExecutionResult{}, execCtx.Err()
			})
			newGateway := func(backend *gatewaybackend.Backend) *toolgateway.Gateway {
				gateway, err := toolgateway.New(backend.Store, allowAllAuthorizer{}, nil, executor, zaptest.NewLogger(t),
					toolgateway.WithLedger(toolgateway.NewStoreLedger(backend.Store)))
				if err != nil {
					t.Fatal(err)
				}
				return gateway
			}
			request := toolgateway.Request{Namespace: namespace, Principal: "planner", SubjectKind: "AgentInstance", SubjectName: "planner-r1", ToolName: "crm-update", InvocationID: "invocation-1", Input: map[string]any{"ticket": "42"}}
			_, err := newGateway(backend).Invoke(ctx, request)
			if tc.returned && err != nil || !tc.returned && !errors.Is(err, context.Canceled) {
				t.Fatalf("first invocation: %v", err)
			}
			replay, replayErr := newGateway(openSettlementBackend(t)).Invoke(context.Background(), request)
			if tc.returned {
				if replayErr != nil || replay.Output["updated"] != true {
					t.Fatalf("replay = %v, %v; want the persisted result", replay.Output, replayErr)
				}
			} else if !errors.Is(replayErr, toolgateway.ErrToolInvocationInProgress) {
				t.Fatalf("replay = %v; want the claim retained", replayErr)
			}
			if calls != 1 {
				t.Fatalf("tool executed %d times", calls)
			}
		})
	}
}

// cancelAfterReply cancels the caller once the target has answered, before the
// gateway settles the delegation.
type cancelAfterReply struct{ cancel context.CancelFunc }

func (t cancelAfterReply) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := http.DefaultTransport.RoundTrip(request)
	if err == nil {
		t.cancel()
	}
	return response, err
}

func TestDelegationSettlementPersistsAcrossRestart(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lostReply bool
		first     int
		replay    int
	}{
		{name: "reply received before disconnect replays", first: http.StatusAccepted, replay: http.StatusAccepted},
		{name: "lost reply stays claimed", lostReply: true, first: http.StatusBadGateway, replay: http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := openSettlementBackend(t)
			source, target := "source-"+uuid.NewString(), "target-"+uuid.NewString()
			createResource(t, backend, "Agent", source, "planner", v1alpha1.Agent{ObjectMeta: v1alpha1.ObjectMeta{Name: "planner", Namespace: source, UID: "planner-uid"}})
			var agent v1alpha1.Agent
			data, err := backend.Store.Get(context.Background(), "Agent", source, "planner")
			if err != nil || json.Unmarshal(data, &agent) != nil {
				t.Fatalf("read source Agent: %v", err)
			}
			createResource(t, backend, "AgentIdentity", source, "agent-identity-planner", v1alpha1.AgentIdentity{
				ObjectMeta: v1alpha1.ObjectMeta{Name: "agent-identity-planner", Namespace: source, Labels: map[string]string{"kognition.dev/auto-created-for-agent": "planner"}, OwnerReferences: []v1alpha1.OwnerReference{{Kind: "Agent", Name: "planner", UID: agent.ObjectMeta.UID}}},
				Spec:       v1alpha1.AgentIdentitySpec{AgentRef: v1alpha1.LocalObjectReference{Name: "planner"}, SPIFFEID: "spiffe://kognition.dev/workspace/" + source + "/agent/planner"},
				Status:     v1alpha1.AgentIdentityStatus{Phase: v1alpha1.PhaseReady},
			})
			createResource(t, backend, "AgentInstance", source, "planner-r1", v1alpha1.AgentInstance{
				ObjectMeta: v1alpha1.ObjectMeta{Name: "planner-r1", Namespace: source, UID: "instance-uid"},
				Spec:       v1alpha1.AgentInstanceSpec{AgentRef: v1alpha1.LocalObjectReference{Name: "planner"}},
				Status:     v1alpha1.AgentInstanceStatus{Phase: v1alpha1.PhaseRunning, SessionID: "session-1"},
			})
			var instance v1alpha1.AgentInstance
			data, err = backend.Store.Get(context.Background(), "AgentInstance", source, "planner-r1")
			if err != nil || json.Unmarshal(data, &instance) != nil {
				t.Fatalf("read source AgentInstance: %v", err)
			}
			createResource(t, backend, "AgentService", target, "review-service", v1alpha1.AgentService{
				ObjectMeta: v1alpha1.ObjectMeta{Name: "review-service", Namespace: target},
				Spec:       v1alpha1.AgentServiceSpec{AgentRef: v1alpha1.LocalObjectReference{Name: "reviewer"}},
				Status:     v1alpha1.AgentServiceStatus{Phase: v1alpha1.PhaseReady, ReadyInstances: 1},
			})

			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil || !strings.HasSuffix(r.URL.Path, "/agentservices/review-service/invoke") {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				calls.Add(1)
				if tc.lostReply {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(http.StatusAccepted)
			}))
			defer server.Close()

			key := []byte("0123456789abcdef0123456789abcdef")
			sessions, err := runtimeauth.NewAgentDelegationSessionCapabilityIssuer(key, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			exact, err := runtimeauth.NewAgentDelegationCapabilityIssuer(key, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			const message = "review this"
			capability, err := exact.Issue(runtimeauth.AgentDelegationCapabilityBinding{
				Namespace: source, AgentName: "planner", AgentIdentityName: "agent-identity-planner", InstanceName: "planner-r1", InstanceUID: instance.ObjectMeta.UID, SessionID: "session-1",
				TargetNamespace: target, TargetAgentService: "review-service", TargetAgent: "reviewer", InvocationID: "delegation-1",
				MessageDigest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(message))),
			})
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(map[string]string{"target_namespace": target, "target_agent_service": "review-service", "invocation_id": "delegation-1", "message": message})
			if err != nil {
				t.Fatal(err)
			}
			invoke := func(ctx context.Context, backend *gatewaybackend.Backend, client *http.Client) *httptest.ResponseRecorder {
				gateway, err := agentgateway.NewServer(backend.Store, sessions, exact, allowAllAuthorizer{}, "runtime-token", "", client, zaptest.NewLogger(t),
					agentgateway.WithStandaloneAPIServer(server.URL, "standalone-token"))
				if err != nil {
					t.Fatal(err)
				}
				request := httptest.NewRequest(http.MethodPost, "/v1/agent-services/invoke", bytes.NewReader(body)).WithContext(ctx)
				request.Header.Set("Authorization", "Bearer "+capability)
				recorder := httptest.NewRecorder()
				gateway.ServeHTTP(recorder, request)
				return recorder
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if got := invoke(ctx, backend, &http.Client{Transport: cancelAfterReply{cancel}}); got.Code != tc.first {
				t.Fatalf("first = %d %s, want %d", got.Code, got.Body, tc.first)
			}
			if got := invoke(context.Background(), openSettlementBackend(t), &http.Client{}); got.Code != tc.replay {
				t.Fatalf("replay = %d %s, want %d", got.Code, got.Body, tc.replay)
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("target invoked %d times", n)
			}
		})
	}
}
