// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kognition-ai/kognition/internal/studiohosted"
	"github.com/spf13/cobra"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// hostedSATokenPath is where Kubernetes mounts a pod's service account token. A hosted
// Studio refuses to start when it is there: the Studio account is meant to hold no
// authority, and a token on disk is a credential a request could be served with.
var hostedSATokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"

const (
	hostedUserAgent       = "kognition-studio-hosted"
	hostedClientSecretEnv = "KOGNITION_STUDIO_OIDC_CLIENT_SECRET"
	hostedDefaultPort     = 8080
)

var (
	studioHosted bool

	hostedExternalURL       string
	hostedIssuer            string
	hostedClientID          string
	hostedClientSecretFile  string
	hostedIssuerCAFile      string
	hostedScopes            []string
	hostedTokenSource       string
	hostedExchangeAudience  string
	hostedExchangeSubject   string
	hostedExchangeEndpoint  string
	hostedSessionMax        time.Duration
	hostedSessionIdle       time.Duration
	hostedMaxSessions       int
	hostedKubeAPIServer     string
	hostedKubeCAFile        string
	hostedTLSCertFile       string
	hostedTLSKeyFile        string
	hostedUsernameClaimFlag string
)

func init() {
	f := studioCmd.Flags()
	f.BoolVar(&studioHosted, "hosted", false, "Serve Studio to many people from a cluster, acting as each signed-in person (ADR-0032)")
	f.StringVar(&hostedExternalURL, "external-url", "", "Hosted: the https address people use to reach Studio")
	f.StringVar(&hostedIssuer, "oidc-issuer", "", "Hosted: OIDC issuer URL; the cluster's API server must trust the same issuer")
	f.StringVar(&hostedClientID, "oidc-client-id", "", "Hosted: OIDC client ID")
	f.StringVar(&hostedClientSecretFile, "oidc-client-secret-file", "", "Hosted: file holding the OIDC client secret (or set "+hostedClientSecretEnv+"); omit for a public client")
	f.StringVar(&hostedIssuerCAFile, "oidc-ca-file", "", "Hosted: CA bundle for the OIDC issuer when it is not publicly trusted")
	f.StringSliceVar(&hostedScopes, "oidc-scope", nil, "Hosted: OIDC scopes (default openid, email, profile, offline_access)")
	f.StringVar(&hostedTokenSource, "token-source", studiohosted.SourceIDToken, "Hosted: token sent to the cluster: id_token, access_token or exchange")
	f.StringVar(&hostedExchangeAudience, "exchange-audience", "", "Hosted: audience for RFC 8693 token exchange (token-source exchange)")
	f.StringVar(&hostedExchangeSubject, "exchange-subject-token", "", "Hosted: token offered for exchange, access_token (default) or id_token")
	f.StringVar(&hostedExchangeEndpoint, "exchange-endpoint", "", "Hosted: token exchange endpoint when it is not the provider's token endpoint")
	f.DurationVar(&hostedSessionMax, "session-max", studiohosted.CeilingMaxSession, "Hosted: longest a session lasts; can only be lowered from 8h")
	f.DurationVar(&hostedSessionIdle, "session-idle", studiohosted.CeilingIdleTimeout, "Hosted: idle time that ends a session; can only be lowered from 30m")
	f.IntVar(&hostedMaxSessions, "max-sessions", 0, "Hosted: most sessions held at once (default 1000)")
	f.StringVar(&hostedKubeAPIServer, "kube-api-server", "", "Hosted: Kubernetes API server URL (default from KUBERNETES_SERVICE_HOST)")
	f.StringVar(&hostedKubeCAFile, "kube-ca-file", "", "Hosted: CA bundle for the Kubernetes API server (the kube-root-ca.crt ConfigMap)")
	f.StringVar(&hostedTLSCertFile, "tls-cert-file", "", "Hosted: serve HTTPS with this certificate instead of relying on TLS in front of Studio")
	f.StringVar(&hostedTLSKeyFile, "tls-key-file", "", "Hosted: private key for --tls-cert-file")
	f.StringVar(&hostedUsernameClaimFlag, "oidc-username-claim", "", "Hosted: claim shown as the person's name; display only (default email)")
}

