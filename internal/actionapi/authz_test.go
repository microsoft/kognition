// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/client-go/rest"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

// sarServer is a kube-apiserver that answers SubjectAccessReviews and records what it was asked.
// The authorizer under test talks to it through the real client and the real library code, so the
// cache, the retries and the attributes on the wire are the ones a cluster would see.
type sarServer struct {
	*httptest.Server
	mu     sync.Mutex
	specs  []authorizationv1.SubjectAccessReviewSpec
	decide func(authorizationv1.SubjectAccessReviewSpec) (allowed bool, failure int)
	hang   chan struct{} // when set, a review blocks until it is closed
	// evaluationError, when set, is returned in status.evaluationError with an HTTP 200, as the
	// kube-apiserver does when one of its authorizers failed while others had no opinion or allowed.
	evaluationError string
}

func newSARServer(t *testing.T, decide func(authorizationv1.SubjectAccessReviewSpec) (bool, int)) *sarServer {
	t.Helper()
	s := &sarServer{decide: decide}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/apis/authorization.k8s.io/v1/subjectaccessreviews" {
			http.NotFound(w, r)
			return
		}
		var review authorizationv1.SubjectAccessReview
		if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.specs = append(s.specs, review.Spec)
		hang := s.hang
		s.mu.Unlock()
		if hang != nil {
			select {
			case <-hang:
			case <-r.Context().Done():
				return
			}
		}
		allowed, failure := s.decide(review.Spec)
		if failure != 0 {
			http.Error(w, "the API server is unavailable", failure)
			return
		}
		review.Status = authorizationv1.SubjectAccessReviewStatus{Allowed: allowed, Reason: "test", EvaluationError: s.evaluationError}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(review)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *sarServer) reviews() []authorizationv1.SubjectAccessReviewSpec {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]authorizationv1.SubjectAccessReviewSpec(nil), s.specs...)
}

func (s *sarServer) restConfig() *rest.Config {
	return &rest.Config{Host: s.URL, Timeout: 3 * time.Second}
}

func allowAllReviews(authorizationv1.SubjectAccessReviewSpec) (bool, int) { return true, 0 }

