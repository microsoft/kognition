// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Package kindaccess proves the human roles on a real cluster with two credential
// types. It is driven by e2e/kubernetes-access-e2e.ps1, which creates a disposable
// kind cluster and installs the chart's role template. Without
// KOGNITION_ACCESS_KUBECONFIG the tests do nothing, so `go test ./...` stays hermetic.
package kindaccess

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

const (
	nsA        = "team-a"
	nsB        = "team-b"
	identityNS = "e2e-identities"

	kubeconfigEnv = "KOGNITION_ACCESS_KUBECONFIG"
	phaseEnv      = "KOGNITION_ACCESS_PHASE"
	crdDirEnv     = "KOGNITION_ACCESS_CRDS"
	// actionAPIEnv is "1" when the chart installed the action API, which changes the roles the
	// chart renders: kognition-chat holds no right on agentinstances then.
	actionAPIEnv = "KOGNITION_ACCESS_ACTION_API"

	// The harness creates principals and bindings, so it refuses any cluster that
	// the script did not create for it.
	contextPrefix = "kind-kog-access-"

	phaseInert      = "inert"
	phaseAggregated = "aggregated"
	phaseRemoved    = "removed"
)

type credential string

const (
	certificate credential = "certificate"
	token       credential = "token"
)

var credentials = []credential{certificate, token}

type principal struct {
	name    string
	cred    credential
	kube    kubernetes.Interface
	dyn     dynamic.Interface
	cfg     *rest.Config
	subject rbacv1.Subject
}

type suite struct {
	admin   *rest.Config
	kube    kubernetes.Interface
	dyn     dynamic.Interface
	catalog accesscatalog.Catalog
	crds    []accesscatalog.ShippedCRD
	phase   string
	byRole  map[string]map[credential]*principal
	builtIn map[string]map[credential]*principal

	// issued is every principal made in this run, so a check over all credentials cannot miss one that a
	// test made for itself.
	issuedMu sync.Mutex
	issued   []*principal
}

// allPrincipals is a snapshot of every principal issued so far.
func (st *suite) allPrincipals() []*principal {
	st.issuedMu.Lock()
	defer st.issuedMu.Unlock()
	return append([]*principal(nil), st.issued...)
}

var builtInRoles = []string{"view", "edit", "admin"}

var s *suite

// actionAPIEnabled says whether the chart under test installed the action API.
var actionAPIEnabled = os.Getenv(actionAPIEnv) == "1"

// permits is the catalog's answer for the chart under test: the roles the chart renders depend on
// whether it installed the action API.
func (st *suite) permits(role, kind, subresource, verb string) bool {
	if actionAPIEnabled {
		return st.catalog.Permits(role, kind, subresource, verb)
	}
	return st.catalog.PermitsWithoutActionAPI(role, kind, subresource, verb)
}

func TestMain(m *testing.M) {
	path := os.Getenv(kubeconfigEnv)
	if path == "" {
		fmt.Printf("skipped: set %s to the kubeconfig of a disposable kind cluster (see e2e/kubernetes-access-e2e.ps1)\n", kubeconfigEnv)
		os.Exit(0)
	}
	built, err := setup(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "kindaccess setup:", err)
		os.Exit(1)
	}
	s = built
	os.Exit(m.Run())
}

