// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

// Most tests exercise the direct-instance path, which is what a cluster without the action API gets.
// A test that wants the action API says so with serveActionAPI.
func TestMain(m *testing.M) {
	actionAPIListed = func(context.Context) (bool, error) { return false, nil }
	os.Exit(m.Run())
}

func serveActionAPI(t *testing.T, listed bool, err error) {
	t.Helper()
	previous := actionAPIListed
	actionAPIListed = func(context.Context) (bool, error) { return listed, err }
	t.Cleanup(func() { actionAPIListed = previous })
}

// actionCluster stands for a cluster that serves the action API. Every call on the instance resources
// fails the test, because a client that has chosen the action API must not touch them.
type actionCluster struct {
	client    *dynamicfake.FakeDynamicClient
	created   []*unstructured.Unstructured
	gets      int
	respondTo func(name string, poll int) (*unstructured.Unstructured, error)
}

func newActionCluster(t *testing.T) *actionCluster {
	t.Helper()
	serveActionAPI(t, true, nil)
	cluster := &actionCluster{client: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())}
	previous := k8sDynClient
	k8sDynClient = cluster.client
	t.Cleanup(func() { k8sDynClient = previous })
	cluster.client.PrependReactor("*", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		switch action.GetResource().Resource {
		case "agentinvocations":
			return false, nil, nil
		default:
			t.Errorf("the action API path touched %s %s", action.GetVerb(), action.GetResource().Resource)
			return true, nil, errors.New("not allowed in this test")
		}
	})
	cluster.client.PrependReactor("create", "agentinvocations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		object := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		cluster.created = append(cluster.created, object.DeepCopy())
		object.SetName("inv-0123456789abcdef")
		return true, object, nil
	})
	cluster.client.PrependReactor("get", "agentinvocations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		cluster.gets++
		object, err := cluster.respondTo(action.(k8stesting.GetAction).GetName(), cluster.gets)
		return true, object, err
	})
	return cluster
}

func invocationWithStatus(name string, status map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "actions.kognition.dev/v1alpha1", "kind": "AgentInvocation",
		"metadata": map[string]any{"name": name, "namespace": "team-a"},
		"status":   status,
	}}
}

func forbidInvocations(verb string) error {
	return apierrors.NewForbidden(schema.GroupResource{Group: "actions.kognition.dev", Resource: "agentinvocations"}, "", errors.New(`User "alice" cannot `+verb))
}

func TestChatUsesTheActionAPIWhenTheClusterServesIt(t *testing.T) {
	cluster := newActionCluster(t)
	cluster.respondTo = func(name string, poll int) (*unstructured.Unstructured, error) {
		if poll == 1 {
			return invocationWithStatus(name, map[string]any{"phase": "Pending"}), nil
		}
		return invocationWithStatus(name, map[string]any{
			"phase": "Ready", "output": "analysis complete", "toolCalls": int64(1),
			"tokenUsage":      map[string]any{"promptTokens": int64(8), "completionTokens": int64(3)},
			"toolCallsDetail": []any{map[string]any{"name": "analyze"}},
		}), nil
	}

	result, err := invokeInteractiveAgentK8s(context.Background(), "team-a", "researcher", "analyze data", "conversation-7", "studio")
	if err != nil {
		t.Fatal(err)
	}
	if result.Output != "analysis complete" || result.ToolCalls != 1 || result.TokenUsage["promptTokens"] != float64(8) || len(result.ToolCallsDetail) != 1 {
		t.Fatalf("result = %#v", result)
	}
	// An invocation has no runtime session id to report; a caller that reads one gets it empty.
	if result.SessionID != "" {
		t.Fatalf("SessionID = %q, want empty on the action API path", result.SessionID)
	}
	if len(cluster.created) != 1 {
		t.Fatalf("created %d invocations, want one", len(cluster.created))
	}
	spec, _, _ := unstructured.NestedMap(cluster.created[0].Object, "spec")
	agent, _, _ := unstructured.NestedString(spec, "agentRef", "name")
	if agent != "researcher" || spec["message"] != "analyze data" || spec["conversationID"] != "conversation-7" {
		t.Fatalf("spec = %#v", spec)
	}
	if cluster.created[0].GetAPIVersion() != "actions.kognition.dev/v1alpha1" || cluster.created[0].GetKind() != "AgentInvocation" || cluster.created[0].GetNamespace() != "team-a" {
		t.Fatalf("created object = %#v", cluster.created[0].Object)
	}
	if cluster.created[0].GetName() != "" || cluster.created[0].GetGenerateName() != "" {
		t.Fatal("the server names an invocation; a name or generateName is refused")
	}
}

