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
	intadmission "github.com/kognition-ai/kognition/internal/admission"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
	"github.com/kognition-ai/kognition/internal/store"
)

// approvalFactsLookup finds what a decision needs to know about the invocation an approval was
// raised for (ADR-0035):
//   - who owns it. That is the person the aggregated action API recorded on the exact AgentInstance
//     the approval references, or else the person admission recorded as its creator
//     (kognition.dev/submitted-by), so an instance someone created directly has an owner too. The
//     reference is to one incarnation. An instance that has the same name but another UID, one that
//     is gone, one created before the creator was recorded, and one the action server created
//     without naming an owner have none that can be named: the facts say the owner is unknown, and an
//     approval whose class requires an independent approver is refused for that reason. An instance
//     the controller itself created for anything but an AgentJob (an Agent's replicas, a job that
//     predates the creator record) has no person to separate, and is
//     neither owned nor unknown. An approval that names no instance (a workflow's) is neither;
//   - whether the approval's autonomy class requires an independent approver. It is read live, from
//     the class incarnation the approval pinned, and only when the decision asks: for an agent
//     invocation, and only once the approver is its owner or its owner is unknown, because the flag
//     cannot matter otherwise. A class that is gone or is another incarnation fails that read, which
//     refuses the approval; it never blocks a rejection, or an approval by someone else where the
//     owner is known.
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
	// platformCreators are the accounts that create instances for the platform itself (the
	// controller), not for a person.
	platformCreators map[string]struct{}
	// actionServer is the aggregated action server's account, which always names an owner.
	actionServer string
}

// NewApprovalFactsLookup builds the lookup. It needs `get` on runtimeapprovals, agentinstances and
// autonomyclasses, which the resource webhook's Role and ClusterRole already hold. The platform
// creators are the accounts whose instances belong to no person; the action server's account is the
// one that records an owner for the person it acts for.
func NewApprovalFactsLookup(reader client.Reader, platformCreators []string, actionServer string) actionrules.ApprovalFactsLookup {
	creators := make(map[string]struct{}, len(platformCreators))
	for _, creator := range platformCreators {
		if creator != "" {
			creators[creator] = struct{}{}
		}
	}
	return approvalFactsLookup{reader: reader, platformCreators: creators, actionServer: actionServer}
}

func (l approvalFactsLookup) isActionServer(creator string) bool {
	return l.actionServer != "" && creator == l.actionServer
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
	owner, unknown, err := l.owner(ctx, namespace, approval.Spec.AgentInstanceRef)
	if err != nil {
		return actionrules.ApprovalFacts{}, err
	}
	if owner.Username == "" && !unknown {
		return facts, nil
	}
	class := approval.Spec.AutonomyClassRef
	facts.Owner, facts.OwnerUnknown = owner, unknown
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

// owner says who owns the invocation, or that nobody can be named. The action server's owner
// annotation comes first. Without it the platform-recorded creator is the owner, unless that is the
// controller (an instance it started for anything but an AgentJob has no person) or the action
// server itself, which always names an owner: an instance it created without one cannot be
// attributed. A reference that names no instance is not an invocation of an agent.
func (l approvalFactsLookup) owner(ctx context.Context, namespace string, reference k8s.RuntimeApprovalReference) (actionrules.Owner, bool, error) {
	if reference.Name == "" {
		return actionrules.Owner{}, false, nil
	}
	instanceNamespace := reference.Namespace
	if instanceNamespace == "" {
		instanceNamespace = namespace
	}
	var instance k8s.AgentInstance
	if err := l.reader.Get(ctx, client.ObjectKey{Namespace: instanceNamespace, Name: reference.Name}, &instance); err != nil {
		if apierrors.IsNotFound(err) {
			return actionrules.Owner{}, true, nil
		}
		return actionrules.Owner{}, false, err
	}
	if reference.UID != "" && string(instance.UID) != reference.UID {
		return actionrules.Owner{}, true, nil
	}
	if username := instance.Annotations[actionrules.OwnerAnnotation]; username != "" {
		return actionrules.Owner{Username: username, UID: instance.Annotations[actionrules.OwnerUIDAnnotation]}, false, nil
	}
	creator := instance.Annotations[intadmission.SubmittedByAnnotation]
	if _, platform := l.platformCreators[creator]; platform {
		return actionrules.Owner{}, false, nil
	}
	if creator == "" || l.isActionServer(creator) {
		return actionrules.Owner{}, true, nil
	}
	return actionrules.Owner{Username: creator}, false, nil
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
