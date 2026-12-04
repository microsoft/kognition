// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package studiohosted

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

const (
	// SessionCookie holds the one opaque value the browser keeps. The __Host- prefix
	// makes browsers refuse it unless it is Secure, host-only and scoped to "/".
	SessionCookie = "__Host-kognition-session"
	loginCookie   = "__Host-kognition-login"

	// CSRFHeader carries the session's CSRF token on state-changing requests.
	CSRFHeader = "X-Kognition-CSRF"

	// BackgroundHeader marks a read the page made on a timer, not because the person did
	// something. The session must still be alive for it, but it does not count as
	// activity, so a tab left open cannot keep a session from going idle.
	BackgroundHeader = "X-Kognition-Background"

	PathLogin    = "/auth/login"
	PathCallback = "/auth/callback"
	PathLogout   = "/auth/logout"
	PathSession  = "/auth/session"
	PathHealth   = "/auth/healthz"

	tokenTypeAccess = "urn:ietf:params:oauth:token-type:access_token"
	tokenTypeID     = "urn:ietf:params:oauth:token-type:id_token"
)

// Manager runs sign-in and holds the sessions of one hosted Studio.
type Manager struct {
	cfg         Config
	external    *url.URL
	redirectURI string
	authURL     string
	tokenURL    string
	verifier    *oidc.IDTokenVerifier
	baseCtx     context.Context

	mu       sync.Mutex
	sessions map[string]*Session
	pending  map[string]*pendingLogin
}

// pendingLogin is a sign-in that has left for the provider and not yet come back.
type pendingLogin struct {
	verifier   string
	nonce      string
	returnTo   string
	cookieHash [sha256.Size]byte
	created    time.Time
}

// New discovers the provider and starts the manager. It fails when the provider
// cannot be reached, so a misconfigured Studio does not start. The manager stops
// sweeping expired sessions when ctx ends.
func New(ctx context.Context, cfg Config) (*Manager, error) {
	cfg, external, err := cfg.normalized()
	if err != nil {
		return nil, err
	}
	if cfg.HTTPClient.CheckRedirect == nil {
		client := *cfg.HTTPClient
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		cfg.HTTPClient = &client
	}
	baseCtx := oidc.ClientContext(ctx, cfg.HTTPClient)
	provider, err := oidc.NewProvider(baseCtx, cfg.IssuerURL)
	if err != nil {
		return nil, fmt.Errorf("hosted Studio sign-in: discover the OIDC provider: %w", err)
	}
	endpoint := provider.Endpoint()
	var discovered struct {
		JWKSURL string `json:"jwks_uri"`
	}
	if err := provider.Claims(&discovered); err != nil {
		return nil, fmt.Errorf("hosted Studio sign-in: read the provider's discovery document: %w", err)
	}
	// The issuer is https, but it chooses where the rest of the flow goes. A client
	// secret, an authorization code or a refresh token must never be sent over plain
	// http, and signing keys must not be fetched that way.
	for name, address := range map[string]string{"authorization": endpoint.AuthURL, "token": endpoint.TokenURL, "jwks": discovered.JWKSURL} {
		if err := requireHTTPS(address); err != nil {
			return nil, fmt.Errorf("hosted Studio sign-in: the provider's %s endpoint %w", name, err)
		}
	}
	m := &Manager{
		cfg:         cfg,
		external:    external,
		redirectURI: strings.TrimSuffix(external.String(), "/") + PathCallback,
		authURL:     endpoint.AuthURL,
		tokenURL:    endpoint.TokenURL,
		verifier:    provider.Verifier(&oidc.Config{ClientID: cfg.ClientID, Now: cfg.Now}),
		baseCtx:     baseCtx,
		sessions:    map[string]*Session{},
		pending:     map[string]*pendingLogin{},
	}
	go m.janitor(ctx)
	return m, nil
}

// RedirectURI is the address to register with the provider for this Studio.
func (m *Manager) RedirectURI() string { return m.redirectURI }

func (m *Manager) providerContext(ctx context.Context) context.Context {
	return oidc.ClientContext(ctx, m.cfg.HTTPClient)
}

func (m *Manager) janitor(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.sweep()
		}
	}
}

// sweep drops sign-ins that were abandoned and sessions that are over.
func (m *Manager) sweep() {
	now := m.cfg.Now()
	m.mu.Lock()
	for state, p := range m.pending {
		if now.Sub(p.created) > loginTimeout {
			delete(m.pending, state)
		}
	}
	sessions := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.Unlock()
	for _, s := range sessions {
		s.mu.Lock()
		if !s.aliveLocked(now) {
			s.endLocked()
			s.mu.Unlock()
			m.forget(s.key)
			continue
		}
		s.mu.Unlock()
	}
}

