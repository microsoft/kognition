// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package kindaccess

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

// These tests prove the aggregated action API (ADR-0035) on a real cluster, with both credential
// types, through the real aggregation layer, the chart's RBAC and its deployed admission webhook. They
// run only when e2e/kubernetes-action-api-e2e.ps1 has installed the chart with actionAPI.enabled.

const (
	actionNamespace  = "kognition-system"
	apiServiceName   = "v1alpha1.actions.kognition.dev"
	groupVersionPath = "/apis/" + accesscatalog.ActionAPIGroup + "/v1alpha1"

	evidenceEnv = "KOGNITION_ACTION_E2E_EVIDENCE"
	caCertEnv   = "KOGNITION_ACTION_E2E_CA_CERT"
	caKeyEnv    = "KOGNITION_ACTION_E2E_CA_KEY"
	caBundleEnv = "KOGNITION_ACTION_E2E_CA_BUNDLE"
)

// promptMarker is text no log may ever hold: it is sent as a prompt in every invocation made here.
var (
	runTag       = fmt.Sprintf("%d", time.Now().UnixNano())
	promptMarker = "E2E-PROMPT-" + runTag
)

func withActionAPI(t *testing.T) {
	t.Helper()
	if !actionAPIEnabled {
		t.Skip("the chart under test did not install the action API")
	}
	withWebhook(t)
}

// reply is what a call to the cluster's API answered.
type reply struct {
	code int
	body []byte
}

func (r reply) String() string {
	return fmt.Sprintf("%d %s", r.code, strings.TrimSpace(string(r.body)))
}

// call makes one request with the credential of kube and reports the status and body. A status other
// than 2xx is not an error here: the tests are about which one the cluster gives.
func call(ctx context.Context, kube kubernetes.Interface, method, path string, body any) (reply, error) {
	target, err := url.Parse(path)
	if err != nil {
		return reply{}, err
	}
	request := kube.Discovery().RESTClient().Verb(method).AbsPath(target.Path)
	for key, values := range target.Query() {
		for _, value := range values {
			request = request.Param(key, value)
		}
	}
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return reply{}, err
		}
		request = request.Body(raw).SetHeader("Content-Type", "application/json")
	}
	result := request.Do(ctx)
	var code int
	result.StatusCode(&code)
	raw, err := result.Raw()
	if code == 0 {
		return reply{}, fmt.Errorf("%s %s: %w", method, path, err)
	}
	return reply{code: code, body: raw}, nil
}

func (p *principal) call(t *testing.T, method, path string, body any) reply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, err := call(ctx, p.kube, method, path, body)
	if err != nil {
		t.Fatalf("%s: %v", p.name, err)
	}
	return got
}

func adminCall(t *testing.T, method, path string, body any) reply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, err := call(ctx, s.kube, method, path, body)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func actionPath(namespace, resource, name string) string {
	path := groupVersionPath + "/namespaces/" + namespace + "/" + resource
	if name != "" {
		path += "/" + name
	}
	return path
}

func invocationBody(agent, message, token string) map[string]any {
	spec := map[string]any{"agentRef": map[string]any{"name": agent}, "message": message}
	if token != "" {
		// A token names an invocation for its owner for good, so a rerun on the same cluster must not
		// reuse one: the same token with a different request is a conflict, which is the point of it.
		spec["clientToken"] = runTag + "-" + token
	}
	return map[string]any{"apiVersion": accesscatalog.ActionAPIGroup + "/v1alpha1", "kind": "AgentInvocation", "metadata": map[string]any{"namespace": nsA}, "spec": spec}
}

func nameOf(t *testing.T, r reply) string {
	t.Helper()
	var object struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(r.body, &object); err != nil || object.Metadata.Name == "" {
		t.Fatalf("no name in %s", r)
	}
	return object.Metadata.Name
}

var apiServiceResource = schema.GroupVersionResource{Group: "apiregistration.k8s.io", Version: "v1", Resource: "apiservices"}