func newTestAccessAuthorizer(t *testing.T, server *sarServer, mutate func(*AccessConfig)) *AccessAuthorizer {
	t.Helper()
	cfg := AccessConfig{
		RESTConfig: server.restConfig(), Timeout: 2 * time.Second,
		Backoff: &wait.Backoff{Duration: time.Millisecond, Factor: 1, Steps: 2},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	authz, err := NewAccessAuthorizer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return authz
}

func resourceAttributes(userName, verb, resource, name string) authorizer.Attributes {
	return authorizer.AttributesRecord{
		User: &user.DefaultInfo{Name: userName, UID: "uid-" + userName, Groups: []string{"team-a", "system:authenticated"}, Extra: map[string][]string{"scope": {"read"}}},
		Verb: verb, Namespace: "team-a", APIGroup: accesscatalog.ActionAPIGroup, APIVersion: Version, Resource: resource, Name: name, ResourceRequest: true,
	}
}

// The cluster is asked about the whole identity (name, UID, groups and extra), because RBAC and
// webhook authorizers may decide on any of them, and about the exact resource in the action group.
func TestAccessAuthorizerAsksTheClusterWithTheWholeIdentity(t *testing.T) {
	server := newSARServer(t, allowAllReviews)
	authz := newTestAccessAuthorizer(t, server, nil)

	decision, _, err := authz.Authorize(context.Background(), resourceAttributes("alice", "create", "agentinvocations", ""))
	if err != nil || decision != authorizer.DecisionAllow {
		t.Fatalf("decision = %v, err = %v", decision, err)
	}
	reviews := server.reviews()
	if len(reviews) != 1 {
		t.Fatalf("got %d reviews", len(reviews))
	}
	spec := reviews[0]
	if spec.User != "alice" || spec.UID != "uid-alice" {
		t.Errorf("user = %q / %q", spec.User, spec.UID)
	}
	if !contains(spec.Groups, "team-a") || !contains(spec.Groups, "system:authenticated") {
		t.Errorf("groups = %v", spec.Groups)
	}
	if got := spec.Extra["scope"]; len(got) != 1 || got[0] != "read" {
		t.Errorf("extra = %v", spec.Extra)
	}
	attrs := spec.ResourceAttributes
	if attrs == nil || attrs.Namespace != "team-a" || attrs.Verb != "create" || attrs.Group != accesscatalog.ActionAPIGroup ||
		attrs.Version != Version || attrs.Resource != "agentinvocations" || attrs.Name != "" || attrs.Subresource != "" {
		t.Errorf("resource attributes = %+v", attrs)
	}
	if spec.NonResourceAttributes != nil {
		t.Errorf("a resource request carried non-resource attributes: %+v", spec.NonResourceAttributes)
	}
}

func TestAccessAuthorizerAsksAboutNonResourceURLs(t *testing.T) {
	server := newSARServer(t, allowAllReviews)
	authz := newTestAccessAuthorizer(t, server, nil)
	attrs := authorizer.AttributesRecord{User: &user.DefaultInfo{Name: "system:kube-aggregator", Groups: []string{"system:masters"}}, Verb: "get", Path: groupVersionPath}
	if decision, _, err := authz.Authorize(context.Background(), attrs); err != nil || decision != authorizer.DecisionAllow {
		t.Fatalf("decision = %v, err = %v", decision, err)
	}
	spec := server.reviews()[0]
	if spec.NonResourceAttributes == nil || spec.NonResourceAttributes.Path != groupVersionPath || spec.NonResourceAttributes.Verb != "get" || spec.ResourceAttributes != nil {
		t.Errorf("spec = %+v", spec)
	}
}

// Only reads of an invocation are cached. The rights that start work or decide an approval are
// reviewed on every call, so a revoked right stops working at once and the two paths give the same
// answer for the actions that matter.
func TestAccessAuthorizerCachesOnlyReadsOfAnInvocation(t *testing.T) {
	server := newSARServer(t, allowAllReviews)
	authz := newTestAccessAuthorizer(t, server, func(c *AccessConfig) { c.ReadAllowTTL, c.ReadDenyTTL = time.Minute, time.Minute })
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		authz.Authorize(ctx, resourceAttributes("alice", "get", "agentinvocations", "run-1"))
	}
	if got := len(server.reviews()); got != 1 {
		t.Fatalf("three reads of the same invocation made %d reviews, want 1 (cached)", got)
	}
	authz.Authorize(ctx, resourceAttributes("bob", "get", "agentinvocations", "run-1"))
	authz.Authorize(ctx, resourceAttributes("alice", "get", "agentinvocations", "run-2"))
	if got := len(server.reviews()); got != 3 {
		t.Fatalf("a different caller or invocation must be reviewed on its own: %d reviews, want 3", got)
	}

	before := len(server.reviews())
	for _, attrs := range []authorizer.Attributes{
		resourceAttributes("alice", "create", "agentinvocations", ""),
		resourceAttributes("alice", "create", "runtimeapprovaldecisions", ""),
		resourceAttributes("alice", "create", "runtimeapprovalreconciliations", ""),
	} {
		for i := 0; i < 2; i++ {
			authz.Authorize(ctx, attrs)
		}
	}
	if got := len(server.reviews()) - before; got != 6 {
		t.Fatalf("two calls of each of three commands made %d reviews, want 6 (never cached)", got)
	}
	// A non-resource request (discovery) is not a read of an invocation either.
	before = len(server.reviews())
	discovery := authorizer.AttributesRecord{User: &user.DefaultInfo{Name: "alice"}, Verb: "get", Path: "/apis"}
	authz.Authorize(ctx, discovery)
	authz.Authorize(ctx, discovery)
	if got := len(server.reviews()) - before; got != 2 {
		t.Fatalf("two discovery requests made %d reviews, want 2", got)
	}
}

// A revoked create stops at once, while a revoked read keeps its cached answer for the stated time.
// The time to live here is a minute, so no assertion depends on a short window staying open.
func TestAccessAuthorizerRevokedCreateStopsAtOnceButACachedReadDoesNot(t *testing.T) {
	var lock sync.Mutex
	revoked := false
	server := newSARServer(t, func(authorizationv1.SubjectAccessReviewSpec) (bool, int) {
		lock.Lock()
		defer lock.Unlock()
		return !revoked, 0
	})
	authz := newTestAccessAuthorizer(t, server, func(c *AccessConfig) { c.ReadAllowTTL, c.ReadDenyTTL = time.Minute, time.Minute })
	ctx := context.Background()
	read := resourceAttributes("alice", "get", "agentinvocations", "run-1")
	create := resourceAttributes("alice", "create", "agentinvocations", "")

	for _, attrs := range []authorizer.Attributes{read, create} {
		if decision, _, _ := authz.Authorize(ctx, attrs); decision != authorizer.DecisionAllow {
			t.Fatalf("%s must be allowed before the revocation", attrs.GetVerb())
		}
	}
	lock.Lock()
	revoked = true
	lock.Unlock()

	if decision, _, _ := authz.Authorize(ctx, create); decision == authorizer.DecisionAllow {
		t.Fatal("a revoked right to create kept working: creates must never be cached")
	}
	if decision, _, _ := authz.Authorize(ctx, read); decision != authorizer.DecisionAllow {
		t.Fatal("within the time to live, the cached read answer is used: that is the stated trade")
	}
}

