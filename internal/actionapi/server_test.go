// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericrequest "k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

type serverFixture struct {
	server     *httptest.Server
	serverCA   *testCA
	aggregator tls.Certificate
	guard      *Guard
	source     *fakeConfigMaps
	metrics    *Metrics
	logs       *logRecorder
}

// allowEverything is the authorizer the handler tests use when authorization is not what they test.
var allowEverything = authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
	return authorizer.DecisionAllow, "", nil
})

// newServerFixture serves the action API handler over TLS with a ready guard, and authorization
// that allows everything.
func newServerFixture(t *testing.T, resources http.Handler) *serverFixture {
	t.Helper()
	return newServerFixtureWith(t, resources, allowEverything)
}

// newServerFixtureWith serves the handler with the given authorizer; nil leaves it unset.
func newServerFixtureWith(t *testing.T, resources http.Handler, authz authorizer.Authorizer) *serverFixture {
	t.Helper()
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	logs := newLogRecorder()
	source := &fakeConfigMaps{cm: platformConfigMap(proxy, client, map[string]string{keyUIDHeaders: `["X-Remote-Uid"]`})}
	guard, err := NewGuard(source, Settings{}, GuardOptions{PollInterval: 20 * time.Millisecond, Logger: logs.logger()})
	if err != nil {
		t.Fatal(err)
	}
	if err := guard.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	metrics := NewMetrics()
	handler := NewHandler(ServerOptions{Guard: guard, Logger: logs.logger(), Metrics: metrics, Resources: resources, Authorizer: authz})
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{serverCA.serverCertificate(t)}, ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	return &serverFixture{server: server, serverCA: serverCA, aggregator: proxy.clientCertificate(t, "front-proxy-client"), guard: guard, source: source, metrics: metrics, logs: logs}
}

// httpResult is the part of a response the tests look at, with the body already read and closed.
type httpResult struct {
	StatusCode int
	Header     http.Header
}

func (f *serverFixture) do(t *testing.T, method, path string, authenticated bool, body string) (httpResult, []byte) {
	t.Helper()
	config := &tls.Config{RootCAs: f.serverCA.pool(), MinVersion: tls.VersionTLS12}
	if authenticated {
		config.Certificates = []tls.Certificate{f.aggregator}
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: config}, Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	request, err := http.NewRequest(method, f.server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if authenticated {
		request.Header.Set("X-Remote-User", "alice@example.com")
		request.Header.Set("X-Remote-Uid", "uid-1")
		request.Header.Add("X-Remote-Group", "team-a")
		request.Header.Set("X-Remote-Extra-Scope", "read")
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return httpResult{StatusCode: response.StatusCode, Header: response.Header}, raw
}

func decodeStatus(t *testing.T, raw []byte) metav1.Status {
	t.Helper()
	var status metav1.Status
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatalf("the body is not a Status: %v\n%s", err, raw)
	}
	if status.Kind != "Status" || status.APIVersion != "v1" || status.Status != metav1.StatusFailure {
		t.Fatalf("not a failure Status: %+v", status)
	}
	return status
}

func TestHandlerAnswersADeadGuardBeforeAnything(t *testing.T) {
	f := newServerFixture(t, nil)
	f.source.set(nil, nil)
	if err := f.guard.Refresh(context.Background()); err == nil {
		t.Fatal("the platform must be refused")
	}
	for _, authenticated := range []bool{false, true} {
		response, raw := f.do(t, http.MethodGet, groupVersionPath, authenticated, "")
		if response.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("authenticated=%v: status = %d, want 503", authenticated, response.StatusCode)
		}
		status := decodeStatus(t, raw)
		if status.Code != http.StatusServiceUnavailable || status.Reason != metav1.StatusReasonServiceUnavailable {
			t.Errorf("status = %+v", status)
		}
		// The cause is for the operator, in the logs and on the probe listener. A caller, who may be
		// anyone with a network path, learns only that the server is not ready.
		if strings.Contains(string(raw), "ConfigMap") || strings.Contains(string(raw), "requestheader") {
			t.Errorf("the response discloses the platform state: %s", raw)
		}
	}
}

