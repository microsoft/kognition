// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package studiohosted

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kognition-ai/kognition/internal/studiohosted/fakeidp"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type harness struct {
	t     *testing.T
	idp   *fakeidp.Server
	srv   *httptest.Server
	m     *Manager
	clock *fakeClock
	logs  *syncBuffer
	pool  *x509.CertPool
}

// newHarness starts a provider and a Studio that signs people in against it. mutate
// may change the configuration or the provider before the Studio starts.
func newHarness(t *testing.T, mutate func(*Config, *fakeidp.Server)) *harness {
	t.Helper()
	clock := &fakeClock{t: time.Now()}
	idp := fakeidp.New(t, "studio", "s3cret")
	idp.Now = clock.Now

	var handler http.Handler
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	srv.StartTLS()
	t.Cleanup(srv.Close)

	logs := &syncBuffer{}
	cfg := Config{
		IssuerURL:    idp.Issuer(),
		ClientID:     "studio",
		ClientSecret: "s3cret",
		ExternalURL:  srv.URL,
		HTTPClient:   idp.HTTPClient(),
		Now:          clock.Now,
		Logger:       slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	if mutate != nil {
		mutate(&cfg, idp)
	}
	idp.AllowRedirect(srv.URL + PathCallback)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/whoami", func(w http.ResponseWriter, r *http.Request) {
		s, ok := SessionFrom(r.Context())
		if !ok {
			t.Error("a request reached the application without a session")
			http.Error(w, "no session", http.StatusInternalServerError)
			return
		}
		cred, err := s.Credential(r.Context())
		if err != nil {
			http.Error(w, "session ended", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, cred.Bearer())
	})
	mux.HandleFunc("/api/thing", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "done") })
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "home") })
	handler = m.Middleware(mux)

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	pool.AddCert(idp.Server.Certificate())
	return &harness{t: t, idp: idp, srv: srv, m: m, clock: clock, logs: logs, pool: pool}
}

type browser struct {
	h      *harness
	client *http.Client
}

