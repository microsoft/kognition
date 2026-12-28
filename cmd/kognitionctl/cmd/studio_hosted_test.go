// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/kognition-ai/kognition/internal/studiohosted"
	"github.com/kognition-ai/kognition/internal/studiohosted/fakeidp"
	"github.com/spf13/cobra"
	"k8s.io/client-go/rest"
)

// upstreamCall is one request the cluster received from the hosted Studio.
type upstreamCall struct {
	method, path     string
	authorization    []string
	impersonation    []string
	userAgent        string
	clientCertSeen   bool
	bearerSubject    string
	bearerAudience   string
	bearerSigned     bool
	rawAuthorization string
}

// fakeKubeAPI answers like a small Kubernetes API server and records who each request
// claimed to be. It can be told to reject every token, as a real one does once a
// token is revoked or expired.
type fakeKubeAPI struct {
	*httptest.Server
	mu     sync.Mutex
	calls  []upstreamCall
	reject bool
}

func newFakeKubeAPI(t *testing.T) *fakeKubeAPI {
	t.Helper()
	k := &fakeKubeAPI{}
	k.Server = httptest.NewTLSServer(http.HandlerFunc(k.serve))
	t.Cleanup(k.Close)
	return k
}

func (k *fakeKubeAPI) caPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: k.Certificate().Raw})
}

func (k *fakeKubeAPI) reset() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.calls = nil
}

func (k *fakeKubeAPI) setReject(reject bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.reject = reject
}

func (k *fakeKubeAPI) recorded() []upstreamCall {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]upstreamCall(nil), k.calls...)
}

func (k *fakeKubeAPI) serve(w http.ResponseWriter, r *http.Request) {
	call := upstreamCall{
		method: r.Method, path: r.URL.Path, authorization: r.Header.Values("Authorization"),
		userAgent: r.UserAgent(), clientCertSeen: r.TLS != nil && len(r.TLS.PeerCertificates) > 0,
	}
	for name, values := range r.Header {
		if strings.HasPrefix(strings.ToLower(name), "impersonate-") {
			call.impersonation = append(call.impersonation, name+"="+strings.Join(values, ","))
		}
	}
	if len(call.authorization) == 1 {
		call.rawAuthorization = call.authorization[0]
		if token, ok := strings.CutPrefix(call.rawAuthorization, "Bearer "); ok {
			if parts := strings.Split(token, "."); len(parts) == 3 {
				if raw, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
					var claims struct {
						Subject  string `json:"sub"`
						Audience string `json:"aud"`
					}
					if json.Unmarshal(raw, &claims) == nil {
						call.bearerSubject, call.bearerAudience, call.bearerSigned = claims.Subject, claims.Audience, true
					}
				}
			}
		}
	}
	k.mu.Lock()
	k.calls = append(k.calls, call)
	reject := k.reject
	k.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if reject {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Unauthorized","code":401,"message":"Unauthorized"}`)
		return
	}
	path := r.URL.Path
	switch {
	case path == "/apis/kognition.dev/v1alpha1":
		var resources []map[string]any
		for _, group := range dashboardCatalog() {
			for _, item := range group.Items {
				if item.Plural != "" {
					resources = append(resources, map[string]any{"name": item.Plural, "namespaced": true, "kind": item.Singular, "verbs": []string{"get", "list"}})
				}
			}
		}
		writeFakeJSON(w, http.StatusOK, map[string]any{"kind": "APIResourceList", "apiVersion": "v1", "groupVersion": "kognition.dev/v1alpha1", "resources": resources})
	case strings.HasSuffix(path, "/selfsubjectreviews"):
		writeFakeJSON(w, http.StatusCreated, map[string]any{"kind": "SelfSubjectReview", "apiVersion": "authentication.k8s.io/v1", "status": map[string]any{"userInfo": map[string]any{"username": "alice@example.com"}}})
	case strings.HasSuffix(path, "/selfsubjectaccessreviews"):
		writeFakeJSON(w, http.StatusCreated, map[string]any{"kind": "SelfSubjectAccessReview", "apiVersion": "authorization.k8s.io/v1", "status": map[string]any{"allowed": true}})
	case strings.HasSuffix(path, "/selfsubjectrulesreviews"):
		writeFakeJSON(w, http.StatusCreated, map[string]any{"kind": "SelfSubjectRulesReview", "apiVersion": "authorization.k8s.io/v1", "status": map[string]any{"resourceRules": []any{}, "nonResourceRules": []any{}, "incomplete": false}})
	case path == "/api/v1/namespaces":
		writeFakeJSON(w, http.StatusOK, map[string]any{"kind": "NamespaceList", "apiVersion": "v1", "items": []any{map[string]any{"metadata": map[string]any{"name": "team-a"}}}})
	case strings.HasPrefix(path, "/apis/kognition.dev/v1alpha1/"):
		k.serveKognition(w, r)
	default:
		writeFakeJSON(w, http.StatusOK, map[string]any{"kind": "List", "apiVersion": "v1", "items": []any{}})
	}
}

