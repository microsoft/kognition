// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
	"github.com/spf13/cobra"

	"github.com/kognition-ai/kognition/internal/auth"
)

// TestCredentialPluginHelper is the credential plugin the tests run: a re-execution
// of the test binary, which speaks the kubectl exec credential protocol. It does
// nothing in a normal test run.
func TestCredentialPluginHelper(t *testing.T) {
	if os.Getenv("KOGNITION_TEST_CREDENTIAL_PLUGIN") != "1" {
		t.Skip("only runs as a credential plugin")
	}
	settings := map[string]string{}
	arguments := os.Args
	for index, argument := range arguments {
		if argument == "--" {
			for _, pair := range arguments[index+1:] {
				key, value, _ := strings.Cut(pair, "=")
				settings[key] = value
			}
		}
	}
	token := settings["token"]
	if counter := settings["counter"]; counter != "" {
		current := 0
		if raw, err := os.ReadFile(counter); err == nil {
			current, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
		current++
		_ = os.WriteFile(counter, []byte(strconv.Itoa(current)), 0o600)
		token = fmt.Sprintf("%s-%d", token, current)
	}
	switch settings["mode"] {
	case "fail":
		fmt.Fprint(os.Stderr, "login required "+settings["secret"])
		os.Exit(3)
	case "malformed":
		fmt.Print("not json " + settings["secret"])
		os.Exit(0)
	case "certonly":
		certificate, key := selfSignedPEM()
		fmt.Printf(`{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential","status":{"clientCertificateData":%q,"clientKeyData":%q}}`, certificate, key)
		os.Exit(0)
	}
	expiry := time.Now().Add(time.Hour)
	if settings["expires"] == "past" {
		expiry = time.Now().Add(-time.Hour)
	}
	fmt.Printf(`{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential","status":{"token":%q,"expirationTimestamp":%q}}`,
		token, expiry.UTC().Format(time.RFC3339))
	os.Exit(0)
}

// selfSignedPEM returns a certificate and key a plugin could hand back instead of a
// token, which standalone authentication cannot use.
func selfSignedPEM() (certificate, key string) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "plugin"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		panic(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(private)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

func useCredentialPlugin(t *testing.T, settings ...string) {
	t.Helper()
	t.Setenv("KOGNITION_TEST_CREDENTIAL_PLUGIN", "1")
	previousCommand, previousArguments := credentialPlugin, credentialPluginArgs
	credentialPlugin = os.Args[0]
	credentialPluginArgs = append([]string{"-test.run=^TestCredentialPluginHelper$", "--"}, settings...)
	t.Cleanup(func() { credentialPlugin, credentialPluginArgs = previousCommand, previousArguments })
}

func recordingServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
	}))
	t.Cleanup(server.Close)
	return server, func() []string { return seen }
}

// get sends a request through the configured client and reports the status. It closes
// the body itself, so callers have nothing to leak.
func get(t *testing.T, url string) (int, error) {
	t.Helper()
	response, err := httpClient.Get(url)
	if err != nil {
		return 0, err
	}
	status := response.StatusCode
	_ = response.Body.Close()
	return status, nil
}

func TestCredentialPluginTokenAuthenticatesTheStandaloneCommands(t *testing.T) {
	server, seen := recordingServer(t)
	useStandaloneAuthState(t, server.URL)
	useCredentialPlugin(t, "token=from-plugin")
	if err := resolveMode(&cobra.Command{}); err != nil {
		t.Fatal(err)
	}
	if _, err := get(t, server.URL+"/apis"); err != nil {
		t.Fatal(err)
	}
	if got := seen(); len(got) != 1 || got[0] != "Bearer from-plugin" {
		t.Fatalf("authorization = %v", got)
	}
}