func (h *harness) newBrowser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{h: h, client: &http.Client{
		Jar:           jar,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: h.pool}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// testResponse is what a test needs from a response whose body has already been read and closed.
type testResponse struct {
	StatusCode int
	Header     http.Header
	cookies    []*http.Cookie
}

func (r testResponse) Cookies() []*http.Cookie { return r.cookies }

func (b *browser) do(method, target string, mutate func(*http.Request)) (testResponse, string) {
	b.h.t.Helper()
	req, err := http.NewRequest(method, target, nil)
	if err != nil {
		b.h.t.Fatal(err)
	}
	if mutate != nil {
		mutate(req)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		b.h.t.Fatalf("%s %s: %v", method, target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return testResponse{StatusCode: resp.StatusCode, Header: resp.Header, cookies: resp.Cookies()}, string(body)
}

func (b *browser) get(path string, headers ...string) (testResponse, string) {
	return b.do(http.MethodGet, b.h.srv.URL+path, func(r *http.Request) {
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
	})
}

var apiHeaders = []string{"Accept", "application/json", "Sec-Fetch-Mode", "cors"}

func (b *browser) api(path string) (testResponse, string) { return b.get(path, apiHeaders...) }

// startLogin runs the sign-in as far as the provider's answer, and returns the
// callback address the provider sent the browser to.
func (b *browser) startLogin(returnTo string) string {
	b.h.t.Helper()
	target := "/auth/login"
	if returnTo != "" {
		target += "?return=" + url.QueryEscape(returnTo)
	}
	resp, _ := b.get(target)
	if resp.StatusCode != http.StatusFound {
		b.h.t.Fatalf("login = %d, want a redirect to the provider", resp.StatusCode)
	}
	authorize := resp.Header.Get("Location")
	if !strings.HasPrefix(authorize, b.h.idp.Issuer()+"/authorize") {
		b.h.t.Fatalf("login redirected to %q, want the provider", authorize)
	}
	resp, _ = b.do(http.MethodGet, authorize, nil)
	if resp.StatusCode != http.StatusFound {
		b.h.t.Fatalf("authorize = %d, want a redirect back", resp.StatusCode)
	}
	return resp.Header.Get("Location")
}

// login signs the browser in and returns the callback's response.
func (b *browser) login(returnTo string) testResponse {
	b.h.t.Helper()
	callback := b.startLogin(returnTo)
	resp, _ := b.do(http.MethodGet, callback, nil)
	if resp.StatusCode != http.StatusFound {
		b.h.t.Fatalf("callback = %d, want a redirect", resp.StatusCode)
	}
	return resp
}

func (b *browser) sessionCookie() string {
	u, _ := url.Parse(b.h.srv.URL)
	for _, c := range b.client.Jar.Cookies(u) {
		if c.Name == SessionCookie {
			return c.Value
		}
	}
	return ""
}

func (b *browser) whoami() (int, string) {
	resp, body := b.api("/whoami")
	return resp.StatusCode, body
}

func (b *browser) csrfToken() string {
	b.h.t.Helper()
	resp, body := b.api("/auth/session")
	if resp.StatusCode != http.StatusOK {
		b.h.t.Fatalf("/auth/session = %d", resp.StatusCode)
	}
	var info struct {
		CSRFToken string `json:"csrfToken"`
	}
	if err := json.Unmarshal([]byte(body), &info); err != nil {
		b.h.t.Fatal(err)
	}
	return info.CSRFToken
}

func claimsOf(t *testing.T, token string) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", token)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

func TestSignInEndsWithOneOpaqueHostOnlyCookieAndTheCallerGetsTheirOwnIDToken(t *testing.T) {
	h := newHarness(t, nil)
	b := h.newBrowser()

	resp := b.login("/studio?ns=team-a")
	if got := resp.Header.Get("Location"); got != "/studio?ns=team-a" {
		t.Fatalf("callback sent the browser to %q, want the page it asked for", got)
	}
	var session *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == SessionCookie {
			session = c
		}
	}
	if session == nil {
		t.Fatal("sign-in set no session cookie")
	}
	if !session.HttpOnly || !session.Secure || session.SameSite != http.SameSiteLaxMode || session.Path != "/" || session.Domain != "" {
		t.Fatalf("session cookie = %+v, want HttpOnly, Secure, SameSite=Lax, Path=/ and no Domain", session)
	}
	if strings.Count(session.Value, ".") != 0 || len(session.Value) < 40 {
		t.Fatalf("the cookie must be an opaque random value, got %q", session.Value)
	}

	code, bearer := b.whoami()
	if code != http.StatusOK {
		t.Fatalf("whoami = %d", code)
	}
	claims := claimsOf(t, bearer)
	if claims["sub"] != "user-1" || claims["aud"] != "studio" || claims["email"] != "alice@example.com" {
		t.Fatalf("the cluster would receive claims %v, want the person's own ID token", claims)
	}
	if bearer == session.Value {
		t.Fatal("the browser's cookie must not be the token")
	}
}

func TestSignInUsesPKCEStateAndNonce(t *testing.T) {
	h := newHarness(t, nil)
	b := h.newBrowser()
	resp, _ := b.get("/auth/login")
	target, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	q := target.Query()
	for key, want := range map[string]string{
		"response_type": "code", "client_id": "studio", "code_challenge_method": "S256",
		"redirect_uri": h.srv.URL + PathCallback,
	} {
		if q.Get(key) != want {
			t.Fatalf("authorization request %s = %q, want %q", key, q.Get(key), want)
		}
	}
	if len(q.Get("code_challenge")) < 40 || len(q.Get("state")) < 40 || len(q.Get("nonce")) < 40 {
		t.Fatalf("PKCE challenge, state and nonce must be long and random, got %v", q)
	}
	if !strings.Contains(q.Get("scope"), "openid") {
		t.Fatalf("scope = %q, want openid", q.Get("scope"))
	}
	var binding *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == loginCookie {
			binding = c
		}
	}
	if binding == nil || !binding.HttpOnly || !binding.Secure || binding.MaxAge <= 0 {
		t.Fatalf("login must be bound to the browser by a short-lived HttpOnly Secure cookie, got %+v", binding)
	}
}

func TestRequestsWithoutAValidSessionAreRefused(t *testing.T) {
	h := newHarness(t, nil)
	anonymous := h.newBrowser()

	if resp, body := anonymous.api("/whoami"); resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "sign in required") {
		t.Fatalf("an API request without a session = %d %q, want 401", resp.StatusCode, body)
	}
	if resp, _ := anonymous.get("/", "Sec-Fetch-Mode", "navigate"); resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/auth/login" {
		t.Fatalf("a page load without a session = %d to %q, want a redirect to sign in", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp, _ := anonymous.get("/studio/page?x=1", "Sec-Fetch-Mode", "navigate"); resp.Header.Get("Location") != "/auth/login?return=%2Fstudio%2Fpage%3Fx%3D1" {
		t.Fatalf("a deep link must survive sign-in, redirected to %q", resp.Header.Get("Location"))
	}

	for name, cookie := range map[string]string{
		"a guessed value":   "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"an empty value":    "x",
		"a forged hash key": hashKey("anything"),
	} {
		forged := h.newBrowser()
		resp, _ := forged.do(http.MethodGet, h.srv.URL+"/whoami", func(r *http.Request) {
			r.Header.Set("Accept", "application/json")
			r.AddCookie(&http.Cookie{Name: SessionCookie, Value: cookie})
		})
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401", name, resp.StatusCode)
		}
	}
}