func (k *fakeKubeAPI) serveKognition(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/apis/kognition.dev/v1alpha1/"), "/"), "/")
	plural, name := "", ""
	if len(parts) >= 3 && parts[0] == "namespaces" {
		plural = parts[2]
		if len(parts) >= 4 {
			name = parts[3]
		}
	}
	item := map[string]any{"apiVersion": "kognition.dev/v1alpha1", "kind": "Thing", "metadata": map[string]any{"name": name, "namespace": "team-a", "uid": "uid-1"}}
	switch plural {
	case "agentinstances":
		item["status"] = map[string]any{"phase": "ready", "output": "hello", "sessionID": "s1"}
	case "agents":
		item["status"] = map[string]any{"revisionCount": 1}
	}
	switch {
	case r.Method == http.MethodGet && name == "":
		writeFakeJSON(w, http.StatusOK, map[string]any{"apiVersion": "kognition.dev/v1alpha1", "kind": "ThingList", "items": []any{}})
	case r.Method == http.MethodGet, r.Method == http.MethodPut:
		writeFakeJSON(w, http.StatusOK, item)
	case r.Method == http.MethodPost:
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body == nil {
			body = item
		}
		writeFakeJSON(w, http.StatusCreated, body)
	default:
		writeFakeJSON(w, http.StatusOK, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Success"})
	}
}

func writeFakeJSON(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// hostedHarness is a complete hosted Studio: sign-in against a fake provider, the real
// Studio routes, and a recording cluster behind them.
type hostedHarness struct {
	t    *testing.T
	idp  *fakeidp.Server
	kube *fakeKubeAPI
	srv  *httptest.Server
	pool *x509.CertPool
}

func newHostedHarness(t *testing.T) *hostedHarness {
	t.Helper()
	previous := struct {
		hosted, mode bool
		dyn, core    any
		cfg          *rest.Config
	}{hostedStudio, k8sMode, k8sDynClient, k8sCoreClient, k8sRESTConfig}
	prevDyn, prevCore := k8sDynClient, k8sCoreClient
	t.Cleanup(func() {
		hostedStudio, k8sMode, k8sDynClient, k8sCoreClient, k8sRESTConfig = previous.hosted, previous.mode, prevDyn, prevCore, previous.cfg
		resetHostedDiscovery()
	})
	hostedStudio, k8sMode = true, true
	k8sDynClient, k8sCoreClient, k8sRESTConfig = nil, nil, nil
	resetHostedDiscovery()

	idp := fakeidp.New(t, "studio", "s3cret")
	kube := newFakeKubeAPI(t)

	var handler http.Handler
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	srv.StartTLS()
	t.Cleanup(srv.Close)
	idp.AllowRedirect(srv.URL + studiohosted.PathCallback)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	manager, err := studiohosted.New(ctx, studiohosted.Config{
		IssuerURL: idp.Issuer(), ClientID: "studio", ClientSecret: "s3cret", ExternalURL: srv.URL, HTTPClient: idp.HTTPClient(),
	})
	if err != nil {
		t.Fatalf("studiohosted.New: %v", err)
	}
	assets, err := fs.Sub(studioAssets, "studio_assets")
	if err != nil {
		t.Fatal(err)
	}
	handler = newHostedStudioHandler(manager, hostedKube{host: kube.URL, caData: kube.caPEM()}, assets)

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	pool.AddCert(idp.Server.Certificate())
	return &hostedHarness{t: t, idp: idp, kube: kube, srv: srv, pool: pool}
}

type hostedBrowser struct {
	h      *hostedHarness
	client *http.Client
	csrf   string
}

func (h *hostedHarness) signedInBrowser(user fakeidp.User) *hostedBrowser {
	h.t.Helper()
	h.idp.SetUser(user)
	jar, _ := cookiejar.New(nil)
	b := &hostedBrowser{h: h, client: &http.Client{
		Jar:           jar,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: h.pool}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	// login -> provider -> callback, one hop at a time.
	resp, _ := b.do(http.MethodGet, h.srv.URL+studiohosted.PathLogin, "", nil)
	resp, _ = b.do(http.MethodGet, resp.Header.Get("Location"), "", nil)
	resp, _ = b.do(http.MethodGet, resp.Header.Get("Location"), "", nil)
	if resp.StatusCode != http.StatusFound {
		h.t.Fatalf("sign-in callback = %d", resp.StatusCode)
	}
	_, body := b.do(http.MethodGet, h.srv.URL+studiohosted.PathSession, "", nil)
	var info struct {
		CSRFToken string `json:"csrfToken"`
	}
	if err := json.Unmarshal([]byte(body), &info); err != nil || info.CSRFToken == "" {
		h.t.Fatalf("no CSRF token from the session endpoint: %q", body)
	}
	b.csrf = info.CSRFToken
	return b
}

// hostedResponse is what a test needs from a response whose body has already been read and closed.
type hostedResponse struct {
	StatusCode int
	Header     http.Header
}

func (b *hostedBrowser) do(method, target, body string, mutate func(*http.Request)) (hostedResponse, string) {
	b.h.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, target, reader)
	if err != nil {
		b.h.t.Fatal(err)
	}
	req.Header.Set("Accept", "application/json")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if b.csrf != "" && method != http.MethodGet {
		req.Header.Set(studiohosted.CSRFHeader, b.csrf)
	}
	if mutate != nil {
		mutate(req)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		b.h.t.Fatalf("%s %s: %v", method, target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return hostedResponse{StatusCode: resp.StatusCode, Header: resp.Header}, string(raw)
}

// hostedRoute is one Studio route, with a request that exercises it.
type hostedRoute struct {
	pattern string
	method  string
	path    string
	body    string
	// reachesCluster is whether the route is expected to make a request of the cluster.
	reachesCluster bool
}

const manifest = `{"apiVersion":"kognition.dev/v1alpha1","kind":"Agent","metadata":{"name":"a1"},"spec":{}}`

var baseHostedRoutes = []hostedRoute{
	{"GET /api/meta", "GET", "/api/meta", "", true},
	{"GET /api/namespaces", "GET", "/api/namespaces", "", true},
	{"GET /api/trust-decisions", "GET", "/api/trust-decisions", "", true},
	{"POST /api/parse-yaml", "POST", "/api/parse-yaml", "name: a", false},
	{"GET /api/resources/{kind}", "GET", "/api/resources/agents?namespace=team-a", "", true},
	{"POST /api/resources/{kind}", "POST", "/api/resources/agents?namespace=team-a", manifest, true},
	{"GET /api/resources/{kind}/{name}", "GET", "/api/resources/agents/a1?namespace=team-a", "", true},
	{"PUT /api/resources/{kind}/{name}", "PUT", "/api/resources/agents/a1?namespace=team-a", manifest, true},
	{"DELETE /api/resources/{kind}/{name}", "DELETE", "/api/resources/agents/a1?namespace=team-a", "", true},
	{"GET /api/access", "GET", "/api/access?namespace=team-a", "", true},
	{"POST /api/invoke/agent/{name}", "POST", "/api/invoke/agent/a1?namespace=team-a", `{"message":"hi"}`, true},
	{"POST /api/invoke/workflow/{name}", "POST", "/api/invoke/workflow/w1?namespace=team-a", `{"input":"x"}`, true},
	{"POST /api/invoke/tool/{name}", "POST", "/api/invoke/tool/t1?namespace=team-a", `{}`, false},
	{"GET /api/tools/{name}/schema", "GET", "/api/tools/t1/schema?namespace=team-a", "", false},
	{"GET /api/workflowruns/{name}/collaboration", "GET", "/api/workflowruns/r1/collaboration?namespace=team-a", "", true},
	{"POST /api/studio/profile-digest", "POST", "/api/studio/profile-digest", `{}`, false},
}

// hostedRoutes is every Studio route with a request that exercises it, including the
// gallery, whose item ids come from the embedded manifest.
func hostedRoutes(t *testing.T) []hostedRoute {
	t.Helper()
	items, err := loadGallery()
	if err != nil || len(items) == 0 {
		t.Fatalf("the gallery has no items to exercise: %v", err)
	}
	id := items[0].ID
	return append(append([]hostedRoute(nil), baseHostedRoutes...),
		hostedRoute{"GET /api/gallery", "GET", "/api/gallery", "", false},
		hostedRoute{"GET /api/gallery/{id}/yaml", "GET", "/api/gallery/" + id + "/yaml", "", false},
		hostedRoute{"POST /api/gallery/{id}/import", "POST", "/api/gallery/" + id + "/import?namespace=team-a", "", true},
	)
}

func TestEveryHostedStudioRouteIsInTheRouteTable(t *testing.T) {
	registered := registeredStudioRoutes(t)
	listed := map[string]bool{}
	for _, route := range hostedRoutes(t) {
		listed[route.pattern] = true
	}
	var missing []string
	for pattern := range registered {
		if !listed[pattern] {
			missing = append(missing, pattern)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("these Studio routes are served in hosted mode but are not in hostedRoutes, so nothing proves they act as the person: %v", missing)
	}
	for pattern := range listed {
		if !registered[pattern] {
			t.Fatalf("hostedRoutes lists %q, which no hosted route registers", pattern)
		}
	}
}

// registeredStudioRoutes reads the patterns the hosted mux registers from the source,
// so a route added later cannot be missed.
func registeredStudioRoutes(t *testing.T) map[string]bool {
	t.Helper()
	wanted := map[string]bool{
		"registerResourceAPIWithMeta": true, "registerStudioInvokeAPI": true,
		"registerStudioAccessAPI": true, "registerStudioCollaborationAPI": true, "newHostedStudioHandler": true,
		"registerGalleryAPI": true,
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	routes := map[string]bool{}
	fset := token.NewFileSet()
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !wanted[fn.Name.Name] || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || (selector.Sel.Name != "HandleFunc" && selector.Sel.Name != "Handle") {
					return true
				}
				if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if pattern, err := strconv.Unquote(lit.Value); err == nil && pattern != "GET /" {
						routes[pattern] = true
					}
				}
				return true
			})
		}
	}
	if len(routes) < 10 {
		t.Fatalf("found only %d routes; the scan is broken: %v", len(routes), routes)
	}
	return routes
}

// A username prefix or claim mapping makes the cluster's name for a person differ from
// the sign-in name. The page matches recorded votes against the cluster's.
func TestHostedStudioTellsThePageWhoApprovalsAreRecordedAs(t *testing.T) {
	h := newHostedHarness(t)
	carol := h.signedInBrowser(fakeidp.User{Subject: "carol-sub", Email: "carol@example.com"})
	resetHostedDiscovery()

	_, body := carol.do("GET", h.srv.URL+"/api/meta", "", nil)

	var meta struct {
		Person   string `json:"person"`
		Approver string `json:"approver"`
	}
	if err := json.Unmarshal([]byte(body), &meta); err != nil {
		t.Fatalf("meta %q: %v", body, err)
	}
	// The fake cluster calls every caller alice@example.com.
	if meta.Person != "carol@example.com" || meta.Approver != "alice@example.com" {
		t.Fatalf("meta person = %q approver = %q", meta.Person, meta.Approver)
	}
}

func TestEveryHostedRouteActsAsTheSignedInPersonAndNoOneElse(t *testing.T) {
	h := newHostedHarness(t)
	alice := h.signedInBrowser(fakeidp.User{Subject: "alice-sub", Email: "alice@example.com"})
	bob := h.signedInBrowser(fakeidp.User{Subject: "bob-sub", Email: "bob@example.com"})

	for _, person := range []struct {
		name    string
		browser *hostedBrowser
		subject string
	}{{"alice", alice, "alice-sub"}, {"bob", bob, "bob-sub"}} {
		for _, route := range hostedRoutes(t) {
			resetHostedDiscovery()
			h.kube.reset()
			person.browser.do(route.method, h.srv.URL+route.path, route.body, nil)
			calls := h.kube.recorded()

			if route.reachesCluster && len(calls) == 0 {
				t.Fatalf("%s %s: %s's request never reached the cluster, so the route proves nothing", person.name, route.pattern, person.name)
			}
			if !route.reachesCluster && len(calls) != 0 {
				t.Fatalf("%s %s must not call the cluster, but made %d requests", person.name, route.pattern, len(calls))
			}
			for _, call := range calls {
				where := person.name + " " + route.pattern + " -> " + call.method + " " + call.path
				if len(call.authorization) != 1 || !call.bearerSigned {
					t.Fatalf("%s: carried authorization %q, want exactly the person's bearer token", where, call.authorization)
				}
				if call.bearerSubject != person.subject || call.bearerAudience != "studio" {
					t.Fatalf("%s: acted as %q for %q, want %q", where, call.bearerSubject, call.bearerAudience, person.subject)
				}
				if len(call.impersonation) != 0 {
					t.Fatalf("%s: used impersonation %v", where, call.impersonation)
				}
				if call.clientCertSeen {
					t.Fatalf("%s: presented a client certificate", where)
				}
				if call.userAgent == "" || !strings.HasPrefix(call.userAgent, hostedUserAgent) {
					t.Fatalf("%s: user agent %q", where, call.userAgent)
				}
			}
		}
	}
}

func TestNoHostedRouteReachesTheClusterWithoutASession(t *testing.T) {
	h := newHostedHarness(t)
	h.signedInBrowser(fakeidp.User{Subject: "alice-sub", Email: "alice@example.com"})
	anonymous := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: h.pool}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	h.kube.reset()

	for _, forged := range []string{"", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		for _, route := range hostedRoutes(t) {
			var body io.Reader
			if route.body != "" {
				body = strings.NewReader(route.body)
			}
			req, _ := http.NewRequest(route.method, h.srv.URL+route.path, body)
			req.Header.Set("Accept", "application/json")
			if forged != "" {
				req.AddCookie(&http.Cookie{Name: studiohosted.SessionCookie, Value: forged})
			}
			resp, err := anonymous.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("%s without a session = %d, want 401", route.pattern, resp.StatusCode)
			}
		}
	}
	if calls := h.kube.recorded(); len(calls) != 0 {
		t.Fatalf("requests without a session made %d calls to the cluster; first: %+v", len(calls), calls[0])
	}
}