func (m *Manager) forget(key string) {
	m.mu.Lock()
	delete(m.sessions, key)
	m.mu.Unlock()
}

// Middleware serves the sign-in routes and lets a request through to next only with a
// valid session, and, for a state-changing method, a valid CSRF proof. The session is
// on the request context for next.
func (m *Manager) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w, r)
		// A kubelet probe addresses the pod, not the external host, and has no session.
		if r.URL.Path == PathHealth {
			m.requireMethod(w, r, http.MethodGet, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
			return
		}
		if !strings.EqualFold(r.Host, m.external.Host) {
			http.Error(w, "unknown host", http.StatusMisdirectedRequest)
			return
		}
		switch r.URL.Path {
		case PathLogin:
			m.requireMethod(w, r, http.MethodGet, m.login)
			return
		case PathCallback:
			m.requireMethod(w, r, http.MethodGet, m.callback)
			return
		case PathLogout:
			m.requireMethod(w, r, http.MethodPost, m.logout)
			return
		case PathSession:
			m.requireMethod(w, r, http.MethodGet, m.sessionInfo)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/auth/") {
			http.NotFound(w, r)
			return
		}
		s := m.authenticate(r)
		if s == nil {
			m.deny(w, r)
			return
		}
		if !m.csrfAllowed(r, s) {
			writeError(w, http.StatusForbidden, "request refused: it did not come from this Studio")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, s)))
	})
}

func (m *Manager) requireMethod(w http.ResponseWriter, r *http.Request, method string, h http.HandlerFunc) {
	if r.Method != method {
		w.Header().Set("Allow", method)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	h(w, r)
}

func setSecurityHeaders(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "frame-ancestors 'none'; base-uri 'self'; form-action 'self'; object-src 'none'")
	h.Set("Strict-Transport-Security", "max-age=31536000")
	if strings.HasPrefix(r.URL.Path, "/auth/") || strings.HasPrefix(r.URL.Path, "/api/") {
		h.Set("Cache-Control", "no-store")
	} else {
		h.Set("Cache-Control", "private, no-cache")
	}
}

// authenticate returns the session a request's cookie names, or nil.
func (m *Manager) authenticate(r *http.Request) *Session {
	cookie, err := r.Cookie(SessionCookie)
	if err != nil || cookie.Value == "" {
		return nil
	}
	key := hashKey(cookie.Value)
	m.mu.Lock()
	s := m.sessions[key]
	m.mu.Unlock()
	if s == nil {
		return nil
	}
	// A background poll must find the session alive but is not the person's activity.
	background := r.Method == http.MethodGet && r.Header.Get(BackgroundHeader) == "1"
	if !s.touch(m.cfg.Now(), !background) {
		m.forget(key)
		return nil
	}
	return s
}

// deny answers a request that has no session: a browser navigation is sent to sign
// in and then back; anything else gets 401 for the page's script to act on.
func (m *Manager) deny(w http.ResponseWriter, r *http.Request) {
	if _, err := r.Cookie(SessionCookie); err == nil {
		http.SetCookie(w, clearCookie(SessionCookie))
	}
	if isNavigation(r) {
		target := PathLogin
		if back := safeReturn(r.URL.RequestURI()); back != "/" {
			target += "?return=" + url.QueryEscape(back)
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "sign in required", "login": PathLogin})
}

func isNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	if mode := r.Header.Get("Sec-Fetch-Mode"); mode != "" {
		return mode == "navigate"
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// csrfAllowed requires, for a state-changing method, that the request came from this
// Studio's own pages: the browser's fetch metadata and Origin must agree, and the
// request must carry the session's CSRF token, which a page on another site cannot
// read. The session cookie alone is never enough.
func (m *Manager) csrfAllowed(r *http.Request, s *Session) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != m.origin() {
		return false
	}
	return s.csrfMatches(r.Header.Get(CSRFHeader))
}

func (m *Manager) origin() string { return m.external.Scheme + "://" + m.external.Host }