func setup(kubeconfig string) (*suite, error) {
	raw, err := clientcmd.LoadFromFile(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("read kubeconfig: %w", err)
	}
	if !strings.HasPrefix(raw.CurrentContext, contextPrefix) {
		return nil, fmt.Errorf("refusing to run against context %q: only clusters whose context starts with %q are disposable test clusters", raw.CurrentContext, contextPrefix)
	}
	admin, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("build client config: %w", err)
	}
	admin.QPS, admin.Burst = 2000, 4000
	kube, err := kubernetes.NewForConfig(admin)
	if err != nil {
		return nil, err
	}
	if err := requireDisposableNodes(kube, strings.TrimPrefix(raw.CurrentContext, "kind-")); err != nil {
		return nil, err
	}

	adminDyn, err := dynamic.NewForConfig(admin)
	if err != nil {
		return nil, err
	}

	crdDir := os.Getenv(crdDirEnv)
	if crdDir == "" {
		crdDir = "../../../../deploy/helm/kognition/crds"
	}
	crds, err := accesscatalog.LoadShippedCRDs(crdDir)
	if err != nil {
		return nil, err
	}
	phase := os.Getenv(phaseEnv)
	if phase == "" {
		phase = phaseInert
	}
	if phase != phaseInert && phase != phaseAggregated && phase != phaseRemoved {
		return nil, fmt.Errorf("%s must be %q, %q or %q, got %q", phaseEnv, phaseInert, phaseAggregated, phaseRemoved, phase)
	}

	built := &suite{admin: admin, kube: kube, dyn: adminDyn, catalog: accesscatalog.Default(), crds: crds, phase: phase, byRole: map[string]map[credential]*principal{}, builtIn: map[string]map[credential]*principal{}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for _, namespace := range []string{nsA, nsB, identityNS} {
		if _, err := kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
	}
	for _, role := range built.catalog.Roles {
		built.byRole[role.Name] = map[credential]*principal{}
		for _, cred := range credentials {
			p, err := built.newPrincipal(ctx, principalName(role.Name, cred), cred)
			if err != nil {
				return nil, err
			}
			if err := built.bind(ctx, principalName(role.Name, cred), role.Name, role.Binding == accesscatalog.BindingCluster, p); err != nil {
				return nil, err
			}
			built.byRole[role.Name][cred] = p
		}
	}
	for _, builtin := range builtInRoles {
		built.builtIn[builtin] = map[credential]*principal{}
		for _, cred := range credentials {
			name := "e2e-builtin-" + builtin + "-" + string(cred)
			p, err := built.newPrincipal(ctx, name, cred)
			if err != nil {
				return nil, err
			}
			if err := built.bind(ctx, name, builtin, false, p); err != nil {
				return nil, err
			}
			built.builtIn[builtin][cred] = p
		}
	}
	if phase != phaseRemoved {
		for _, role := range built.catalog.Roles {
			for _, cred := range credentials {
				if err := built.waitUntilBound(ctx, role, built.byRole[role.Name][cred]); err != nil {
					return nil, err
				}
			}
		}
	}
	if err := built.recordBindings(ctx); err != nil {
		return nil, err
	}
	return built, nil
}

func principalName(role string, cred credential) string {
	return "e2e-" + strings.TrimPrefix(role, "kognition-") + "-" + string(cred)
}

// requireDisposableNodes is a second guard behind the context name: a context can
// be renamed, but the nodes of the kind cluster the script created are named after
// it. The suite creates principals and bindings, so it must not run on any other
// cluster.
func requireDisposableNodes(kube kubernetes.Interface, clusterName string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	nodes, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list nodes to confirm the cluster is disposable: %w", err)
	}
	if len(nodes.Items) == 0 {
		return fmt.Errorf("the cluster reports no nodes, so it cannot be confirmed as disposable")
	}
	for _, node := range nodes.Items {
		if !strings.HasPrefix(node.Name, clusterName+"-") {
			return fmt.Errorf("refusing to run: node %q does not belong to the disposable cluster %q", node.Name, clusterName)
		}
	}
	return nil
}

func ptr[T any](value T) *T { return &value }

// identity says who a principal authenticates as beyond its name. A certificate
// presents the groups in its organization fields; a token presents the groups of
// its ServiceAccount's namespace, so the namespace is what selects them.
type identity struct {
	groups    []string
	namespace string
}

// newPrincipal returns a principal with its own credential. A certificate principal
// gets a client certificate signed through the CSR API (the identity is its common
// name); a token principal is a ServiceAccount with a TokenRequest token.
func (st *suite) newPrincipal(ctx context.Context, name string, cred credential) (*principal, error) {
	return st.newPrincipalAs(ctx, name, cred, identity{})
}