func TestLogoutEndsTheSessionAndAReplayedCookieIsRefused(t *testing.T) {
	h := newHarness(t, nil)
	b := h.newBrowser()
	b.login("")
	token := b.csrfToken()
	stolen := b.sessionCookie()

	resp, _ := b.do(http.MethodPost, h.srv.URL+PathLogout, func(r *http.Request) { r.Header.Set(CSRFHeader, token) })
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("logout = %d, want 204", resp.StatusCode)
	}
	if code, _ := b.whoami(); code != http.StatusUnauthorized {
		t.Fatalf("after logout whoami = %d, want 401", code)
	}
	replay := h.newBrowser()
	resp, _ = replay.do(http.MethodGet, h.srv.URL+"/whoami", func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: SessionCookie, Value: stolen})
	})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a logged-out cookie replayed = %d, want 401", resp.StatusCode)
	}
}

func TestLogoutNeedsTheCSRFProof(t *testing.T) {
	h := newHarness(t, nil)
	b := h.newBrowser()
	b.login("")
	resp, _ := b.do(http.MethodPost, h.srv.URL+PathLogout, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a logout without the CSRF token = %d, want 403", resp.StatusCode)
	}
	if code, _ := b.whoami(); code != http.StatusOK {
		t.Fatal("a refused logout must leave the session alone")
	}
}

func TestSessionEndsAfterTheIdleTimeoutButActivityKeepsItAlive(t *testing.T) {
	h := newHarness(t, nil)
	b := h.newBrowser()
	b.login("")
	for range 3 {
		h.clock.Advance(25 * time.Minute)
		if code, _ := b.whoami(); code != http.StatusOK {
			t.Fatalf("a session in use must stay alive, got %d", code)
		}
	}
	h.clock.Advance(31 * time.Minute)
	if code, _ := b.whoami(); code != http.StatusUnauthorized {
		t.Fatalf("an idle session = %d, want 401", code)
	}
	if code, _ := b.whoami(); code != http.StatusUnauthorized {
		t.Fatal("an ended session must stay ended")
	}
}

func TestSessionEndsAtTheMaximumLifetimeEvenWhenActive(t *testing.T) {
	h := newHarness(t, nil)
	b := h.newBrowser()
	b.login("")
	for range 19 {
		h.clock.Advance(25 * time.Minute)
		if code, _ := b.whoami(); code != http.StatusOK {
			t.Fatalf("session ended early: %d", code)
		}
	}
	h.clock.Advance(25 * time.Minute)
	if code, _ := b.whoami(); code != http.StatusUnauthorized {
		t.Fatalf("a session past eight hours = %d, want 401", code)
	}
}