// A cached read answer is dropped once its time to live has passed. The only timing assumption is
// that more than the time to live has elapsed, which sleeping longer cannot violate.
func TestAccessAuthorizerReadCacheExpires(t *testing.T) {
	var lock sync.Mutex
	revoked := false
	server := newSARServer(t, func(authorizationv1.SubjectAccessReviewSpec) (bool, int) {
		lock.Lock()
		defer lock.Unlock()
		return !revoked, 0
	})
	authz := newTestAccessAuthorizer(t, server, func(c *AccessConfig) { c.ReadAllowTTL, c.ReadDenyTTL = 100*time.Millisecond, 100*time.Millisecond })
	ctx := context.Background()
	read := resourceAttributes("alice", "get", "agentinvocations", "run-1")

	if decision, _, _ := authz.Authorize(ctx, read); decision != authorizer.DecisionAllow {
		t.Fatal("the read must be allowed")
	}
	lock.Lock()
	revoked = true
	lock.Unlock()
	time.Sleep(500 * time.Millisecond)
	if decision, _, _ := authz.Authorize(ctx, read); decision == authorizer.DecisionAllow {
		t.Fatal("a revoked read right must stop working once the time to live has passed")
	}
}

// If the cluster cannot answer, nothing is allowed, and the caller learns there was an error and
// not a refusal.
func TestAccessAuthorizerFailsClosed(t *testing.T) {
	t.Run("the API server fails", func(t *testing.T) {
		server := newSARServer(t, func(authorizationv1.SubjectAccessReviewSpec) (bool, int) { return true, http.StatusInternalServerError })
		authz := newTestAccessAuthorizer(t, server, nil)
		decision, _, err := authz.Authorize(context.Background(), resourceAttributes("alice", "create", "agentinvocations", ""))
		if err == nil || decision == authorizer.DecisionAllow {
			t.Fatalf("decision = %v, err = %v: a failed review must not allow", decision, err)
		}
	})
	t.Run("the API server stalls", func(t *testing.T) {
		server := newSARServer(t, allowAllReviews)
		server.hang = make(chan struct{})
		defer close(server.hang)
		authz := newTestAccessAuthorizer(t, server, func(c *AccessConfig) { c.Timeout = 100 * time.Millisecond })
		started := time.Now()
		decision, _, err := authz.Authorize(context.Background(), resourceAttributes("alice", "create", "agentinvocations", ""))
		if err == nil || decision == authorizer.DecisionAllow {
			t.Fatalf("decision = %v, err = %v: a stalled review must not allow", decision, err)
		}
		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Fatalf("the review took %s: it has no deadline", elapsed)
		}
	})
	t.Run("a denial is a denial, not an error", func(t *testing.T) {
		server := newSARServer(t, func(authorizationv1.SubjectAccessReviewSpec) (bool, int) { return false, 0 })
		authz := newTestAccessAuthorizer(t, server, nil)
		decision, _, err := authz.Authorize(context.Background(), resourceAttributes("mallory", "create", "agentinvocations", ""))
		if err != nil || decision == authorizer.DecisionAllow {
			t.Fatalf("decision = %v, err = %v", decision, err)
		}
	})
}

// A review that came back with an evaluation error was not a real answer: an authorizer failed.
// The delegating library drops that field, so without a guard an indeterminate review would be a
// denial that is cached, and an allow next to an error would be an allow. The webhook endpoint
// treats both as "could not be evaluated"; so does this.
func TestAccessAuthorizerRefusesAReviewThatHadAnEvaluationError(t *testing.T) {
	for name, allowed := range map[string]bool{"allowed with an error": true, "not allowed with an error": false} {
		for _, read := range []bool{false, true} {
			verb, kind := "create", "write"
			if read {
				verb, kind = "get", "cached read"
			}
			t.Run(name+" "+kind, func(t *testing.T) {
				server := newSARServer(t, func(authorizationv1.SubjectAccessReviewSpec) (bool, int) { return allowed, 0 })
				server.evaluationError = "an authorizer failed"
				authz := newTestAccessAuthorizer(t, server, nil)
				attrs := resourceAttributes("alice", verb, "agentinvocations", "")
				if read {
					attrs = resourceAttributes("alice", verb, "agentinvocations", "run-1")
				}
				for attempt := 1; attempt <= 2; attempt++ {
					decision, _, err := authz.Authorize(context.Background(), attrs)
					if err == nil || decision == authorizer.DecisionAllow {
						t.Fatalf("attempt %d: decision = %v, err = %v: an indeterminate review must be an error and never an allow", attempt, decision, err)
					}
				}
			})
		}
	}
}

func TestNewAccessAuthorizerRejectsBadConfig(t *testing.T) {
	server := newSARServer(t, allowAllReviews)
	for name, mutate := range map[string]func(*AccessConfig){
		"no config":        func(c *AccessConfig) { c.RESTConfig = nil },
		"a negative TTL":   func(c *AccessConfig) { c.ReadAllowTTL = -time.Second },
		"a negative deny":  func(c *AccessConfig) { c.ReadDenyTTL = -time.Second },
		"negative timeout": func(c *AccessConfig) { c.Timeout = -time.Second },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := AccessConfig{RESTConfig: server.restConfig()}
			mutate(&cfg)
			if _, err := NewAccessAuthorizer(cfg); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
	authz, err := NewAccessAuthorizer(AccessConfig{RESTConfig: server.restConfig()})
	if err != nil || authz == nil {
		t.Fatalf("the defaults must work: %v", err)
	}
}