// refuseStaticCredentials stops a hosted Studio that has been given any credential of
// its own. Studio acts only as the signed-in person; with a kubeconfig, token file,
// plugin or service account token present, a mistake could serve a request as Studio
// itself, so the process does not start (ADR-0032, decision 4).
func refuseStaticCredentials(cmd *cobra.Command) error {
	var found []string
	if os.Getenv("KUBECONFIG") != "" {
		found = append(found, "the KUBECONFIG environment variable")
	}
	if os.Getenv(apiTokenEnv) != "" {
		found = append(found, "the "+apiTokenEnv+" environment variable")
	}
	for _, name := range []string{"kube-context", "token-file", "credential-plugin", "server"} {
		if cmd.Flags().Changed(name) {
			found = append(found, "--"+name)
		}
	}
	if cmd.Flags().Changed("mode") && cliMode != "kubernetes" {
		found = append(found, "--mode "+cliMode)
	}
	if _, err := os.Stat(hostedSATokenPath); err == nil {
		found = append(found, "a mounted service account token ("+hostedSATokenPath+"; set automountServiceAccountToken: false)")
	}
	if len(found) > 0 {
		return fmt.Errorf("hosted Studio acts as the signed-in person and holds no credential of its own; remove %s", strings.Join(found, ", "))
	}
	return nil
}

func runHostedStudio(ctx context.Context, cmd *cobra.Command) error {
	if studioTutorial {
		return errors.New("--hosted and --tutorial cannot be combined")
	}
	if err := refuseStaticCredentials(cmd); err != nil {
		return err
	}
	// From here no request may be served with the process's own clients.
	hostedStudio, k8sMode = true, true
	k8sDynClient, k8sCoreClient, k8sRESTConfig = nil, nil, nil

	kube, err := hostedKubeFromFlags()
	if err != nil {
		return err
	}
	cfg, err := hostedSignInConfig()
	if err != nil {
		return err
	}
	assets, err := fs.Sub(studioAssets, "studio_assets")
	if err != nil {
		return fmt.Errorf("load studio assets: %w", err)
	}
	manager, err := studiohosted.New(ctx, cfg)
	if err != nil {
		return err
	}
	slog.Info("hosted Studio ready", "externalURL", hostedExternalURL, "redirectURI", manager.RedirectURI(), "tokenSource", cfg.TokenSource)
	return serveHostedStudio(ctx, newHostedStudioHandler(manager, kube, assets))
}

func hostedSignInConfig() (studiohosted.Config, error) {
	secret := os.Getenv(hostedClientSecretEnv)
	if hostedClientSecretFile != "" {
		raw, err := os.ReadFile(hostedClientSecretFile)
		if err != nil {
			return studiohosted.Config{}, fmt.Errorf("read the OIDC client secret: %w", err)
		}
		secret = strings.TrimSpace(string(raw))
	}
	client := &http.Client{Timeout: 15 * time.Second}
	if hostedIssuerCAFile != "" {
		pool, err := certPoolFromFile(hostedIssuerCAFile)
		if err != nil {
			return studiohosted.Config{}, fmt.Errorf("read the OIDC issuer CA: %w", err)
		}
		client.Transport = &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}}
	}
	return studiohosted.Config{
		IssuerURL:            hostedIssuer,
		ClientID:             hostedClientID,
		ClientSecret:         secret,
		ExternalURL:          hostedExternalURL,
		Scopes:               hostedScopes,
		TokenSource:          hostedTokenSource,
		ExchangeAudience:     hostedExchangeAudience,
		ExchangeSubjectToken: hostedExchangeSubject,
		ExchangeEndpoint:     hostedExchangeEndpoint,
		MaxSession:           hostedSessionMax,
		IdleTimeout:          hostedSessionIdle,
		MaxSessions:          hostedMaxSessions,
		UsernameClaim:        hostedUsernameClaimFlag,
		HTTPClient:           client,
		Logger:               slog.New(slog.NewJSONHandler(os.Stderr, nil)),
	}, nil
}

func certPoolFromFile(path string) (*x509.CertPool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(raw) {
		return nil, fmt.Errorf("%s holds no PEM certificate", path)
	}
	return pool, nil
}

// hostedKube is where the person's requests go: an API server address and the CA
// that signs it. It carries no credential.
type hostedKube struct {
	host   string
	caData []byte
}

func hostedKubeFromFlags() (hostedKube, error) {
	host := hostedKubeAPIServer
	if host == "" {
		address, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
		if address == "" || port == "" {
			return hostedKube{}, errors.New("hosted Studio needs --kube-api-server (KUBERNETES_SERVICE_HOST is not set)")
		}
		host = "https://" + net.JoinHostPort(address, port)
	}
	if hostedKubeCAFile == "" {
		return hostedKube{}, errors.New("hosted Studio needs --kube-ca-file, the CA of the Kubernetes API server (mount the kube-root-ca.crt ConfigMap)")
	}
	ca, err := os.ReadFile(hostedKubeCAFile)
	if err != nil {
		return hostedKube{}, fmt.Errorf("read the API server CA: %w", err)
	}
	return hostedKube{host: host, caData: ca}, nil
}