func TestHandlerRefusesUnauthenticatedRequestsWithAStatus(t *testing.T) {
	f := newServerFixture(t, nil)
	for _, path := range []string{"/apis", groupVersionPath, "/apis/" + accesscatalog.ActionAPIGroup, groupVersionPath + "/namespaces/team-a/agentinvocations", "/nowhere"} {
		response, raw := f.do(t, http.MethodGet, path, false, "")
		if response.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401 (an unknown path must not be told apart from a known one without credentials)", path, response.StatusCode)
		}
		if status := decodeStatus(t, raw); status.Reason != metav1.StatusReasonUnauthorized {
			t.Errorf("%s: reason = %q", path, status.Reason)
		}
	}
}

func TestHandlerServesDiscoveryToAuthenticatedCallers(t *testing.T) {
	f := newServerFixture(t, nil)

	t.Run("the group list", func(t *testing.T) {
		response, raw := f.do(t, http.MethodGet, "/apis", true, "")
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d: %s", response.StatusCode, raw)
		}
		var groups metav1.APIGroupList
		if err := json.Unmarshal(raw, &groups); err != nil {
			t.Fatal(err)
		}
		if groups.Kind != "APIGroupList" || len(groups.Groups) != 1 || groups.Groups[0].Name != accesscatalog.ActionAPIGroup {
			t.Fatalf("groups = %+v", groups)
		}
		if groups.Groups[0].PreferredVersion.GroupVersion != accesscatalog.ActionAPIGroup+"/v1alpha1" {
			t.Errorf("preferred version = %+v", groups.Groups[0].PreferredVersion)
		}
	})

	t.Run("the group", func(t *testing.T) {
		response, raw := f.do(t, http.MethodGet, "/apis/"+accesscatalog.ActionAPIGroup, true, "")
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d: %s", response.StatusCode, raw)
		}
		var group metav1.APIGroup
		if err := json.Unmarshal(raw, &group); err != nil {
			t.Fatal(err)
		}
		if group.Kind != "APIGroup" || group.Name != accesscatalog.ActionAPIGroup || len(group.Versions) != 1 {
			t.Fatalf("group = %+v", group)
		}
	})

	t.Run("the resources are exactly the catalog's actions and verbs", func(t *testing.T) {
		response, raw := f.do(t, http.MethodGet, groupVersionPath, true, "")
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d: %s", response.StatusCode, raw)
		}
		var list metav1.APIResourceList
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatal(err)
		}
		if list.Kind != "APIResourceList" || list.GroupVersion != accesscatalog.ActionAPIGroup+"/v1alpha1" {
			t.Fatalf("list = %+v", list)
		}
		catalog := accesscatalog.Default()
		if len(list.APIResources) != len(catalog.Actions) {
			t.Fatalf("served %d resources, the catalog has %d actions", len(list.APIResources), len(catalog.Actions))
		}
		for _, action := range catalog.Actions {
			var served *metav1.APIResource
			for i := range list.APIResources {
				if list.APIResources[i].Name == action.Resource {
					served = &list.APIResources[i]
				}
			}
			if served == nil {
				t.Errorf("the catalog's %s is not served", action.Resource)
				continue
			}
			if !served.Namespaced || served.Kind != action.Name {
				t.Errorf("%s = %+v", action.Resource, *served)
			}
			if got, want := strings.Join(canonical(served.Verbs), ","), strings.Join(canonical(action.Verbs), ","); got != want {
				t.Errorf("%s verbs = %s, the catalog's are %s", action.Resource, got, want)
			}
		}
	})

	t.Run("discovery is read-only", func(t *testing.T) {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			response, raw := f.do(t, method, groupVersionPath, true, "{}")
			if response.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("%s status = %d, want 405: %s", method, response.StatusCode, raw)
			}
		}
	})
}

