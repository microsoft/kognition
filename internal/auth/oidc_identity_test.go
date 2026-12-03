// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package auth

import (
	"context"
	"crypto/rsa"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestEmailUsernameRequiresAVerifiedEmailWhenTheProviderSaysSo(t *testing.T) {
	issuer, priv, kid := newTestOIDCProvider(t)
	ctx := context.Background()
	tests := []struct {
		name    string
		config  ProviderConfig
		claims  jwt.MapClaims
		wantErr bool
		want    string
	}{
		{name: "verified email is the username", claims: jwt.MapClaims{"email": "a@x.example", "email_verified": true}, want: "a@x.example"},
		{name: "unverified email is refused", claims: jwt.MapClaims{"email": "a@x.example", "email_verified": false}, wantErr: true},
		{name: "a string false is not verified", claims: jwt.MapClaims{"email": "a@x.example", "email_verified": "false"}, wantErr: true},
		{name: "a missing claim is accepted, as Kubernetes does", claims: jwt.MapClaims{"email": "a@x.example"}, want: "a@x.example"},
		{name: "a missing claim is refused when the provider always sends it", config: ProviderConfig{RequireEmailVerifiedClaim: true}, claims: jwt.MapClaims{"email": "a@x.example"}, wantErr: true},
		{name: "strict mode accepts a verified email", config: ProviderConfig{RequireEmailVerifiedClaim: true}, claims: jwt.MapClaims{"email": "a@x.example", "email_verified": true}, want: "a@x.example"},
		{name: "the fallback to email is checked too", config: ProviderConfig{UsernameClaim: "preferred_username"}, claims: jwt.MapClaims{"email": "a@x.example", "email_verified": false}, wantErr: true},
		{name: "an email that is not the username is not checked", config: ProviderConfig{UsernameClaim: "preferred_username"}, claims: jwt.MapClaims{"preferred_username": "alice", "email": "a@x.example", "email_verified": false}, want: "alice"},
		{name: "a subject username does not depend on email", claims: jwt.MapClaims{}, want: "sub-1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := test.config
			config.IssuerURL, config.Audience = issuer, "c"
			a, err := NewOIDCAuthenticator(ctx, []ProviderConfig{config})
			if err != nil {
				t.Fatal(err)
			}
			test.claims["iss"], test.claims["aud"], test.claims["exp"] = issuer, "c", time.Now().Add(time.Hour).Unix()
			if _, ok := test.claims["sub"]; !ok {
				test.claims["sub"] = "sub-1"
			}
			id, err := a.Authenticate(ctx, signJWT(t, priv, kid, test.claims))
			if test.wantErr {
				if !errors.Is(err, ErrInvalidToken) {
					t.Fatalf("err = %v, want ErrInvalidToken", err)
				}
				return
			}
			if err != nil || id.Username != test.want {
				t.Fatalf("username = %q, err = %v; want %q", id.Username, err, test.want)
			}
		})
	}
}

func TestUsernameAndGroupPrefixes(t *testing.T) {
	issuer, priv, kid := newTestOIDCProvider(t)
	ctx := context.Background()
	tests := []struct {
		name       string
		config     ProviderConfig
		claims     jwt.MapClaims
		wantUser   string
		wantGroups []string
	}{
		{name: "legacy: no prefix", config: ProviderConfig{UsernameClaim: "preferred_username"}, claims: jwt.MapClaims{"preferred_username": "alice", "groups": []string{"dev"}}, wantUser: "alice", wantGroups: []string{"dev"}},
		{name: "a dash disables the prefix", config: ProviderConfig{UsernameClaim: "preferred_username", UsernamePrefix: "-"}, claims: jwt.MapClaims{"preferred_username": "alice"}, wantUser: "alice"},
		{name: "issuer qualifies a claim other than email", config: ProviderConfig{UsernameClaim: "preferred_username", UsernamePrefix: UsernamePrefixIssuer}, claims: jwt.MapClaims{"preferred_username": "alice"}, wantUser: issuer + "#alice"},
		{name: "issuer leaves the email claim alone", config: ProviderConfig{UsernamePrefix: UsernamePrefixIssuer}, claims: jwt.MapClaims{"email": "a@x.example"}, wantUser: "a@x.example"},
		{name: "issuer qualifies the subject fallback", config: ProviderConfig{UsernamePrefix: UsernamePrefixIssuer}, claims: jwt.MapClaims{}, wantUser: issuer + "#sub-1"},
		{name: "a literal prefix applies to every username", config: ProviderConfig{UsernamePrefix: "oidc:"}, claims: jwt.MapClaims{"email": "a@x.example"}, wantUser: "oidc:a@x.example"},
		{name: "a groups prefix applies to every group", config: ProviderConfig{UsernameClaim: "preferred_username", GroupsPrefix: "oidc:"}, claims: jwt.MapClaims{"preferred_username": "alice", "groups": []string{"dev", "ops"}}, wantUser: "alice", wantGroups: []string{"oidc:dev", "oidc:ops"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := test.config
			config.IssuerURL, config.Audience = issuer, "c"
			a, err := NewOIDCAuthenticator(ctx, []ProviderConfig{config})
			if err != nil {
				t.Fatal(err)
			}
			test.claims["iss"], test.claims["aud"], test.claims["exp"] = issuer, "c", time.Now().Add(time.Hour).Unix()
			if _, ok := test.claims["sub"]; !ok {
				test.claims["sub"] = "sub-1"
			}
			id, err := a.Authenticate(ctx, signJWT(t, priv, kid, test.claims))
			if err != nil {
				t.Fatal(err)
			}
			if id.Username != test.wantUser {
				t.Errorf("username = %q, want %q", id.Username, test.wantUser)
			}
			if len(id.Groups) != len(test.wantGroups) {
				t.Fatalf("groups = %v, want %v", id.Groups, test.wantGroups)
			}
			for index := range test.wantGroups {
				if id.Groups[index] != test.wantGroups[index] {
					t.Errorf("groups = %v, want %v", id.Groups, test.wantGroups)
				}
			}
			if id.Email != "" && id.Email != "a@x.example" {
				t.Errorf("the raw email must not be prefixed: %q", id.Email)
			}
		})
	}
}

