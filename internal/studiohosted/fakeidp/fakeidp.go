// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Package fakeidp is an in-process OpenID Connect provider for tests. It serves
// discovery, a JWKS, the authorization-code flow with PKCE, refresh, and RFC 8693
// token exchange over TLS, and signs real RS256 tokens, so a verifier or a
// kube-apiserver under test checks them as it would a real provider's.
package fakeidp

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// User is the person the provider signs in.
type User struct {
	Subject string
	Email   string
	Groups  []string
}

// Server is a running fake provider.
type Server struct {
	*httptest.Server

	// Now is the provider's clock. Tests move it to expire tokens.
	Now func() time.Time

	// IDTokenTTL and AccessTokenTTL set the lifetime of the tokens it issues.
	IDTokenTTL     time.Duration
	AccessTokenTTL time.Duration

	// NoRefreshToken stops the provider issuing refresh tokens.
	NoRefreshToken bool
	// OmitIDTokenOnRefresh makes a refresh answer without an id_token.
	OmitIDTokenOnRefresh bool
	// RefreshSubject, when set, is the subject a refreshed token names.
	RefreshSubject string
	// NoExchange makes the token endpoint refuse RFC 8693 exchange.
	NoExchange bool
	// WrongNonce makes the ID token carry a nonce the client did not send.
	WrongNonce bool
	// HTTPEndpoint names one discovered endpoint ("authorization", "token" or "jwks")
	// that discovery advertises over plain http, as a misconfigured provider might.
	HTTPEndpoint string

	clientID     string
	clientSecret string
	key          *rsa.PrivateKey
	signer       jose.Signer

	mu        sync.Mutex
	user      User
	redirects map[string]bool
	codes     map[string]codeGrant
	refresh   map[string]refreshGrant
	calls     map[string]int
	exchanged []string
}

type codeGrant struct {
	user        User
	challenge   string
	nonce       string
	redirectURI string
	used        bool
}

type refreshGrant struct {
	user    User
	revoked bool
}

const keyID = "fakeidp-1"

// New starts a provider that knows one client. An empty secret makes it a public
// client. The server stops when the test ends.
func New(t testing.TB, clientID, clientSecret string) *Server {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate signing key: %v", err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: keyID}}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatalf("create signer: %v", err)
	}
	s := &Server{
		Now:            time.Now,
		IDTokenTTL:     10 * time.Minute,
		AccessTokenTTL: 10 * time.Minute,
		clientID:       clientID,
		clientSecret:   clientSecret,
		key:            key,
		signer:         signer,
		user:           User{Subject: "user-1", Email: "alice@example.com", Groups: []string{"team-a"}},
		redirects:      map[string]bool{},
		codes:          map[string]codeGrant{},
		refresh:        map[string]refreshGrant{},
		calls:          map[string]int{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", s.discovery)
	mux.HandleFunc("GET /jwks", s.jwks)
	mux.HandleFunc("GET /authorize", s.authorize)
	mux.HandleFunc("POST /token", s.token)
	s.Server = httptest.NewTLSServer(mux)
	t.Cleanup(s.Server.Close)
	return s
}

// Issuer is the issuer URL a client is configured with.
func (s *Server) Issuer() string { return s.Server.URL }

// CAPEM is the certificate that signs the provider's TLS endpoint.
func (s *Server) CAPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Server.Certificate().Raw})
}

// HTTPClient trusts the provider's certificate.
func (s *Server) HTTPClient() *http.Client { return s.Server.Client() }

// AllowRedirect registers a redirect URI for the client.
func (s *Server) AllowRedirect(uri string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.redirects[uri] = true
}

// SetUser changes the person the next sign-in returns.
func (s *Server) SetUser(u User) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.user = u
}

// RevokeRefreshTokens makes every refresh token issued so far fail.
func (s *Server) RevokeRefreshTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for token, grant := range s.refresh {
		grant.revoked = true
		s.refresh[token] = grant
	}
}

// Calls counts the requests the token endpoint served for a grant type.
func (s *Server) Calls(grant string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[grant]
}

// Exchanged lists the audiences token exchange was asked for.
func (s *Server) Exchanged() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.exchanged...)
}

// Mint signs a token for a person, valid for ttl from the provider's clock.
func (s *Server) Mint(u User, audience, nonce string, ttl time.Duration) string {
	now := s.Now()
	claims := map[string]any{
		"iss":            s.Issuer(),
		"sub":            u.Subject,
		"aud":            audience,
		"iat":            now.Unix(),
		"exp":            now.Add(ttl).Unix(),
		"email":          u.Email,
		"email_verified": true,
		"groups":         u.Groups,
	}
	if nonce != "" {
		claims["nonce"] = nonce
	}
	token, err := jwt.Signed(s.signer).Claims(claims).Serialize()
	if err != nil {
		panic(fmt.Sprintf("fakeidp: sign token: %v", err))
	}
	return token
}

// endpoint is where discovery says a named endpoint is.
func (s *Server) endpoint(name, path string) string {
	base := s.Issuer()
	if s.HTTPEndpoint == name {
		base = "http://" + strings.TrimPrefix(base, "https://")
	}
	return base + path
}

func (s *Server) discovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                s.Issuer(),
		"authorization_endpoint":                s.endpoint("authorization", "/authorize"),
		"token_endpoint":                        s.endpoint("token", "/token"),
		"jwks_uri":                              s.endpoint("jwks", "/jwks"),
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"code_challenge_methods_supported":      []string{"S256"},
	})
}

