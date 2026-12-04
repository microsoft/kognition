// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

package cmd

// This suite proves ADR-0032's acceptance against a real kube-apiserver that trusts a
// fake OIDC provider: Studio acts as the signed-in person, the cluster's own RBAC
// allows and denies them, the cluster's audit log names them, an expired token ends
// the session, and the Studio account holds no authority even with the complete
// rendered chart RBAC installed.
//
// To run:
//
//	$env:KUBEBUILDER_ASSETS = (setup-envtest use 1.30.x -p path -i)
//	go test -tags integration ./cmd/kognitionctl/cmd -run HostedStudioOIDC

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/kognition-ai/kognition/internal/studiohosted"
	"github.com/kognition-ai/kognition/internal/studiohosted/fakeidp"
)

const (
	oidcCRDPath   = "../../../deploy/helm/kognition/crds"
	oidcChartPath = "../../../deploy/helm/kognition"
	oidcPrefix    = "oidc:"
)

type oidcCluster struct {
	t       *testing.T
	idp     *fakeidp.Server
	admin   kubernetes.Interface
	host    string
	caPEM   []byte
	auditAt string
}

// startOIDCCluster starts a kube-apiserver with RBAC and audit that trusts the fake
// provider, and installs the shipped human roles. alice may build in team-a, bob may
// only view it, carol has no binding.
func startOIDCCluster(t *testing.T, mutateIDP func(*fakeidp.Server)) *oidcCluster {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set; run: $env:KUBEBUILDER_ASSETS = (setup-envtest use 1.30.x -p path -i)")
	}
	// Not t.TempDir: on Windows the API server still holds the audit log for a moment
	// after it stops, and a failed removal would fail the test.
	dir, err := os.MkdirTemp("", "hosted-studio-oidc-")
	requireNoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	idp := fakeidp.New(t, "studio", "s3cret")
	if mutateIDP != nil {
		mutateIDP(idp)
	}
	idpCA := filepath.Join(dir, "idp-ca.pem")
	policy := filepath.Join(dir, "audit-policy.yaml")
	auditLog := filepath.Join(dir, "audit.log")
	requireNoError(t, os.WriteFile(idpCA, idp.CAPEM(), 0o600))
	requireNoError(t, os.WriteFile(policy, []byte("apiVersion: audit.k8s.io/v1\nkind: Policy\nrules:\n- level: Metadata\n"), 0o600))

	env := &envtest.Environment{CRDDirectoryPaths: []string{oidcCRDPath}, ErrorIfCRDPathMissing: true}
	flags := env.ControlPlane.GetAPIServer().Configure()
	flags.Set("authorization-mode", "RBAC")
	flags.Set("oidc-issuer-url", idp.Issuer())
	flags.Set("oidc-client-id", "studio")
	flags.Set("oidc-username-claim", "email")
	flags.Set("oidc-username-prefix", oidcPrefix)
	flags.Set("oidc-groups-claim", "groups")
	flags.Set("oidc-groups-prefix", oidcPrefix)
	flags.Set("oidc-ca-file", idpCA)
	flags.Set("audit-policy-file", policy)
	flags.Set("audit-log-path", auditLog)
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })

	admin, err := kubernetes.NewForConfig(cfg)
	requireNoError(t, err)
	c := &oidcCluster{t: t, idp: idp, admin: admin, host: cfg.Host, caPEM: cfg.TLSClientConfig.CAData, auditAt: auditLog}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	for _, ns := range []string{"team-a", "team-b", "control"} {
		_, err := admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{})
		requireNoError(t, err)
	}
	c.installChartRBAC(ctx)
	c.bind(ctx, "team-a", "kognition-builder", oidcPrefix+"alice@example.com")
	c.bind(ctx, "team-a", "kognition-viewer", oidcPrefix+"bob@example.com")
	c.waitAllowed(ctx, oidcPrefix+"alice@example.com", authorizationv1.ResourceAttributes{Namespace: "team-a", Group: "kognition.dev", Resource: "agents", Verb: "create"})
	c.waitAllowed(ctx, oidcPrefix+"bob@example.com", authorizationv1.ResourceAttributes{Namespace: "team-a", Group: "kognition.dev", Resource: "agents", Verb: "list"})
	return c
}