// Until the action handlers land, an authenticated request for an action is answered with
// 501 and does nothing. An unknown resource is a 404, and the shape of the path is checked.
func TestHandlerAnswersActionsWith501UntilTheyAreImplemented(t *testing.T) {
	f := newServerFixture(t, nil)
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodPost, groupVersionPath + "/namespaces/team-a/agentinvocations", http.StatusNotImplemented},
		{http.MethodGet, groupVersionPath + "/namespaces/team-a/agentinvocations/run-1", http.StatusNotImplemented},
		{http.MethodPost, groupVersionPath + "/namespaces/team-a/runtimeapprovaldecisions", http.StatusNotImplemented},
		{http.MethodPost, groupVersionPath + "/namespaces/team-a/runtimeapprovalreconciliations", http.StatusNotImplemented},
		{http.MethodPost, groupVersionPath + "/namespaces/team-a/agentinstances", http.StatusNotFound},
		{http.MethodPost, groupVersionPath + "/agentinvocations", http.StatusNotFound},
		{http.MethodPost, groupVersionPath + "/namespaces/team-a/agentinvocations/a/b", http.StatusNotFound},
		{http.MethodPost, groupVersionPath + "/namespaces//agentinvocations", http.StatusNotFound},
		{http.MethodGet, "/apis/kognition.dev/v1alpha1/namespaces/team-a/agents", http.StatusNotFound},
		{http.MethodGet, "/api/v1/namespaces", http.StatusNotFound},
		{http.MethodGet, "/", http.StatusNotFound},
	} {
		response, raw := f.do(t, tc.method, tc.path, true, `{"spec":{}}`)
		if response.StatusCode != tc.want {
			t.Errorf("%s %s: status = %d, want %d: %s", tc.method, tc.path, response.StatusCode, tc.want, raw)
			continue
		}
		decodeStatus(t, raw)
	}
}

// A later slice plugs the action handlers in here. They receive the authenticated user in the
// request context, the way every Kubernetes API handler does, and never a header.
func TestHandlerPassesTheAuthenticatedIdentityToTheResourceHandler(t *testing.T) {
	type seen struct {
		name, uid string
		groups    []string
		extra     map[string][]string
		headers   []string
		path      string
	}
	got := make(chan seen, 1)
	f := newServerFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := genericrequest.UserFrom(r.Context())
		if !ok {
			t.Error("the request context carries no user")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		got <- seen{user.GetName(), user.GetUID(), user.GetGroups(), user.GetExtra(), remoteHeaders(r.Header), r.URL.Path}
		w.WriteHeader(http.StatusAccepted)
	}))
	response, _ := f.do(t, http.MethodPost, groupVersionPath+"/namespaces/team-a/agentinvocations", true, `{}`)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d", response.StatusCode)
	}
	select {
	case s := <-got:
		if s.name != "alice@example.com" || s.uid != "uid-1" {
			t.Errorf("identity = %q / %q", s.name, s.uid)
		}
		if !contains(s.groups, "team-a") || !contains(s.groups, "system:authenticated") {
			t.Errorf("groups = %v", s.groups)
		}
		if got := s.extra["scope"]; len(got) != 1 || got[0] != "read" {
			t.Errorf("extra = %v", s.extra)
		}
		if len(s.headers) != 0 {
			t.Errorf("the handler still sees identity headers: %v", s.headers)
		}
	default:
		t.Fatal("the resource handler was not called")
	}

	// A refused request never reaches the resource handler.
	got2 := make(chan struct{}, 1)
	g := newServerFixture(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { got2 <- struct{}{} }))
	g.do(t, http.MethodPost, groupVersionPath+"/namespaces/team-a/agentinvocations", false, `{}`)
	select {
	case <-got2:
		t.Fatal("an unauthenticated request reached the resource handler")
	default:
	}
	// Only requests for a known resource reach it.
	g.do(t, http.MethodPost, groupVersionPath+"/namespaces/team-a/agentinstances", true, `{}`)
	select {
	case <-got2:
		t.Fatal("a request for an unknown resource reached the resource handler")
	default:
	}
}

func TestHandlerCountsRefusals(t *testing.T) {
	f := newServerFixture(t, nil)
	f.do(t, http.MethodGet, groupVersionPath, false, "")
	f.source.set(nil, nil)
	_ = f.guard.Refresh(context.Background())
	f.do(t, http.MethodGet, groupVersionPath, true, "")

	probe := httptest.NewServer(NewProbeHandler(f.guard, f.metrics))
	defer probe.Close()
	response, err := http.Get(probe.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	for _, want := range []string{
		`kognition_action_api_requests_refused_total{reason="unauthenticated"} 1`,
		`kognition_action_api_requests_refused_total{reason="not_ready"} 1`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("metrics lack %q:\n%s", want, raw)
		}
	}
	if strings.Contains(string(raw), "alice") {
		t.Error("metrics carry an identity")
	}
}