func (s *Server) jwks(w http.ResponseWriter, _ *http.Request) {
	set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &s.key.PublicKey, KeyID: keyID, Algorithm: string(jose.RS256), Use: "sig"}}}
	writeJSON(w, http.StatusOK, set)
}

// registeredRedirect returns the registered redirect URI equal to candidate, or "".
func (s *Server) registeredRedirect(candidate string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for registered := range s.redirects {
		if registered == candidate {
			return registered
		}
	}
	return ""
}

// authorize signs the configured person in without a prompt and sends the browser
// back with a one-time code.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	// The redirect target is the registered URI itself, selected by comparison, and
	// never the string the request supplied.
	redirect := s.registeredRedirect(q.Get("redirect_uri"))
	if q.Get("client_id") != s.clientID || redirect == "" || q.Get("response_type") != "code" {
		http.Error(w, "invalid_request", http.StatusBadRequest)
		return
	}
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("state") == "" {
		http.Error(w, "invalid_request: PKCE and state are required", http.StatusBadRequest)
		return
	}
	code := random()
	s.mu.Lock()
	s.codes[code] = codeGrant{user: s.user, challenge: q.Get("code_challenge"), nonce: q.Get("nonce"), redirectURI: redirect}
	s.mu.Unlock()
	target, err := url.Parse(redirect)
	if err != nil {
		http.Error(w, "invalid_request", http.StatusBadRequest)
		return
	}
	values := target.Query()
	values.Set("code", code)
	values.Set("state", q.Get("state"))
	target.RawQuery = values.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, "invalid_request")
		return
	}
	if !s.authenticateClient(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="fakeidp"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	grant := r.PostForm.Get("grant_type")
	s.mu.Lock()
	s.calls[grant]++
	s.mu.Unlock()
	switch grant {
	case "authorization_code":
		s.codeGrant(w, r)
	case "refresh_token":
		s.refreshGrant(w, r)
	case "urn:ietf:params:oauth:grant-type:token-exchange":
		s.exchangeGrant(w, r)
	default:
		oauthError(w, "unsupported_grant_type")
	}
}

func (s *Server) authenticateClient(r *http.Request) bool {
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id != s.clientID {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(secret), []byte(s.clientSecret)) == 1
}

func (s *Server) codeGrant(w http.ResponseWriter, r *http.Request) {
	code := r.PostForm.Get("code")
	s.mu.Lock()
	grant, ok := s.codes[code]
	if ok {
		used := grant.used
		grant.used = true
		s.codes[code] = grant
		ok = !used
	}
	s.mu.Unlock()
	if !ok || r.PostForm.Get("redirect_uri") != grant.redirectURI {
		oauthError(w, "invalid_grant")
		return
	}
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != grant.challenge {
		oauthError(w, "invalid_grant")
		return
	}
	nonce := grant.nonce
	if s.WrongNonce {
		nonce = "not-the-clients-nonce"
	}
	s.issue(w, grant.user, nonce, true)
}

func (s *Server) refreshGrant(w http.ResponseWriter, r *http.Request) {
	token := r.PostForm.Get("refresh_token")
	s.mu.Lock()
	grant, ok := s.refresh[token]
	s.mu.Unlock()
	if !ok || grant.revoked {
		oauthError(w, "invalid_grant")
		return
	}
	user := grant.user
	if s.RefreshSubject != "" {
		user.Subject = s.RefreshSubject
	}
	s.issue(w, user, "", !s.OmitIDTokenOnRefresh)
}

func (s *Server) exchangeGrant(w http.ResponseWriter, r *http.Request) {
	if s.NoExchange {
		oauthError(w, "unsupported_grant_type")
		return
	}
	subject := r.PostForm.Get("subject_token")
	audience := r.PostForm.Get("audience")
	if subject == "" || audience == "" {
		oauthError(w, "invalid_request")
		return
	}
	parsed, err := jwt.ParseSigned(subject, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil {
		oauthError(w, "invalid_grant")
		return
	}
	var claims struct {
		Email  string   `json:"email"`
		Groups []string `json:"groups"`
		jwt.Claims
	}
	if err := parsed.Claims(&s.key.PublicKey, &claims); err != nil || claims.Expiry == nil || !claims.Expiry.Time().After(s.Now()) {
		oauthError(w, "invalid_grant")
		return
	}
	s.mu.Lock()
	s.exchanged = append(s.exchanged, audience)
	s.mu.Unlock()
	user := User{Subject: claims.Subject, Email: claims.Email, Groups: claims.Groups}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":      s.Mint(user, audience, "", s.AccessTokenTTL),
		"issued_token_type": "urn:ietf:params:oauth:token-type:access_token",
		"token_type":        "Bearer",
		"expires_in":        int(s.AccessTokenTTL.Seconds()),
	})
}

func (s *Server) issue(w http.ResponseWriter, user User, nonce string, withIDToken bool) {
	body := map[string]any{
		"access_token": s.Mint(user, s.clientID, "", s.AccessTokenTTL),
		"token_type":   "Bearer",
		"expires_in":   int(s.AccessTokenTTL.Seconds()),
	}
	if withIDToken {
		body["id_token"] = s.Mint(user, s.clientID, nonce, s.IDTokenTTL)
	}
	if !s.NoRefreshToken {
		refresh := random()
		s.mu.Lock()
		s.refresh[refresh] = refreshGrant{user: user}
		s.mu.Unlock()
		body["refresh_token"] = refresh
	}
	writeJSON(w, http.StatusOK, body)
}

func random() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func oauthError(w http.ResponseWriter, code string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