// apiServiceAvailable reads the APIService's Available condition.
func apiServiceAvailable(ctx context.Context) (bool, error) {
	object, err := s.dyn.Resource(apiServiceResource).Get(ctx, apiServiceName, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	conditions, _, _ := unstructured.NestedSlice(object.Object, "status", "conditions")
	for _, raw := range conditions {
		condition, _ := raw.(map[string]any)
		if condition["type"] == "Available" {
			return condition["status"] == "True", nil
		}
	}
	return false, nil
}

// waitForAvailable is the wait loop a cluster that has just installed the chart needs: the APIService
// is Available only once the aggregator has reached a ready replica.
func waitForAvailable(t *testing.T, within time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	for {
		available, err := apiServiceAvailable(ctx)
		if err == nil && available {
			return
		}
		if ctx.Err() != nil {
			t.Fatalf("the APIService was not Available within %s (last error %v)", within, err)
		}
		time.Sleep(2 * time.Second)
	}
}

func actionServerDeployment(ctx context.Context) (*appsv1.Deployment, error) {
	list, err := s.kube.AppsV1().Deployments(actionNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=action-server"})
	if err != nil {
		return nil, err
	}
	if len(list.Items) != 1 {
		return nil, fmt.Errorf("found %d action server Deployments, want one", len(list.Items))
	}
	return &list.Items[0], nil
}

func TestActionAPIAvailableAndDiscoverable(t *testing.T) {
	withActionAPI(t)
	waitForAvailable(t, 3*time.Minute)

	deployment, err := actionServerDeployment(testContext(t))
	if err != nil {
		t.Fatal(err)
	}
	if deployment.Status.ReadyReplicas < 2 {
		t.Errorf("%d replicas are ready, the chart runs two so that a restart is not an outage", deployment.Status.ReadyReplicas)
	}

	resources := func(r reply) []string {
		var list metav1.APIResourceList
		if err := json.Unmarshal(r.body, &list); err != nil {
			t.Fatalf("not a resource list: %v: %s", err, r)
		}
		var names []string
		for _, resource := range list.APIResources {
			names = append(names, resource.Name)
		}
		return names
	}
	want := map[string]bool{}
	for _, action := range accesscatalog.Default().Actions {
		want[action.Resource] = true
	}
	check := func(who string, r reply) {
		t.Helper()
		if r.code != http.StatusOK {
			t.Errorf("%s: discovery of the group answered %s", who, r)
			return
		}
		got := resources(r)
		if len(got) != len(want) {
			t.Errorf("%s: discovery lists %v, want exactly %v", who, got, want)
		}
		for _, name := range got {
			if !want[name] {
				t.Errorf("%s: discovery lists %q, which the catalog does not name", who, name)
			}
		}
	}
	check("admin", adminCall(t, http.MethodGet, groupVersionPath, nil))

	// Root discovery is the one read every authenticated person may make, so a client needs no right
	// on apiservices to choose its path (decision 7). A person with no role at all can read it.
	for _, cred := range credentials {
		p, err := s.newPrincipal(testContext(t), "e2e-norole-"+string(cred), cred)
		if err != nil {
			t.Fatal(err)
		}
		root := p.call(t, http.MethodGet, "/apis", nil)
		var groups metav1.APIGroupList
		if err := json.Unmarshal(root.body, &groups); err != nil || root.code != http.StatusOK {
			t.Fatalf("%s: root discovery answered %s", cred, root)
		}
		listed := false
		for _, group := range groups.Groups {
			listed = listed || group.Name == accesscatalog.ActionAPIGroup
		}
		if !listed {
			t.Errorf("%s: root discovery does not list %s, so a client could not tell the action API is served", cred, accesscatalog.ActionAPIGroup)
		}
		check(string(cred)+" with no role", p.call(t, http.MethodGet, groupVersionPath, nil))
	}
}

// Every action is allowed or refused exactly as the catalog says, for every shipped role, and the two
// credential types never differ. Only a request the cluster let through reaches the server's own
// checks, so the status tells the two apart: 403 is the authorization, anything else is the server.
func TestActionAPIAuthorizationMatchesTheCatalogForBothCredentialTypes(t *testing.T) {
	withActionAPI(t)
	waitForAvailable(t, 3*time.Minute)
	catalog := accesscatalog.Default()

	type attempt struct {
		verb, method string
		path         func(resource string) string
		body         any
	}
	attempts := []attempt{
		{"create", http.MethodPost, func(r string) string { return actionPath(nsA, r, "") }, map[string]any{}},
		{"get", http.MethodGet, func(r string) string { return actionPath(nsA, r, "nobody-ever-made-this") }, nil},
		{"list", http.MethodGet, func(r string) string { return actionPath(nsA, r, "") }, nil},
		{"update", http.MethodPut, func(r string) string { return actionPath(nsA, r, "nobody-ever-made-this") }, map[string]any{}},
		{"patch", http.MethodPatch, func(r string) string { return actionPath(nsA, r, "nobody-ever-made-this") }, map[string]any{}},
		{"delete", http.MethodDelete, func(r string) string { return actionPath(nsA, r, "nobody-ever-made-this") }, nil},
	}
	// Counted so that a matrix in which nothing is ever allowed (or refused) cannot pass.
	var allowedCases, refusedCases atomic.Int64
	t.Run("every shipped role", func(t *testing.T) {
		for _, role := range catalog.Roles {
			for _, cred := range credentials {
				role, p := role, s.byRole[role.Name][cred]
				t.Run(role.Name+"/"+string(cred), func(t *testing.T) {
					t.Parallel()
					for _, action := range catalog.Actions {
						for _, a := range attempts {
							want := catalog.PermitsAction(role.Name, action.Name, a.verb)
							deadline := time.Now().Add(60 * time.Second)
							var got reply
							for {
								got = p.call(t, a.method, a.path(action.Resource), a.body)
								// RBAC reads bindings through an informer, so an allowed request may be refused
								// for a moment after the binding is created. A request that should be refused is
								// asked once: retrying it would hide a request that was let through early.
								if !want || got.code != http.StatusForbidden || time.Now().After(deadline) {
									break
								}
								time.Sleep(500 * time.Millisecond)
							}
							if want {
								allowedCases.Add(1)
							} else {
								refusedCases.Add(1)
							}
							if refused := got.code == http.StatusForbidden; refused == want {
								t.Errorf("%s %s %s: %s, the catalog says allowed=%v", role.Name, a.verb, action.Resource, got, want)
							}
							if got.code == http.StatusUnauthorized || got.code >= 500 {
								t.Errorf("%s %s %s: the server failed instead of answering: %s", role.Name, a.verb, action.Resource, got)
							}
						}
					}
					// A binding in team-a reaches nothing in team-b.
					if got := p.call(t, http.MethodPost, actionPath(nsB, "agentinvocations", ""), map[string]any{}); got.code != http.StatusForbidden {
						t.Errorf("%s: a binding in team-a reached team-b: %s", role.Name, got)
					}
				})
			}
		}
	})
	if allowedCases.Load() == 0 || refusedCases.Load() == 0 {
		t.Fatalf("the matrix allowed %d and refused %d requests; a matrix that does not do both proves nothing", allowedCases.Load(), refusedCases.Load())
	}
	t.Logf("%d allowed and %d refused requests agreed with the catalog, for both credential types", allowedCases.Load(), refusedCases.Load())
}

// chatRules are what a person who may chat with one Agent holds: create and get on invocations and
// invoke on the Agent named "approved" and on no other. The first rule exists because customRole waits
// for rules[0] to be observed, and a rule limited to a name cannot be probed without one.
func chatRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{APIGroups: []string{accesscatalog.APIGroup}, Resources: []string{"agents"}, Verbs: []string{"get"}},
		{APIGroups: []string{accesscatalog.APIGroup}, Resources: []string{"agents"}, Verbs: []string{"invoke"}, ResourceNames: []string{"approved"}},
		{APIGroups: []string{accesscatalog.ActionAPIGroup}, Resources: []string{"agentinvocations"}, Verbs: []string{"create", "get"}},
	}
}

// chatPeople is two people who may chat in team-a, with the credential types given.
func chatPeople(t *testing.T, tag string, first, second credential) (*principal, *principal) {
	t.Helper()
	return customRole(t, first, "e2e-chat-"+tag+"-a", chatRules()), customRole(t, second, "e2e-chat-"+tag+"-b", chatRules())
}

