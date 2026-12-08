// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// fakeConfigMaps serves a scripted ConfigMap, or an error, and counts reads.
type fakeConfigMaps struct {
	mu      sync.Mutex
	cm      *corev1.ConfigMap
	err     error
	reads   int
	hang    bool          // a read blocks until its context ends, as a stalled connection does
	hanging chan struct{} // receives a value each time a read starts hanging
}

func (f *fakeConfigMaps) Get(ctx context.Context, namespace, name string) (*corev1.ConfigMap, error) {
	f.mu.Lock()
	f.reads++
	hang, hanging := f.hang, f.hanging
	f.mu.Unlock()
	if hang {
		if hanging != nil {
			select {
			case hanging <- struct{}{}:
			default:
			}
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if namespace != AuthenticationConfigMapNamespace || name != AuthenticationConfigMapName {
		return nil, errors.New("the guard read something other than the authentication ConfigMap")
	}
	if f.err != nil {
		return nil, f.err
	}
	if f.cm == nil {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, name)
	}
	return f.cm.DeepCopy(), nil
}

func (f *fakeConfigMaps) setHang(hang bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hang = hang
}

func (f *fakeConfigMaps) set(cm *corev1.ConfigMap, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cm, f.err = cm, err
}

func (f *fakeConfigMaps) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// proxyRequest sends a request through a real TLS handshake, presenting cert (or none), and
// returns the status the guard's authenticator produced and the identity it passed on.
type probeResult struct {
	code     int
	username string
	uid      string
	groups   []string
	extra    map[string][]string
	headers  http.Header
}

// serveAuthenticated serves the guard's authenticator behind a TLS listener that requests,
// but does not verify, a client certificate, as the action server does. The handler writes
// 200 with the identity or 401.
func serveAuthenticated(t *testing.T, guard *Guard, serverCA *testCA) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response, ok, err := guard.Authenticator().AuthenticateRequest(r)
		if err != nil || !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("X-Seen-User", response.User.GetName())
		w.Header().Set("X-Seen-UID", response.User.GetUID())
		w.Header().Set("X-Seen-Groups", strings.Join(response.User.GetGroups(), ","))
		w.Header().Set("X-Seen-Remaining-Remote-Headers", strings.Join(remoteHeaders(r.Header), ","))
		w.WriteHeader(http.StatusOK)
	}))
	serverCert := serverCA.serverCertificate(t)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}, ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func remoteHeaders(h http.Header) []string {
	var names []string
	for name := range h {
		if strings.HasPrefix(strings.ToLower(name), "x-remote-") {
			names = append(names, name)
		}
	}
	return names
}

