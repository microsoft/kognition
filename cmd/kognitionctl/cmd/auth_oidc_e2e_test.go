// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"

	"github.com/kognition-ai/kognition/internal/auth"
)

// The end-to-end test runs the CLI's credential plugin path against a real identity
// provider (Dex) with the real int128/kubelogin plugin, and checks the token with the
// same OIDC verifier the standalone API server uses. It needs both running, so it is
// skipped unless e2e/standalone-oidc-e2e.ps1 (or the same environment) provides them:
//
//	KOGNITION_TEST_DEX_ISSUER     the Dex issuer URL, for example http://127.0.0.1:5556/dex
//	KOGNITION_TEST_KUBELOGIN      the path of the kubelogin binary
//	KOGNITION_TEST_DEX_CLIENT_ID, KOGNITION_TEST_DEX_CLIENT_SECRET, KOGNITION_TEST_DEX_USERNAME, KOGNITION_TEST_DEX_PASSWORD
func realIdentityProvider(t *testing.T) (issuer, kubelogin, clientID, clientSecret, username, password string) {
	t.Helper()
	issuer, kubelogin = os.Getenv("KOGNITION_TEST_DEX_ISSUER"), os.Getenv("KOGNITION_TEST_KUBELOGIN")
	if issuer == "" || kubelogin == "" {
		t.Skip("set KOGNITION_TEST_DEX_ISSUER and KOGNITION_TEST_KUBELOGIN (see e2e/standalone-oidc-e2e.ps1)")
	}
	return issuer, kubelogin, os.Getenv("KOGNITION_TEST_DEX_CLIENT_ID"), os.Getenv("KOGNITION_TEST_DEX_CLIENT_SECRET"),
		os.Getenv("KOGNITION_TEST_DEX_USERNAME"), os.Getenv("KOGNITION_TEST_DEX_PASSWORD")
}

func identityEchoServer(t *testing.T, config auth.ProviderConfig) *httptest.Server {
	t.Helper()
	authenticator, err := auth.NewOIDCAuthenticator(context.Background(), []auth.ProviderConfig{config})
	if err != nil {
		t.Fatalf("the verifier could not use the real provider: %v", err)
	}
	server := httptest.NewServer(auth.Middleware(authenticator, auth.MiddlewareConfig{})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, _ := auth.IdentityFromContext(r.Context())
		_ = json.NewEncoder(w).Encode(map[string]any{"username": identity.Username, "email": identity.Email, "issuer": identity.Issuer})
	})))
	t.Cleanup(server.Close)
	return server
}

func useKubelogin(t *testing.T, issuer, kubelogin, clientID, clientSecret, username, password string) {
	t.Helper()
	cache := filepath.Join(t.TempDir(), "kubelogin")
	previousCommand, previousArguments := credentialPlugin, credentialPluginArgs
	credentialPlugin = kubelogin
	credentialPluginArgs = []string{"get-token", "--oidc-issuer-url=" + issuer, "--oidc-client-id=" + clientID,
		"--oidc-client-secret=" + clientSecret, "--grant-type=password", "--username=" + username, "--password=" + password,
		"--oidc-extra-scope=email", "--token-cache-dir=" + cache}
	t.Cleanup(func() { credentialPlugin, credentialPluginArgs = previousCommand, previousArguments })
}

func TestRealKubeloginTokenFromDexAuthenticatesAgainstTheServersVerifier(t *testing.T) {
	issuer, kubelogin, clientID, clientSecret, username, password := realIdentityProvider(t)

	mappings := map[string]auth.ProviderConfig{
		"verified email":                  {IssuerURL: issuer, Audience: clientID, RequireEmailVerifiedClaim: true},
		"subject qualified by the issuer": {IssuerURL: issuer, Audience: clientID, UsernameClaim: "sub", UsernamePrefix: auth.UsernamePrefixIssuer},
	}
	for name, config := range mappings {
		t.Run(name, func(t *testing.T) {
			server := identityEchoServer(t, config)
			useStandaloneAuthState(t, server.URL)
			useKubelogin(t, issuer, kubelogin, clientID, clientSecret, username, password)
			if err := resolveMode(&cobra.Command{}); err != nil {
				t.Fatal(err)
			}
			// Twice: the second call must come from kubelogin's cache or a refresh, not fail.
			for range 2 {
				response, err := httpClient.Get(server.URL + "/apis")
				if err != nil {
					t.Fatalf("a real kubelogin token was refused or the plugin failed: %v", err)
				}
				var body map[string]string
				_ = json.NewDecoder(response.Body).Decode(&body)
				_ = response.Body.Close()
				if response.StatusCode != http.StatusOK {
					t.Fatalf("status = %d, body = %v", response.StatusCode, body)
				}
				if name == "verified email" && body["username"] != username {
					t.Fatalf("username = %q, want %q", body["username"], username)
				}
				if name != "verified email" {
					want := issuer + "#"
					if len(body["username"]) <= len(want) || body["username"][:len(want)] != want {
						t.Fatalf("a subject username must be qualified by the issuer %q, got %q", want, body["username"])
					}
				}
			}
		})
	}
}

func TestRealKubeloginTokenForAnotherAudienceIsRefused(t *testing.T) {
	issuer, kubelogin, clientID, clientSecret, username, password := realIdentityProvider(t)
	server := identityEchoServer(t, auth.ProviderConfig{IssuerURL: issuer, Audience: "another-application"})
	useStandaloneAuthState(t, server.URL)
	useKubelogin(t, issuer, kubelogin, clientID, clientSecret, username, password)
	if err := resolveMode(&cobra.Command{}); err != nil {
		t.Fatal(err)
	}
	response, err := httpClient.Get(server.URL + "/apis")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a token for client %q must not be accepted for another audience; status = %d", clientID, response.StatusCode)
	}
}