// login sends the browser to the provider with a fresh state, nonce and PKCE
// challenge, and binds the attempt to this browser with a short-lived cookie so a
// callback someone else started cannot be completed here.
func (m *Manager) login(w http.ResponseWriter, r *http.Request) {
	now := m.cfg.Now()
	m.sweep()
	state, nonce, verifier, binding := random(), random(), random(), random()
	m.mu.Lock()
	if len(m.pending) >= m.cfg.MaxPendingLogins {
		m.mu.Unlock()
		m.cfg.Logger.Warn("studio sign-in refused", "reason", "too many sign-ins in progress")
		writeError(w, http.StatusServiceUnavailable, "too many people are signing in; try again in a moment")
		return
	}
	m.pending[state] = &pendingLogin{
		verifier:   verifier,
		nonce:      nonce,
		returnTo:   safeReturn(r.URL.Query().Get("return")),
		cookieHash: sha256.Sum256([]byte(binding)),
		created:    now,
	}
	m.mu.Unlock()

	challenge := sha256.Sum256([]byte(verifier))
	target, err := url.Parse(m.authURL)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "sign-in is not available")
		return
	}
	q := target.Query()
	q.Set("response_type", "code")
	q.Set("client_id", m.cfg.ClientID)
	q.Set("redirect_uri", m.redirectURI)
	q.Set("scope", strings.Join(m.cfg.Scopes, " "))
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	q.Set("code_challenge_method", "S256")
	target.RawQuery = q.Encode()

	// Lax, because the provider's redirect back is a cross-site navigation.
	http.SetCookie(w, &http.Cookie{Name: loginCookie, Value: binding, Path: "/", MaxAge: int(loginTimeout.Seconds()), HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, target.String(), http.StatusFound)
}

func (m *Manager) callback(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, clearCookie(loginCookie))
	q := r.URL.Query()
	state := q.Get("state")
	m.mu.Lock()
	attempt := m.pending[state]
	delete(m.pending, state)
	m.mu.Unlock()

	fail := func(reason string) {
		m.cfg.Logger.Info("studio sign-in failed", "reason", reason)
		writeError(w, http.StatusBadRequest, "sign-in failed; go back and try again")
	}
	if q.Get("error") != "" {
		fail("the provider returned an error")
		return
	}
	binding, err := r.Cookie(loginCookie)
	if attempt == nil || err != nil || q.Get("code") == "" {
		fail("unknown or repeated sign-in")
		return
	}
	bound := sha256.Sum256([]byte(binding.Value))
	if subtle.ConstantTimeCompare(bound[:], attempt.cookieHash[:]) != 1 {
		fail("sign-in was not started by this browser")
		return
	}
	now := m.cfg.Now()
	if now.Sub(attempt.created) > loginTimeout {
		fail("sign-in took too long")
		return
	}

	ctx := m.providerContext(r.Context())
	resp, err := m.tokenRequest(ctx, m.tokenURL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {q.Get("code")},
		"redirect_uri":  {m.redirectURI},
		"code_verifier": {attempt.verifier},
	})
	if err != nil || resp.IDToken == "" || resp.AccessToken == "" {
		fail("the provider did not issue tokens")
		return
	}
	idToken, err := m.verifier.Verify(ctx, resp.IDToken)
	if err != nil {
		fail("the ID token did not verify")
		return
	}
	if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(attempt.nonce)) != 1 {
		fail("the ID token's nonce did not match")
		return
	}
	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		fail("the ID token's claims could not be read")
		return
	}

	cookieValue := random()
	s := &Session{
		manager:      m,
		key:          hashKey(cookieValue),
		subject:      idToken.Subject,
		username:     m.displayName(claims, idToken.Subject),
		csrf:         random(),
		created:      now,
		lastSeen:     now,
		idToken:      resp.IDToken,
		idExpiry:     idToken.Expiry,
		accessToken:  resp.AccessToken,
		accessExpiry: now.Add(time.Duration(resp.ExpiresIn) * time.Second),
		refreshToken: resp.RefreshToken,
	}
	s.mu.Lock()
	err = s.renewLocked(ctx, now)
	s.mu.Unlock()
	if err != nil {
		fail("the token the cluster needs could not be obtained")
		return
	}

	// Signing in again replaces the session this browser held, so the earlier cookie
	// stops working instead of living on until it expires.
	if previous, err := r.Cookie(SessionCookie); err == nil && previous.Value != "" {
		m.mu.Lock()
		old := m.sessions[hashKey(previous.Value)]
		m.mu.Unlock()
		if old != nil {
			old.End()
		}
	}

	m.sweep()
	m.mu.Lock()
	if len(m.sessions) >= m.cfg.MaxSessions {
		m.mu.Unlock()
		m.cfg.Logger.Warn("studio sign-in refused", "reason", "too many sessions")
		writeError(w, http.StatusServiceUnavailable, "Studio is at its session limit; try again later")
		return
	}
	m.sessions[s.key] = s
	m.mu.Unlock()

	m.cfg.Logger.Info("studio session started")
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Value: cookieValue, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, attempt.returnTo, http.StatusFound)
}

