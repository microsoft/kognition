// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"context"
	"errors"

	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
)

// Instances is what the invoke action needs of the cluster: the server creates an AgentInstance as its
// own account, reads one back for its owner, and lists a person's instances to count what is in
// flight. It never updates or deletes, and the account it holds is granted no more.
type Instances interface {
	Create(ctx context.Context, instance *k8s.AgentInstance) error
	Get(ctx context.Context, namespace, name string) (*k8s.AgentInstance, error)
	// ListOwned returns one page of the instances in a namespace that carry the owner label with this
	// hash, and the token for the next page ("" when there is none). The label only selects: whoever
	// can create an instance can set it, so a caller of this compares the owner annotation too.
	ListOwned(ctx context.Context, namespace, ownerHash, continueToken string, limit int64) ([]k8s.AgentInstance, string, error)
}

// NewClusterInstances serves Instances from a Kubernetes client.
func NewClusterInstances(c client.Client) Instances { return clusterInstances{c} }

type clusterInstances struct{ client client.Client }

func (c clusterInstances) Create(ctx context.Context, instance *k8s.AgentInstance) error {
	return c.client.Create(ctx, instance)
}

func (c clusterInstances) Get(ctx context.Context, namespace, name string) (*k8s.AgentInstance, error) {
	var instance k8s.AgentInstance
	if err := c.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &instance); err != nil {
		return nil, err
	}
	return &instance, nil
}

func (c clusterInstances) ListOwned(ctx context.Context, namespace, ownerHash, continueToken string, limit int64) ([]k8s.AgentInstance, string, error) {
	var list k8s.AgentInstanceList
	if err := c.client.List(ctx, &list, client.InNamespace(namespace), client.MatchingLabels{actionrules.OwnerLabel: ownerHash},
		client.Limit(limit), client.Continue(continueToken)); err != nil {
		return nil, "", err
	}
	return list.Items, list.Continue, nil
}

// reviewer answers the rules' questions with the server's authorizer, as the person the aggregator
// forwarded. For the invoke right it is the uncached authorizer, so a revoked right stops working at
// once, as it does on the CRD path (ADR-0035, decision 3).
type reviewer struct {
	authorizer authorizer.Authorizer
	logger     *zap.Logger
}

// NewAuthorizerReviewer adapts an authorizer to the question the shared rules ask. A review that cannot
// be answered is an error, never an allow; what failed is logged and never shown to the caller.
func NewAuthorizerReviewer(a authorizer.Authorizer, logger *zap.Logger) actionrules.Reviewer {
	if logger == nil {
		logger = zap.NewNop()
	}
	return reviewer{authorizer: a, logger: logger}
}

func (r reviewer) Allowed(ctx context.Context, caller actionrules.Caller, access actionrules.Access) (bool, error) {
	if r.authorizer == nil {
		return false, errors.New("no authorizer is configured")
	}
	decision, _, err := r.authorizer.Authorize(ctx, authorizer.AttributesRecord{
		User:            &user.DefaultInfo{Name: caller.Username, UID: caller.UID, Groups: caller.Groups, Extra: caller.Extra},
		Verb:            access.Verb,
		Namespace:       access.Namespace,
		APIGroup:        access.Group,
		Resource:        access.Resource,
		Subresource:     access.Subresource,
		Name:            access.Name,
		ResourceRequest: true,
	})
	if err != nil {
		r.logger.Warn("authorization failed", zap.String("verb", access.Verb), zap.String("resource", access.Resource), zap.Error(err))
		return false, err
	}
	return decision == authorizer.DecisionAllow, nil
}

// metaTime returns a pointer to a metav1.Time, or nil for the zero time.
func metaTime(t metav1.Time) *metav1.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
