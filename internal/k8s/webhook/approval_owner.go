// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

// approvalOwnerLookup finds the owner of the invocation an approval was raised for: the owner the
// aggregated action API recorded on the exact AgentInstance the approval references (ADR-0035). The
// reference is to one incarnation, so an instance that has the same name but another UID, one that
// is gone, and an approval that names none have no owner here. A read that fails is an error,
// never a guess, because the answer is evidence.
//
// It reads the objects directly and never through the store's lookup, which can write (it recovers
// the initial status of an approval that has none) and would change the resource version the
// caller is about to decide against. An approval that cannot be found has no owner here; the
// decision itself still answers for it.
type approvalOwnerLookup struct {
	reader client.Reader
}

// NewApprovalOwnerLookup builds the lookup. It needs `get` on runtimeapprovals and agentinstances,
// which the resource webhook's Role already holds in the managed namespaces.
func NewApprovalOwnerLookup(reader client.Reader) actionrules.OwnerLookup {
	return approvalOwnerLookup{reader: reader}
}

func (l approvalOwnerLookup) ApprovalOwner(ctx context.Context, namespace, invocationID string) (actionrules.Owner, error) {
	var approval k8s.RuntimeApproval
	key := client.ObjectKey{Namespace: namespace, Name: runtimeapproval.CanonicalName(namespace, invocationID)}
	if err := l.reader.Get(ctx, key, &approval); err != nil {
		if apierrors.IsNotFound(err) {
			return actionrules.Owner{}, nil
		}
		return actionrules.Owner{}, err
	}
	if approval.Spec.Workspace != namespace || approval.Spec.InvocationID != invocationID {
		return actionrules.Owner{}, nil
	}
	reference := approval.Spec.AgentInstanceRef
	if reference.Name == "" {
		return actionrules.Owner{}, nil
	}
	instanceNamespace := reference.Namespace
	if instanceNamespace == "" {
		instanceNamespace = namespace
	}
	var instance k8s.AgentInstance
	if err := l.reader.Get(ctx, client.ObjectKey{Namespace: instanceNamespace, Name: reference.Name}, &instance); err != nil {
		if apierrors.IsNotFound(err) {
			return actionrules.Owner{}, nil
		}
		return actionrules.Owner{}, err
	}
	if reference.UID != "" && string(instance.UID) != reference.UID {
		return actionrules.Owner{}, nil
	}
	return actionrules.Owner{
		Username: instance.Annotations[actionrules.OwnerAnnotation],
		UID:      instance.Annotations[actionrules.OwnerUIDAnnotation],
	}, nil
}
