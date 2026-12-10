// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

// approvalFactsLookup finds what a decision needs to know about the invocation an approval was
// raised for (ADR-0035):
//   - the owner the aggregated action API recorded on the exact AgentInstance the approval
//     references. The reference is to one incarnation, so an instance that has the same name but
//     another UID, one that is gone, and an approval that names none have no owner here;
//   - whether the approval's autonomy class requires an independent approver. It is read live, from
//     the class incarnation the approval pinned, and only when the decision asks: for an invocation
//     that has an owner, and only once that owner is the one approving, because the flag cannot
//     matter otherwise. A class that is gone or is another incarnation fails that read, which
//     refuses the owner's approval; it never blocks a rejection or another person's approval.
//
// A read that fails is an error, never a guess, because the answer is evidence or a policy.
//
// It reads the objects directly and never through the store's lookup, which can write (it recovers
// the initial status of an approval that has none) and would change the version the caller is about
// to decide against. An approval that cannot be found has no facts here; the decision itself still
// answers for it.
type approvalFactsLookup struct {
	reader client.Reader
}

// NewApprovalFactsLookup builds the lookup. It needs `get` on runtimeapprovals, agentinstances and
// autonomyclasses, which the resource webhook's Role and ClusterRole already hold.
func NewApprovalFactsLookup(reader client.Reader) actionrules.ApprovalFactsLookup {
	return approvalFactsLookup{reader: reader}
}

func (l approvalFactsLookup) ApprovalFacts(ctx context.Context, namespace, invocationID string) (actionrules.ApprovalFacts, error) {
	var approval k8s.RuntimeApproval
	key := client.ObjectKey{Namespace: namespace, Name: runtimeapproval.CanonicalName(namespace, invocationID)}
	if err := l.reader.Get(ctx, key, &approval); err != nil {
		if apierrors.IsNotFound(err) {
			return actionrules.ApprovalFacts{}, nil
		}
		return actionrules.ApprovalFacts{}, err
	}
	if approval.Spec.Workspace != namespace || approval.Spec.InvocationID != invocationID {
		return actionrules.ApprovalFacts{}, nil
	}
	owner, err := l.owner(ctx, namespace, approval.Spec.AgentInstanceRef)
	if err != nil || owner.Username == "" {
		return actionrules.ApprovalFacts{}, err
	}
	class := approval.Spec.AutonomyClassRef
	status := approval.Status
	return actionrules.ApprovalFacts{
		Owner: owner,
		// Only what answers a repeat of the decision: its state and who made it.
		Current: api.RuntimeApprovalStatus{DecisionState: status.DecisionState, DecidedByIssuer: status.DecidedByIssuer, DecidedBySubject: status.DecidedBySubject},
		RequireIndependentApprover: func(ctx context.Context) (bool, error) {
			return l.requiresIndependentApprover(ctx, class)
		},
	}, nil
}

func (l approvalFactsLookup) owner(ctx context.Context, namespace string, reference k8s.RuntimeApprovalReference) (actionrules.Owner, error) {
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

func (l approvalFactsLookup) requiresIndependentApprover(ctx context.Context, reference k8s.RuntimeApprovalReference) (bool, error) {
	// The class the resolver falls back to when none is installed is not an object and sets no policy.
	if reference.Name == "" || reference.UID == runtimeapproval.SyntheticSupervisedUID {
		return false, nil
	}
	var class k8s.AutonomyClass
	if err := l.reader.Get(ctx, client.ObjectKey{Name: reference.Name}, &class); err != nil {
		if apierrors.IsNotFound(err) {
			return false, fmt.Errorf("the autonomy class %q the approval was raised under no longer exists", reference.Name)
		}
		return false, err
	}
	if reference.UID != "" && string(class.UID) != reference.UID {
		return false, fmt.Errorf("the autonomy class %q is no longer the incarnation the approval was raised under", reference.Name)
	}
	return class.Spec.ApprovalPolicy != nil && class.Spec.ApprovalPolicy.RequireIndependentApprover, nil
}