func TestChatOmitsAConversationIDItWasNotGiven(t *testing.T) {
	cluster := newActionCluster(t)
	cluster.respondTo = func(name string, _ int) (*unstructured.Unstructured, error) {
		return invocationWithStatus(name, map[string]any{"phase": "Ready", "output": "ok"}), nil
	}
	if _, err := invokeInteractiveAgentK8s(context.Background(), "team-a", "researcher", "hello", "", "cli"); err != nil {
		t.Fatal(err)
	}
	if _, present, _ := unstructured.NestedString(cluster.created[0].Object, "spec", "conversationID"); present {
		t.Fatal("an empty conversationID was sent; the server keeps no history for an empty one, and an absent one says so")
	}
}

// A repeated create returns the same invocation instead of running the model twice, which is what makes
// a retry after a timeout safe. Each turn is its own request, so each needs its own token.
func TestChatAlwaysSendsAFreshValidClientToken(t *testing.T) {
	cluster := newActionCluster(t)
	cluster.respondTo = func(name string, _ int) (*unstructured.Unstructured, error) {
		return invocationWithStatus(name, map[string]any{"phase": "Ready", "output": "ok"}), nil
	}
	for range 3 {
		if _, err := invokeInteractiveAgentK8s(context.Background(), "team-a", "researcher", "hello", "", "cli"); err != nil {
			t.Fatal(err)
		}
	}
	valid := regexp.MustCompile(`^[A-Za-z0-9._-]{16,64}$`)
	seen := map[string]bool{}
	for _, object := range cluster.created {
		token, _, _ := unstructured.NestedString(object.Object, "spec", "clientToken")
		if !valid.MatchString(token) {
			t.Fatalf("clientToken %q is not one the server accepts, or is too short to be unguessable", token)
		}
		if seen[token] {
			t.Fatalf("clientToken %q was reused across turns, so the server would return the first answer again", token)
		}
		seen[token] = true
	}
}

func TestChatPollsTheInvocationItCreated(t *testing.T) {
	cluster := newActionCluster(t)
	var polled []string
	cluster.respondTo = func(name string, _ int) (*unstructured.Unstructured, error) {
		polled = append(polled, name)
		return invocationWithStatus(name, map[string]any{"phase": "Ready", "output": "ok"}), nil
	}
	if _, err := invokeInteractiveAgentK8s(context.Background(), "team-a", "researcher", "hello", "", "cli"); err != nil {
		t.Fatal(err)
	}
	if len(polled) != 1 || polled[0] != "inv-0123456789abcdef" {
		t.Fatalf("polled %v, want the name the server returned", polled)
	}
}

