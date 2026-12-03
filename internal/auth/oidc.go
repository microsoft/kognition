// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package auth

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
)

// UsernamePrefixIssuer asks for a username qualified by its issuer ("<issuer>#name"),
// except when the username is the email claim, as Kubernetes does.
const UsernamePrefixIssuer = "issuer"

// ProviderConfig configures a single trusted OIDC issuer.
type ProviderConfig struct {
	// IssuerURL is the OIDC issuer, e.g.
	// https://login.microsoftonline.com/<tenant>/v2.0 for Microsoft Entra ID.
	IssuerURL string
	// Audience is the required expected `aud` (the app/client id).
	Audience string
	// UsernameClaim selects the claim mapped to Identity.Username.
	// Defaults to "email".
	UsernameClaim string
	// GroupsClaim selects the claim mapped to Identity.Groups.
	// Defaults to "groups".
	GroupsClaim string
	// UsernamePrefix is put in front of the username. Empty or "-" means none, which
	// keeps the usernames of an existing install; UsernamePrefixIssuer qualifies a
	// username that does not come from the email claim with the issuer, so two
	// issuers cannot present the same name; anything else is used literally.
	UsernamePrefix string
	// GroupsPrefix is put in front of every group. Required groups and the
	// control-plane admin groups are compared after the prefix is applied.
	GroupsPrefix string
	// RequireEmailVerifiedClaim makes a username taken from the email require an
	// `email_verified` claim that is true. By default the claim is checked only when
	// the provider sends it, as Kubernetes does, because some providers (Microsoft
	// Entra ID among them) do not send it.
	RequireEmailVerifiedClaim bool
}

// ProviderConfigFromEnvironment builds the single provider the servers configure from
// KOGNITION_OIDC_* variables, so every server maps identities the same way. Only the
// exact value "true" turns strict email verification on.
func ProviderConfigFromEnvironment(issuer string) ProviderConfig {
	return ProviderConfig{
		IssuerURL:                 issuer,
		Audience:                  os.Getenv("KOGNITION_OIDC_AUDIENCE"),
		UsernameClaim:             os.Getenv("KOGNITION_OIDC_USERNAME_CLAIM"),
		GroupsClaim:               os.Getenv("KOGNITION_OIDC_GROUPS_CLAIM"),
		UsernamePrefix:            os.Getenv("KOGNITION_OIDC_USERNAME_PREFIX"),
		GroupsPrefix:              os.Getenv("KOGNITION_OIDC_GROUPS_PREFIX"),
		RequireEmailVerifiedClaim: os.Getenv("KOGNITION_OIDC_REQUIRE_EMAIL_VERIFIED_CLAIM") == "true",
	}
}

func (p ProviderConfig) withDefaults() ProviderConfig {
	if p.UsernameClaim == "" {
		p.UsernameClaim = "email"
	}
	if p.GroupsClaim == "" {
		p.GroupsClaim = "groups"
	}
	return p
}

type providerVerifier struct {
	cfg      ProviderConfig
	verifier *oidc.IDTokenVerifier
}

// OIDCAuthenticator verifies bearer JWTs against one or more OIDC providers.
type OIDCAuthenticator struct {
	verifiers []providerVerifier
}

// NewOIDCAuthenticator performs OIDC discovery for each provider and builds the
// token verifiers. It requires network access to each issuer's discovery
// endpoint at construction time.
func NewOIDCAuthenticator(ctx context.Context, providers []ProviderConfig) (*OIDCAuthenticator, error) {
	if len(providers) == 0 {
		return nil, fmt.Errorf("auth: no OIDC providers configured")
	}
	a := &OIDCAuthenticator{}
	for _, p := range providers {
		if strings.TrimSpace(p.IssuerURL) == "" {
			return nil, fmt.Errorf("auth: OIDC issuer is required")
		}
		if strings.TrimSpace(p.Audience) == "" {
			return nil, fmt.Errorf("auth: OIDC audience is required for issuer %q", p.IssuerURL)
		}
		provider, err := oidc.NewProvider(ctx, p.IssuerURL)
		if err != nil {
			return nil, fmt.Errorf("auth: OIDC discovery for %q: %w", p.IssuerURL, err)
		}
		a.addVerifier(provider, p)
	}
	return a, nil
}