func TestTwoIssuersCannotPresentTheSameUsernameWithTheIssuerPrefix(t *testing.T) {
	issuerA, privA, kidA := newTestOIDCProvider(t)
	issuerB, privB, kidB := newTestOIDCProvider(t)
	ctx := context.Background()
	providers := func(prefix string) []ProviderConfig {
		return []ProviderConfig{
			{IssuerURL: issuerA, Audience: "c", UsernameClaim: "preferred_username", UsernamePrefix: prefix},
			{IssuerURL: issuerB, Audience: "c", UsernameClaim: "preferred_username", UsernamePrefix: prefix},
		}
	}
	claims := func(issuer string) jwt.MapClaims {
		return jwt.MapClaims{"iss": issuer, "aud": "c", "sub": "s", "preferred_username": "alice", "exp": time.Now().Add(time.Hour).Unix()}
	}
	username := func(prefix, issuer string, priv *rsa.PrivateKey, kid string) string {
		a, err := NewOIDCAuthenticator(ctx, providers(prefix))
		if err != nil {
			t.Fatal(err)
		}
		id, err := a.Authenticate(ctx, signJWT(t, priv, kid, claims(issuer)))
		if err != nil {
			t.Fatal(err)
		}
		return id.Username
	}

	if username("", issuerA, privA, kidA) != username("", issuerB, privB, kidB) {
		t.Fatal("the legacy behavior is two providers with the same name: that is the collision to fix")
	}
	if a, b := username(UsernamePrefixIssuer, issuerA, privA, kidA), username(UsernamePrefixIssuer, issuerB, privB, kidB); a == b {
		t.Fatalf("two issuers present the same username %q", a)
	}
}

func TestProviderConfigFromEnvironment(t *testing.T) {
	t.Setenv("KOGNITION_OIDC_AUDIENCE", "aud")
	t.Setenv("KOGNITION_OIDC_USERNAME_CLAIM", "preferred_username")
	t.Setenv("KOGNITION_OIDC_GROUPS_CLAIM", "roles")
	t.Setenv("KOGNITION_OIDC_USERNAME_PREFIX", "issuer")
	t.Setenv("KOGNITION_OIDC_GROUPS_PREFIX", "oidc:")
	t.Setenv("KOGNITION_OIDC_REQUIRE_EMAIL_VERIFIED_CLAIM", "true")
	got := ProviderConfigFromEnvironment("https://issuer.example")
	want := ProviderConfig{IssuerURL: "https://issuer.example", Audience: "aud", UsernameClaim: "preferred_username", GroupsClaim: "roles",
		UsernamePrefix: "issuer", GroupsPrefix: "oidc:", RequireEmailVerifiedClaim: true}
	if got != want {
		t.Fatalf("config = %+v, want %+v", got, want)
	}
	for _, value := range []string{"", "1", "yes", "TRUE"} {
		t.Setenv("KOGNITION_OIDC_REQUIRE_EMAIL_VERIFIED_CLAIM", value)
		if ProviderConfigFromEnvironment("https://issuer.example").RequireEmailVerifiedClaim {
			t.Errorf("%q must not turn strict mode on; only the exact value true does", value)
		}
	}
}