// Isolation, ownership and idempotency, in both directions between the credential types.
func TestActionAPIIsolationOwnershipAndIdempotency(t *testing.T) {
	withActionAPI(t)
	waitForAvailable(t, 3*time.Minute)
	for _, pair := range [][2]credential{{certificate, token}, {token, certificate}} {
		t.Run(string(pair[0])+" and "+string(pair[1]), func(t *testing.T) {
			alice, bob := chatPeople(t, fmt.Sprintf("%s-%s", pair[0], pair[1]), pair[0], pair[1])
			ctx := testContext(t)
			collection := actionPath(nsA, "agentinvocations", "")

			// A person invokes an Agent they hold invoke on and reads their own result.
			created := alice.call(t, http.MethodPost, collection, invocationBody("approved", promptMarker+" from alice", "alice-token-0001"))
			if created.code != http.StatusCreated {
				t.Fatalf("alice's invocation: %s", created)
			}
			name := nameOf(t, created)
			if got := alice.call(t, http.MethodGet, actionPath(nsA, "agentinvocations", name), nil); got.code != http.StatusOK {
				t.Errorf("alice reading her own invocation: %s", got)
			}

			// Another holder of the same role cannot read it, and learns nothing from the refusal: it is
			// the answer for a name that does not exist.
			theirs := bob.call(t, http.MethodGet, actionPath(nsA, "agentinvocations", name), nil)
			missing := bob.call(t, http.MethodGet, actionPath(nsA, "agentinvocations", "inv-0000000000000000000000000000dead"), nil)
			if theirs.code != http.StatusNotFound || missing.code != http.StatusNotFound {
				t.Errorf("bob reading alice's invocation: %s; reading a name that does not exist: %s; both must be 404", theirs, missing)
			}
			if strings.ReplaceAll(string(theirs.body), name, "NAME") != strings.ReplaceAll(string(missing.body), "inv-0000000000000000000000000000dead", "NAME") {
				t.Errorf("bob can tell alice's invocation from a missing one:\n  %s\n  %s", theirs, missing)
			}
			if got := bob.call(t, http.MethodGet, collection, nil); got.code != http.StatusForbidden {
				t.Errorf("bob listing invocations: %s; no role holds list", got)
			}

			// A repeated create with the same token is the same invocation; a different request with it is
			// refused; and another person's identical token does not collide with it.
			again := alice.call(t, http.MethodPost, collection, invocationBody("approved", promptMarker+" from alice", "alice-token-0001"))
			if again.code != http.StatusOK || nameOf(t, again) != name {
				t.Errorf("alice repeating her create: %s, want 200 and the same name %s", again, name)
			}
			if got := alice.call(t, http.MethodPost, collection, invocationBody("approved", promptMarker+" something else", "alice-token-0001")); got.code != http.StatusConflict {
				t.Errorf("alice reusing a token for a different request: %s, want 409", got)
			}
			bobs := bob.call(t, http.MethodPost, collection, invocationBody("approved", promptMarker+" from alice", "alice-token-0001"))
			if bobs.code != http.StatusCreated || nameOf(t, bobs) == name {
				t.Errorf("bob using alice's token: %s, want his own new invocation and not hers", bobs)
			}

			// An Agent the person may not invoke, and another namespace, are refused.
			if got := alice.call(t, http.MethodPost, collection, invocationBody("payroll", promptMarker, "alice-token-0002")); got.code != http.StatusForbidden {
				t.Errorf("alice invoking an Agent she holds no invoke on: %s, want 403", got)
			}
			if got := alice.call(t, http.MethodPost, actionPath(nsB, "agentinvocations", ""), invocationBody("approved", promptMarker, "alice-token-0003")); got.code != http.StatusForbidden {
				t.Errorf("alice invoking in team-b: %s, want 403", got)
			}
			// dryRun commits nothing on any request, and is refused.
			if got := alice.call(t, http.MethodPost, collection+"?dryRun=All", invocationBody("approved", promptMarker, "alice-token-0004")); got.code != http.StatusBadRequest {
				t.Errorf("alice sending dryRun: %s, want 400", got)
			}

			// What the server made is an instance the person cannot read directly, owned by them.
			instance, err := s.dyn.Resource(kognitionResource("agentinstances")).Namespace(nsA).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("the instance behind the invocation: %v", err)
			}
			annotations := instance.GetAnnotations()
			if annotations["actions.kognition.dev/owner"] != alice.username() {
				t.Errorf("owner annotation = %q, want %q", annotations["actions.kognition.dev/owner"], alice.username())
			}
			if _, err := alice.dyn.Resource(kognitionResource("agentinstances")).Namespace(nsA).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsForbidden(err) {
				t.Errorf("alice reading the instance directly: %v, want Forbidden (chat holds nothing on agentinstances here)", err)
			}
			if _, err := alice.dyn.Resource(kognitionResource("agentinstances")).Namespace(nsA).Create(ctx, newObject("AgentInstance", "e2e-direct", map[string]any{"agentRef": map[string]any{"name": "approved"}, "revision": int64(1)}), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}); !apierrors.IsForbidden(err) {
				t.Errorf("alice creating an instance directly: %v, want Forbidden", err)
			}
		})
	}
}

// serverUser is the identity the action server runs as.
func serverUser(t *testing.T) string {
	t.Helper()
	deployment, err := actionServerDeployment(testContext(t))
	if err != nil {
		t.Fatal(err)
	}
	return "system:serviceaccount:" + actionNamespace + ":" + deployment.Spec.Template.Spec.ServiceAccountName
}

// The server creates the instance as itself, after it has authorized the person, so admission is what
// keeps that account to creating an invocation that has an owner and nothing else, and keeps everyone
// else from setting the owner.
func TestActionAPIAdmissionConstrainsTheServersAccountAndTheOwnerAnnotation(t *testing.T) {
	withActionAPI(t)
	user := serverUser(t)
	impersonated := rest.CopyConfig(s.admin)
	impersonated.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + actionNamespace, "system:authenticated"}}
	dyn, err := dynamic.NewForConfig(impersonated)
	if err != nil {
		t.Fatal(err)
	}
	instances := dyn.Resource(kognitionResource("agentinstances")).Namespace(nsA)
	attempt := func(mutate func(*unstructured.Unstructured)) error {
		object := newObject("AgentInstance", "e2e-server-made", map[string]any{
			"agentRef": map[string]any{"name": "approved"}, "sessionContext": map[string]any{"input": "hello"},
		})
		object.SetAnnotations(map[string]string{"actions.kognition.dev/owner": "alice"})
		if mutate != nil {
			mutate(object)
		}
		return retryThroughWebhookOutage(func(ctx context.Context) error {
			_, err := instances.Create(ctx, object, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
			return err
		})
	}
	expectAdmitted(t, "an invocation with an owner and an input", attempt(nil))
	expectWebhookDenial(t, "an instance with no owner", attempt(func(o *unstructured.Unstructured) { o.SetAnnotations(nil) }), "needs the actions.kognition.dev/owner annotation")
	expectWebhookDenial(t, "an instance owned by the anonymous user", attempt(func(o *unstructured.Unstructured) {
		o.SetAnnotations(map[string]string{"actions.kognition.dev/owner": "system:anonymous"})
	}), "needs the actions.kognition.dev/owner annotation")
	expectWebhookDenial(t, "an instance with a session key other than input", attempt(func(o *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(o.Object, "x", "spec", "sessionContext", "capability")
	}), "sessionContext holds only input and conversation_id")
	expectWebhookDenial(t, "an instance that pins a revision", attempt(func(o *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(o.Object, int64(3), "spec", "revision")
	}), "pins no revision")
	expectWebhookDenial(t, "an instance with the routing annotation", attempt(func(o *unstructured.Unstructured) {
		o.SetAnnotations(map[string]string{"actions.kognition.dev/owner": "alice", "kognition.dev/agent-service": "payroll-api"})
	}), "action server may set only the actions.kognition.dev/")
	expectWebhookDenial(t, "an instance with a conversation id the owner did not derive", attempt(func(o *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(o.Object, "chosen-by-the-server", "spec", "sessionContext", "conversation_id")
	}), "conversation_id")

	// Nobody else may set the owner, so nobody can read an invocation as another person.
	for _, cred := range credentials {
		invoker := s.byRole["kognition-invoker"][cred]
		withOwner := newObject("AgentInstance", "e2e-forged-owner", map[string]any{"agentRef": map[string]any{"name": "approved"}, "revision": int64(1)})
		withOwner.SetAnnotations(map[string]string{"actions.kognition.dev/owner": "alice"})
		expectWebhookDenial(t, string(cred)+" invoker setting the owner annotation", invoker.dryRunCreate("agentinstances", nsA, withOwner), "actions.kognition.dev")
	}
}

