// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/authorization/authorizerfactory"
	authorizationv1client "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

const (
	// DefaultReadCacheTTL is how long an answer about a read of an invocation is kept, for allow
	// and for deny. It is short so a revoked read right stops working quickly.
	DefaultReadCacheTTL = 10 * time.Second

	defaultAuthorizeTimeout = 5 * time.Second
)

// AccessConfig configures the AccessAuthorizer.
type AccessConfig struct {
	// RESTConfig is how to reach the kube-apiserver for SubjectAccessReviews. It is required, and it
	// is copied, not changed. A configuration and not a client, because the answers must be checked
	// on the wire: see rejectIndeterminateReviews.
	RESTConfig *rest.Config
	// ReadAllowTTL and ReadDenyTTL are how long an answer about reading an invocation is kept.
	// Zero means DefaultReadCacheTTL. Nothing else is ever cached.
	ReadAllowTTL, ReadDenyTTL time.Duration
	// Timeout bounds each review, so a stalled API server fails closed. Zero means five seconds.
	Timeout time.Duration
	// Backoff is the retry policy for a review that fails. Nil means a short default.
	Backoff *wait.Backoff
}

// AccessAuthorizer asks the kube-apiserver whether the caller the aggregator forwarded may do
// what they asked (ADR-0035 decision 3), through the library's delegating authorizer.
//
// Caching has a cost: a revoked right keeps working until the entry expires, while admission and
// the webhook endpoint review without a cache. So only reads of an invocation are cached, where
// polling would otherwise become a review per poll, for a short, stated time. The rights that
// start work or decide an approval are reviewed on every call, so the two paths give the same
// answer for the actions that matter. Discovery is reviewed on every call too.
type AccessAuthorizer struct {
	cached, uncached authorizer.Authorizer
	timeout          time.Duration
}

// NewAccessAuthorizer builds the authorizer.
func NewAccessAuthorizer(cfg AccessConfig) (*AccessAuthorizer, error) {
	if cfg.RESTConfig == nil {
		return nil, errors.New("an authorizer needs the configuration to reach the kube-apiserver")
	}
	if cfg.ReadAllowTTL < 0 || cfg.ReadDenyTTL < 0 || cfg.Timeout < 0 {
		return nil, fmt.Errorf("the cache time to live (%s, %s) and the timeout (%s) must not be negative", cfg.ReadAllowTTL, cfg.ReadDenyTTL, cfg.Timeout)
	}
	if cfg.ReadAllowTTL == 0 {
		cfg.ReadAllowTTL = DefaultReadCacheTTL
	}
	if cfg.ReadDenyTTL == 0 {
		cfg.ReadDenyTTL = DefaultReadCacheTTL
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = defaultAuthorizeTimeout
	}
	backoff := wait.Backoff{Duration: 50 * time.Millisecond, Factor: 2, Jitter: 0.1, Steps: 3}
	if cfg.Backoff != nil {
		backoff = *cfg.Backoff
	}

	// The library sends reviews through the REST client of this client, never through the typed
	// methods, and it drops status.evaluationError. So the check is on the transport.
	restConfig := rest.CopyConfig(cfg.RESTConfig)
	restConfig.ContentType, restConfig.AcceptContentTypes = runtime.ContentTypeJSON, runtime.ContentTypeJSON
	restConfig.Wrap(func(next http.RoundTripper) http.RoundTripper { return rejectIndeterminateReviews{next: next} })
	client, err := authorizationv1client.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("build the SubjectAccessReview client: %w", err)
	}
	build := func(allow, deny time.Duration) (authorizer.Authorizer, error) {
		return authorizerfactory.DelegatingAuthorizerConfig{
			SubjectAccessReviewClient: client, AllowCacheTTL: allow, DenyCacheTTL: deny, WebhookRetryBackoff: &backoff,
		}.New()
	}
	cached, err := build(cfg.ReadAllowTTL, cfg.ReadDenyTTL)
	if err != nil {
		return nil, fmt.Errorf("build the cached authorizer: %w", err)
	}
	// A zero TTL does not mean "do not cache": the library's cache keeps an entry whose expiry is the
	// instant it was added, so a second review in the same clock tick is answered from it. A negative
	// TTL is already expired when it is added, so every review reaches the cluster.
	uncached, err := build(-time.Second, -time.Second)
	if err != nil {
		return nil, fmt.Errorf("build the uncached authorizer: %w", err)
	}
	return &AccessAuthorizer{cached: cached, uncached: uncached, timeout: cfg.Timeout}, nil
}

// Authorize implements authorizer.Authorizer. Anything other than an allow is a refusal, and an
// error means the cluster could not answer; neither is ever an allow.
func (a *AccessAuthorizer) Authorize(ctx context.Context, attrs authorizer.Attributes) (authorizer.Decision, string, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	next := a.uncached
	if isReadOfAnInvocation(attrs) {
		next = a.cached
	}
	decision, reason, err := next.Authorize(ctx, attrs)
	if err != nil {
		return authorizer.DecisionNoOpinion, reason, err
	}
	return decision, reason, nil
}

// rejectIndeterminateReviews turns a review that carries status.evaluationError into an error. The
// kube-apiserver answers such a review with HTTP 200 when one of its authorizers failed, and the
// delegating library drops the field: an allow next to the error would be an allow, and the rest
// would be a denial that is cached. The webhook endpoint treats both as "could not be evaluated"
// (internal/k8s/webhook/subject_access_reviewer.go), so this gives the same answer, and an error
// is never cached. A review that cannot be read is an error too.
type rejectIndeterminateReviews struct {
	next http.RoundTripper
}

const (
	reviewsPath    = "/subjectaccessreviews"
	maxReviewBytes = 1 << 20
)

var errReviewNotEvaluated = errors.New("the SubjectAccessReview could not be evaluated")

func (t rejectIndeterminateReviews) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil || req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, reviewsPath) || resp.StatusCode/100 != 2 {
		return resp, err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReviewBytes+1))
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	var review struct {
		Status struct {
			EvaluationError string `json:"evaluationError"`
		} `json:"status"`
	}
	if len(body) > maxReviewBytes || json.Unmarshal(body, &review) != nil {
		return nil, errors.New("the SubjectAccessReview answer could not be read")
	}
	if review.Status.EvaluationError != "" {
		return nil, errReviewNotEvaluated
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

func isReadOfAnInvocation(attrs authorizer.Attributes) bool {
	return attrs.IsResourceRequest() && attrs.GetAPIGroup() == accesscatalog.ActionAPIGroup &&
		attrs.GetResource() == "agentinvocations" && attrs.GetSubresource() == "" && attrs.GetVerb() == "get"
}