func TestMetricsReportWhetherThePlatformIsTrusted(t *testing.T) {
	f := newServerFixture(t, nil)
	probe := httptest.NewServer(NewProbeHandler(f.guard, f.metrics))
	defer probe.Close()
	scrape := func() string {
		response, err := http.Get(probe.URL + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		raw, _ := io.ReadAll(response.Body)
		return string(raw)
	}
	// A replica that does not trust the platform is not ready, so the aggregator stops routing to it
	// and no request ever increments a counter. Only a state metric can say it persists.
	if body := scrape(); !strings.Contains(body, "kognition_action_api_platform_trusted 1") {
		t.Errorf("a trusted platform is not reported:\n%s", body)
	}
	f.source.set(nil, nil)
	_ = f.guard.Refresh(context.Background())
	if body := scrape(); !strings.Contains(body, "kognition_action_api_platform_trusted 0") {
		t.Errorf("a platform that is no longer trusted is not reported:\n%s", body)
	}
	// Serving a second probe handler from the same metrics must not register the gauge twice.
	other := httptest.NewServer(NewProbeHandler(f.guard, f.metrics))
	defer other.Close()
}

func TestProbeHandler(t *testing.T) {
	f := newServerFixture(t, nil)
	probe := httptest.NewServer(NewProbeHandler(f.guard, f.metrics))
	defer probe.Close()
	get := func(path string) (int, string) {
		response, err := http.Get(probe.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		raw, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(raw)
	}

	if code, _ := get("/livez"); code != http.StatusOK {
		t.Errorf("/livez = %d", code)
	}
	if code, _ := get("/readyz"); code != http.StatusOK {
		t.Errorf("/readyz = %d while the platform is trusted", code)
	}
	f.source.set(nil, nil)
	_ = f.guard.Refresh(context.Background())
	if code, _ := get("/livez"); code != http.StatusOK {
		t.Errorf("/livez = %d: a refused platform must not make the kubelet restart the pod", code)
	}
	code, body := get("/readyz")
	if code != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d while the ConfigMap is gone, want 503", code)
	}
	if !strings.Contains(body, "ConfigMap") {
		t.Errorf("/readyz must say why, on the internal listener: %q", body)
	}
	// The probe listener serves nothing else: it has no authentication.
	for _, path := range []string{"/apis", groupVersionPath, "/", "/debug/pprof/"} {
		if code, _ := get(path); code != http.StatusNotFound {
			t.Errorf("%s = %d on the probe listener, want 404", path, code)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		request, _ := http.NewRequest(method, probe.URL+"/readyz", nil)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s /readyz = %d, want 405", method, response.StatusCode)
		}
	}
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return listener
}

// secureBinder stands in for binding the main port. Serve must call it only once the platform is
// trusted, so what it records is what the main listener's existence says about the server.
type secureBinder struct {
	t        *testing.T
	guard    *Guard
	mu       sync.Mutex
	calls    int
	trusted  bool
	listener net.Listener
	bound    chan struct{}
}

func newSecureBinder(t *testing.T, guard *Guard) *secureBinder {
	return &secureBinder{t: t, guard: guard, bound: make(chan struct{})}
}

func (b *secureBinder) listen() (net.Listener, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls++
	b.trusted = b.guard.Ready() == nil
	b.listener = listen(b.t)
	close(b.bound)
	return b.listener, nil
}

func (b *secureBinder) callCount() (int, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls, b.trusted
}

func (b *secureBinder) address(t *testing.T) string {
	select {
	case <-b.bound:
	case <-time.After(10 * time.Second):
		t.Fatal("the main listener was never bound")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.listener.Addr().String()
}

// Serve starts the probe listener first, so the kubelet can see the pod while it waits for the
// platform, and binds the main port only once the platform is trusted: until then a connection
// to it is refused and does not sit in a backlog. It refuses to start, and says why, when the
// platform is never trusted.
func TestServeRefusesToStartWithoutATrustedPlatform(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	source := &fakeConfigMaps{cm: platformConfigMap(proxy, client, map[string]string{keyRequestHeaderCA: "-"})}
	guard, err := NewGuard(source, Settings{}, GuardOptions{PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	serverCert := serverCA.serverCertificate(t)
	binder := newSecureBinder(t, guard)
	err = Serve(context.Background(), ServeConfig{
		ListenSecure: binder.listen, ProbeListener: listen(t), Guard: guard, Authorizer: allowEverything, ReadyTimeout: 1500 * time.Millisecond,
		Certificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &serverCert, nil },
	})
	if err == nil || !strings.Contains(err.Error(), keyRequestHeaderCA) {
		t.Fatalf("Serve must refuse to start and name the missing key, got %v", err)
	}
	if calls, _ := binder.callCount(); calls != 0 {
		t.Fatalf("the main port was bound %d times although the platform was never trusted", calls)
	}
}

func TestServeServesBothListenersAndStopsOnCancel(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	source := &fakeConfigMaps{cm: platformConfigMap(proxy, client, nil)}
	guard, err := NewGuard(source, Settings{}, GuardOptions{PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	serverCert := serverCA.serverCertificate(t)
	binder, probeListener := newSecureBinder(t, guard), listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ServeConfig{
			ListenSecure: binder.listen, ProbeListener: probeListener, Guard: guard, Authorizer: allowEverything, ReadyTimeout: 5 * time.Second,
			Certificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &serverCert, nil },
		})
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		response, err := http.Get("http://" + probeListener.Addr().String() + "/readyz")
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server never became ready: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	aggregator := proxy.clientCertificate(t, "front-proxy-client")
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: serverCA.pool(), Certificates: []tls.Certificate{aggregator}, MinVersion: tls.VersionTLS12}}
	defer transport.CloseIdleConnections()
	request, _ := http.NewRequest(http.MethodGet, "https://"+binder.address(t)+groupVersionPath, nil)
	request.Header.Set("X-Remote-User", "alice")
	response, err := (&http.Client{Transport: transport, Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("discovery through the real listener = %d", response.StatusCode)
	}

	if calls, trusted := binder.callCount(); calls != 1 || !trusted {
		t.Fatalf("the main port must be bound once, after the platform is trusted: calls=%d trusted=%v", calls, trusted)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a clean shutdown returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not stop after cancellation")
	}
}

// Shutdown must not change what the guard trusts. A refresh cut short by SIGTERM says nothing
// about the platform, and the requests still in flight during the drain are judged on the trust
// they started with.
// While the main server drains a request that is still in flight, the guard keeps polling: the
// request is judged on a current trust, and a platform change during the drain still takes effect.
// This fails if the guard is stopped with the shutdown signal instead of after the drain.
func TestServeKeepsPollingWhileARequestIsInFlight(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	source := &fakeConfigMaps{cm: platformConfigMap(proxy, client, nil)}
	guard, err := NewGuard(source, Settings{}, GuardOptions{PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	serverCert := serverCA.serverCertificate(t)
	binder, probeListener := newSecureBinder(t, guard), listen(t)
	started, release := make(chan struct{}), make(chan struct{})
	inFlight := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusAccepted)
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ServeConfig{
			ListenSecure: binder.listen, ProbeListener: probeListener, Guard: guard, Authorizer: allowEverything, Resources: inFlight, ReadyTimeout: 5 * time.Second,
			Certificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &serverCert, nil },
		})
	}()
	address := binder.address(t)

	aggregator := proxy.clientCertificate(t, "front-proxy-client")
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: serverCA.pool(), Certificates: []tls.Certificate{aggregator}, MinVersion: tls.VersionTLS12}}
	defer transport.CloseIdleConnections()
	status := make(chan int, 1)
	go func() {
		request, _ := http.NewRequest(http.MethodPost, "https://"+address+groupVersionPath+"/namespaces/team-a/agentinvocations", strings.NewReader("{}"))
		request.Header.Set("X-Remote-User", "alice")
		response, err := (&http.Client{Transport: transport, Timeout: 20 * time.Second}).Do(request)
		if err != nil {
			status <- -1
			return
		}
		response.Body.Close()
		status <- response.StatusCode
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached the handler")
	}

	cancel() // the shutdown signal, with a request in flight
	before := source.readCount()
	deadline := time.Now().Add(5 * time.Second)
	for source.readCount() < before+3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if source.readCount() < before+3 {
		t.Fatal("the guard stopped polling when the shutdown began, while a request was still being drained")
	}
	select {
	case err := <-done:
		t.Fatalf("Serve returned (%v) before the in-flight request finished", err)
	default:
	}

	close(release)
	if got := <-status; got != http.StatusAccepted {
		t.Fatalf("the in-flight request ended with %d: the drain cut it short", got)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a clean shutdown returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not stop after the request finished")
	}
}