func call(t *testing.T, server *httptest.Server, serverCA *testCA, cert *tls.Certificate, headers map[string]string) (int, http.Header) {
	t.Helper()
	config := &tls.Config{RootCAs: serverCA.pool(), MinVersion: tls.VersionTLS12}
	if cert != nil {
		config.Certificates = []tls.Certificate{*cert}
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: config}, Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	request, err := http.NewRequest(http.MethodGet, server.URL+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer response.Body.Close()
	return response.StatusCode, response.Header
}

var validIdentity = map[string]string{
	"X-Remote-User":        "alice@example.com",
	"X-Remote-Group":       "team-a",
	"X-Remote-Extra-Scope": "read",
}

func newReadyGuard(t *testing.T, cm *corev1.ConfigMap, settings Settings) (*Guard, *fakeConfigMaps) {
	t.Helper()
	source := &fakeConfigMaps{cm: cm}
	guard, err := NewGuard(source, settings, GuardOptions{PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if err := guard.Refresh(context.Background()); err != nil {
		t.Fatalf("the platform was refused: %v", err)
	}
	return guard, source
}

func TestGuardAuthenticatesOnlyWhatTheAggregatorProxied(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	guard, _ := newReadyGuard(t, platformConfigMap(proxy, client, map[string]string{keyUIDHeaders: `["X-Remote-Uid"]`}), Settings{})
	server := serveAuthenticated(t, guard, serverCA)

	aggregator := proxy.clientCertificate(t, "front-proxy-client")
	identity := map[string]string{"X-Remote-Uid": "uid-1"}
	for key, value := range validIdentity {
		identity[key] = value
	}

	t.Run("a verified aggregator certificate carries the identity through", func(t *testing.T) {
		code, headers := call(t, server, serverCA, &aggregator, identity)
		if code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
		if headers.Get("X-Seen-User") != "alice@example.com" || headers.Get("X-Seen-UID") != "uid-1" {
			t.Errorf("identity = %q / %q", headers.Get("X-Seen-User"), headers.Get("X-Seen-UID"))
		}
		groups := strings.Split(headers.Get("X-Seen-Groups"), ",")
		if !contains(groups, "team-a") {
			t.Errorf("groups = %v, want team-a", groups)
		}
		if remaining := headers.Get("X-Seen-Remaining-Remote-Headers"); remaining != "" {
			t.Errorf("identity headers must be removed once read, still present: %s", remaining)
		}
	})

	t.Run("a certificate from the client CA is not the aggregator, whatever the name", func(t *testing.T) {
		imposter := client.clientCertificate(t, "front-proxy-client")
		if code, _ := call(t, server, serverCA, &imposter, identity); code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401: a client-CA certificate must never carry an identity", code)
		}
	})

	t.Run("a certificate from the request-header CA with another name is refused", func(t *testing.T) {
		stranger := proxy.clientCertificate(t, "someone-else")
		if code, _ := call(t, server, serverCA, &stranger, identity); code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", code)
		}
	})

	t.Run("a certificate that is not a client certificate is refused", func(t *testing.T) {
		serverUsage := proxy.issue(t, "front-proxy-client", x509.ExtKeyUsageServerAuth)
		if code, _ := call(t, server, serverCA, &serverUsage, identity); code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", code)
		}
	})

	t.Run("identity headers without a certificate are ignored", func(t *testing.T) {
		if code, _ := call(t, server, serverCA, nil, identity); code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", code)
		}
	})

	t.Run("a bearer token and anonymous requests are not a way in", func(t *testing.T) {
		if code, _ := call(t, server, serverCA, nil, map[string]string{"Authorization": "Bearer abc"}); code != http.StatusUnauthorized {
			t.Fatalf("a bearer token status = %d, want 401", code)
		}
		if code, _ := call(t, server, serverCA, nil, nil); code != http.StatusUnauthorized {
			t.Fatalf("an anonymous request status = %d, want 401", code)
		}
		if code, _ := call(t, server, serverCA, &aggregator, map[string]string{"Authorization": "Bearer abc"}); code != http.StatusUnauthorized {
			t.Fatalf("a verified certificate without an identity header status = %d, want 401", code)
		}
	})
}