func (st *suite) newPrincipalAs(ctx context.Context, name string, cred credential, who identity) (*principal, error) {
	cfg := &rest.Config{Host: st.admin.Host, QPS: 2000, Burst: 4000}
	cfg.TLSClientConfig = rest.TLSClientConfig{CAData: st.admin.CAData, CAFile: st.admin.CAFile, ServerName: st.admin.ServerName}
	p := &principal{name: name, cred: cred}

	switch cred {
	case certificate:
		certPEM, keyPEM, err := st.issueClientCertificate(ctx, name, who.groups...)
		if err != nil {
			return nil, err
		}
		cfg.TLSClientConfig.CertData, cfg.TLSClientConfig.KeyData = certPEM, keyPEM
		p.subject = rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: name}
	case token:
		namespace := who.namespace
		if namespace == "" {
			namespace = identityNS
		}
		if _, err := st.kube.CoreV1().ServiceAccounts(namespace).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
		issued, err := st.kube.CoreV1().ServiceAccounts(namespace).CreateToken(ctx, name, &authenticationv1.TokenRequest{
			Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: ptr(int64(3600))},
		}, metav1.CreateOptions{})
		if err != nil {
			return nil, fmt.Errorf("request a token for %s: %w", name, err)
		}
		cfg.BearerToken = issued.Status.Token
		p.subject = rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: name, Namespace: namespace}
	default:
		return nil, fmt.Errorf("unknown credential type %q", cred)
	}

	var err error
	p.cfg = cfg
	if p.kube, err = kubernetes.NewForConfig(cfg); err != nil {
		return nil, err
	}
	if p.dyn, err = dynamic.NewForConfig(cfg); err != nil {
		return nil, err
	}
	st.issuedMu.Lock()
	st.issued = append(st.issued, p)
	st.issuedMu.Unlock()
	return p, nil
}

func (st *suite) issueClientCertificate(ctx context.Context, commonName string, groups ...string) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	request, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: commonName, Organization: groups}}, key)
	if err != nil {
		return nil, nil, err
	}
	csrName := fmt.Sprintf("%s-%d", commonName, time.Now().UnixNano())
	csr := &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: csrName},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			Request:           pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: request}),
			SignerName:        certificatesv1.KubeAPIServerClientSignerName,
			Usages:            []certificatesv1.KeyUsage{certificatesv1.UsageClientAuth},
			ExpirationSeconds: ptr(int32(3600)),
		},
	}
	api := st.kube.CertificatesV1().CertificateSigningRequests()
	if _, err := api.Create(ctx, csr, metav1.CreateOptions{}); err != nil {
		return nil, nil, fmt.Errorf("create CSR for %s: %w", commonName, err)
	}
	csr.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{{
		Type: certificatesv1.CertificateApproved, Status: corev1.ConditionTrue, Reason: "KognitionAccessE2E", Message: "disposable test principal",
	}}
	if _, err := api.UpdateApproval(ctx, csrName, csr, metav1.UpdateOptions{}); err != nil {
		return nil, nil, fmt.Errorf("approve CSR for %s: %w", commonName, err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		issued, err := api.Get(ctx, csrName, metav1.GetOptions{})
		if err != nil {
			return nil, nil, err
		}
		if len(issued.Status.Certificate) > 0 {
			keyDER, err := x509.MarshalECPrivateKey(key)
			if err != nil {
				return nil, nil, err
			}
			return issued.Status.Certificate, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), nil
		}
		if time.Now().After(deadline) {
			return nil, nil, fmt.Errorf("the cluster never signed the certificate for %s", commonName)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// bind attaches a shipped ClusterRole to the principal the way an operator would:
// a RoleBinding in team-a for namespace-bound roles, a ClusterRoleBinding for the
// cluster-bound ones. It is idempotent so a second phase reuses the first phase's
// bindings, which is what the upgrade check relies on.
func (st *suite) bind(ctx context.Context, name, clusterRole string, clusterBound bool, p *principal) error {
	return st.bindSubject(ctx, name, clusterRole, clusterBound, p.subject)
}

// bindSubject is bind for any subject, such as a group an identity provider fills.
func (st *suite) bindSubject(ctx context.Context, name, clusterRole string, clusterBound bool, subject rbacv1.Subject) error {
	ref := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: clusterRole}
	subjects := []rbacv1.Subject{subject}
	var err error
	if clusterBound {
		_, err = st.kube.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, RoleRef: ref, Subjects: subjects}, metav1.CreateOptions{})
	} else {
		_, err = st.kube.RbacV1().RoleBindings(nsA).Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, RoleRef: ref, Subjects: subjects}, metav1.CreateOptions{})
	}
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("bind %s: %w", clusterRole, err)
	}
	return nil
}

func (p *principal) can(ctx context.Context, attrs authorizationv1.ResourceAttributes) (bool, error) {
	review, err := p.kube.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &attrs},
	}, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	if review.Status.EvaluationError != "" {
		return false, fmt.Errorf("the cluster could not evaluate the request: %s", review.Status.EvaluationError)
	}
	return review.Status.Allowed && !review.Status.Denied, nil
}