// restConfig is the one way a hosted request reaches the cluster: the person's bearer
// token and nothing else. It is built from nothing rather than from a kubeconfig or
// in-cluster configuration, so no certificate, token file, exec plugin or
// impersonation can come with it. A 401 from the cluster ends the session.
func (k hostedKube) restConfig(bearer string, onUnauthorized func()) *rest.Config {
	return &rest.Config{
		Host:            k.host,
		TLSClientConfig: rest.TLSClientConfig{CAData: k.caData},
		BearerToken:     bearer,
		UserAgent:       hostedUserAgent,
		QPS:             20,
		Burst:           40,
		Timeout:         60 * time.Second,
		WrapTransport: func(next http.RoundTripper) http.RoundTripper {
			return endSessionOnUnauthorized{next: next, end: onUnauthorized}
		},
	}
}

// endSessionOnUnauthorized ends the person's session when the cluster stops accepting
// their token, so a revoked or expired token does not linger as a session.
type endSessionOnUnauthorized struct {
	next http.RoundTripper
	end  func()
}

func (t endSessionOnUnauthorized) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		t.end()
	}
	return resp, err
}

// bindPersonClients gives each request the Kubernetes clients of the person who
// made it. A request without a session, or whose token cannot be had, never reaches a
// handler, and a handler that was not wired to these clients finds none.
func (k hostedKube) bindPersonClients(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, ok := studiohosted.SessionFrom(r.Context())
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "sign in required", "login": studiohosted.PathLogin})
			return
		}
		credential, err := session.Credential(r.Context())
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "sign in required", "login": studiohosted.PathLogin})
			return
		}
		cfg := k.restConfig(credential.Bearer(), session.End)
		dyn, dynErr := dynamic.NewForConfig(cfg)
		core, coreErr := kubernetes.NewForConfig(cfg)
		if dynErr != nil || coreErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not reach the cluster"})
			return
		}
		ctx := withKubeClients(r.Context(), &kubeClients{dyn: dyn, core: core, rest: cfg})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// newHostedStudioHandler is hosted Studio's whole HTTP surface: sign-in, then the
// Studio routes acting as the signed-in person.
func newHostedStudioHandler(manager *studiohosted.Manager, kube hostedKube, assets fs.FS) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServer(http.FS(assets)))
	registerResourceAPIWithMeta(mux, handleHostedMeta)
	registerStudioInvokeAPI(mux)
	registerStudioAccessAPI(mux)
	registerStudioCollaborationAPI(mux)
	mux.HandleFunc("POST /api/studio/profile-digest", handleStudioProfileDigest)
	return manager.Middleware(kube.bindPersonClients(mux))
}

// handleHostedMeta is the metadata a hosted Studio gives its page. Practice runs a
// local server, so it is not offered here.
func handleHostedMeta(w http.ResponseWriter, r *http.Request) {
	person := ""
	if session, ok := studiohosted.SessionFrom(r.Context()); ok {
		person = session.Username()
	}
	writeJSON(w, http.StatusOK, struct {
		dashboardMeta
		Hosted            bool   `json:"hosted"`
		Person            string `json:"person,omitempty"`
		TutorialAvailable bool   `json:"tutorialAvailable"`
		TutorialDismissed bool   `json:"tutorialDismissed"`
	}{dashboardMetadata(r.Context()), true, person, false, true})
}

func serveHostedStudio(ctx context.Context, handler http.Handler) error {
	port := studioPort
	if port == 0 {
		port = hostedDefaultPort
	}
	addr := net.JoinHostPort(studioBind, strconv.Itoa(port))
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// Chat waits for an agent's answer for up to five minutes.
		WriteTimeout:   6 * time.Minute,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 64 << 10,
		TLSConfig:      &tls.Config{MinVersion: tls.VersionTLS12},
	}
	errCh := make(chan error, 1)
	go func() {
		if hostedTLSCertFile != "" {
			errCh <- srv.ListenAndServeTLS(hostedTLSCertFile, hostedTLSKeyFile)
			return
		}
		errCh <- srv.ListenAndServe()
	}()
	slog.Info("hosted Studio listening", "address", addr, "tls", hostedTLSCertFile != "")
	select {
	case <-ctx.Done():
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
