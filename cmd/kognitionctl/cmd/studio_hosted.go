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
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kognition-ai/kognition/internal/studiohosted"
	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	return newHostedKube(host, ca)
}

// newHostedKube refuses any API server address that is not https: every person's
// bearer token travels to it, and a CA does not make an http URL secure, because
// client-go keeps the scheme it is given.
func newHostedKube(host string, caData []byte) (hostedKube, error) {
	u, err := url.Parse(host)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return hostedKube{}, errors.New("hosted Studio needs an https Kubernetes API server address without credentials: it sends each person's token there")
	}
	return hostedKube{host: host, caData: caData}, nil
}

// credentialEnded reports whether a call failed because the person's credential is no
// longer accepted: the cluster refused it, or the session is over. Waiting does not help.
func credentialEnded(err error) bool {
	return apierrors.IsUnauthorized(err) || errors.Is(err, studiohosted.ErrSessionEnded)
}

// bearerSource is the signed-in person, as the Kubernetes client sees them: the token
// to send right now, and a way to end the session when the cluster refuses it.
type bearerSource interface {
	Bearer(ctx context.Context) (string, error)
	End()
}

// sessionPerson adapts a session. Credential renews the token when it is near its end
// and fails once the session is over.
type sessionPerson struct{ session *studiohosted.Session }

func (p sessionPerson) Bearer(ctx context.Context) (string, error) {
	credential, err := p.session.Credential(ctx)
	if err != nil {
		return "", err
	}
	return credential.Bearer(), nil
}

func (p sessionPerson) End() { p.session.End() }

// restConfig is the one way a hosted request reaches the cluster. It is built from
// nothing rather than from a kubeconfig or in-cluster configuration, so no static token,
// certificate, token file, exec plugin or impersonation can come with it. The person's
// token is added by the transport on each request, so a token renewed while a long
// request is still running is the one the next call carries, and nothing is sent once the
// session has ended.
func (k hostedKube) restConfig(person bearerSource) *rest.Config {
	return &rest.Config{
		Host:            k.host,
		TLSClientConfig: rest.TLSClientConfig{CAData: k.caData},
		UserAgent:       hostedUserAgent,
		QPS:             20,
		Burst:           40,
		Timeout:         60 * time.Second,
		WrapTransport: func(next http.RoundTripper) http.RoundTripper {
			return personTransport{next: next, person: person}
		},
	}
}

// personTransport authenticates each request as the person, and ends their session when
// the cluster stops accepting their token.
type personTransport struct {
	next   http.RoundTripper
	person bearerSource
}

func (t personTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := t.person.Bearer(req.Context())
	if err != nil {
		return nil, err
	}
	// A RoundTripper must not change the request it is given.
	authenticated := req.Clone(req.Context())
	authenticated.Header.Set("Authorization", "Bearer "+token)
	resp, err := t.next.RoundTrip(authenticated)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		t.person.End()
	}
	return resp, err
}

// bindPersonClients gives each request the Kubernetes clients of the person who made
// it. A request without a session never reaches a handler, and a handler that was not
// wired to these clients finds none. The token is resolved when the clients call the
// cluster, not here, so a person whose token cannot be renewed still loads the page and
// is told their session ended by the first call that needs the cluster.
func (k hostedKube) bindPersonClients(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, ok := studiohosted.SessionFrom(r.Context())
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "sign in required", "login": studiohosted.PathLogin})
			return
		}
		cfg := k.restConfig(sessionPerson{session})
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
	meta := dashboardMetadata(r.Context())
	// The sign-in name shown in the header can differ from the cluster's, which is what a vote records.
	meta.Approver, _ = approvalIdentity(r.Context())
	writeJSON(w, http.StatusOK, struct {
		dashboardMeta
		Hosted            bool   `json:"hosted"`
		Person            string `json:"person,omitempty"`
		TutorialAvailable bool   `json:"tutorialAvailable"`
		TutorialDismissed bool   `json:"tutorialDismissed"`
	}{meta, true, person, false, true})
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