func TestChatNeverFallsBackToInstancesWhenTheActionAPIIsUnavailable(t *testing.T) {
	for name, fail := range map[string]func(*actionCluster){
		"creating": func(cluster *actionCluster) {
			cluster.client.PrependReactor("create", "agentinvocations", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewServiceUnavailable("the server is not ready")
			})
		},
		"reading": func(cluster *actionCluster) {
			cluster.respondTo = func(string, int) (*unstructured.Unstructured, error) {
				return nil, apierrors.NewServiceUnavailable("the server is not ready")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newActionCluster(t)
			fail(cluster)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, err := invokeInteractiveAgentK8s(ctx, "team-a", "researcher", "hello", "", "cli")
			if err == nil {
				t.Fatal("chat succeeded while the action API was unavailable")
			}
			if !apierrors.IsServiceUnavailable(err) && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v", err)
			}
			if name == "creating" && !strings.Contains(err.Error(), "action API") {
				t.Fatalf("the error does not say the action API is what is unavailable: %v", err)
			}
		})
	}
}

func TestChatFailsWithoutGuessingWhenTheClusterCannotBeAskedWhichAPIItServes(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	previous := k8sDynClient
	k8sDynClient = client
	t.Cleanup(func() { k8sDynClient = previous })
	client.PrependReactor("*", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		t.Errorf("a request reached the cluster after discovery failed: %s %s", action.GetVerb(), action.GetResource().Resource)
		return true, nil, errors.New("unexpected")
	})
	serveActionAPI(t, false, errors.New("connection refused"))

	_, err := invokeInteractiveAgentK8s(context.Background(), "team-a", "researcher", "hello", "", "cli")
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("err = %v", err)
	}
}

func TestChatExplainsAForbiddenActionAPIStep(t *testing.T) {
	for name, test := range map[string]struct {
		deny      string
		wantParts []string
	}{
		"creating": {deny: "create", wantParts: []string{"create agentinvocations", "team-a", "kubectl auth can-i create agentinvocations.actions.kognition.dev", "kognition-chat", "invoke"}},
		"reading":  {deny: "get", wantParts: []string{"get agentinvocations", "team-a", "kubectl auth can-i get agentinvocations.actions.kognition.dev", "kognition-chat"}},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newActionCluster(t)
			cluster.respondTo = func(string, int) (*unstructured.Unstructured, error) {
				return nil, forbidInvocations("get")
			}
			if test.deny == "create" {
				cluster.client.PrependReactor("create", "agentinvocations", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, forbidInvocations("create")
				})
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, err := invokeInteractiveAgentK8s(ctx, "team-a", "researcher", "hello", "", "cli")
			if err == nil {
				t.Fatal("a forbidden step succeeded")
			}
			for _, part := range test.wantParts {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error does not mention %q:\n%v", part, err)
				}
			}
			if !apierrors.IsForbidden(err) {
				t.Errorf("the original Forbidden error was lost: %v", err)
			}
		})
	}
}

