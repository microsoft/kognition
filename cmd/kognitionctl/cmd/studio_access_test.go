// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestWriteErrKeepsTheKubernetesStatusOfAnAPIError(t *testing.T) {
	resource := schema.GroupResource{Group: "kognition.dev", Resource: "agents"}
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"forbidden", fmt.Errorf("create: %w", apierrors.NewForbidden(resource, "planner", errors.New(`User "alice" cannot create`))), http.StatusForbidden},
		{"unauthorized", fmt.Errorf("get: %w", apierrors.NewUnauthorized("expired token")), http.StatusUnauthorized},
		{"not found", fmt.Errorf("get: %w", apierrors.NewNotFound(resource, "planner")), http.StatusNotFound},
		{"conflict", fmt.Errorf("update: %w", apierrors.NewConflict(resource, "planner", errors.New("changed"))), http.StatusConflict},
		{"invalid", fmt.Errorf("create: %w", apierrors.NewBadRequest("bad spec")), http.StatusBadRequest},
		{"server error stays a bad gateway", fmt.Errorf("create: %w", apierrors.NewInternalError(errors.New("boom"))), http.StatusBadGateway},
		{"plain error stays a bad gateway", errors.New("connection refused"), http.StatusBadGateway},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writeErr(recorder, test.err)
			if recorder.Code != test.want {
				t.Fatalf("status = %d, want %d (body %s)", recorder.Code, test.want, recorder.Body.String())
			}
		})
	}
}

// A request the browser was not supposed to send, because Studio disabled the
// control, must still be refused by the server's own authorization.
func TestAForgedStudioWriteForADeniedActionReturnsTheServers403AndChangesNothing(t *testing.T) {
	previousMode, previousDynamic, previousCore := k8sMode, k8sDynClient, k8sCoreClient
	t.Cleanup(func() { k8sMode, k8sDynClient, k8sCoreClient = previousMode, previousDynamic, previousCore })
	k8sMode = true
	dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Group: "kognition.dev", Version: "v1alpha1", Resource: "agents"}: "AgentList",
	})
	forbid := func(verb string) k8stesting.ReactionFunc {
		return func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "kognition.dev", Resource: "agents"}, "planner",
				fmt.Errorf(`User "viewer" cannot %s resource "agents"`, verb))
		}
	}
	for _, verb := range []string{"create", "update", "delete"} {
		dynamic.PrependReactor(verb, "agents", forbid(verb))
	}
	k8sDynClient = dynamic

	manifest := "apiVersion: kognition.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: planner\n  namespace: team-a\n  resourceVersion: \"1\"\n"
	requests := []struct {
		name    string
		handler http.HandlerFunc
		request *http.Request
	}{
		{"create", handleDashCreate, dashboardRequest(http.MethodPost, "/api/resources/agents?namespace=team-a", manifest, map[string]string{"kind": "agents"})},
		{"update", handleDashUpdate, dashboardRequest(http.MethodPut, "/api/resources/agents/planner?namespace=team-a", manifest, map[string]string{"kind": "agents", "name": "planner"})},
		{"delete", handleDashDelete, dashboardRequest(http.MethodDelete, "/api/resources/agents/planner?namespace=team-a", "", map[string]string{"kind": "agents", "name": "planner"})},
	}
	for _, test := range requests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			test.handler(recorder, test.request)
			if recorder.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body = %s", recorder.Code, recorder.Body.String())
			}
			if !strings.Contains(recorder.Body.String(), "forbidden") {
				t.Errorf("the server's own message must reach the user: %s", recorder.Body.String())
			}
		})
	}
	items, err := dynamic.Resource(schema.GroupVersionResource{Group: "kognition.dev", Version: "v1alpha1", Resource: "agents"}).Namespace("team-a").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(items.Items) != 0 {
		t.Fatalf("a refused request must change nothing: %v, %d items", err, len(items.Items))
	}
}

func useAccessCluster(t *testing.T, rules *authorizationv1.SubjectRulesReviewStatus, allowed func(authorizationv1.ResourceAttributes) bool) {
	t.Helper()
	useFakeAccessClient(t, allowed, rules)
}