func TestAnExpiringTokenIsRenewedAndTheSameSubjectIsRequired(t *testing.T) {
	h := newHarness(t, func(_ *Config, idp *fakeidp.Server) { idp.IDTokenTTL = 5 * time.Minute })
	b := h.newBrowser()
	b.login("")
	_, first := b.whoami()

	h.clock.Advance(2 * time.Minute)
	if _, again := b.whoami(); again != first {
		t.Fatal("a token with time left must be reused, not renewed")
	}
	if h.idp.Calls("refresh_token") != 0 {
		t.Fatal("no refresh expected yet")
	}

	h.clock.Advance(2*time.Minute + 45*time.Second)
	code, renewed := b.whoami()
	if code != http.StatusOK || renewed == first {
		t.Fatalf("a token near its end must be renewed, got %d", code)
	}
	if h.idp.Calls("refresh_token") != 1 {
		t.Fatalf("refresh calls = %d, want 1", h.idp.Calls("refresh_token"))
	}
	if claimsOf(t, renewed)["sub"] != "user-1" {
		t.Fatal("the renewed token must be the same person's")
	}
}

func TestRevokedRefreshEndsTheSessionWithoutFallingBackToTheOldToken(t *testing.T) {
	h := newHarness(t, func(_ *Config, idp *fakeidp.Server) { idp.IDTokenTTL = 5 * time.Minute })
	b := h.newBrowser()
	b.login("")
	h.idp.RevokeRefreshTokens()
	h.clock.Advance(4*time.Minute + 45*time.Second)
	if code, body := b.whoami(); code != http.StatusUnauthorized || strings.Contains(body, ".") {
		t.Fatalf("after revocation whoami = %d %q, want 401 and no token", code, body)
	}
	if code, _ := b.whoami(); code != http.StatusUnauthorized {
		t.Fatal("the session must stay ended")
	}
}

func TestRenewalThatNamesAnotherPersonOrOmitsTheIDTokenEndsTheSession(t *testing.T) {
	for name, mutate := range map[string]func(*fakeidp.Server){
		"another subject": func(idp *fakeidp.Server) { idp.RefreshSubject = "user-2" },
		"no ID token":     func(idp *fakeidp.Server) { idp.OmitIDTokenOnRefresh = true },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, func(_ *Config, idp *fakeidp.Server) { idp.IDTokenTTL = 5 * time.Minute })
			b := h.newBrowser()
			b.login("")
			mutate(h.idp)
			h.clock.Advance(4*time.Minute + 45*time.Second)
			if code, _ := b.whoami(); code != http.StatusUnauthorized {
				t.Fatalf("whoami = %d, want 401", code)
			}
		})
	}
}

func TestWithoutARefreshTokenTheSessionEndsWhenTheTokenDoes(t *testing.T) {
	h := newHarness(t, func(_ *Config, idp *fakeidp.Server) {
		idp.IDTokenTTL = 5 * time.Minute
		idp.NoRefreshToken = true
	})
	b := h.newBrowser()
	b.login("")
	h.clock.Advance(4*time.Minute + 45*time.Second)
	if code, _ := b.whoami(); code != http.StatusOK {
		t.Fatalf("a token still valid must be usable, got %d", code)
	}
	h.clock.Advance(time.Minute)
	if code, _ := b.whoami(); code != http.StatusUnauthorized {
		t.Fatalf("an expired token that cannot be renewed = %d, want 401", code)
	}
}

func TestATokenShorterThanTheRenewalMarginIsStillUsedUntilItEnds(t *testing.T) {
	h := newHarness(t, func(_ *Config, idp *fakeidp.Server) {
		idp.IDTokenTTL = 10 * time.Second
		idp.NoRefreshToken = true
	})
	b := h.newBrowser()
	b.login("")
	if code, _ := b.whoami(); code != http.StatusOK {
		t.Fatalf("a short-lived token with time left = %d, want it used", code)
	}
	h.clock.Advance(11 * time.Second)
	if code, _ := b.whoami(); code != http.StatusUnauthorized {
		t.Fatalf("the same token after it ended = %d, want 401", code)
	}
}