// The action API leaves condition messages out, because controllers fill them with internal names, so a
// person is told the reason instead.
func TestChatReportsAFailedInvocationByItsReason(t *testing.T) {
	for name, test := range map[string]struct {
		status map[string]any
		want   string
	}{
		"a terminal failure": {
			status: map[string]any{"phase": "Failed", "conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "InvocationFailed"}}},
			want:   "InvocationFailed",
		},
		"a failure with no reason": {status: map[string]any{"phase": "Failed"}, want: "agent run failed"},
		"a passing probe after the failure": {
			status: map[string]any{"phase": "Failed", "conditions": []any{
				map[string]any{"type": "Ready", "status": "False", "reason": "RuntimeStatusError"},
				map[string]any{"type": "ProbeHealthy", "status": "True", "reason": "ProbeHealthy"},
			}},
			want: "RuntimeStatusError",
		},
		"a model that was denied": {
			status: map[string]any{"phase": "Pending", "conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "ModelAccessDenied"}}},
			want:   "model access denied",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newActionCluster(t)
			cluster.respondTo = func(name string, _ int) (*unstructured.Unstructured, error) {
				return invocationWithStatus(name, test.status), nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, err := invokeInteractiveAgentK8s(ctx, "team-a", "researcher", "hello", "", "cli")
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("err = %v, want it to say %q", err, test.want)
			}
		})
	}
}

func TestChatStopsPollingTheActionAPIAsSoonAsTheCredentialEnds(t *testing.T) {
	cluster := newActionCluster(t)
	polls := 0
	cluster.respondTo = func(string, int) (*unstructured.Unstructured, error) {
		polls++
		return nil, apierrors.NewUnauthorized("token rejected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	started := time.Now()
	if _, err := invokeInteractiveAgentK8s(ctx, "team-a", "researcher", "hello", "", "studio"); err == nil {
		t.Fatal("chat succeeded")
	}
	if polls != 1 || time.Since(started) > 2*time.Second {
		t.Fatalf("polled %d times over %s; a rejected credential must stop the poll at once", polls, time.Since(started))
	}
}

func discoveryServer(t *testing.T, groups []string, status int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","code":` + strconv.Itoa(status) + `}`))
			return
		}
		switch r.URL.Path {
		case "/api":
			_ = json.NewEncoder(w).Encode(metav1.APIVersions{TypeMeta: metav1.TypeMeta{Kind: "APIVersions"}, Versions: []string{"v1"}})
		case "/apis":
			list := metav1.APIGroupList{TypeMeta: metav1.TypeMeta{Kind: "APIGroupList", APIVersion: "v1"}}
			for _, group := range groups {
				version := metav1.GroupVersionForDiscovery{GroupVersion: group + "/v1alpha1", Version: "v1alpha1"}
				list.Groups = append(list.Groups, metav1.APIGroup{Name: group, Versions: []metav1.GroupVersionForDiscovery{version}, PreferredVersion: version})
			}
			_ = json.NewEncoder(w).Encode(list)
		default:
			t.Errorf("discovery asked for %s; only root discovery needs no right", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// Root discovery is the one read every authenticated person may make, so the client needs no right on
// apiservices to choose its path (ADR-0035, decision 7).
func TestActionAPIIsChosenFromRootDiscovery(t *testing.T) {
	for name, test := range map[string]struct {
		groups []string
		want   bool
	}{
		"listed":             {groups: []string{"kognition.dev", "actions.kognition.dev"}, want: true},
		"not listed":         {groups: []string{"kognition.dev"}, want: false},
		"a lookalike group":  {groups: []string{"actions.kognition.dev.example.com", "kognition.dev"}, want: false},
		"no groups at all":   {groups: nil, want: false},
		"only a core server": {groups: []string{"apps"}, want: false},
	} {
		t.Run(name, func(t *testing.T) {
			server := discoveryServer(t, test.groups, http.StatusOK)
			ctx := withKubeClients(context.Background(), &kubeClients{rest: &rest.Config{Host: server.URL}})
			got, err := discoverActionAPI(ctx)
			if err != nil || got != test.want {
				t.Fatalf("discoverActionAPI() = %v, %v; want %v", got, err, test.want)
			}
		})
	}

	t.Run("a failed discovery is an error and not an absent group", func(t *testing.T) {
		server := discoveryServer(t, nil, http.StatusInternalServerError)
		ctx := withKubeClients(context.Background(), &kubeClients{rest: &rest.Config{Host: server.URL}})
		if got, err := discoverActionAPI(ctx); err == nil || got {
			t.Fatalf("discoverActionAPI() = %v, %v; a failure must not read as an absent group", got, err)
		}
	})

	t.Run("a request with no client cannot use another identity's", func(t *testing.T) {
		previous, previousHosted := k8sRESTConfig, hostedStudio
		server := discoveryServer(t, []string{"actions.kognition.dev"}, http.StatusOK)
		k8sRESTConfig, hostedStudio = &rest.Config{Host: server.URL}, true
		t.Cleanup(func() { k8sRESTConfig, hostedStudio = previous, previousHosted })
		if got, err := discoverActionAPI(context.Background()); err == nil || got {
			t.Fatalf("discoverActionAPI() = %v, %v; a hosted request without its own credential must fail", got, err)
		}
	})
}