// A request that outlasts the shutdown grace period must not keep the process alive or the
// connection open after Serve returns: the graceful drain gives up, the server is closed, and the
// request's context ends.
func TestServeClosesConnectionsThatOutlastTheGracePeriod(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	guard, err := NewGuard(&fakeConfigMaps{cm: platformConfigMap(proxy, client, nil)}, Settings{}, GuardOptions{PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	serverCert := serverCA.serverCertificate(t)
	binder, probeListener := newSecureBinder(t, guard), listen(t)
	started, handlerEnded := make(chan struct{}), make(chan struct{})
	stuck := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // a handler reads its body, which is also what lets net/http notice a closed connection
		close(started)
		<-r.Context().Done() // a slow client: the request never completes by itself
		close(handlerEnded)
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ServeConfig{
			ListenSecure: binder.listen, ProbeListener: probeListener, Guard: guard, Authorizer: allowEverything, Resources: stuck, ReadyTimeout: 5 * time.Second,
			ShutdownGrace: 200 * time.Millisecond,
			Certificate:   func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &serverCert, nil },
		})
	}()
	address := binder.address(t)

	aggregator := proxy.clientCertificate(t, "front-proxy-client")
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: serverCA.pool(), Certificates: []tls.Certificate{aggregator}, MinVersion: tls.VersionTLS12}}
	defer transport.CloseIdleConnections()
	clientDone := make(chan error, 1)
	go func() {
		request, _ := http.NewRequest(http.MethodPost, "https://"+address+groupVersionPath+"/namespaces/team-a/agentinvocations", strings.NewReader("{}"))
		request.Header.Set("X-Remote-User", "alice")
		response, err := (&http.Client{Transport: transport, Timeout: 30 * time.Second}).Do(request)
		if err == nil {
			response.Body.Close()
		}
		clientDone <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached the handler")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a shutdown returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after the grace period")
	}
	select {
	case <-handlerEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("the request outlived Serve: the connection was not closed when the grace period ran out")
	}
	select {
	case err := <-clientDone:
		if err == nil {
			t.Fatal("the client got a response from a request that should have been cut off")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the client connection is still open after Serve returned")
	}
}