func TestAccessTokenSourceSendsTheAccessToken(t *testing.T) {
	h := newHarness(t, func(c *Config, _ *fakeidp.Server) { c.TokenSource = SourceAccessToken })
	b := h.newBrowser()
	b.login("")
	_, bearer := b.whoami()
	if _, has := claimsOf(t, bearer)["nonce"]; has {
		t.Fatal("the bearer is the ID token; the access token was expected")
	}
}

func TestExchangeSourceSendsATokenIssuedForTheCluster(t *testing.T) {
	h := newHarness(t, func(c *Config, idp *fakeidp.Server) {
		c.TokenSource = SourceExchange
		c.ExchangeAudience = "kubernetes"
		idp.AccessTokenTTL = 5 * time.Minute
	})
	b := h.newBrowser()
	b.login("")
	_, first := b.whoami()
	claims := claimsOf(t, first)
	if claims["aud"] != "kubernetes" || claims["sub"] != "user-1" {
		t.Fatalf("exchanged token claims = %v, want the person's, for the cluster", claims)
	}
	h.clock.Advance(4*time.Minute + 45*time.Second)
	code, second := b.whoami()
	if code != http.StatusOK || second == first {
		t.Fatalf("an exchanged token near its end must be renewed, got %d", code)
	}
	if got := h.idp.Exchanged(); len(got) != 2 {
		t.Fatalf("exchanges = %v, want one at sign-in and one after renewal", got)
	}
}

func TestExchangeRefusedByTheProviderFailsSignIn(t *testing.T) {
	h := newHarness(t, func(c *Config, idp *fakeidp.Server) {
		c.TokenSource = SourceExchange
		c.ExchangeAudience = "kubernetes"
		idp.NoExchange = true
	})
	b := h.newBrowser()
	callback := b.startLogin("")
	resp, _ := b.do(http.MethodGet, callback, nil)
	if resp.StatusCode != http.StatusBadRequest || b.sessionCookie() != "" {
		t.Fatalf("callback = %d with cookie %q, want a refused sign-in and no session", resp.StatusCode, b.sessionCookie())
	}
}

func TestCallbackRejectsReplayForeignBrowsersAndProviderErrors(t *testing.T) {
	h := newHarness(t, nil)

	victim := h.newBrowser()
	callback := victim.startLogin("")
	attacker := h.newBrowser()
	if resp, _ := attacker.do(http.MethodGet, callback, nil); resp.StatusCode != http.StatusBadRequest || attacker.sessionCookie() != "" {
		t.Fatalf("a callback completed from a browser that did not start the sign-in = %d, want a refusal (login CSRF)", resp.StatusCode)
	}

	// An attacker with a sign-in of their own still cannot complete the victim's.
	victim = h.newBrowser()
	callback = victim.startLogin("")
	attacker = h.newBrowser()
	attacker.startLogin("")
	if resp, _ := attacker.do(http.MethodGet, callback, nil); resp.StatusCode != http.StatusBadRequest || attacker.sessionCookie() != "" {
		t.Fatalf("a callback completed with another sign-in's cookie = %d, want a refusal", resp.StatusCode)
	}

	b := h.newBrowser()
	callback = b.startLogin("")
	if resp, _ := b.do(http.MethodGet, callback, nil); resp.StatusCode != http.StatusFound {
		t.Fatalf("first callback = %d", resp.StatusCode)
	}
	other := h.newBrowser()
	if resp, _ := other.do(http.MethodGet, callback, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a replayed callback = %d, want a refusal", resp.StatusCode)
	}

	for name, query := range map[string]string{
		"unknown state":  "?state=nope&code=abc",
		"missing code":   "?state=nope",
		"provider error": "?error=access_denied&error_description=%3Cscript%3Ealert(1)%3C/script%3E",
	} {
		resp, body := h.newBrowser().get("/auth/callback" + query)
		if resp.StatusCode != http.StatusBadRequest || strings.Contains(body, "script") || strings.Contains(body, "access_denied") {
			t.Fatalf("%s: %d %q, want a generic refusal that reflects nothing", name, resp.StatusCode, body)
		}
	}
}