// The server's account holds only what ADR-0035 decision 13 lists, evaluated by the cluster's real
// authorizer on the rules the chart installed.
func TestActionAPIHoldsOnlyWhatTheServersAccountNeeds(t *testing.T) {
	withActionAPI(t)
	user := serverUser(t)
	groups := []string{"system:serviceaccounts", "system:serviceaccounts:" + actionNamespace, "system:authenticated"}
	allowed := func(attrs authorizationv1.ResourceAttributes) bool {
		review, err := s.kube.AuthorizationV1().SubjectAccessReviews().Create(testContext(t), &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{User: user, Groups: groups, ResourceAttributes: &attrs},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return review.Status.Allowed && !review.Status.Denied
	}
	resource := func(group, name, namespace, verb string) authorizationv1.ResourceAttributes {
		return authorizationv1.ResourceAttributes{Group: group, Resource: name, Namespace: namespace, Verb: verb}
	}
	for _, namespace := range []string{nsA, nsB} {
		for _, verb := range []string{"create", "get", "list"} {
			if !allowed(resource(accesscatalog.APIGroup, "agentinstances", namespace, verb)) {
				t.Errorf("the server may not %s agentinstances in %s, which it needs", verb, namespace)
			}
		}
	}
	for _, review := range []authorizationv1.ResourceAttributes{
		resource(accesscatalog.APIGroup, "agentinstances", nsA, "watch"),
		resource(accesscatalog.APIGroup, "agentinstances", nsA, "update"),
		resource(accesscatalog.APIGroup, "agentinstances", nsA, "patch"),
		resource(accesscatalog.APIGroup, "agentinstances", nsA, "delete"),
		resource(accesscatalog.APIGroup, "agentinstances", "kube-system", "create"),
		resource(accesscatalog.APIGroup, "runtimeapprovals", nsA, "get"),
		resource(accesscatalog.APIGroup, "runtimeapprovals", nsA, "update"),
		{Group: accesscatalog.APIGroup, Resource: "runtimeapprovals", Subresource: "status", Namespace: nsA, Verb: "update"},
		{Group: accesscatalog.APIGroup, Resource: "runtimeapprovals", Subresource: "decision", Namespace: nsA, Verb: "approve"},
		resource(accesscatalog.APIGroup, "agents", nsA, "get"),
		resource("", "secrets", nsA, "get"),
		resource("", "secrets", actionNamespace, "get"),
		resource("", "secrets", actionNamespace, "list"),
		resource("", "configmaps", actionNamespace, "create"),
		resource("", "configmaps", actionNamespace, "update"),
		resource("", "configmaps", nsA, "create"),
		resource("", "pods", nsA, "get"),
		resource("", "namespaces", "", "delete"),
		resource("", "users", "", "impersonate"),
		resource("", "groups", "", "impersonate"),
		resource("", "serviceaccounts", nsA, "impersonate"),
		resource("rbac.authorization.k8s.io", "clusterroles", "", "bind"),
		resource("rbac.authorization.k8s.io", "clusterroles", "", "escalate"),
		resource("rbac.authorization.k8s.io", "roles", nsA, "bind"),
		resource("rbac.authorization.k8s.io", "rolebindings", nsA, "create"),
		resource("authentication.k8s.io", "tokenrequests", nsA, "create"),
		resource("", "serviceaccounts/token", nsA, "create"),
	} {
		if allowed(review) {
			t.Errorf("the server may %s %s%s in %q, which it must never hold", review.Verb, review.Resource, map[bool]string{true: "/" + review.Subresource}[review.Subresource != ""], review.Namespace)
		}
	}
	// The two cluster-wide rights the aggregation guide gives an extension server, and no more.
	for _, resource := range []string{"tokenreviews", "subjectaccessreviews"} {
		group := "authentication.k8s.io"
		if resource == "subjectaccessreviews" {
			group = "authorization.k8s.io"
		}
		if !allowed(authorizationv1.ResourceAttributes{Group: group, Resource: resource, Verb: "create"}) {
			t.Errorf("the server may not create %s, which delegated authentication needs", resource)
		}
	}
}

// With the action API on, the shipped chat role must hold nothing directly on instances: a retained
// create or get would let a person reach results through the CRD path, around ownership. The custom
// roles in the isolation test cannot show that, because they never held the shipped grants.
func TestActionAPIHoldsNothingOnInstancesForShippedChat(t *testing.T) {
	withActionAPI(t)
	ctx := testContext(t)
	verbs := []string{"create", "get", "list", "watch", "update", "patch", "delete", "deletecollection"}
	for _, cred := range credentials {
		chat, invoker := s.byRole["kognition-chat"][cred], s.byRole["kognition-invoker"][cred]
		for _, verb := range verbs {
			attrs := authorizationv1.ResourceAttributes{Namespace: nsA, Group: accesscatalog.APIGroup, Resource: "agentinstances", Verb: verb}
			if allowed, err := chat.can(ctx, attrs); err != nil || allowed {
				t.Errorf("%s kognition-chat %s agentinstances: allowed=%v err=%v, want refused", cred, verb, allowed, err)
			}
		}
		// Positive controls: what the shipped roles do hold is visible to the same review.
		invocations := authorizationv1.ResourceAttributes{Namespace: nsA, Group: accesscatalog.ActionAPIGroup, Resource: "agentinvocations", Verb: "create"}
		if allowed, err := chat.can(ctx, invocations); err != nil || !allowed {
			t.Errorf("%s kognition-chat create agentinvocations: allowed=%v err=%v, want allowed", cred, allowed, err)
		}
		for _, verb := range []string{"create", "get"} {
			attrs := authorizationv1.ResourceAttributes{Namespace: nsA, Group: accesscatalog.APIGroup, Resource: "agentinstances", Verb: verb}
			if allowed, err := invoker.can(ctx, attrs); err != nil || !allowed {
				t.Errorf("%s kognition-invoker %s agentinstances: allowed=%v err=%v, want allowed", cred, verb, allowed, err)
			}
		}
	}
}

// Only the kube-apiserver's aggregation layer, with its certificate, can make the server believe an
// identity. A call that reaches the server any other way is refused even with identity headers.
func TestActionAPIDirectCallsAreRefused(t *testing.T) {
	withActionAPI(t)
	waitForAvailable(t, 3*time.Minute)
	service := ""
	list, err := s.kube.CoreV1().Services(actionNamespace).List(testContext(t), metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=action-server"})
	if err != nil || len(list.Items) == 0 {
		t.Fatalf("the action server's Service: %v (%d found)", err, len(list.Items))
	}
	for _, item := range list.Items {
		if item.Spec.ClusterIP != "" && len(item.Spec.Ports) > 0 && item.Name != "" && !strings.HasSuffix(item.Name, "-metrics") {
			service = item.Name
		}
	}
	if service == "" {
		t.Fatal("no action server Service found")
	}
	// The API server's own proxy reaches the Service with the API server's credentials, which is what a
	// holder of any valid cluster credential could do, and it is not the aggregator's certificate.
	path := "/api/v1/namespaces/" + actionNamespace + "/services/https:" + service + ":443/proxy" + groupVersionPath + "/namespaces/" + nsA + "/agentinvocations"
	for name, headers := range map[string]map[string]string{
		"a cluster administrator's credential":  nil,
		"the same with forged identity headers": {"X-Remote-User": "alice", "X-Remote-Group": "system:masters"},
	} {
		ctx := testContext(t)
		request := s.kube.Discovery().RESTClient().Get().AbsPath(path)
		for key, value := range headers {
			request = request.SetHeader(key, value)
		}
		result := request.Do(ctx)
		var code int
		result.StatusCode(&code)
		raw, rawErr := result.Raw()
		// 401 is the server's own authentication refusing a caller that is not the aggregation layer. Any
		// other answer (a 404 from a wrong path, a 503 from a server that is down, no answer at all) would
		// show a different reason for the refusal.
		if code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s (%v), want 401 from the server", name, code, raw, rawErr)
		}
		t.Logf("%s: %d", name, code)
	}
}

// kubectl runs the cluster's own client against the test cluster with the administrator's kubeconfig.
// A machine without kubectl skips the checks that need it: the script that runs the suite requires it.
func kubectl(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	path, err := exec.LookPath("kubectl")
	if err != nil {
		t.Skip("kubectl is not on PATH")
	}
	command := exec.CommandContext(testContext(t), path, append([]string{"--kubeconfig", os.Getenv(kubeconfigEnv)}, args...)...)
	command.Stdin = strings.NewReader(stdin)
	var out, errOut bytes.Buffer
	command.Stdout, command.Stderr = &out, &errOut
	if err := command.Run(); err != nil {
		t.Fatalf("kubectl %s: %v\n%s%s", strings.Join(args, " "), err, out.String(), errOut.String())
	}
	return out.String()
}

// The server's OpenAPI v3 document reaches clients through the aggregator, which fetches it from the
// server as its own user and then proxies each read with the reader's identity. So a person with no
// role of ours must be able to read it with either credential type, and kubectl, which works from it,
// must be able to explain the kinds and create an invocation from a file.
func TestActionAPIOpenAPIIsPublishedAndKubectlUsesIt(t *testing.T) {
	withActionAPI(t)
	waitForAvailable(t, 3*time.Minute)
	const key = "apis/" + accesscatalog.ActionAPIGroup + "/v1alpha1"
	catalog := accesscatalog.Default()

	for _, cred := range credentials {
		// Any authenticated person, with a role that says nothing about this group.
		reader := s.byRole["kognition-viewer"][cred]
		var document []byte
		published := waitUntil(t, 3*time.Minute, string(cred)+" to find the group in /openapi/v3", func() bool {
			paths, err := reader.kube.Discovery().OpenAPIV3().Paths()
			if err != nil {
				return false
			}
			version, ok := paths[key]
			if !ok {
				return false
			}
			document, err = version.Schema("application/json")
			return err == nil && len(document) > 0
		})
		t.Logf("%s: the group was in /openapi/v3 %s after the check began", cred, published)

		var doc struct {
			Paths      map[string]map[string]any `json:"paths"`
			Components struct {
				Schemas map[string]map[string]any `json:"schemas"`
			} `json:"components"`
		}
		if err := json.Unmarshal(document, &doc); err != nil {
			t.Fatalf("%s: the document is not JSON: %v", cred, err)
		}
		for _, action := range catalog.Actions {
			schema, ok := doc.Components.Schemas["dev.kognition.actions.v1alpha1."+action.Name]
			if !ok {
				t.Errorf("%s: the document has no schema for %s", cred, action.Name)
				continue
			}
			if _, ok := schema["x-kubernetes-group-version-kind"]; !ok {
				t.Errorf("%s: %s's schema does not say which kind it is, so kubectl explain cannot find it", cred, action.Name)
			}
			if _, ok := doc.Paths[groupVersionPath+"/namespaces/{namespace}/"+action.Resource]; !ok && containsVerb(action.Verbs, "create") {
				t.Errorf("%s: the document has no path to create %s", cred, action.Resource)
			}
		}
	}

	t.Run("kubectl explain", func(t *testing.T) {
		for _, tc := range []struct {
			target string
			want   []string
		}{
			{"agentinvocations.spec", []string{"agentRef", "message", "clientToken", "conversationID"}},
			{"agentinvocations.status", []string{"phase", "output", "tokenUsage"}},
			{"runtimeapprovaldecisions.spec", []string{"approvalName", "decision", "expectedResourceVersion"}},
			{"runtimeapprovalreconciliations.spec.disposition", []string{"ReconciledCompleted", "ReconciledNotExecuted"}},
		} {
			out := kubectl(t, "", "explain", tc.target, "--api-version="+accesscatalog.ActionAPIGroup+"/v1alpha1")
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("kubectl explain %s does not mention %s:\n%s", tc.target, want, out)
				}
			}
		}
	})

	t.Run("kubectl create -f", func(t *testing.T) {
		clearInvocations(t, nsA)
		manifest, err := json.Marshal(invocationBody("approved", promptMarker+" from kubectl", "kubectl-0001"))
		if err != nil {
			t.Fatal(err)
		}
		out := kubectl(t, string(manifest), "create", "-n", nsA, "-f", "-")
		if !strings.Contains(out, "agentinvocation.actions.kognition.dev/inv-") || !strings.Contains(out, "created") {
			t.Errorf("kubectl create answered %q", out)
		}
		// A field the API does not have is refused by the server, whatever kubectl validated.
		var withTypo map[string]any
		if err := json.Unmarshal(manifest, &withTypo); err != nil {
			t.Fatal(err)
		}
		withTypo["spec"].(map[string]any)["mesage"] = "a misspelt field"
		typo, err := json.Marshal(withTypo)
		if err != nil {
			t.Fatal(err)
		}
		command := exec.CommandContext(testContext(t), "kubectl", "--kubeconfig", os.Getenv(kubeconfigEnv), "create", "-n", nsA, "-f", "-")
		command.Stdin = bytes.NewReader(typo)
		if output, err := command.CombinedOutput(); err == nil {
			t.Errorf("a request with a misspelt field was accepted: %s", output)
		}
	})
}