func TestAClusterRejectionOfThePersonsTokenEndsTheirSessionAndNothingElseIsTried(t *testing.T) {
	h := newHostedHarness(t)
	alice := h.signedInBrowser(fakeidp.User{Subject: "alice-sub", Email: "alice@example.com"})
	if resp, _ := alice.do(http.MethodGet, h.srv.URL+"/api/namespaces", "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("namespaces before revocation = %d", resp.StatusCode)
	}

	h.kube.setReject(true)
	alice.do(http.MethodGet, h.srv.URL+"/api/namespaces", "", nil)
	h.kube.setReject(false)
	h.kube.reset()

	resp, body := alice.do(http.MethodGet, h.srv.URL+"/api/namespaces", "", nil)
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "sign in required") {
		t.Fatalf("after the cluster rejected the token the session = %d %q, want it ended", resp.StatusCode, body)
	}
	if calls := h.kube.recorded(); len(calls) != 0 {
		t.Fatalf("an ended session still reached the cluster %d times", len(calls))
	}
}

func TestHostedClientsCarryNoCredentialOfTheirOwn(t *testing.T) {
	cfg := (hostedKube{host: "https://kube.example", caData: []byte("ca")}).restConfig(&fakePerson{token: "person-token"})
	if cfg.Host != "https://kube.example" || cfg.WrapTransport == nil {
		t.Fatalf("config = %+v", cfg)
	}
	// The person's token is added per request by the transport, so the config holds
	// no static token, and no other credential of any kind.
	if cfg.BearerToken != "" || cfg.BearerTokenFile != "" || cfg.Username != "" || cfg.Password != "" || cfg.ExecProvider != nil || cfg.AuthProvider != nil ||
		cfg.Impersonate.UserName != "" || len(cfg.Impersonate.Groups) != 0 || cfg.Impersonate.UID != "" || len(cfg.Impersonate.Extra) != 0 ||
		len(cfg.CertData) != 0 || cfg.CertFile != "" || len(cfg.KeyData) != 0 || cfg.KeyFile != "" || cfg.Insecure {
		t.Fatalf("a hosted config must carry no credential of its own: %+v", cfg)
	}
}