// installChartRBAC installs every Role, ClusterRole and binding the chart renders
// with hosted Studio on, exactly as an operator's release would.
func (c *oidcCluster) installChartRBAC(ctx context.Context) {
	c.t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		c.t.Fatal("helm is required to render the chart")
	}
	output, err := exec.CommandContext(ctx, "helm", append([]string{"template", "access-test", oidcChartPath, "--namespace", "control", "--kube-version", "1.30.3"}, hostedStudioHelmValues()...)...).CombinedOutput()
	if err != nil {
		c.t.Fatalf("render chart: %v\n%s", err, output)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(output), 4096)
	for {
		var doc runtime.RawExtension
		if err := decoder.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			c.t.Fatal(err)
		}
		var meta struct {
			Kind string `json:"kind"`
		}
		if len(doc.Raw) == 0 || json.Unmarshal(doc.Raw, &meta) != nil {
			continue
		}
		switch meta.Kind {
		case "ClusterRole":
			var o rbacv1.ClusterRole
			requireNoError(c.t, json.Unmarshal(doc.Raw, &o))
			_, err = c.admin.RbacV1().ClusterRoles().Create(ctx, &o, metav1.CreateOptions{})
		case "ClusterRoleBinding":
			var o rbacv1.ClusterRoleBinding
			requireNoError(c.t, json.Unmarshal(doc.Raw, &o))
			_, err = c.admin.RbacV1().ClusterRoleBindings().Create(ctx, &o, metav1.CreateOptions{})
		case "Role":
			var o rbacv1.Role
			requireNoError(c.t, json.Unmarshal(doc.Raw, &o))
			_, err = c.admin.RbacV1().Roles(o.Namespace).Create(ctx, &o, metav1.CreateOptions{})
		case "RoleBinding":
			var o rbacv1.RoleBinding
			requireNoError(c.t, json.Unmarshal(doc.Raw, &o))
			_, err = c.admin.RbacV1().RoleBindings(o.Namespace).Create(ctx, &o, metav1.CreateOptions{})
		default:
			continue
		}
		if err != nil {
			c.t.Fatalf("install rendered %s: %v", meta.Kind, err)
		}
	}
}

func hostedStudioHelmValues() []string {
	return []string{
		"--set", "mode=kubernetes", "--set", "networkPolicy.kubeletProbeIngressCIDRs[0]=172.16.0.0/12",
		"--set", "apiserver.auth.allowUnauthenticated=true", "--set", "networkPolicy.kubernetesApiEgressCIDRs[0]=10.0.0.1/32",
		"--set", "hostedStudio.enabled=true", "--set", "hostedStudio.externalURL=https://studio.example.com",
		"--set", "hostedStudio.oidc.issuer=https://idp.example.com", "--set", "hostedStudio.oidc.clientID=studio",
	}
}

func (c *oidcCluster) bind(ctx context.Context, namespace, role, user string) {
	c.t.Helper()
	_, err := c.admin.RbacV1().RoleBindings(namespace).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "bind-" + role + "-" + strings.NewReplacer("@", "-", ":", "-").Replace(user)},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: user}},
	}, metav1.CreateOptions{})
	requireNoError(c.t, err)
}

func (c *oidcCluster) review(ctx context.Context, user string, groups []string, attrs authorizationv1.ResourceAttributes) bool {
	c.t.Helper()
	result, err := c.admin.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{User: user, Groups: groups, ResourceAttributes: &attrs},
	}, metav1.CreateOptions{})
	requireNoError(c.t, err)
	return result.Status.Allowed
}