func containsVerb(verbs []string, want string) bool {
	for _, verb := range verbs {
		if verb == want {
			return true
		}
	}
	return false
}

// Nothing a person sent reaches a log: not a prompt, not a credential, and (on the server) not who the
// person was. Run after the tests that send prompts and tokens.
func TestActionAPILogsHoldNothingSensitive(t *testing.T) {
	withActionAPI(t)
	secrets := []string{promptMarker}
	var names []string
	principals := s.allPrincipals()
	t.Logf("scanning the logs for the credentials of %d principals, those the tests made for themselves included", len(principals))
	for _, p := range principals {
		if p.cfg.BearerToken != "" {
			secrets = append(secrets, p.cfg.BearerToken)
		}
		if len(p.cfg.TLSClientConfig.KeyData) > 0 {
			secrets = append(secrets, strings.TrimSpace(string(p.cfg.TLSClientConfig.KeyData)))
		}
		names = append(names, p.username())
	}
	ctx := testContext(t)
	for _, component := range []string{"action-server", "resource-webhooks"} {
		pods, err := s.kube.CoreV1().Pods(actionNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=" + component})
		if err != nil || len(pods.Items) == 0 {
			t.Fatalf("pods of %s: %v (%d found)", component, err, len(pods.Items))
		}
		for _, pod := range pods.Items {
			stream, err := s.kube.CoreV1().Pods(actionNamespace).GetLogs(pod.Name, &corev1.PodLogOptions{}).Stream(ctx)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(stream)
			_ = stream.Close()
			if err != nil {
				t.Fatal(err)
			}
			text := string(raw)
			if len(raw) == 0 {
				t.Errorf("%s logged nothing, so the check would pass vacuously", pod.Name)
			}
			for _, secret := range secrets {
				if strings.Contains(text, secret) {
					t.Errorf("%s logged a prompt or a token", pod.Name)
				}
			}
			if component == "action-server" {
				for _, name := range names {
					if strings.Contains(text, name) {
						t.Errorf("%s logged the identity %q", pod.Name, name)
					}
				}
			}
		}
	}
}

// ---- renewal ---------------------------------------------------------------------

func readPEMFile(t *testing.T, env string) []byte {
	t.Helper()
	path := os.Getenv(env)
	if path == "" {
		t.Skipf("%s is not set: the script that installs the chart provides the action server's CA", env)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// renewedLeaf is what a certificate manager does at renewal: a new certificate under the same CA.
func renewedLeaf(t *testing.T, caCertPEM, caKeyPEM []byte, dnsNames []string) (certPEM, keyPEM []byte, serial string) {
	t.Helper()
	caBlock, _ := pem.Decode(caCertPEM)
	keyBlock, _ := pem.Decode(caKeyPEM)
	if caBlock == nil || keyBlock == nil {
		t.Fatal("the CA's certificate or key is not PEM")
	}
	ca, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	caKey := parsed.(*ecdsa.PrivateKey)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	number, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	template := &x509.Certificate{
		SerialNumber: number, Subject: pkix.Name{CommonName: dnsNames[0]}, DNSNames: dnsNames,
		NotBefore: time.Now().Add(-5 * time.Minute), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), number.Text(16)
}

// servedSerial connects to one replica of the server through a port-forward and reads the serial of the
// certificate it presents.
func servedSerial(t *testing.T, pod string) string {
	t.Helper()
	url := s.kube.CoreV1().RESTClient().Post().Resource("pods").Namespace(actionNamespace).Name(pod).SubResource("portforward").URL()
	transport, upgrader, err := spdy.RoundTripperFor(s.admin)
	if err != nil {
		t.Fatal(err)
	}
	stop, ready := make(chan struct{}), make(chan struct{})
	forwarder, err := portforward.New(spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, url), []string{"0:8443"}, stop, ready, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	failed := make(chan error, 1)
	go func() { failed <- forwarder.ForwardPorts() }()
	defer close(stop)
	select {
	case <-ready:
	case err := <-failed:
		t.Fatalf("port-forward to %s: %v", pod, err)
	case <-time.After(30 * time.Second):
		t.Fatalf("port-forward to %s did not become ready", pod)
	}
	ports, err := forwarder.GetPorts()
	if err != nil || len(ports) == 0 {
		t.Fatalf("forwarded ports: %v", err)
	}
	connection, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", fmt.Sprintf("127.0.0.1:%d", ports[0].Local), &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // reading the certificate the server presents is the point
	if err != nil {
		t.Fatalf("TLS to %s: %v", pod, err)
	}
	defer func() { _ = connection.Close() }()
	return connection.ConnectionState().PeerCertificates[0].SerialNumber.Text(16)
}

// A serving certificate renewed under the same CA leaves the APIService Available, does not change the
// caBundle, and is served by every replica without a restart.
func TestActionAPIRenewalKeepsTheGroupAvailableAndTheCABundleUnchanged(t *testing.T) {
	withActionAPI(t)
	caCert, caKey := readPEMFile(t, caCertEnv), readPEMFile(t, caKeyEnv)
	waitForAvailable(t, 3*time.Minute)
	ctx := testContext(t)

	apiService, err := s.dyn.Resource(apiServiceResource).Get(ctx, apiServiceName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	before, _, _ := unstructured.NestedString(apiService.Object, "spec", "caBundle")
	if want := os.Getenv(caBundleEnv); want != "" && before != want {
		t.Fatalf("the APIService's caBundle is not the one the script installed")
	}

	deployment, err := actionServerDeployment(ctx)
	if err != nil {
		t.Fatal(err)
	}
	secretName := ""
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		if volume.Name == "tls" && volume.Secret != nil {
			secretName = volume.Secret.SecretName
		}
	}
	if secretName == "" {
		t.Fatal("the server's serving Secret is not mounted as the tls volume")
	}
	pods, err := s.kube.CoreV1().Pods(actionNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=action-server"})
	if err != nil || len(pods.Items) < 2 {
		t.Fatalf("pods: %v (%d found)", err, len(pods.Items))
	}
	oldSerial := map[string]string{}
	for _, pod := range pods.Items {
		oldSerial[pod.Name] = servedSerial(t, pod.Name)
	}

	secret, err := s.kube.CoreV1().Secrets(actionNamespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	service := deployment.Name + "." + actionNamespace + ".svc"
	certPEM, keyPEM, newSerial := renewedLeaf(t, caCert, caKey, []string{service, service + ".cluster.local"})
	secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey] = certPEM, keyPEM
	if _, err := s.kube.CoreV1().Secrets(actionNamespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	renewedAt := time.Now()

	// Until every replica serves the new certificate, the group must never be unavailable.
	deadline := time.Now().Add(6 * time.Minute)
	checks := 0
	for {
		available, err := apiServiceAvailable(ctx)
		if err != nil || !available {
			t.Fatalf("the APIService was not Available during the renewal (check %d, error %v)", checks, err)
		}
		if got := adminCall(t, http.MethodGet, groupVersionPath, nil); got.code != http.StatusOK {
			t.Fatalf("discovery failed during the renewal (check %d): %s", checks, got)
		}
		checks++
		renewed := true
		for _, pod := range pods.Items {
			renewed = renewed && servedSerial(t, pod.Name) == newSerial
		}
		if renewed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the replicas still served the old certificate %s after %s", time.Since(renewedAt).Round(time.Second), "6m")
		}
		time.Sleep(5 * time.Second)
	}
	after, err := s.dyn.Resource(apiServiceResource).Get(ctx, apiServiceName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	now, _, _ := unstructured.NestedString(after.Object, "spec", "caBundle")
	if now != before {
		t.Error("the renewal changed the APIService's caBundle")
	}
	t.Logf("renewed under the same CA: every replica served the new certificate after %s, with %d checks and the APIService Available throughout", time.Since(renewedAt).Round(time.Second), checks)
	record(t, "renewal", map[string]any{"secondsUntilEveryReplicaServedTheNewCertificate": int(time.Since(renewedAt).Seconds()), "availabilityChecks": checks, "caBundleChanged": now != before})
}

// ---- outage ----------------------------------------------------------------------

// measurements are written next to the logs, so the effect of an outage is a record and not a claim.
var measurements = map[string]any{}

// measurementsName names the file the measurements of a run are written to.
func measurementsName() string {
	if name := os.Getenv("KOGNITION_ACTION_E2E_PHASE"); name != "" {
		return name
	}
	return "run"
}

func record(t *testing.T, key string, value any) {
	t.Helper()
	measurements[key] = value
	dir := os.Getenv(evidenceEnv)
	if dir == "" {
		return
	}
	raw, err := json.MarshalIndent(measurements, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/action-api-measurements-"+measurementsName()+".json", raw, 0o600); err != nil {
		t.Errorf("could not write the measurements: %v", err)
	}
}

func scaleActionServer(t *testing.T, replicas int32) {
	t.Helper()
	ctx := testContext(t)
	deployment, err := actionServerDeployment(ctx)
	if err != nil {
		t.Fatal(err)
	}
	scale, err := s.kube.AppsV1().Deployments(actionNamespace).GetScale(ctx, deployment.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	scale.Spec.Replicas = replicas
	if _, err := s.kube.AppsV1().Deployments(actionNamespace).UpdateScale(ctx, deployment.Name, scale, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func waitUntil(t *testing.T, within time.Duration, what string, condition func() bool) time.Duration {
	t.Helper()
	started := time.Now()
	for !condition() {
		if time.Since(started) > within {
			t.Fatalf("%s did not happen within %s", what, within)
		}
		time.Sleep(time.Second)
	}
	return time.Since(started).Round(time.Second)
}

// discoveryReportsFailure reports whether aggregated discovery marks a group as failing. The APIService
// turns Unavailable first; discovery follows a little later, and a namespace deleted in between is
// finished against the last good discovery document instead of getting stuck.
func discoveryReportsFailure() bool {
	_, err := s.kube.Discovery().ServerPreferredNamespacedResources()
	return err != nil
}

// clearInvocations removes the invocations the action API made in a namespace. The server refuses an
// owner with too many unfinished ones, which is right, and a rerun on the same cluster would meet it.
func clearInvocations(t *testing.T, namespace string) {
	t.Helper()
	instances := s.dyn.Resource(kognitionResource("agentinstances")).Namespace(namespace)
	list, err := instances.List(testContext(t), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range list.Items {
		if strings.HasPrefix(item.GetName(), "inv-") {
			if err := instances.Delete(testContext(t), item.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
		}
	}
}

// namespaceGone reports whether the namespace no longer exists.
func namespaceGone(name string) bool {
	_, err := s.kube.CoreV1().Namespaces().Get(context.Background(), name, metav1.GetOptions{})
	return apierrors.IsNotFound(err)
}

// firstSeen polls the conditions together and reports, for each, how long after start it first held.
// Measuring every milestone from one start keeps a slow earlier wait from hiding in a later number.
func firstSeen(t *testing.T, start time.Time, within time.Duration, conditions map[string]func() bool) map[string]time.Duration {
	t.Helper()
	seen := map[string]time.Duration{}
	for len(seen) < len(conditions) {
		if time.Since(start) > within {
			var missing []string
			for name := range conditions {
				if _, done := seen[name]; !done {
					missing = append(missing, name)
				}
			}
			t.Fatalf("%s did not happen within %s of the start", strings.Join(missing, " and "), within)
		}
		for name, held := range conditions {
			if _, done := seen[name]; !done && held() {
				seen[name] = time.Since(start).Round(time.Millisecond)
			}
		}
		time.Sleep(time.Second)
	}
	return seen
}

// namespaceDiscoveryFailure reports whether the namespace controller has said it cannot finish because
// API discovery fails.
func namespaceDiscoveryFailure(name string) bool {
	namespace, err := s.kube.CoreV1().Namespaces().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return false
	}
	for _, condition := range namespace.Status.Conditions {
		if condition.Type == corev1.NamespaceDeletionDiscoveryFailure && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// With the server stopped, actions fail closed, the CRD path is unaffected, and API discovery and
// namespace deletion degrade for the whole cluster. This measures that and the two ways back.
func TestActionAPIOutageFailsClosedAndRecovers(t *testing.T) {
	withActionAPI(t)
	waitForAvailable(t, 3*time.Minute)
	deployment, err := actionServerDeployment(testContext(t))
	if err != nil {
		t.Fatal(err)
	}
	replicas := *deployment.Spec.Replicas
	clearInvocations(t, nsA)
	person := customRole(t, certificate, "e2e-outage-chat", chatRules())
	if got := person.call(t, http.MethodPost, actionPath(nsA, "agentinvocations", ""), invocationBody("approved", promptMarker, "outage-before-0001")); got.code != http.StatusCreated {
		t.Fatalf("an invocation before the outage: %s", got)
	}

	// A namespace that is being deleted while the server is down.
	doomed := fmt.Sprintf("e2e-outage-%d", time.Now().Unix())
	if _, err := s.kube.CoreV1().Namespaces().Create(testContext(t), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: doomed}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.kube.CoreV1().Namespaces().Delete(context.Background(), doomed, metav1.DeleteOptions{}) })

	scaleActionServer(t, 0)
	stoppedAt := time.Now()
	t.Cleanup(func() { scaleActionServer(t, replicas) })
	down := firstSeen(t, stoppedAt, 3*time.Minute, map[string]func() bool{
		"the APIService to report unavailable": func() bool {
			ok, err := apiServiceAvailable(context.Background())
			return err == nil && !ok
		},
		"aggregated discovery to report the group failing": discoveryReportsFailure,
	})
	unavailableAfter := down["the APIService to report unavailable"]
	discoveryFailedAfter := down["aggregated discovery to report the group failing"]
	if err := s.kube.CoreV1().Namespaces().Delete(testContext(t), doomed, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	deletedAt := time.Now()

	// Closed: an action is refused and nothing falls back. The CRD path is unaffected.
	closed := person.call(t, http.MethodPost, actionPath(nsA, "agentinvocations", ""), invocationBody("approved", promptMarker, "outage-during-0001"))
	if closed.code != http.StatusServiceUnavailable {
		t.Errorf("an invocation with the server stopped: %s, want 503", closed)
	}
	if got := adminCall(t, http.MethodGet, groupVersionPath, nil); got.code != http.StatusServiceUnavailable {
		t.Errorf("discovery of the group with the server stopped: %s, want 503", got)
	}
	if _, err := s.dyn.Resource(kognitionResource("agents")).Namespace(nsA).List(testContext(t), metav1.ListOptions{}); err != nil {
		t.Errorf("the CRD path failed with the server stopped: %v", err)
	}
	// Root discovery still lists the group, which is how a client tells "unavailable" from "absent".
	root := adminCall(t, http.MethodGet, "/apis", nil)
	if !strings.Contains(string(root.body), accesscatalog.ActionAPIGroup) {
		t.Errorf("root discovery does not list the group while it is unavailable, so a client would take an outage for an absent group")
	}
	// The cluster-wide effect: aggregated discovery reports the group failing, and the namespace stays.
	_, discoveryErr := s.kube.Discovery().ServerPreferredResources()
	discoveryDegraded := discoveryErr != nil
	namespaceStuck := false
	waitUntil(t, 3*time.Minute, "the namespace controller to report the discovery failure", func() bool {
		return namespaceDiscoveryFailure(doomed)
	})
	namespaceStuck = !namespaceGone(doomed)
	stuckAfterDelete := time.Since(deletedAt).Round(time.Millisecond)
	if !namespaceStuck {
		t.Errorf("the namespace finished deleting while the group was unavailable; the ADR says it stays Terminating")
	}

	// Recovery 1: the server comes back and everything is restored. The milestones are polled together
	// and measured from the scale-up, including a real invocation: the token makes retrying safe, and
	// Available means the aggregator found a ready endpoint, not that every path to it works yet.
	scaleActionServer(t, replicas)
	scaledUpAt := time.Now()
	var lastInvocation reply
	recovered := firstSeen(t, scaledUpAt, 5*time.Minute, map[string]func() bool{
		"the APIService to become Available again": func() bool {
			ok, err := apiServiceAvailable(context.Background())
			return err == nil && ok
		},
		"aggregated discovery to work again": func() bool { return !discoveryReportsFailure() },
		"the namespace to finish deleting":   func() bool { return namespaceGone(doomed) },
		"an invocation to succeed": func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			got, err := call(ctx, person.kube, http.MethodPost, actionPath(nsA, "agentinvocations", ""), invocationBody("approved", promptMarker, "outage-after-0001"))
			lastInvocation = got
			return err == nil && (got.code == http.StatusCreated || got.code == http.StatusOK)
		},
	})
	if lastInvocation.code != http.StatusCreated && lastInvocation.code != http.StatusOK {
		t.Errorf("an invocation after recovery: %s", lastInvocation)
	}
	restoredAfter := recovered["the APIService to become Available again"]
	discoveryBackAfter := recovered["aggregated discovery to work again"]
	namespaceFinishedAfter := recovered["the namespace to finish deleting"]
	firstInvocationAfter := recovered["an invocation to succeed"]

	// Recovery 2, the documented emergency one: delete the APIService and a terminating namespace
	// finishes while the server stays down. Then put the APIService back as it was.
	apiService, err := s.dyn.Resource(apiServiceResource).Get(testContext(t), apiServiceName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	second := fmt.Sprintf("e2e-outage-b-%d", time.Now().Unix())
	if _, err := s.kube.CoreV1().Namespaces().Create(testContext(t), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: second}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.kube.CoreV1().Namespaces().Delete(context.Background(), second, metav1.DeleteOptions{}) })
	scaleActionServer(t, 0)
	waitUntil(t, 3*time.Minute, "the APIService to report unavailable", func() bool {
		ok, err := apiServiceAvailable(context.Background())
		return err == nil && !ok
	})
	waitUntil(t, 3*time.Minute, "aggregated discovery to report the group failing", discoveryReportsFailure)
	if err := s.kube.CoreV1().Namespaces().Delete(testContext(t), second, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Minute, "the namespace controller to report the discovery failure", func() bool { return namespaceDiscoveryFailure(second) })
	if err := s.dyn.Resource(apiServiceResource).Delete(testContext(t), apiServiceName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	emergencyFinishedAfter := waitUntil(t, 5*time.Minute, "the namespace to finish deleting after the APIService was deleted", func() bool { return namespaceGone(second) })
	restored := apiService.DeepCopy()
	for _, key := range []string{"resourceVersion", "uid", "creationTimestamp", "generation", "managedFields"} {
		unstructured.RemoveNestedField(restored.Object, "metadata", key)
	}
	unstructured.RemoveNestedField(restored.Object, "status")
	if _, err := s.dyn.Resource(apiServiceResource).Create(testContext(t), restored, metav1.CreateOptions{}); err != nil {
		t.Fatalf("putting the APIService back: %v", err)
	}
	scaleActionServer(t, replicas)
	waitUntil(t, 5*time.Minute, "the APIService to become Available after it was recreated", func() bool {
		ok, err := apiServiceAvailable(context.Background())
		return err == nil && ok
	})

	// Every figure is in seconds. "FromStop" ones are measured from the moment the server was scaled to
	// zero, "FromScaleUp" ones from the moment it was scaled back up, "FromDelete" ones from the namespace's
	// or the APIService's deletion, so none of them leaves out an earlier wait.
	record(t, "outage", map[string]any{
		"actionWhileDown":                                  closed.code,
		"aggregatedDiscoveryReportedAFailure":              discoveryDegraded,
		"namespaceStayedTerminatingWhileDown":              namespaceStuck,
		"apiServiceUnavailableSecondsFromStop":             unavailableAfter.Seconds(),
		"aggregatedDiscoveryFailingSecondsFromStop":        discoveryFailedAfter.Seconds(),
		"namespaceStuckConditionSecondsFromDelete":         stuckAfterDelete.Seconds(),
		"apiServiceAvailableSecondsFromScaleUp":            restoredAfter.Seconds(),
		"aggregatedDiscoveryWorkingSecondsFromScaleUp":     discoveryBackAfter.Seconds(),
		"namespaceFinishedSecondsFromScaleUp":              namespaceFinishedAfter.Seconds(),
		"firstInvocationSucceededSecondsFromScaleUp":       firstInvocationAfter.Seconds(),
		"namespaceFinishedAfterAPIServiceDeleteFromDelete": emergencyFinishedAfter.Seconds(),
		"replicas": replicas,
	})
	t.Logf("with the server stopped: the APIService was unavailable %s after the stop and an action answered %d (discovery degraded=%v, the namespace stayed Terminating=%v); after the scale-up the APIService was Available at %s, the namespace finished at %s and an invocation succeeded at %s; deleting the APIService finished the other namespace in %s",
		unavailableAfter, closed.code, discoveryDegraded, namespaceStuck, restoredAfter, namespaceFinishedAfter, firstInvocationAfter, emergencyFinishedAfter)
}