// addVerifier registers a verifier for the given provider/config. Split out so
// tests can inject a verifier built against a custom key set.
func (a *OIDCAuthenticator) addVerifier(provider *oidc.Provider, p ProviderConfig) {
	oc := &oidc.Config{ClientID: p.Audience}
	a.verifiers = append(a.verifiers, providerVerifier{
		cfg:      p.withDefaults(),
		verifier: provider.Verifier(oc),
	})
}

// Authenticate implements Authenticator.
func (a *OIDCAuthenticator) Authenticate(ctx context.Context, token string) (*Identity, error) {
	if token == "" {
		return nil, ErrNoToken
	}
	var lastErr error
	for _, pv := range a.verifiers {
		idToken, err := pv.verifier.Verify(ctx, token)
		if err != nil {
			lastErr = err
			continue
		}
		var claims map[string]any
		if err := idToken.Claims(&claims); err != nil {
			return nil, fmt.Errorf("%w: parse claims: %w", ErrInvalidToken, err)
		}
		id, err := identityFromClaims(idToken, claims, pv.cfg)
		if err != nil {
			return nil, err
		}
		return id, nil
	}
	return nil, fmt.Errorf("%w: %w", ErrInvalidToken, lastErr)
}

func identityFromClaims(idToken *oidc.IDToken, claims map[string]any, cfg ProviderConfig) (*Identity, error) {
	id := &Identity{
		Subject: idToken.Subject,
		Issuer:  idToken.Issuer,
		Method:  "oidc",
		Claims:  claims,
	}
	if email, _ := claims["email"].(string); email != "" {
		id.Email = email
	}
	usernameClaim := cfg.UsernameClaim
	switch {
	case stringClaim(claims, cfg.UsernameClaim) != "":
		id.Username = stringClaim(claims, cfg.UsernameClaim)
	case id.Email != "":
		id.Username, usernameClaim = id.Email, "email"
	default:
		id.Username, usernameClaim = idToken.Subject, "sub"
	}
	if usernameClaim == "email" {
		if err := checkEmailVerified(claims, cfg.RequireEmailVerifiedClaim); err != nil {
			return nil, err
		}
	}
	id.Username = usernamePrefix(cfg.UsernamePrefix, idToken.Issuer, usernameClaim) + id.Username
	id.Groups = toStringSlice(claims[cfg.GroupsClaim])
	if cfg.GroupsPrefix != "" {
		prefixed := make([]string, len(id.Groups))
		for index, group := range id.Groups {
			prefixed[index] = cfg.GroupsPrefix + group
		}
		id.Groups = prefixed
	}
	return id, nil
}

func stringClaim(claims map[string]any, name string) string {
	value, _ := claims[name].(string)
	return value
}

// checkEmailVerified refuses an email that the provider says is not verified. A
// claim that is absent is accepted unless the provider is configured to always
// send it; anything other than the boolean true counts as not verified.
func checkEmailVerified(claims map[string]any, require bool) error {
	value, present := claims["email_verified"]
	if !present {
		if require {
			return fmt.Errorf("%w: the email_verified claim is required to use the email as the username", ErrInvalidToken)
		}
		return nil
	}
	if verified, _ := value.(bool); !verified {
		return fmt.Errorf("%w: the email is not verified", ErrInvalidToken)
	}
	return nil
}

func usernamePrefix(configured, issuer, claim string) string {
	switch configured {
	case "", "-":
		return ""
	case UsernamePrefixIssuer:
		if claim == "email" {
			return ""
		}
		return issuer + "#"
	default:
		return configured
	}
}

func toStringSlice(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}