func TestAnIDTokenWithAnotherNonceDoesNotSignAnyoneIn(t *testing.T) {
	h := newHarness(t, func(_ *Config, idp *fakeidp.Server) { idp.WrongNonce = true })
	b := h.newBrowser()
	callback := b.startLogin("")
	if resp, _ := b.do(http.MethodGet, callback, nil); resp.StatusCode != http.StatusBadRequest || b.sessionCookie() != "" {
		t.Fatalf("callback = %d with cookie %q, want a refusal and no session", resp.StatusCode, b.sessionCookie())
	}
}

func TestReturnToStaysOnThisStudio(t *testing.T) {
	h := newHarness(t, nil)
	for returnTo, want := range map[string]string{
		"https://evil.example/":   "/",
		"//evil.example/x":        "/",
		"/\\evil.example":         "/",
		"/auth/callback?code=x":   "/",
		"javascript:alert(1)":     "/",
		"/studio/agents?ns=a%20b": "/studio/agents?ns=a%20b",
	} {
		b := h.newBrowser()
		if got := b.login(returnTo).Header.Get("Location"); got != want {
			t.Fatalf("return=%q sent the browser to %q, want %q", returnTo, got, want)
		}
	}
}

func TestStateChangingRequestsNeedTheSessionsCSRFProof(t *testing.T) {
	h := newHarness(t, nil)
	b := h.newBrowser()
	b.login("")
	token := b.csrfToken()
	post := func(headers map[string]string) int {
		resp, _ := b.do(http.MethodPost, h.srv.URL+"/api/thing", func(r *http.Request) {
			for k, v := range headers {
				r.Header.Set(k, v)
			}
		})
		return resp.StatusCode
	}
	for name, tc := range map[string]struct {
		headers map[string]string
		want    int
	}{
		"no token":              {nil, http.StatusForbidden},
		"wrong token":           {map[string]string{CSRFHeader: "nope"}, http.StatusForbidden},
		"token, other origin":   {map[string]string{CSRFHeader: token, "Origin": "https://evil.example"}, http.StatusForbidden},
		"token, cross-site":     {map[string]string{CSRFHeader: token, "Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		"token, same-site":      {map[string]string{CSRFHeader: token, "Sec-Fetch-Site": "same-site"}, http.StatusForbidden},
		"token":                 {map[string]string{CSRFHeader: token}, http.StatusOK},
		"token, same origin":    {map[string]string{CSRFHeader: token, "Origin": h.srv.URL, "Sec-Fetch-Site": "same-origin"}, http.StatusOK},
		"other session's token": {map[string]string{CSRFHeader: h.newBrowserToken()}, http.StatusForbidden},
	} {
		if got := post(tc.headers); got != tc.want {
			t.Fatalf("%s: POST = %d, want %d", name, got, tc.want)
		}
	}
	if resp, _ := b.api("/api/thing"); resp.StatusCode != http.StatusOK {
		t.Fatal("a read needs no CSRF token")
	}
}

func (h *harness) newBrowserToken() string {
	other := h.newBrowser()
	other.login("")
	return other.csrfToken()
}

func TestOnlyTheExternalHostIsServed(t *testing.T) {
	h := newHarness(t, nil)
	b := h.newBrowser()
	resp, _ := b.do(http.MethodGet, h.srv.URL+"/auth/login", func(r *http.Request) { r.Host = "evil.example" })
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("a request for another host = %d, want 421 (DNS rebinding)", resp.StatusCode)
	}
}

func TestHealthEndpointNeedsNeitherASessionNorTheExternalHost(t *testing.T) {
	h := newHarness(t, nil)
	b := h.newBrowser()
	resp, body := b.do(http.MethodGet, h.srv.URL+"/auth/healthz", func(r *http.Request) { r.Host = "10.1.2.3:8080" })
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(body) != "ok" {
		t.Fatalf("healthz = %d %q, want 200 ok for a kubelet probe", resp.StatusCode, body)
	}
	if resp, _ := b.do(http.MethodPost, h.srv.URL+"/auth/healthz", nil); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST healthz = %d, want 405", resp.StatusCode)
	}
}

