// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

// Package e2e runs output contracts through a real Kubernetes API server with
// the shipped CRDs, the production controller adapters and dispatcher, the real
// Python agent runtime and the real Model Gateway. Only the model provider is
// fake, so every request the platform sends to a model can be inspected.
//
// It needs KUBEBUILDER_ASSETS and KOGNITION_E2E_PYTHON, an interpreter with
// runtime/agent/requirements.txt installed. With KOGNITION_E2E_REQUIRED=true a
// missing one fails the test instead of skipping it.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	api "github.com/kognition-ai/kognition/api/v1alpha1"
	k8sctrl "github.com/kognition-ai/kognition/internal/k8s/controller"
	"github.com/kognition-ai/kognition/internal/k8s/dispatcher"
	"github.com/kognition-ai/kognition/internal/modelgateway"
	"github.com/kognition-ai/kognition/internal/runtimeauth"
	"github.com/kognition-ai/kognition/internal/store"
)

const (
	namespace    = "e2e"
	runtimeToken = "e2e-runtime-token"
	agentPrompt  = "You write release notes."
)

type modelRequest struct {
	Model          string          `json:"model"`
	ResponseFormat json.RawMessage `json:"response_format"`
	Messages       []struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	} `json:"messages"`
}

func (r modelRequest) userText() string {
	for index := len(r.Messages) - 1; index >= 0; index-- {
		if r.Messages[index].Role == "user" {
			text, _ := r.Messages[index].Content.(string)
			return text
		}
	}
	return ""
}

// fakeProvider answers with a JSON object holding the keys the instruction
// names, or with prose when no instruction was sent. The strict model refuses
// response_format as older deployments do.
type fakeProvider struct {
	mu       sync.Mutex
	requests []modelRequest
}