func TestCredentialPluginPrecedenceIsTokenFileThenPluginThenEnvironment(t *testing.T) {
	server, seen := recordingServer(t)
	useStandaloneAuthState(t, server.URL)
	t.Setenv(apiTokenEnv, "from-environment")
	useCredentialPlugin(t, "token=from-plugin")

	if err := resolveMode(&cobra.Command{}); err != nil {
		t.Fatal(err)
	}
	if _, err := get(t, server.URL); err != nil {
		t.Fatal(err)
	}

	apiTokenFile = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(apiTokenFile, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	httpClient = http.DefaultClient
	if err := resolveMode(&cobra.Command{}); err != nil {
		t.Fatal(err)
	}
	if _, err := get(t, server.URL); err != nil {
		t.Fatal(err)
	}

	credentialPlugin = ""
	apiTokenFile = ""
	httpClient = http.DefaultClient
	if err := resolveMode(&cobra.Command{}); err != nil {
		t.Fatal(err)
	}
	if _, err := get(t, server.URL); err != nil {
		t.Fatal(err)
	}
	want := []string{"Bearer from-plugin", "Bearer from-file", "Bearer from-environment"}
	if got := seen(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("authorization = %v, want %v", got, want)
	}
}

func TestCredentialPluginRefreshesAnExpiredCredentialWithoutUserAction(t *testing.T) {
	server, seen := recordingServer(t)
	useStandaloneAuthState(t, server.URL)
	useCredentialPlugin(t, "token=t", "counter="+filepath.Join(t.TempDir(), "count"), "expires=past")
	if err := resolveMode(&cobra.Command{}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := get(t, server.URL); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(seen(), "|"); got != "Bearer t-1|Bearer t-2|Bearer t-3" {
		t.Fatalf("an expired credential must be asked for again each time, got %s", got)
	}
}

func TestCredentialPluginTokenIsCachedUntilItExpires(t *testing.T) {
	server, seen := recordingServer(t)
	useStandaloneAuthState(t, server.URL)
	useCredentialPlugin(t, "token=t", "counter="+filepath.Join(t.TempDir(), "count"))
	if err := resolveMode(&cobra.Command{}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := get(t, server.URL); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(seen(), "|"); got != "Bearer t-1|Bearer t-1|Bearer t-1" {
		t.Fatalf("a valid credential must not run the plugin again, got %s", got)
	}
}

func TestCredentialPluginTokenIsNeverSentToOtherOriginsOrOverPlaintext(t *testing.T) {
	server, seen := recordingServer(t)
	other, otherSeen := recordingServer(t)
	useStandaloneAuthState(t, server.URL)
	useCredentialPlugin(t, "token=from-plugin")
	if err := resolveMode(&cobra.Command{}); err != nil {
		t.Fatal(err)
	}
	if _, err := get(t, other.URL); err != nil {
		t.Fatal(err)
	}
	if got := otherSeen(); len(got) != 1 || got[0] != "" {
		t.Fatalf("another origin received %v", got)
	}
	request, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	request.Header.Set("Authorization", "Bearer caller-supplied")
	if response, err := httpClient.Do(request); err != nil {
		t.Fatal(err)
	} else {
		_ = response.Body.Close()
	}
	if got := seen(); len(got) != 1 || got[0] != "Bearer caller-supplied" {
		t.Fatalf("a request that already carries credentials must be left alone, got %v", got)
	}

	httpClient = http.DefaultClient
	serverURL = "http://api.example.com:8080"
	if err := resolveMode(&cobra.Command{}); err == nil || !strings.Contains(err.Error(), "plaintext") {
		t.Fatalf("a plugin credential over plaintext to a non-loopback host must be refused, got %v", err)
	}
}

func TestCredentialPluginFailuresSendNothingAndRevealNothing(t *testing.T) {
	const secret = "s3cr3t-marker"
	for _, mode := range []string{"fail", "malformed", "certonly"} {
		t.Run(mode, func(t *testing.T) {
			server, seen := recordingServer(t)
			useStandaloneAuthState(t, server.URL)
			useCredentialPlugin(t, "mode="+mode, "secret="+secret)
			if err := resolveMode(&cobra.Command{}); err != nil {
				t.Fatal(err)
			}
			_, err := get(t, server.URL)
			if err == nil {
				t.Fatal("a request must not be sent without the credential the plugin was meant to provide")
			}
			if len(seen()) != 0 {
				t.Fatalf("the server received %v", seen())
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("the error reveals what the plugin wrote: %v", err)
			}
		})
	}
}

func TestCredentialPluginDropsACauseThatQuotesPluginOutput(t *testing.T) {
	rt := &credentialPluginRoundTripper{pluginCmd: "kubelogin"}
	quoting := errors.New(`getting credentials: exec: decoding stdout: invalid character 's' in {"token":"s3cr3t-marker"}`)
	described := rt.describe(quoting)
	if strings.Contains(described.Error(), "s3cr3t-marker") || !strings.Contains(described.Error(), `"kubelogin"`) {
		t.Fatalf("the error must name the plugin and not repeat what it printed: %v", described)
	}
	network := errors.New("dial tcp 127.0.0.1:1: connect: connection refused")
	if got := rt.describe(network); !errors.Is(got, network) {
		t.Fatalf("an error that is not about credentials must pass through unchanged, got %v", got)
	}
}

func TestCredentialPluginRejectsAnUnsupportedProtocolVersion(t *testing.T) {
	server, _ := recordingServer(t)
	useStandaloneAuthState(t, server.URL)
	useCredentialPlugin(t, "token=x")
	previous := credentialPluginAPIVersionFlag
	credentialPluginAPIVersionFlag = "example.com/v9"
	t.Cleanup(func() { credentialPluginAPIVersionFlag = previous })
	if err := resolveMode(&cobra.Command{}); err == nil {
		t.Fatal("an unknown credential plugin protocol version must be refused")
	}
}

// A token from the plugin is checked by a real server: right audience in, wrong
// audience out.
func TestCredentialPluginTokenForTheWrongAudienceIsRefusedByTheServer(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	issuerServer := httptest.NewServer(mux)
	t.Cleanup(issuerServer.Close)
	issuer := issuerServer.URL
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuer, "jwks_uri": issuer + "/keys",
			"authorization_endpoint": issuer + "/auth", "token_endpoint": issuer + "/token",
			"id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: key.Public(), KeyID: "k", Algorithm: "RS256", Use: "sig"}}})
	})
	sign := func(audience string) string {
		token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": issuer, "aud": audience, "sub": "alice", "exp": time.Now().Add(time.Hour).Unix()})
		token.Header["kid"] = "k"
		signed, err := token.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	authenticator, err := auth.NewOIDCAuthenticator(context.Background(), []auth.ProviderConfig{{IssuerURL: issuer, Audience: "kognition"}})
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(auth.Middleware(authenticator, auth.MiddlewareConfig{})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))
	t.Cleanup(api.Close)

	for audience, want := range map[string]int{"kognition": http.StatusOK, "another-application": http.StatusUnauthorized} {
		useStandaloneAuthState(t, api.URL)
		useCredentialPlugin(t, "token="+sign(audience))
		if err := resolveMode(&cobra.Command{}); err != nil {
			t.Fatal(err)
		}
		status, err := get(t, api.URL+"/apis")
		if err != nil || status != want {
			t.Fatalf("audience %q: status = %d, err = %v; want %d", audience, status, err, want)
		}
	}
}