// waitUntilBound blocks until the authorizer has observed the principal's binding,
// so no test races the RBAC informers.
func (st *suite) waitUntilBound(ctx context.Context, role accesscatalog.Role, p *principal) error {
	attrs, ok := st.probe(role)
	if !ok {
		return nil
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		allowed, err := p.can(ctx, attrs)
		if err != nil {
			return fmt.Errorf("%s: %w", p.name, err)
		}
		if allowed {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the authorizer never allowed %s to %s %s", p.name, attrs.Verb, attrs.Resource)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// probe finds one request the role is documented to allow where its binding applies.
func (st *suite) probe(role accesscatalog.Role) (authorizationv1.ResourceAttributes, bool) {
	for _, kind := range st.catalog.Kinds {
		if role.Binding == accesscatalog.BindingNamespace && kind.Scope != accesscatalog.ScopeNamespaced {
			continue
		}
		for _, verb := range standardVerbs {
			if !st.permits(role.Name, kind.Name, "", verb) {
				continue
			}
			namespace := ""
			if kind.Scope == accesscatalog.ScopeNamespaced {
				namespace = nsA
			}
			return authorizationv1.ResourceAttributes{Namespace: namespace, Group: accesscatalog.APIGroup, Resource: kind.Resource, Verb: verb}, true
		}
	}
	return authorizationv1.ResourceAttributes{}, false
}

// deletecollection is listed on purpose: the catalog never ships it, because it
// deletes every object of a kind in one request, so no role may hold it.
var standardVerbs = []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"}

// retryThroughWebhookOutage repeats a request while the chart's webhook is
// unavailable. The webhook fails closed (failurePolicy Fail), so an outage refuses
// requests with an internal error and never admits one; it becomes unavailable
// when the node's kernel clock is not synchronized, which a VM can toggle. Any
// other outcome is returned at once. Every attempt gets its own bounded context,
// so the retry budget does not depend on the lifetime of the caller's context.
func retryThroughWebhookOutage(call func(ctx context.Context) error) error {
	deadline := time.Now().Add(webhookRetryBudget)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), webhookAttemptTimeout)
		err := call(ctx)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "failed calling webhook") || time.Now().After(deadline) {
			return err
		}
		time.Sleep(2 * time.Second)
	}
}

const (
	webhookRetryBudget    = 6 * time.Minute
	webhookAttemptTimeout = 30 * time.Second
)

const recordName = "e2e-binding-record"

// bindingUIDs reads the UID of every operator-created binding. A role change must
// not recreate them: a recreated binding has a new UID.
func (st *suite) bindingUIDs(ctx context.Context) (map[string]string, error) {
	uids := map[string]string{}
	add := func(name string, clusterBound bool) error {
		if clusterBound {
			binding, err := st.kube.RbacV1().ClusterRoleBindings().Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			uids["ClusterRoleBinding."+name] = string(binding.UID)
			return nil
		}
		binding, err := st.kube.RbacV1().RoleBindings(nsA).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		uids["RoleBinding."+nsA+"."+name] = string(binding.UID)
		return nil
	}
	for _, role := range st.catalog.Roles {
		for _, cred := range credentials {
			if err := add(principalName(role.Name, cred), role.Binding == accesscatalog.BindingCluster); err != nil {
				return nil, err
			}
		}
	}
	for _, builtin := range builtInRoles {
		for _, cred := range credentials {
			if err := add("e2e-builtin-"+builtin+"-"+string(cred), false); err != nil {
				return nil, err
			}
		}
	}
	return uids, nil
}

// recordBindings stores the UIDs the first time the suite runs on a cluster.
func (st *suite) recordBindings(ctx context.Context) error {
	if _, err := st.kube.CoreV1().ConfigMaps(identityNS).Get(ctx, recordName, metav1.GetOptions{}); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	uids, err := st.bindingUIDs(ctx)
	if err != nil {
		return err
	}
	_, err = st.kube.CoreV1().ConfigMaps(identityNS).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: recordName}, Data: uids}, metav1.CreateOptions{})
	return err
}

// eventually polls until the condition holds. RBAC reads bindings through an
// informer, so a change is bounded in time and not a next-request guarantee.
func eventually(t *testing.T, within time.Duration, what string, condition func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		ok, err := condition()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		// A success that arrives after the window is not evidence for the bound.
		if ok && time.Now().After(deadline) {
			t.Fatalf("%s: became true only after the %s window", what, within)
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not true within %s", what, within)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