func (p *fakeProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request modelRequest
	body, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(body, &request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	p.requests = append(p.requests, request)
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if request.Model == "strict-model" && len(request.ResponseFormat) != 0 {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"response_format is not supported"}}`))
		return
	}
	content := "plain prose"
	if text := request.userText(); strings.Contains(text, "Output format:") {
		var keys []string
		if _, list, found := strings.Cut(text, "top-level keys: "); found {
			_ = json.Unmarshal([]byte(strings.TrimSuffix(list, ".")), &keys)
		}
		object := map[string]string{}
		for _, key := range keys {
			object[key] = "value"
		}
		encoded, _ := json.Marshal(object)
		content = string(encoded)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": "completion", "object": "chat.completion", "created": 1, "model": request.Model,
		"choices": []map[string]any{{"index": 0, "message": map[string]string{"role": "assistant", "content": content}, "finish_reason": "stop"}},
		"usage":   map[string]int{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
	})
}

// requestsWith returns the provider requests whose user turn starts with prefix.
func (p *fakeProvider) requestsWith(prefix string) []modelRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	var matched []modelRequest
	for _, request := range p.requests {
		if strings.HasPrefix(request.userText(), prefix) {
			matched = append(matched, request)
		}
	}
	return matched
}

type allowModels struct{}

func (allowModels) EvaluateModelAccess(context.Context, string, string, string) error { return nil }

func repositoryRoot() string {
	_, file, _, _ := goruntime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}

type syncBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(data)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// startRuntime runs the shipped agent runtime for one Agent with the
// configuration the dispatcher checks it against.
func startRuntime(t *testing.T, python, agent, modelID, gatewayURL string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	command := exec.Command(python, "-m", "uvicorn", "main:app", "--host", "127.0.0.1", "--port", strconv.Itoa(port))
	command.Dir = filepath.Join(repositoryRoot(), "runtime", "agent")
	command.Env = append(os.Environ(),
		"KOGNITION_EXTERNAL_RUNTIME=true", "KOGNITION_RUNTIME_AUTH_TOKEN="+runtimeToken,
		"KOGNITION_NAMESPACE="+namespace, "KOGNITION_AGENT_NAME="+agent,
		"KOGNITION_MODEL_PROVIDER=openai-compatible", "KOGNITION_MODEL_ID="+modelID,
		"KOGNITION_MODEL_GATEWAY_URL="+gatewayURL, "KOGNITION_SYSTEM_PROMPT="+agentPrompt, "KOGNITION_MEMORY_ENABLED=false",
	)
	logs := &syncBuffer{}
	command.Stdout, command.Stderr = logs, logs
	if err := command.Start(); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_, _ = command.Process.Wait()
		if t.Failed() {
			t.Logf("runtime %s:\n%s", agent, logs.String())
		}
	})
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		request, _ := http.NewRequest(http.MethodGet, base+"/readyz", nil)
		request.Header.Set("Authorization", "Bearer "+runtimeToken)
		if response, err := http.DefaultClient.Do(request); err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return base + "/invoke"
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("runtime %s not ready:\n%s", agent, logs.String())
	return ""
}

func create(t *testing.T, c client.Client, object client.Object) {
	t.Helper()
	if err := c.Create(context.Background(), object); err != nil {
		t.Fatalf("create %T %s: %v", object, object.GetName(), err)
	}
}

func createAgent(t *testing.T, c client.Client, name, model string, contract *k8s.OutputContract) {
	t.Helper()
	agent := &k8s.Agent{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: k8s.AgentSpec{
		ModelRef: k8s.LocalObjectReference{Name: model}, Instructions: k8s.AgentInstructions{Inline: agentPrompt}, OutputContract: contract,
	}}
	create(t, c, agent)
	identity := &k8s.AgentIdentity{
		ObjectMeta: metav1.ObjectMeta{
			Name: "agent-identity-" + name, Namespace: namespace,
			Labels:          map[string]string{"kognition.dev/auto-created-for-agent": name},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "kognition.dev/v1alpha1", Kind: "Agent", Name: name, UID: agent.UID}},
		},
		Spec: k8s.AgentIdentitySpec{AgentRef: k8s.LocalObjectReference{Name: name}, SPIFFEID: "spiffe://kognition.dev/workspace/e2e/agent/" + name},
	}
	create(t, c, identity)
	identity.Status.Phase = string(api.PhaseReady)
	if err := c.Status().Update(context.Background(), identity); err != nil {
		t.Fatalf("ready identity: %v", err)
	}
}

func TestOutputContractEndToEnd(t *testing.T) {
	python := os.Getenv("KOGNITION_E2E_PYTHON")
	if python == "" || os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if os.Getenv("KOGNITION_E2E_REQUIRED") == "true" {
			t.Fatal("KOGNITION_E2E_PYTHON and KUBEBUILDER_ASSETS are required")
		}
		t.Skip("set KOGNITION_E2E_PYTHON and KUBEBUILDER_ASSETS to run the end-to-end test")
	}
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join(repositoryRoot(), "deploy", "helm", "kognition", "crds")}, ErrorIfCRDPathMissing: true}
	config, err := environment.Start()
	if err != nil {
		t.Fatalf("start API server: %v", err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	c, err := client.New(config, client.Options{Scheme: k8sctrl.SetupScheme()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	create(t, c, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
	st := k8sctrl.NewStoreAdapter(c)
	logger := zap.NewNop()

	provider := &fakeProvider{}
	upstream := httptest.NewServer(provider)
	t.Cleanup(upstream.Close)

	create(t, c, &k8s.SecretRef{ObjectMeta: metav1.ObjectMeta{Name: "model-key", Namespace: namespace, Annotations: map[string]string{"kognition.dev/internal-secret-data": `{"type":"api-key","apiKey":"fake"}`}}, Spec: k8s.SecretRefSpec{BackendType: "internal"}})
	for _, model := range []string{"json-model", "strict-model"} {
		create(t, c, &k8s.Model{ObjectMeta: metav1.ObjectMeta{Name: model, Namespace: namespace}, Spec: k8s.ModelSpec{
			Provider: "openai-compatible", Endpoint: upstream.URL, ModelID: model, CredentialRef: &k8s.LocalObjectReference{Name: "model-key"},
		}})
	}
	createAgent(t, c, "writer", "json-model", &k8s.OutputContract{Format: "JSON", RequiredFields: []string{"summary"}})
	createAgent(t, c, "strict", "strict-model", nil)

	issuer, err := runtimeauth.NewModelSessionCapabilityIssuer([]byte("0123456789abcdef0123456789abcdef"), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	gatewayServer, err := modelgateway.New(st, issuer, allowModels{}, upstream.Client(), logger)
	if err != nil {
		t.Fatal(err)
	}
	gateway := httptest.NewServer(gatewayServer)
	t.Cleanup(gateway.Close)

	endpoints := map[string]string{
		namespace + "/writer": startRuntime(t, python, "writer", "json-model", gateway.URL),
		namespace + "/strict": startRuntime(t, python, "strict", "strict-model", gateway.URL),
	}
	agentDispatcher, err := dispatcher.NewExternalDispatcher(st, logger, dispatcher.Config{
		RuntimeAuthToken: runtimeToken, ModelGatewayURL: gateway.URL, ModelSessionCapabilityIssuer: issuer,
	}, endpoints)
	if err != nil {
		t.Fatal(err)
	}

	for name, spec := range map[string]k8s.AgentJobSpec{
		"default-contract": {AgentRef: &k8s.LocalObjectReference{Name: "writer"}, Input: "Direct call."},
		"check-only":       {AgentRef: &k8s.LocalObjectReference{Name: "writer"}, Input: "Check only.", OutputContract: &k8s.OutputContract{Format: "JSON", ValidateOnly: true}},
		"refused":          {AgentRef: &k8s.LocalObjectReference{Name: "strict"}, Input: "Strict call.", OutputContract: &k8s.OutputContract{Format: "JSON", RequiredFields: []string{"summary"}}},
	} {
		create(t, c, &k8s.AgentJob{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: spec})
	}
	create(t, c, &k8s.Workflow{ObjectMeta: metav1.ObjectMeta{Name: "publish", Namespace: namespace}, Spec: k8s.WorkflowSpec{
		OutputContract: &k8s.OutputContract{Format: "JSON", RequiredFields: []string{"en"}},
		Steps: []k8s.WorkflowStep{
			{Name: "draft", AgentRef: k8s.LocalObjectReference{Name: "writer"}, Input: "Draft notes."},
			{Name: "final", AgentRef: k8s.LocalObjectReference{Name: "writer"}, Input: "Publish {{.Steps.draft.Output}}"},
		},
		Edges: []k8s.WorkflowEdge{{From: "draft", To: "final"}},
	}})
	create(t, c, &k8s.WorkflowRun{ObjectMeta: metav1.ObjectMeta{Name: "publish-run", Namespace: namespace}, Spec: k8s.WorkflowRunSpec{WorkflowRef: k8s.LocalObjectReference{Name: "publish"}}})

	runs := k8sctrl.NewWorkflowRunReconcilerAdapter(st, logger)
	jobs := k8sctrl.NewAgentJobReconcilerAdapter(st, logger)
	instances := k8sctrl.NewAgentInstanceReconcilerAdapter(st, agentDispatcher, logger).SetRequireAutomaticIdentity(true)
	reconcile := func(kind string, reconciler interface {
		Reconcile(context.Context, ctrl.Request) (ctrl.Result, error)
	}) {
		items, err := st.List(ctx, kind, store.ListOptions{Namespace: namespace})
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			var object struct {
				Metadata api.ObjectMeta `json:"metadata"`
			}
			if err := json.Unmarshal(item, &object); err != nil {
				t.Fatal(err)
			}
			// Conflicts are retried on the next pass, as the manager would.
			_, _ = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: object.Metadata.Name}})
		}
	}
	get := func(name string, object client.Object) {
		t.Helper()
		if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, object); err != nil {
			t.Fatal(err)
		}
	}
	terminal := func(phase string) bool { return phase == string(api.PhaseReady) || phase == string(api.PhaseFailed) }
	finished := func() bool {
		var run k8s.WorkflowRun
		get("publish-run", &run)
		if !terminal(run.Status.Phase) {
			return false
		}
		for _, name := range []string{"default-contract", "check-only", "refused"} {
			var job k8s.AgentJob
			get(name, &job)
			if !terminal(job.Status.Phase) {
				return false
			}
		}
		return true
	}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		var all k8s.AgentInstanceList
		_ = c.List(ctx, &all, client.InNamespace(namespace))
		for _, instance := range all.Items {
			t.Logf("instance %s: %s %q %+v", instance.Name, instance.Status.Phase, instance.Status.Output, instance.Status.Conditions)
		}
	})
	deadline := time.Now().Add(2 * time.Minute)
	for !finished() {
		if time.Now().After(deadline) {
			t.Fatal("work did not finish")
		}
		reconcile("WorkflowRun", runs)
		reconcile("AgentJob", jobs)
		reconcile("AgentInstance", instances)
		time.Sleep(100 * time.Millisecond)
	}

	validation := func(name string) *k8s.OutputValidation {
		t.Helper()
		var job k8s.AgentJob
		get(name, &job)
		if job.Status.Phase != string(api.PhaseReady) {
			t.Fatalf("job %s = %s %q %+v", name, job.Status.Phase, job.Status.Output, job.Status.Conditions)
		}
		return job.Status.Validation
	}
	asked := func(request modelRequest) bool {
		return string(request.ResponseFormat) == `{"type":"json_object"}` && strings.Contains(request.userText(), "Output format:")
	}

	t.Run("a direct call uses the Agent default", func(t *testing.T) {
		requests := provider.requestsWith("Direct call.")
		if len(requests) != 1 || !asked(requests[0]) || !strings.Contains(requests[0].userText(), `["summary"]`) {
			t.Fatalf("requests = %+v", requests)
		}
		if requests[0].Messages[0].Role != "system" || requests[0].Messages[0].Content != agentPrompt {
			t.Fatalf("system prompt changed: %+v", requests[0].Messages[0])
		}
		if v := validation("default-contract"); v == nil || v.Status != "Passed" || v.FormatRequest != "JSONMode" {
			t.Fatalf("validation = %+v", v)
		}
		var instance k8s.AgentInstance
		get("default-contract-r1", &instance)
		if contract := instance.Status.OutputContract; contract == nil || len(contract.RequiredFields) != 1 || instance.Spec.SessionContext["input"] != "Direct call." {
			t.Fatalf("instance spec=%+v contract=%+v", instance.Spec, contract)
		}
	})

	t.Run("only the step that writes the output is asked", func(t *testing.T) {
		draft := provider.requestsWith("Draft notes.")
		if len(draft) != 1 || len(draft[0].ResponseFormat) != 0 || draft[0].userText() != "Draft notes." {
			t.Fatalf("draft requests = %+v", draft)
		}
		final := provider.requestsWith("Publish plain prose")
		if len(final) != 1 || !asked(final[0]) || !strings.Contains(final[0].userText(), `["en"]`) || strings.Contains(final[0].userText(), `"summary"`) {
			t.Fatalf("final requests = %+v", final)
		}
		var run k8s.WorkflowRun
		get("publish-run", &run)
		v := run.Status.Validation
		if run.Status.Output != `{"en":"value"}` || v == nil || v.Status != "Passed" || v.FormatRequest != "JSONMode" {
			t.Fatalf("run = %s %q %+v", run.Status.Phase, run.Status.Output, v)
		}
	})

	t.Run("a refused JSON mode falls back to the instruction", func(t *testing.T) {
		requests := provider.requestsWith("Strict call.")
		if len(requests) != 2 || len(requests[0].ResponseFormat) == 0 || len(requests[1].ResponseFormat) != 0 || !strings.Contains(requests[1].userText(), "Output format:") {
			t.Fatalf("requests = %+v", requests)
		}
		if v := validation("refused"); v == nil || v.Status != "Passed" || v.FormatRequest != "Instruction" {
			t.Fatalf("validation = %+v", v)
		}
	})

	t.Run("check only leaves the request alone", func(t *testing.T) {
		requests := provider.requestsWith("Check only.")
		if len(requests) != 1 || len(requests[0].ResponseFormat) != 0 || requests[0].userText() != "Check only." {
			t.Fatalf("requests = %+v", requests)
		}
		if v := validation("check-only"); v == nil || v.Status != "Failed" || v.Reason != "InvalidJSON" || v.FormatRequest != "" {
			t.Fatalf("validation = %+v", v)
		}
	})
}