func TestHostedStudioRefusesToStartWithACredentialOfItsOwn(t *testing.T) {
	newCommand := func(flags ...string) *cobra.Command {
		c := &cobra.Command{}
		for _, name := range []string{"kube-context", "token-file", "credential-plugin", "server", "mode"} {
			c.Flags().String(name, "", "")
		}
		for i := 0; i+1 < len(flags); i += 2 {
			if err := c.Flags().Set(flags[i], flags[i+1]); err != nil {
				t.Fatal(err)
			}
		}
		return c
	}
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "absent")

	for name, tc := range map[string]struct {
		env   map[string]string
		flags []string
		sa    string
		want  string
	}{
		"kubeconfig variable": {env: map[string]string{"KUBECONFIG": "/tmp/kc"}, sa: missing, want: "KUBECONFIG"},
		"api token variable":  {env: map[string]string{apiTokenEnv: "x"}, sa: missing, want: apiTokenEnv},
		"token file":          {flags: []string{"token-file", "/tmp/t"}, sa: missing, want: "--token-file"},
		"credential plugin":   {flags: []string{"credential-plugin", "kubelogin"}, sa: missing, want: "--credential-plugin"},
		"kube context":        {flags: []string{"kube-context", "prod"}, sa: missing, want: "--kube-context"},
		"standalone server":   {flags: []string{"server", "http://x"}, sa: missing, want: "--server"},
		"standalone mode":     {flags: []string{"mode", "standalone"}, sa: missing, want: "--mode"},
		"service account":     {sa: tokenPath, want: "service account token"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("KUBECONFIG", "")
			t.Setenv(apiTokenEnv, "")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			previous := hostedSATokenPath
			hostedSATokenPath = tc.sa
			t.Cleanup(func() { hostedSATokenPath = previous })
			err := refuseStaticCredentials(newCommand(tc.flags...))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refuseStaticCredentials = %v, want a refusal naming %q", err, tc.want)
			}
		})
	}

	t.Setenv("KUBECONFIG", "")
	t.Setenv(apiTokenEnv, "")
	previous := hostedSATokenPath
	hostedSATokenPath = missing
	t.Cleanup(func() { hostedSATokenPath = previous })
	if err := refuseStaticCredentials(newCommand()); err != nil {
		t.Fatalf("a clean start was refused: %v", err)
	}
}
