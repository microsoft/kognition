// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kognition-ai/kognition/internal/studiohosted"
)

func TestHostedKubeRefusesAddressesThatAreNotHTTPS(t *testing.T) {
	for name, address := range map[string]string{
		"plain http":           "http://kubernetes.default.svc:443",
		"no scheme":            "kubernetes.default.svc:443",
		"another scheme":       "ftp://kubernetes.default.svc",
		"credentials in a URL": "https://admin:secret@kubernetes.default.svc",
		"no host":              "https://",
		"a relative path":      "/api",
	} {
		if _, err := newHostedKube(address, []byte("ca")); err == nil {
			t.Fatalf("%s: %q was accepted; every person's bearer token would cross it", name, address)
		}
	}
	if _, err := newHostedKube("https://kubernetes.default.svc:443", []byte("ca")); err != nil {
		t.Fatalf("a valid https address was refused: %v", err)
	}
	if _, err := newHostedKube("https://[fd00::1]:6443", []byte("ca")); err != nil {
		t.Fatalf("an https IPv6 address was refused: %v", err)
	}
}

func TestHostedKubeFromFlagsAppliesTheHTTPSRule(t *testing.T) {
	ca := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(ca, []byte("ca"), 0o600); err != nil {
		t.Fatal(err)
	}
	previousServer, previousCA := hostedKubeAPIServer, hostedKubeCAFile
	t.Cleanup(func() { hostedKubeAPIServer, hostedKubeCAFile = previousServer, previousCA })
	hostedKubeCAFile = ca

	hostedKubeAPIServer = "http://kubernetes.default.svc"
	if _, err := hostedKubeFromFlags(); err == nil {
		t.Fatal("--kube-api-server=http://... was accepted")
	}
	hostedKubeAPIServer = ""
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "443")
	kube, err := hostedKubeFromFlags()
	if err != nil || kube.host != "https://10.0.0.1:443" {
		t.Fatalf("the in-cluster address = %q, %v; want https://10.0.0.1:443", kube.host, err)
	}
}

// fakePerson is a signed-in person whose token changes and whose session can end.
type fakePerson struct {
	mu    sync.Mutex
	token string
	err   error
	asked int
	ended int
}

func (p *fakePerson) Bearer(context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked++
	if p.err != nil {
		return "", p.err
	}
	return p.token, nil
}

func (p *fakePerson) End() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ended++
}

func (p *fakePerson) set(token string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.token, p.err = token, err
}

func TestHostedClientsResolveThePersonsTokenForEveryRequest(t *testing.T) {
	api := newFakeKubeAPI(t)
	person := &fakePerson{token: "token-1"}
	cfg := (hostedKube{host: api.URL, caData: api.caPEM()}).restConfig(person)
	core, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	list := func() error { _, err := core.CoreV1().Namespaces().List(ctx, metav1.ListOptions{}); return err }

	if err := list(); err != nil {
		t.Fatal(err)
	}
	// The token is renewed while a long request is still running: the next call to the
	// cluster must carry the renewed one, not the one the request started with.
	person.set("token-2", nil)
	if err := list(); err != nil {
		t.Fatal(err)
	}
	calls := api.recorded()
	if len(calls) != 2 || calls[0].rawAuthorization != "Bearer token-1" || calls[1].rawAuthorization != "Bearer token-2" {
		t.Fatalf("authorization per call = %+v, want token-1 then token-2", calls)
	}

	// Once the session has ended nothing is sent at all.
	api.reset()
	person.set("", studiohosted.ErrSessionEnded)
	err = list()
	if !errors.Is(err, studiohosted.ErrSessionEnded) {
		t.Fatalf("a call after the session ended = %v, want the session-ended error", err)
	}
	if len(api.recorded()) != 0 {
		t.Fatal("a request was sent to the cluster after the session ended")
	}
}

func TestHostedClientsEndTheSessionWhenTheClusterRefusesTheToken(t *testing.T) {
	api := newFakeKubeAPI(t)
	api.setReject(true)
	person := &fakePerson{token: "token-1"}
	core, err := kubernetes.NewForConfig((hostedKube{host: api.URL, caData: api.caPEM()}).restConfig(person))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.CoreV1().Namespaces().List(context.Background(), metav1.ListOptions{}); !apierrors.IsUnauthorized(err) {
		t.Fatalf("err = %v, want Unauthorized", err)
	}
	if person.ended != 1 {
		t.Fatalf("the session was ended %d times, want once", person.ended)
	}
}

func TestChatStopsPollingAsSoonAsTheSessionEnds(t *testing.T) {
	for name, endErr := range map[string]error{
		"the cluster answers Unauthorized": apierrors.NewUnauthorized("token rejected"),
		"the session has ended":            fmt.Errorf("Get \"https://kube/apis\": %w", studiohosted.ErrSessionEnded),
	} {
		t.Run(name, func(t *testing.T) {
			client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
			polls := 0
			client.PrependReactor("get", "agents", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "kognition.dev/v1alpha1", "kind": "Agent", "metadata": map[string]any{"name": "researcher", "namespace": "team-a"}}}, nil
			})
			client.PrependReactor("create", "agentinstances", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, action.(k8stesting.CreateAction).GetObject(), nil
			})
			client.PrependReactor("get", "agentinstances", func(k8stesting.Action) (bool, runtime.Object, error) {
				polls++
				return true, nil, endErr
			})
			ctx, cancel := context.WithTimeout(withKubeClients(context.Background(), &kubeClients{dyn: client}), 4*time.Second)
			defer cancel()

			started := time.Now()
			_, err := invokeInteractiveAgentK8s(ctx, "team-a", "researcher", "hello", "", "studio")
			if err == nil {
				t.Fatal("chat succeeded")
			}
			if polls != 1 || time.Since(started) > 2*time.Second {
				t.Fatalf("polled %d times over %s; a rejected or ended session must stop the poll at once", polls, time.Since(started))
			}
		})
	}
}

func TestAnEndedSessionIsReportedAs401WithTheSignInHint(t *testing.T) {
	for name, err := range map[string]error{
		"direct":  studiohosted.ErrSessionEnded,
		"wrapped": fmt.Errorf("list agents: %w", studiohosted.ErrSessionEnded),
	} {
		rec := httptest.NewRecorder()
		writeErr(rec, err)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "sign in required") || !strings.Contains(rec.Body.String(), studiohosted.PathLogin) {
			t.Fatalf("%s: writeErr = %d %q, want 401 with the sign-in hint", name, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	writeErr(rec, apierrors.NewForbidden(schema.GroupResource{Resource: "agents"}, "a", errors.New("no")))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a Forbidden = %d, want it relayed unchanged", rec.Code)
	}
}
