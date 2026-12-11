// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"
	"fmt"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
	"github.com/kognition-ai/kognition/internal/store"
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
// A read that fails is an error, never a guess, because the answer is evidence or a policy. An
// approval that is not there is store.ErrNotFound: the decision and the reconciliation answer it as
// 404 before recording or writing anything. The facts also carry the approval's decision state and
// execution state, so that only a call that can still change it is recorded (see actionrules).
//
// It reads the objects directly and never through the store's lookup, which can write (it recovers
// the initial status of an approval that has none) and would change the version the caller is about
// to decide against.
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
			return actionrules.ApprovalFacts{}, store.ErrNotFound
		}
		return actionrules.ApprovalFacts{}, err
	}
	// The name is derived from the namespace and the invocation, so this is another approval's name
	// only by a collision; either way it is not the approval that was asked for.
	if approval.Spec.Workspace != namespace || approval.Spec.InvocationID != invocationID {
		return actionrules.ApprovalFacts{}, store.ErrNotFound
	}
	status := approval.Status
	facts := actionrules.ApprovalFacts{
		// The version a call must name to change this approval. One that is missing, does not parse or
		// is not positive is "not known" (0), so it can never turn every call into a conflict.
		ResourceVersion: parseResourceVersion(approval.ResourceVersion),
		// Only what answers a repeat of the decision (its state and who made it) and what decides
		// whether a reconciliation can change anything (the execution state). It is carried whether or
		// not anyone owns the invocation: the endpoints use it to record only a call that can change
		// the approval.
		Current: api.RuntimeApprovalStatus{DecisionState: status.DecisionState, DecidedByIssuer: status.DecidedByIssuer, DecidedBySubject: status.DecidedBySubject,
			ExecutionState: status.ExecutionState},
	}
	// Who initiated the workflow run the approval was raised for, as the store's own self-decision rule
	// reads it.
	if action := approval.Spec.ExecutorAction; action != nil {
		facts.Initiator = actionrules.Initiator{Issuer: action.Initiator.Issuer, Subject: action.Initiator.Subject}
	}
	owner, err := l.owner(ctx, namespace, approval.Spec.AgentInstanceRef)
	if err != nil {
		return actionrules.ApprovalFacts{}, err
	}
	if owner.Username == "" {
		return facts, nil
	}
	class := approval.Spec.AutonomyClassRef
	facts.Owner = owner
	facts.RequireIndependentApprover = func(ctx context.Context) (bool, error) {
		return l.requiresIndependentApprover(ctx, class)
	}
	return facts, nil
}

// parseResourceVersion reads an object's resource version the way the stores do: a positive integer,
// and anything else is not known (0).
func parseResourceVersion(value string) int64 {
	version, err := strconv.ParseInt(value, 10, 64)
	if err != nil || version <= 0 {
		return 0
	}
	return version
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