// waitAllowed blocks until the authorizer has observed a binding, so a test never
// races the RBAC informers.
func (c *oidcCluster) waitAllowed(ctx context.Context, user string, attrs authorizationv1.ResourceAttributes) {
	c.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !c.review(ctx, user, nil, attrs) {
		if time.Now().After(deadline) {
			c.t.Fatalf("the authorizer never allowed %s to %s %s", user, attrs.Verb, attrs.Resource)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

type auditEvent struct {
	Verb      string `json:"verb"`
	UserAgent string `json:"userAgent"`
	User      struct {
		Username string `json:"username"`
	} `json:"user"`
	ObjectRef struct {
		Resource  string `json:"resource"`
		Namespace string `json:"namespace"`
	} `json:"objectRef"`
	Annotations map[string]string `json:"annotations"`
}

func (c *oidcCluster) auditEvents() []auditEvent {
	c.t.Helper()
	file, err := os.Open(c.auditAt)
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()
	var events []auditEvent
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1<<20), 8<<20)
	for scanner.Scan() {
		var event auditEvent
		if json.Unmarshal(scanner.Bytes(), &event) == nil {
			events = append(events, event)
		}
	}
	return events
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func poolFor(srv *httptest.Server, idp *fakeidp.Server) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	pool.AddCert(idp.Server.Certificate())
	return pool
}

// startStudio runs the hosted Studio handler in front of the cluster.
func (c *oidcCluster) startStudio(t *testing.T) (*httptest.Server, func(fakeidp.User) *hostedBrowser) {
	t.Helper()
	previousHosted, previousMode := hostedStudio, k8sMode
	hostedStudio, k8sMode = true, true
	resetHostedDiscovery()
	t.Cleanup(func() { hostedStudio, k8sMode = previousHosted, previousMode; resetHostedDiscovery() })

	var handler http.Handler
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	srv.StartTLS()
	t.Cleanup(srv.Close)
	c.idp.AllowRedirect(srv.URL + studiohosted.PathCallback)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	manager, err := studiohosted.New(ctx, studiohosted.Config{
		IssuerURL: c.idp.Issuer(), ClientID: "studio", ClientSecret: "s3cret", ExternalURL: srv.URL, HTTPClient: c.idp.HTTPClient(),
	})
	requireNoError(t, err)
	assets, err := fs.Sub(studioAssets, "studio_assets")
	requireNoError(t, err)
	handler = newHostedStudioHandler(manager, hostedKube{host: c.host, caData: c.caPEM}, assets)

	harness := &hostedHarness{t: t, idp: c.idp, srv: srv, pool: poolFor(srv, c.idp)}
	return srv, harness.signedInBrowser
}

func (c *oidcCluster) agentCreate(b *hostedBrowser, srvURL, namespace string) int {
	manifest := `{"apiVersion":"kognition.dev/v1alpha1","kind":"Agent","metadata":{"name":"hosted-agent"},"spec":{}}`
	resp, _ := b.do(http.MethodPost, srvURL+"/api/resources/agents?namespace="+namespace, manifest, nil)
	return resp.StatusCode
}

func TestHostedStudioOIDCActsAsThePersonAndTheClusterDecides(t *testing.T) {
	c := startOIDCCluster(t, nil)
	srv, signIn := c.startStudio(t)

	alice := signIn(fakeidp.User{Subject: "alice-sub", Email: "alice@example.com"})
	bob := signIn(fakeidp.User{Subject: "bob-sub", Email: "bob@example.com"})
	carol := signIn(fakeidp.User{Subject: "carol-sub", Email: "carol@example.com"})

	// Allowed: alice builds in team-a. The cluster answers anything but Forbidden
	// (an empty spec may be Invalid, which still means she was authorized).
	if status := c.agentCreate(alice, srv.URL, "team-a"); status == http.StatusForbidden || status == http.StatusUnauthorized || status >= 500 {
		t.Fatalf("alice creating in team-a = %d, want the cluster to authorize her", status)
	}
	// Denied: the same action in a namespace she has no binding in.
	if status := c.agentCreate(alice, srv.URL, "team-b"); status != http.StatusForbidden {
		t.Fatalf("alice creating in team-b = %d, want 403 from the cluster", status)
	}
	// Denied: bob only views, and the refusal names bob, not Studio.
	resp, body := bob.do(http.MethodPost, srv.URL+"/api/resources/agents?namespace=team-a",
		`{"apiVersion":"kognition.dev/v1alpha1","kind":"Agent","metadata":{"name":"bobs"},"spec":{}}`, nil)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, oidcPrefix+"bob@example.com") {
		t.Fatalf("bob creating = %d %q, want 403 naming bob", resp.StatusCode, body)
	}
	// Allowed: bob reads.
	if resp, _ := bob.do(http.MethodGet, srv.URL+"/api/resources/agents?namespace=team-a", "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("bob listing = %d, want 200", resp.StatusCode)
	}
	// Denied: carol has no binding anywhere.
	if resp, _ := carol.do(http.MethodGet, srv.URL+"/api/resources/agents?namespace=team-a", "", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("carol listing = %d, want 403", resp.StatusCode)
	}
	// Access advice is the person's own.
	if resp, body := alice.do(http.MethodGet, srv.URL+"/api/access?namespace=team-a", "", nil); resp.StatusCode != http.StatusOK || !strings.Contains(body, `"available":true`) {
		t.Fatalf("alice's access advice = %d %q", resp.StatusCode, body)
	}

	// The cluster's audit log names each person for what they did, and nothing Studio
	// sent under its own name.
	people := map[string]bool{oidcPrefix + "alice@example.com": false, oidcPrefix + "bob@example.com": false, oidcPrefix + "carol@example.com": false}
	deadline := time.Now().Add(10 * time.Second)
	for {
		sawAlice := false
		for _, event := range c.auditEvents() {
			if !strings.HasPrefix(event.UserAgent, hostedUserAgent) {
				continue
			}
			if _, known := people[event.User.Username]; !known {
				t.Fatalf("a request from Studio was audited as %q, want only the signed-in people", event.User.Username)
			}
			people[event.User.Username] = true
			if event.User.Username == oidcPrefix+"alice@example.com" && event.Verb == "create" && event.ObjectRef.Resource == "agents" && event.ObjectRef.Namespace == "team-a" {
				sawAlice = true
			}
		}
		if sawAlice && people[oidcPrefix+"bob@example.com"] && people[oidcPrefix+"carol@example.com"] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the audit log never named everyone (saw %v, alice's create seen: %v)", people, sawAlice)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestHostedStudioOIDCExpiredTokenEndsTheSession(t *testing.T) {
	c := startOIDCCluster(t, func(idp *fakeidp.Server) {
		idp.IDTokenTTL = 6 * time.Second
		idp.NoRefreshToken = true
	})
	srv, signIn := c.startStudio(t)
	alice := signIn(fakeidp.User{Subject: "alice-sub", Email: "alice@example.com"})

	if resp, _ := alice.do(http.MethodGet, srv.URL+"/api/resources/agents?namespace=team-a", "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("a request with a live token = %d, want 200", resp.StatusCode)
	}
	time.Sleep(7 * time.Second)
	resp, body := alice.do(http.MethodGet, srv.URL+"/api/resources/agents?namespace=team-a", "", nil)
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "sign in required") {
		t.Fatalf("after the token expired = %d %q, want the session ended", resp.StatusCode, body)
	}
	for _, event := range c.auditEvents() {
		if strings.HasPrefix(event.UserAgent, hostedUserAgent) && event.User.Username == "system:anonymous" {
			t.Fatal("an expired token must end the session, not fall back to an anonymous request")
		}
	}
}

func TestHostedStudioAccountHoldsNoAuthorityEvenWithTheWholeChartInstalled(t *testing.T) {
	c := startOIDCCluster(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	account := ""
	output, err := exec.CommandContext(ctx, "helm", append([]string{"template", "access-test", oidcChartPath, "--namespace", "control", "--kube-version", "1.30.3", "-s", "templates/hosted-studio.yaml"}, hostedStudioHelmValues()...)...).CombinedOutput()
	requireNoError(t, err)
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(output), 4096)
	for {
		var sa corev1.ServiceAccount
		if err := decoder.Decode(&sa); err != nil {
			break
		}
		if sa.Kind == "ServiceAccount" {
			account = sa.Name
		}
	}
	if account == "" {
		t.Fatal("the chart rendered no Studio ServiceAccount")
	}
	user := "system:serviceaccount:control:" + account
	groups := []string{"system:serviceaccounts", "system:serviceaccounts:control", "system:authenticated"}

	for _, attrs := range []authorizationv1.ResourceAttributes{
		{Verb: "impersonate", Resource: "users"},
		{Verb: "impersonate", Resource: "groups"},
		{Verb: "impersonate", Resource: "serviceaccounts", Namespace: "control"},
		{Verb: "impersonate", Resource: "userextras", Subresource: "scopes"},
		{Verb: "bind", Group: rbacv1.GroupName, Resource: "clusterroles"},
		{Verb: "bind", Group: rbacv1.GroupName, Resource: "roles", Namespace: "team-a"},
		{Verb: "escalate", Group: rbacv1.GroupName, Resource: "clusterroles"},
		{Verb: "escalate", Group: rbacv1.GroupName, Resource: "roles", Namespace: "team-a"},
		{Verb: "get", Resource: "secrets", Namespace: "team-a"},
		{Verb: "list", Group: "kognition.dev", Resource: "agents", Namespace: "team-a"},
		{Verb: "create", Group: "kognition.dev", Resource: "agents", Namespace: "team-a"},
		{Verb: "create", Group: rbacv1.GroupName, Resource: "rolebindings", Namespace: "team-a"},
	} {
		if c.review(ctx, user, groups, attrs) {
			t.Fatalf("the Studio account may %s %s%s; it must hold no authority (ADR-0032)", attrs.Verb, attrs.Group+"/", attrs.Resource)
		}
	}
	// Its authority is what every authenticated account has, and no more.
	if c.review(ctx, user, groups, authorizationv1.ResourceAttributes{Verb: "get", Resource: "pods", Namespace: "control"}) {
		t.Fatal("the Studio account may read pods")
	}
}