func TestResponsesCarrySecurityHeaders(t *testing.T) {
	h := newHarness(t, nil)
	b := h.newBrowser()
	b.login("")
	for _, path := range []string{"/auth/session", "/api/thing", "/"} {
		resp, _ := b.api(path)
		for header, want := range map[string]string{
			"X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer", "X-Frame-Options": "DENY",
		} {
			if got := resp.Header.Get(header); got != want {
				t.Fatalf("%s %s = %q, want %q", path, header, got, want)
			}
		}
		if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") || resp.Header.Get("Strict-Transport-Security") == "" {
			t.Fatalf("%s lacks frame-ancestors or HSTS", path)
		}
	}
	if resp, _ := b.api("/auth/session"); resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("session information must not be cached")
	}
}

func TestNoTokenReachesALogOrAResponseTheBrowserSees(t *testing.T) {
	h := newHarness(t, func(_ *Config, idp *fakeidp.Server) { idp.IDTokenTTL = 5 * time.Minute })
	b := h.newBrowser()
	callback := b.startLogin("")
	code := mustQuery(t, callback, "code")
	state := mustQuery(t, callback, "state")
	b.do(http.MethodGet, callback, nil)
	cookie := b.sessionCookie()

	_, bearer := b.whoami()
	resp, info := b.api("/auth/session")
	h.clock.Advance(4*time.Minute + 45*time.Second)
	_, renewed := b.whoami()
	h.idp.RevokeRefreshTokens()
	h.clock.Advance(10 * time.Minute)
	b.whoami()
	b.do(http.MethodGet, h.srv.URL+"/auth/callback?error=access_denied&state=x", nil)

	logs := h.logs.String()
	for name, secret := range map[string]string{"bearer": bearer, "renewed bearer": renewed, "session cookie": cookie, "authorization code": code, "state": state, "client secret": "s3cret"} {
		if secret == "" {
			t.Fatalf("%s was empty; the test proves nothing", name)
		}
		if strings.Contains(logs, secret) {
			t.Fatalf("the %s appears in the logs:\n%s", name, logs)
		}
	}
	if logs == "" {
		t.Fatal("expected some log events")
	}
	for _, secret := range []string{bearer, cookie} {
		if strings.Contains(info, secret) {
			t.Fatalf("/auth/session leaks a secret: %s", info)
		}
		for _, v := range resp.Header.Values("Set-Cookie") {
			if strings.Contains(v, bearer) {
				t.Fatal("a cookie carries the token")
			}
		}
	}
}

func mustQuery(t *testing.T, raw, key string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil || u.Query().Get(key) == "" {
		t.Fatalf("no %q in %q", key, raw)
	}
	return u.Query().Get(key)
}