func TestServeReportsAMainListenerThatCannotBind(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	guard, err := NewGuard(&fakeConfigMaps{cm: platformConfigMap(proxy, client, nil)}, Settings{}, GuardOptions{PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	serverCert := serverCA.serverCertificate(t)
	probeListener := listen(t)
	err = Serve(context.Background(), ServeConfig{
		ListenSecure:  func() (net.Listener, error) { return nil, errors.New("address already in use") },
		ProbeListener: probeListener, Guard: guard, Authorizer: allowEverything, ReadyTimeout: 5 * time.Second,
		Certificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &serverCert, nil },
	})
	if err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Fatalf("Serve must report why the main listener could not bind, got %v", err)
	}
	if conn, dialErr := net.DialTimeout("tcp", probeListener.Addr().String(), 200*time.Millisecond); dialErr == nil {
		conn.Close()
		t.Fatal("the probe listener is still open after Serve returned")
	}
}

func TestServeStopsWhenTheProbeListenerDies(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	guard, err := NewGuard(&fakeConfigMaps{cm: platformConfigMap(proxy, client, nil)}, Settings{}, GuardOptions{PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	serverCert := serverCA.serverCertificate(t)
	binder, probeListener := newSecureBinder(t, guard), listen(t)
	done := make(chan error, 1)
	go func() {
		done <- Serve(context.Background(), ServeConfig{
			ListenSecure: binder.listen, ProbeListener: probeListener, Guard: guard, Authorizer: allowEverything, ReadyTimeout: 5 * time.Second,
			Certificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &serverCert, nil },
		})
	}()
	binder.address(t)
	_ = probeListener.Close() // the probe listener fails underneath the server
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "probe listener") {
			t.Fatalf("want an error naming the probe listener, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve kept running without its probe listener: the kubelet could no longer see it")
	}
}

func TestServeClosesTheProbeListenerItIsHandedWhenTheConfigIsInvalid(t *testing.T) {
	probeListener := listen(t)
	if err := Serve(context.Background(), ServeConfig{ProbeListener: probeListener}); err == nil {
		t.Fatal("an incomplete configuration must be refused")
	}
	if conn, err := net.DialTimeout("tcp", probeListener.Addr().String(), 200*time.Millisecond); err == nil {
		conn.Close()
		t.Fatal("the probe listener was left open")
	}
}