func (m *Manager) logout(w http.ResponseWriter, r *http.Request) {
	s := m.authenticate(r)
	if s == nil {
		if _, err := r.Cookie(SessionCookie); err == nil {
			http.SetCookie(w, clearCookie(SessionCookie))
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !m.csrfAllowed(r, s) {
		writeError(w, http.StatusForbidden, "request refused: it did not come from this Studio")
		return
	}
	http.SetCookie(w, clearCookie(SessionCookie))
	s.End()
	m.cfg.Logger.Info("studio session ended", "reason", "signed out")
	w.WriteHeader(http.StatusNoContent)
}

// sessionInfo tells the page who is signed in and gives it the CSRF token.
func (m *Manager) sessionInfo(w http.ResponseWriter, r *http.Request) {
	s := m.authenticate(r)
	if s == nil {
		m.deny(w, r)
		return
	}
	s.mu.Lock()
	idleEnds, maxEnds := s.lastSeen.Add(m.cfg.IdleTimeout), s.created.Add(m.cfg.MaxSession)
	s.mu.Unlock()
	ends := maxEnds
	if idleEnds.Before(ends) {
		ends = idleEnds
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"username":    s.username,
		"csrfToken":   s.csrf,
		"expiresAt":   ends.UTC().Format(time.RFC3339),
		"maxEndsAt":   maxEnds.UTC().Format(time.RFC3339),
		"idleSeconds": int(m.cfg.IdleTimeout.Seconds()),
	})
}

func (m *Manager) displayName(claims map[string]any, subject string) string {
	candidates := []string{m.cfg.UsernameClaim, "email", "preferred_username", "name"}
	for _, claim := range candidates {
		if claim == "" {
			continue
		}
		if value, ok := claims[claim].(string); ok && value != "" {
			return value
		}
	}
	return subject
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

var errTokenEndpoint = errors.New("token endpoint refused the request")

// tokenRequest posts to a token endpoint as this client. Its errors say only that
// the request failed: a provider's error body is not carried into logs.
func (m *Manager) tokenRequest(ctx context.Context, endpoint string, form url.Values) (*tokenResponse, error) {
	form = cloneValues(form)
	if m.cfg.ClientSecret == "" {
		form.Set("client_id", m.cfg.ClientID)
	}
	req, err := http.NewRequestWithContext(m.providerContext(ctx), http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, errTokenEndpoint
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if m.cfg.ClientSecret != "" {
		req.SetBasicAuth(url.QueryEscape(m.cfg.ClientID), url.QueryEscape(m.cfg.ClientSecret))
	}
	resp, err := m.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, errTokenEndpoint
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil, errTokenEndpoint
	}
	var out tokenResponse
	if err := json.Unmarshal(body, &out); err != nil || !strings.EqualFold(out.TokenType, "bearer") {
		return nil, errTokenEndpoint
	}
	return &out, nil
}

// exchange trades a token the provider issued the person for one issued for the
// cluster (RFC 8693).
func (m *Manager) exchange(ctx context.Context, subject, subjectType string, now time.Time) (string, time.Time, error) {
	endpoint := m.tokenURL
	if m.cfg.ExchangeEndpoint != "" {
		endpoint = m.cfg.ExchangeEndpoint
	}
	resp, err := m.tokenRequest(ctx, endpoint, url.Values{
		"grant_type":           {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"subject_token":        {subject},
		"subject_token_type":   {subjectType},
		"requested_token_type": {tokenTypeAccess},
		"audience":             {m.cfg.ExchangeAudience},
	})
	if err != nil || resp.AccessToken == "" || resp.ExpiresIn <= 0 {
		return "", time.Time{}, errExchangeFailed
	}
	return resp.AccessToken, now.Add(time.Duration(resp.ExpiresIn) * time.Second), nil
}

// requireHTTPS refuses anything but an absolute https URL that carries no credentials.
func requireHTTPS(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("must be an https URL")
	}
	return nil
}

// safeReturn keeps a post-sign-in destination on this Studio: a path, never another
// site, never a sign-in route.
func safeReturn(raw string) string {
	if raw == "" || raw[0] != '/' || strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, "/\\") || strings.HasPrefix(raw, "/auth/") {
		return "/"
	}
	for _, c := range raw {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return "/"
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}
	return raw
}

func clearCookie(name string) *http.Cookie {
	return &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode}
}

func cloneValues(v url.Values) url.Values {
	out := make(url.Values, len(v)+1)
	for k, vs := range v {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

func hashKey(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func random() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("studiohosted: no randomness: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