func TestTooManyLoginsOrSessionsAreRefusedNotQueuedForever(t *testing.T) {
	t.Run("pending sign-ins", func(t *testing.T) {
		h := newHarness(t, func(c *Config, _ *fakeidp.Server) { c.MaxPendingLogins = 2 })
		for range 2 {
			if resp, _ := h.newBrowser().get("/auth/login"); resp.StatusCode != http.StatusFound {
				t.Fatalf("login = %d", resp.StatusCode)
			}
		}
		if resp, _ := h.newBrowser().get("/auth/login"); resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("a login over the cap = %d, want 503", resp.StatusCode)
		}
		h.clock.Advance(11 * time.Minute)
		if resp, _ := h.newBrowser().get("/auth/login"); resp.StatusCode != http.StatusFound {
			t.Fatalf("abandoned sign-ins must expire, got %d", resp.StatusCode)
		}
	})
	t.Run("sessions", func(t *testing.T) {
		h := newHarness(t, func(c *Config, _ *fakeidp.Server) { c.MaxSessions = 1 })
		first := h.newBrowser()
		first.login("")
		second := h.newBrowser()
		callback := second.startLogin("")
		if resp, _ := second.do(http.MethodGet, callback, nil); resp.StatusCode != http.StatusServiceUnavailable || second.sessionCookie() != "" {
			t.Fatalf("a sign-in over the session cap = %d, want 503 and no session", resp.StatusCode)
		}
		first.do(http.MethodPost, h.srv.URL+PathLogout, func(r *http.Request) { r.Header.Set(CSRFHeader, first.csrfToken()) })
		third := h.newBrowser()
		if resp := third.login(""); resp.StatusCode != http.StatusFound {
			t.Fatal("room freed by a logout must be usable")
		}
	})
}

func TestConfigurationIsValidatedAndLimitsOnlyGoDown(t *testing.T) {
	h := newHarness(t, nil)
	base := Config{IssuerURL: h.idp.Issuer(), ClientID: "studio", ExternalURL: h.srv.URL, HTTPClient: h.idp.HTTPClient()}
	for name, mutate := range map[string]func(*Config){
		"http external URL":         func(c *Config) { c.ExternalURL = "http://studio.example.com" },
		"external URL with a path":  func(c *Config) { c.ExternalURL = "https://studio.example.com/studio" },
		"http issuer":               func(c *Config) { c.IssuerURL = "http://idp.example.com" },
		"no client ID":              func(c *Config) { c.ClientID = "" },
		"session above the ceiling": func(c *Config) { c.MaxSession = 9 * time.Hour },
		"idle above the ceiling":    func(c *Config) { c.IdleTimeout = time.Hour },
		"idle above the session":    func(c *Config) { c.MaxSession, c.IdleTimeout = 10*time.Minute, 20*time.Minute },
		"exchange with no audience": func(c *Config) { c.TokenSource = SourceExchange },
		"unknown token source":      func(c *Config) { c.TokenSource = "cookie" },
	} {
		cfg := base
		mutate(&cfg)
		if _, err := New(context.Background(), cfg); err == nil {
			t.Fatalf("%s: New accepted the configuration", name)
		}
	}
	lowered := base
	lowered.MaxSession, lowered.IdleTimeout = time.Hour, 10*time.Minute
	if _, err := New(context.Background(), lowered); err != nil {
		t.Fatalf("lowering the limits must be allowed: %v", err)
	}
	unreachable := base
	unreachable.IssuerURL = "https://127.0.0.1:1"
	if _, err := New(context.Background(), unreachable); err == nil {
		t.Fatal("a provider that cannot be reached must stop Studio from starting")
	}
}

func TestCredentialNeverPrintsItsToken(t *testing.T) {
	c := Credential{token: "eyJ.super.secret"}
	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, nil))
	logger.Info("call", "credential", c)
	asJSON, _ := json.Marshal(map[string]any{"credential": c})
	for name, rendered := range map[string]string{
		"%v": fmt.Sprintf("%v", c), "%+v": fmt.Sprintf("%+v", c), "%#v": fmt.Sprintf("%#v", c), "%s": fmt.Sprintf("%s", c),
		"%q": fmt.Sprintf("%q", c), "%x": fmt.Sprintf("%x", c), "pointer": fmt.Sprintf("%v", &c), "json": string(asJSON),
		"slog": out.String(), "error": fmt.Errorf("failed: %w", fmt.Errorf("%v", c)).Error(),
	} {
		if strings.Contains(rendered, "super") || strings.Contains(rendered, "eyJ") {
			t.Fatalf("%s prints the token: %q", name, rendered)
		}
	}
	if c.Bearer() != "eyJ.super.secret" {
		t.Fatal("Bearer must still return the token for the Authorization header")
	}
}
