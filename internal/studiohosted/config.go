// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Package studiohosted is the sign-in and session layer of a hosted Kognition Studio
// (ADR-0032). A browser holds one opaque session cookie; the person's own token stays
// in this process, and every Kubernetes request is made with it, so the cluster
// authorizes and audits the person and not the Studio.
package studiohosted

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Ceilings for the session limits (ADR-0032, OD-4b). A deployment may lower them.
const (
	CeilingMaxSession  = 8 * time.Hour
	CeilingIdleTimeout = 30 * time.Minute
)

// Where the token the cluster receives comes from.
const (
	// SourceIDToken sends the ID token, the one a Kubernetes OIDC authenticator
	// is configured for by default.
	SourceIDToken = "id_token"
	// SourceAccessToken sends the access token, for clusters that accept it.
	SourceAccessToken = "access_token"
	// SourceExchange trades the person's token for one issued for the cluster, using
	// RFC 8693 token exchange.
	SourceExchange = "exchange"
)

// Config configures a hosted Studio's sign-in.
type Config struct {
	// IssuerURL is the OIDC provider the cluster's API server also trusts.
	IssuerURL string
	// ClientID and ClientSecret identify Studio to the provider. The secret may be
	// empty for a public client, which still uses PKCE.
	ClientID     string
	ClientSecret string
	// ExternalURL is where people reach Studio, for example https://studio.example.com.
	// It must be https with no path; the sign-in redirect URI is derived from it.
	ExternalURL string
	// Scopes defaults to openid, email, profile and offline_access.
	Scopes []string

	// TokenSource is SourceIDToken (the default), SourceAccessToken or SourceExchange.
	TokenSource string
	// ExchangeAudience is who the exchanged token is for; required for SourceExchange.
	ExchangeAudience string
	// ExchangeSubjectToken is the token offered for exchange: access_token (the
	// default) or id_token.
	ExchangeSubjectToken string
	// ExchangeEndpoint overrides the provider's token endpoint for exchange.
	ExchangeEndpoint string

	// MaxSession and IdleTimeout default to their ceilings and can only be lowered.
	MaxSession  time.Duration
	IdleTimeout time.Duration
	// MaxSessions and MaxPendingLogins bound memory against a flood of sign-ins.
	MaxSessions      int
	MaxPendingLogins int

	// UsernameClaim picks the claim shown as the person's name. It is display only:
	// the cluster decides who the person is from its own configuration.
	UsernameClaim string

	// HTTPClient reaches the provider. It defaults to a client with a timeout.
	HTTPClient *http.Client
	// Now is the clock; tests replace it.
	Now func() time.Time
	// Logger receives events that never carry a token, code or cookie.
	Logger *slog.Logger
}

const (
	defaultMaxSessions      = 1000
	defaultMaxPendingLogins = 200
	loginTimeout            = 10 * time.Minute
	refreshSkew             = 30 * time.Second
)

var defaultScopes = []string{"openid", "email", "profile", "offline_access"}

func (c Config) normalized() (Config, *url.URL, error) {
	var problems []string
	if u, err := url.Parse(c.IssuerURL); err != nil || u.Scheme != "https" || u.Host == "" {
		problems = append(problems, "issuer URL must be an https URL")
	}
	if c.ClientID == "" {
		problems = append(problems, "client ID is required")
	}
	external, err := url.Parse(c.ExternalURL)
	if err != nil || external.Scheme != "https" || external.Host == "" || (external.Path != "" && external.Path != "/") || external.RawQuery != "" || external.User != nil {
		problems = append(problems, "external URL must be an https origin with no path, such as https://studio.example.com")
		external = &url.URL{}
	}
	if len(c.Scopes) == 0 {
		c.Scopes = append([]string(nil), defaultScopes...)
	}
	switch c.TokenSource {
	case "":
		c.TokenSource = SourceIDToken
	case SourceIDToken, SourceAccessToken:
	case SourceExchange:
		if c.ExchangeAudience == "" {
			problems = append(problems, "exchange needs an audience")
		}
	default:
		problems = append(problems, fmt.Sprintf("token source %q is not one of id_token, access_token, exchange", c.TokenSource))
	}
	switch c.ExchangeSubjectToken {
	case "":
		c.ExchangeSubjectToken = SourceAccessToken
	case SourceIDToken, SourceAccessToken:
	default:
		problems = append(problems, "exchange subject token must be id_token or access_token")
	}
	if c.ExchangeEndpoint != "" {
		if u, err := url.Parse(c.ExchangeEndpoint); err != nil || u.Scheme != "https" || u.Host == "" {
			problems = append(problems, "exchange endpoint must be an https URL")
		}
	}
	if c.MaxSession == 0 {
		c.MaxSession = CeilingMaxSession
	}
	if c.IdleTimeout == 0 {
		c.IdleTimeout = CeilingIdleTimeout
	}
	if c.MaxSession < 0 || c.MaxSession > CeilingMaxSession {
		problems = append(problems, fmt.Sprintf("maximum session must be positive and at most %s", CeilingMaxSession))
	}
	if c.IdleTimeout < 0 || c.IdleTimeout > CeilingIdleTimeout {
		problems = append(problems, fmt.Sprintf("idle timeout must be positive and at most %s", CeilingIdleTimeout))
	}
	if c.IdleTimeout > c.MaxSession {
		problems = append(problems, "idle timeout cannot exceed the maximum session")
	}
	if c.MaxSessions <= 0 {
		c.MaxSessions = defaultMaxSessions
	}
	if c.MaxPendingLogins <= 0 {
		c.MaxPendingLogins = defaultMaxPendingLogins
	}
	if c.HTTPClient == nil {
		c.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	if len(problems) > 0 {
		return Config{}, nil, errors.New("hosted Studio sign-in: " + strings.Join(problems, "; "))
	}
	return c, external, nil
}