// The UID is read only from the header the ConfigMap publishes, unless the operator names it.
func TestGuardReadsTheUIDOnlyFromAPublishedOrConfiguredHeader(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	aggregator := proxy.clientCertificate(t, "front-proxy-client")
	identity := map[string]string{"X-Remote-User": "alice", "X-Remote-Uid": "uid-9"}

	for name, tc := range map[string]struct {
		published string
		settings  Settings
		want      string
	}{
		"not published, not configured": {published: "-", want: ""},
		"configured":                    {published: "-", settings: Settings{UIDHeader: "X-Remote-Uid"}, want: "uid-9"},
		"published":                     {published: `["X-Remote-Uid"]`, want: "uid-9"},
	} {
		t.Run(name, func(t *testing.T) {
			guard, _ := newReadyGuard(t, platformConfigMap(proxy, client, map[string]string{keyUIDHeaders: tc.published}), tc.settings)
			server := serveAuthenticated(t, guard, serverCA)
			code, headers := call(t, server, serverCA, &aggregator, identity)
			if code != http.StatusOK {
				t.Fatalf("status = %d", code)
			}
			if got := headers.Get("X-Seen-UID"); got != tc.want {
				t.Errorf("UID = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGuardIsNotReadyUntilItHasLoadedAValidPlatform(t *testing.T) {
	proxy, client := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca")
	source := &fakeConfigMaps{cm: platformConfigMap(proxy, client, nil)}
	guard, err := NewGuard(source, Settings{}, GuardOptions{PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if err := guard.Ready(); err == nil || !strings.Contains(err.Error(), "not loaded") {
		t.Fatalf("before the first poll the guard must say it has not loaded the platform, got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go guard.Run(ctx)
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := guard.WaitReady(waitCtx); err != nil {
		t.Fatalf("the guard never became ready: %v", err)
	}
	if err := guard.Ready(); err != nil {
		t.Fatal(err)
	}
}

// WaitReady reports why the guard is not ready, so an operator reads the cause in the
// startup failure and not only that the server timed out.
func TestWaitReadyReportsTheRefusal(t *testing.T) {
	proxy, client := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca")
	source := &fakeConfigMaps{cm: platformConfigMap(proxy, client, map[string]string{keyRequestHeaderCA: "-"})}
	guard, err := NewGuard(source, Settings{}, GuardOptions{PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	// Read once first, so the cause is in place however slowly the poll loop is scheduled.
	if err := guard.Refresh(context.Background()); err == nil {
		t.Fatal("the platform must be refused")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go guard.Run(ctx)
	waitCtx, waitCancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer waitCancel()
	err = guard.WaitReady(waitCtx)
	if err == nil || !strings.Contains(err.Error(), keyRequestHeaderCA) {
		t.Fatalf("WaitReady must report the refusal, got %v", err)
	}
}

// Identity headers are read from a verified aggregator request and then removed, and so is every
// other X-Remote-* header: a forged UID header the platform neither publishes nor the operator
// names is never read, and no later handler can mistake it for an identity.
func TestGuardRemovesEveryRemoteHeaderFromAnAuthenticatedRequest(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	guard, _ := newReadyGuard(t, platformConfigMap(proxy, client, map[string]string{keyUIDHeaders: "-"}), Settings{})
	server := serveAuthenticated(t, guard, serverCA)
	aggregator := proxy.clientCertificate(t, "front-proxy-client")

	code, headers := call(t, server, serverCA, &aggregator, map[string]string{
		"X-Remote-User": "alice", "X-Remote-Uid": "forged-uid", "X-Remote-Anything": "x", "X-Remote-Extra-Scope": "read",
	})
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if got := headers.Get("X-Seen-UID"); got != "" {
		t.Errorf("the UID = %q: an unpublished, unconfigured header must never be read", got)
	}
	if remaining := headers.Get("X-Seen-Remaining-Remote-Headers"); remaining != "" {
		t.Errorf("X-Remote-* headers survive authentication: %s", remaining)
	}
}

// A refresh that is cut short because the server is shutting down says nothing about the
// platform, so it must not change what the guard trusts.
func TestRefreshLeavesTheStateAloneWhenItsContextIsCancelled(t *testing.T) {
	proxy, client := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca")
	guard, source := newReadyGuard(t, platformConfigMap(proxy, client, nil), Settings{})
	source.setHang(true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := guard.Refresh(ctx); err == nil {
		t.Fatal("a cancelled refresh must say it did not complete")
	}
	if err := guard.Ready(); err != nil {
		t.Fatalf("a cancelled refresh made the guard not-ready: %v", err)
	}
}

// A stalled connection to the API server must not leave a stale trust in place: each read has a
// deadline, and a read that misses it is a failure like any other.
func TestGuardFailsClosedWhenTheReadStalls(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	source := &fakeConfigMaps{cm: platformConfigMap(proxy, client, nil)}
	guard, err := NewGuard(source, Settings{}, GuardOptions{PollInterval: 20 * time.Millisecond, ReadTimeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if err := guard.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	server := serveAuthenticated(t, guard, serverCA)
	aggregator := proxy.clientCertificate(t, "front-proxy-client")

	source.setHang(true)
	started := time.Now()
	if err := guard.Refresh(context.Background()); err == nil {
		t.Fatal("a stalled read must fail")
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the read took %s: it has no deadline", elapsed)
	}
	if guard.Ready() == nil {
		t.Fatal("the guard stayed ready on a trust it could not refresh")
	}
	if code, _ := call(t, server, serverCA, &aggregator, validIdentity); code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 while the platform cannot be read", code)
	}
	source.setHang(false)
	if err := guard.Refresh(context.Background()); err != nil {
		t.Fatalf("recovery: %v", err)
	}
}

// The library's dynamic request-header authenticator keeps the old CA in memory if the
// ConfigMap is deleted (kubernetes/kubernetes#140130), so it would go on accepting a request
// signed by the old CA. The guard polls the ConfigMap itself and fails closed.
func TestGuardRefusesWhenTheConfigMapDisappearsAndRecovers(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	cm := platformConfigMap(proxy, client, nil)
	guard, source := newReadyGuard(t, cm, Settings{})
	server := serveAuthenticated(t, guard, serverCA)
	aggregator := proxy.clientCertificate(t, "front-proxy-client")

	if code, _ := call(t, server, serverCA, &aggregator, validIdentity); code != http.StatusOK {
		t.Fatalf("baseline status = %d", code)
	}

	source.set(nil, nil) // the ConfigMap is deleted
	if err := guard.Refresh(context.Background()); err == nil {
		t.Fatal("a deleted ConfigMap must not be accepted")
	}
	if err := guard.Ready(); err == nil {
		t.Fatal("the guard must report not-ready after the ConfigMap is deleted")
	}
	if code, _ := call(t, server, serverCA, &aggregator, validIdentity); code != http.StatusUnauthorized {
		t.Fatalf("a request signed by the old CA was accepted after the ConfigMap was deleted: status %d", code)
	}

	source.set(cm, nil)
	if err := guard.Refresh(context.Background()); err != nil {
		t.Fatalf("restoring the ConfigMap must recover: %v", err)
	}
	if code, _ := call(t, server, serverCA, &aggregator, validIdentity); code != http.StatusOK {
		t.Fatalf("status after recovery = %d", code)
	}
}

func TestGuardRefusesWhenTheCAIsRemovedOrTheReadFails(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	cm := platformConfigMap(proxy, client, nil)
	aggregator := proxy.clientCertificate(t, "front-proxy-client")

	for name, break_ := range map[string]func(*fakeConfigMaps){
		"the request-header CA is removed": func(s *fakeConfigMaps) {
			s.set(platformConfigMap(proxy, client, map[string]string{keyRequestHeaderCA: "-"}), nil)
		},
		"the client CA becomes the same CA": func(s *fakeConfigMaps) { s.set(platformConfigMap(proxy, proxy, nil), nil) },
		"the API server returns an error":   func(s *fakeConfigMaps) { s.set(nil, errors.New("forbidden: access revoked")) },
		"the allowed names are emptied": func(s *fakeConfigMaps) {
			s.set(platformConfigMap(proxy, client, map[string]string{keyAllowedNames: `[]`}), nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			guard, source := newReadyGuard(t, cm, Settings{})
			server := serveAuthenticated(t, guard, serverCA)
			break_(source)
			if err := guard.Refresh(context.Background()); err == nil {
				t.Fatal("the change must be refused")
			}
			if guard.Ready() == nil {
				t.Fatal("the guard must be not-ready")
			}
			if code, _ := call(t, server, serverCA, &aggregator, validIdentity); code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 while the platform is refused", code)
			}
			source.set(cm, nil)
			if err := guard.Refresh(context.Background()); err != nil {
				t.Fatalf("recovery: %v", err)
			}
			if guard.Ready() != nil {
				t.Fatal("the guard must be ready again")
			}
		})
	}
}

func TestGuardFollowsARotationOfTheRequestHeaderCA(t *testing.T) {
	oldProxy, newProxy, client, serverCA := newTestCA(t, "old-proxy-ca"), newTestCA(t, "new-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	guard, source := newReadyGuard(t, platformConfigMap(oldProxy, client, nil), Settings{})
	server := serveAuthenticated(t, guard, serverCA)
	oldCert, newCert := oldProxy.clientCertificate(t, "front-proxy-client"), newProxy.clientCertificate(t, "front-proxy-client")

	if code, _ := call(t, server, serverCA, &oldCert, validIdentity); code != http.StatusOK {
		t.Fatalf("old CA before rotation: %d", code)
	}
	if code, _ := call(t, server, serverCA, &newCert, validIdentity); code != http.StatusUnauthorized {
		t.Fatalf("new CA before it is published: %d", code)
	}
	source.set(platformConfigMap(newProxy, client, nil), nil)
	if err := guard.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, _ := call(t, server, serverCA, &newCert, validIdentity); code != http.StatusOK {
		t.Fatalf("new CA after rotation: %d", code)
	}
	if code, _ := call(t, server, serverCA, &oldCert, validIdentity); code != http.StatusUnauthorized {
		t.Fatalf("old CA after rotation: %d, a withdrawn CA must stop working", code)
	}
}

// The CA and the names the platform publishes change together, and a request is judged against
// one snapshot of both: a certificate from the new CA with an old name, or from the old CA with
// a new name, is neither.
func TestGuardJudgesACertificateAgainstOneSnapshotOfCAAndNames(t *testing.T) {
	oldProxy, newProxy, client, serverCA := newTestCA(t, "old-proxy-ca"), newTestCA(t, "new-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	guard, source := newReadyGuard(t, platformConfigMap(oldProxy, client, map[string]string{keyAllowedNames: `["old-name"]`}), Settings{})
	server := serveAuthenticated(t, guard, serverCA)
	source.set(platformConfigMap(newProxy, client, map[string]string{keyAllowedNames: `["new-name"]`}), nil)
	if err := guard.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		ca   *testCA
		cn   string
		want int
	}{
		"the new CA with the new name": {newProxy, "new-name", http.StatusOK},
		"the new CA with the old name": {newProxy, "old-name", http.StatusUnauthorized},
		"the old CA with the new name": {oldProxy, "new-name", http.StatusUnauthorized},
		"the old CA with the old name": {oldProxy, "old-name", http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			cert := tc.ca.clientCertificate(t, tc.cn)
			if code, _ := call(t, server, serverCA, &cert, validIdentity); code != tc.want {
				t.Fatalf("status = %d, want %d", code, tc.want)
			}
		})
	}
}

func TestGuardRunPollsUntilCancelled(t *testing.T) {
	proxy, client := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca")
	source := &fakeConfigMaps{cm: platformConfigMap(proxy, client, nil)}
	guard, err := NewGuard(source, Settings{}, GuardOptions{PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { guard.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for source.readCount() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if source.readCount() < 3 {
		t.Fatalf("the guard polled %d times", source.readCount())
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}

func TestNewGuardRejectsBadSettings(t *testing.T) {
	source := &fakeConfigMaps{}
	if _, err := NewGuard(nil, Settings{}, GuardOptions{}); err == nil {
		t.Fatal("a guard needs a ConfigMap source")
	}
	if _, err := NewGuard(source, Settings{UIDHeader: "bad header"}, GuardOptions{}); err == nil {
		t.Fatal("an invalid UID header name must be refused at construction")
	}
	if _, err := NewGuard(source, Settings{}, GuardOptions{PollInterval: -time.Second}); err == nil {
		t.Fatal("a negative poll interval must be refused")
	}
}

// With any-name accepted, the server logs the common name of the first verified aggregator
// connection (the name of a certificate, never an identity header), so the operator can pin it.
func TestGuardLogsTheFirstAggregatorNameWhenAnyNameIsAccepted(t *testing.T) {
	proxy, client, serverCA := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca"), newTestCA(t, "serving-ca")
	logs := newLogRecorder()
	source := &fakeConfigMaps{cm: platformConfigMap(proxy, client, map[string]string{keyAllowedNames: `[]`})}
	guard, err := NewGuard(source, Settings{AcceptAnyName: true}, GuardOptions{PollInterval: 20 * time.Millisecond, Logger: logs.logger()})
	if err != nil {
		t.Fatal(err)
	}
	if err := guard.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	server := serveAuthenticated(t, guard, serverCA)
	aggregator := proxy.clientCertificate(t, "kube-aggregator")
	for i := 0; i < 3; i++ {
		if code, _ := call(t, server, serverCA, &aggregator, validIdentity); code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
	}
	entries := logs.messagesContaining("aggregatorCommonNames")
	if len(entries) != 1 {
		t.Fatalf("the name must be logged exactly once, got %d entries: %v", len(entries), logs.all())
	}
	if !strings.Contains(entries[0], "kube-aggregator") {
		t.Errorf("the log must name the certificate's common name: %s", entries[0])
	}
	for _, entry := range logs.all() {
		if strings.Contains(entry, "alice@example.com") || strings.Contains(entry, "team-a") {
			t.Errorf("a log entry carries an identity header value: %s", entry)
		}
	}

	pinned := &fakeConfigMaps{cm: platformConfigMap(proxy, client, nil)}
	quiet := newLogRecorder()
	pinnedGuard, err := NewGuard(pinned, Settings{AcceptAnyName: true}, GuardOptions{Logger: quiet.logger()})
	if err != nil {
		t.Fatal(err)
	}
	if err := pinnedGuard.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	pinnedServer := serveAuthenticated(t, pinnedGuard, serverCA)
	named := proxy.clientCertificate(t, "front-proxy-client")
	if code, _ := call(t, pinnedServer, serverCA, &named, validIdentity); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if got := quiet.messagesContaining("aggregatorCommonNames"); len(got) != 0 {
		t.Errorf("a published name needs no pinning advice, got %v", got)
	}
}
