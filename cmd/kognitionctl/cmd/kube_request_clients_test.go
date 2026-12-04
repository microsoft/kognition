// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
)

func fakeClients() (dynamic.Interface, kubernetes.Interface) {
	return dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), kubefake.NewSimpleClientset()
}

func TestKubeClientsPreferTheRequestsOwnAndFallBackToTheProcessOnlyLocally(t *testing.T) {
	processDyn, processCore := fakeClients()
	requestDyn, requestCore := fakeClients()
	previousDyn, previousCore, previousConfig, previousHosted := k8sDynClient, k8sCoreClient, k8sRESTConfig, hostedStudio
	t.Cleanup(func() {
		k8sDynClient, k8sCoreClient, k8sRESTConfig, hostedStudio = previousDyn, previousCore, previousConfig, previousHosted
	})
	k8sDynClient, k8sCoreClient, k8sRESTConfig = processDyn, processCore, &rest.Config{Host: "https://process"}

	local := context.Background()
	if kubeDyn(local) != processDyn || kubeCore(local) != processCore || kubeREST(local).Host != "https://process" {
		t.Fatal("a local request must use the process's own clients")
	}
	own := withKubeClients(local, &kubeClients{dyn: requestDyn, core: requestCore, rest: &rest.Config{Host: "https://person"}})
	if kubeDyn(own) != requestDyn || kubeCore(own) != requestCore || kubeREST(own).Host != "https://person" {
		t.Fatal("a request's own clients must win over the process's")
	}

	hostedStudio = true
	if kubeDyn(local) != nil || kubeCore(local) != nil || kubeREST(local) != nil {
		t.Fatal("a hosted request with no credential of its own must never use the process's clients")
	}
	if kubeDyn(own) != requestDyn {
		t.Fatal("a hosted request must use its own clients")
	}
}

func TestHostedDiscoveryIsSharedButAFailureIsNeverCached(t *testing.T) {
	var calls, fail atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if fail.Load() == 1 {
			http.Error(w, "token rejected", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"kind": "APIResourceList", "groupVersion": "kognition.dev/v1alpha1",
			"resources": []map[string]any{
				{"name": "agents", "namespaced": true, "kind": "Agent"},
				{"name": "agents/status", "namespaced": true, "kind": "Agent"},
				{"name": "modelclasses", "namespaced": false, "kind": "ModelClass"},
			},
		})
	}))
	defer server.Close()
	resetHostedDiscovery()
	t.Cleanup(resetHostedDiscovery)
	ctx := withKubeClients(context.Background(), &kubeClients{rest: &rest.Config{Host: server.URL}})
	now := time.Now()

	fail.Store(1)
	if _, _, err := hostedAvailableKognitionResources(ctx, now); err == nil {
		t.Fatal("a rejected discovery must be an error")
	}
	fail.Store(0)
	plural, scope, err := hostedAvailableKognitionResources(ctx, now)
	if err != nil || !plural["agents"] || plural["agents/status"] || !scope["agents"] || scope["modelclasses"] {
		t.Fatalf("one person's failed discovery was remembered for the next: %v %v %v", plural, scope, err)
	}
	before := calls.Load()
	if _, _, err := hostedAvailableKognitionResources(ctx, now.Add(time.Minute)); err != nil || calls.Load() != before {
		t.Fatalf("a success must be shared within the TTL (calls %d -> %d, err %v)", before, calls.Load(), err)
	}
	if _, _, err := hostedAvailableKognitionResources(ctx, now.Add(hostedDiscoveryTTL+time.Second)); err != nil || calls.Load() == before {
		t.Fatalf("a success must expire (calls %d, err %v)", calls.Load(), err)
	}
	if _, _, err := hostedAvailableKognitionResources(context.Background(), now.Add(time.Hour)); err == nil {
		t.Fatal("discovery with no credential of its own must fail")
	}
}

func TestHostedStudioDoesNotMakeOutboundToolCallsOnThePersonsBehalf(t *testing.T) {
	previous := hostedStudio
	t.Cleanup(func() { hostedStudio = previous })
	hostedStudio = true

	mux := http.NewServeMux()
	registerStudioInvokeAPI(mux)
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/api/invoke/tool/search"},
		{http.MethodGet, "/api/tools/search/schema"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(route.method, route.path, strings.NewReader(`{}`)))
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("%s %s = %d, want 501 so the Studio pod never calls a tool endpoint itself", route.method, route.path, rec.Code)
		}
	}
}