func getAccess(t *testing.T, target string) (int, map[string]any) {
	t.Helper()
	recorder := httptest.NewRecorder()
	handleStudioAccess(recorder, httptest.NewRequest(http.MethodGet, target, nil))
	var body map[string]any
	if err := json.NewDecoder(recorder.Body).Decode(&body); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	return recorder.Code, body
}

func TestStudioAccessReportsTheCallersVerdictsPerKindAndVerb(t *testing.T) {
	useAccessCluster(t, &authorizationv1.SubjectRulesReviewStatus{ResourceRules: []authorizationv1.ResourceRule{
		{APIGroups: []string{"kognition.dev"}, Resources: []string{"agents"}, Verbs: []string{"get", "create", "update"}},
	}}, func(authorizationv1.ResourceAttributes) bool { return false })

	status, body := getAccess(t, "/api/access?namespace=team-a")
	if status != http.StatusOK || body["available"] != true || body["namespace"] != "team-a" {
		t.Fatalf("status = %d, body = %v", status, body)
	}
	kinds, _ := body["kinds"].(map[string]any)
	agent, _ := kinds["Agent"].(map[string]any)
	if agent["create"] != "allowed" || agent["update"] != "allowed" || agent["delete"] != "denied" {
		t.Fatalf("Agent verdicts = %v", agent)
	}
	workflow, _ := kinds["Workflow"].(map[string]any)
	if workflow["create"] != "denied" {
		t.Fatalf("Workflow verdicts = %v", workflow)
	}
}

func TestStudioAccessIsUnavailableNotDeniedWhenItCannotAnswer(t *testing.T) {
	previousMode, previousClient := k8sMode, k8sCoreClient
	t.Cleanup(func() { k8sMode, k8sCoreClient = previousMode, previousClient })

	// Standalone mode has its own role model: no advice, and no denial either.
	k8sMode, k8sCoreClient = false, nil
	status, body := getAccess(t, "/api/access?namespace=team-a")
	if status != http.StatusOK || body["available"] != false || body["kinds"] != nil || body["reason"] == "" {
		t.Fatalf("standalone: status = %d, body = %v", status, body)
	}

	// A cluster that cannot be asked is also unavailable, with the reason.
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "selfsubjectrulesreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	k8sMode, k8sCoreClient = true, client
	status, body = getAccess(t, "/api/access?namespace=team-a")
	if status != http.StatusOK || body["available"] != false || body["kinds"] != nil {
		t.Fatalf("unreachable: status = %d, body = %v", status, body)
	}
	if reason, _ := body["reason"].(string); !strings.Contains(reason, "connection refused") {
		t.Fatalf("reason = %q", reason)
	}
}

func TestStudioAccessRejectsAnInvalidOrMissingNamespace(t *testing.T) {
	useAccessCluster(t, nil, func(authorizationv1.ResourceAttributes) bool { return true })
	for _, target := range []string{"/api/access", "/api/access?namespace=", "/api/access?namespace=Team_A", "/api/access?namespace=a/b", "/api/access?namespace=" + strings.Repeat("a", 64)} {
		recorder := httptest.NewRecorder()
		handleStudioAccess(recorder, httptest.NewRequest(http.MethodGet, target, nil))
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", target, recorder.Code)
		}
	}
}

func TestStudioAccessIsRegisteredOnTheStudioServerAndNeverCarriesCredentials(t *testing.T) {
	useAccessCluster(t, &authorizationv1.SubjectRulesReviewStatus{}, func(authorizationv1.ResourceAttributes) bool { return false })
	mux := http.NewServeMux()
	registerStudioAccessAPI(mux)
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/access?namespace=team-a", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	for _, forbidden := range []string{"token", "Bearer", "password", "client-key"} {
		if strings.Contains(recorder.Body.String(), forbidden) {
			t.Errorf("the response mentions %q", forbidden)
		}
	}
	post := httptest.NewRecorder()
	mux.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/api/access?namespace=team-a", nil))
	if post.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405: the endpoint only reads", post.Code)
	}
}