// The probe listener has no authentication, so a host with a network path must not be able to
// hold idle connections open for ever.
func TestProbeServerClosesIdleConnections(t *testing.T) {
	proxy, client := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca")
	guard, err := NewGuard(&fakeConfigMaps{cm: platformConfigMap(proxy, client, nil)}, Settings{}, GuardOptions{PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	server := newProbeServer(guard, nil)
	if server.IdleTimeout <= 0 || server.ReadTimeout <= 0 || server.ReadHeaderTimeout <= 0 {
		t.Fatalf("the probe server has no timeouts: %+v", server)
	}
}

func TestServeKeepsTheTrustWhileItDrains(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	source := &fakeConfigMaps{cm: platformConfigMap(proxy, client, nil), hanging: make(chan struct{}, 1)}
	guard, err := NewGuard(source, Settings{}, GuardOptions{PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	serverCert := serverCA.serverCertificate(t)
	binder, probeListener := newSecureBinder(t, guard), listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ServeConfig{
			ListenSecure: binder.listen, ProbeListener: probeListener, Guard: guard, Authorizer: allowEverything, ReadyTimeout: 5 * time.Second,
			Certificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &serverCert, nil },
		})
	}()
	binder.address(t) // the platform is trusted and the main listener is up

	source.setHang(true) // the next poll is in flight, as it would be at the moment of a SIGTERM
	select {
	case <-source.hanging:
	case <-time.After(5 * time.Second):
		t.Fatal("the guard never polled")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a clean shutdown returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not stop after cancellation")
	}
	if err := guard.Ready(); err != nil {
		t.Fatalf("shutdown made the guard not-ready: %v", err)
	}
}

// While the platform is not trusted every request is refused, and the cause is logged when the
// trust changes, not once per request: anyone with a network path could otherwise fill the logs.
func TestHandlerDoesNotLogOncePerRefusedRequest(t *testing.T) {
	f := newServerFixture(t, nil)
	f.source.set(nil, nil)
	_ = f.guard.Refresh(context.Background())
	before := len(f.logs.all())
	for i := 0; i < 25; i++ {
		f.do(t, http.MethodGet, groupVersionPath, false, "")
	}
	if got := len(f.logs.all()) - before; got != 0 {
		t.Fatalf("25 refused requests wrote %d log entries: %v", got, f.logs.all()[before:])
	}
}

// The serving certificate is read for every handshake, so a renewed certificate is used
// without a restart (the knowledge adapters do the same; ADR-0035 decision 13).
func TestServeReadsTheServingCertificateForEveryHandshake(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	source := &fakeConfigMaps{cm: platformConfigMap(proxy, client, nil)}
	guard, err := NewGuard(source, Settings{}, GuardOptions{PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	first, second := serverCA.serverCertificate(t), serverCA.serverCertificate(t)
	var current atomic.Pointer[tls.Certificate]
	var calls atomic.Int32
	current.Store(&first)
	binder, probeListener := newSecureBinder(t, guard), listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = Serve(ctx, ServeConfig{
			ListenSecure: binder.listen, ProbeListener: probeListener, Guard: guard, Authorizer: allowEverything, ReadyTimeout: 5 * time.Second,
			Certificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { calls.Add(1); return current.Load(), nil },
		})
	}()
	served := func() []byte {
		address := binder.address(t)
		deadline := time.Now().Add(5 * time.Second)
		for {
			conn, err := tls.Dial("tcp", address, &tls.Config{RootCAs: serverCA.pool(), ServerName: "localhost", MinVersion: tls.VersionTLS12})
			if err == nil {
				defer conn.Close()
				return conn.ConnectionState().PeerCertificates[0].Raw
			}
			if time.Now().After(deadline) {
				t.Fatalf("the listener never accepted: %v", err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if got := served(); string(got) != string(first.Certificate[0]) {
		t.Fatal("the first certificate was not served")
	}
	current.Store(&second)
	if got := served(); string(got) != string(second.Certificate[0]) {
		t.Fatal("the renewed certificate was not served without a restart")
	}
	if calls.Load() < 2 {
		t.Fatalf("the certificate getter was called %d times", calls.Load())
	}
}
