// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"strings"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
)

// WithActionServer names the service account of the aggregated action server (ADR-0035
// decision 5). Admission does not run for an aggregated request, so the server creates the
// AgentInstance as itself, after it has authorized the person. That account is not exempt from the
// hook as the controller is: it gets a rule that constrains the whole object, and it is the only
// account that may set the owner and the conversation id the rest of the platform trusts. With no
// account named, nobody may set them.
func (a *AgentInstanceAuthorizer) WithActionServer(username string) *AgentInstanceAuthorizer {
	a.actionServer = strings.TrimSpace(username)
	return a
}

// validateActionServer is the whole rule for the action server's account. It never reviews
// `invoke`, because the server asked the cluster about the person; what it checks is that the
// server asked for nothing but an invocation that has an owner, since the person's authority, and
// not the server's, is what the instance runs on. The creator stamp admission writes on every
// instance (CreatedByAnnotation, which the mutating step has already set to the account itself) is
// the one annotation it may carry besides its own, and only with that value.
func validateActionServer(operation Operation, username string, instance *v1alpha1.AgentInstance) *Response {
	if operation != OperationCreate {
		return solutionDenied("the action server creates instances and never changes them")
	}
	if len(instance.ObjectMeta.OwnerReferences) != 0 {
		// The controller counts the instances an Agent owns as its replicas and drains the stale ones.
		return solutionDenied("the action server's instances have no owner reference")
	}
	allowed := make(map[string]struct{}, len(actionrules.ServerAnnotations))
	for _, key := range actionrules.ServerAnnotations {
		allowed[key] = struct{}{}
	}
	for key, value := range instance.ObjectMeta.Annotations {
		if key == CreatedByAnnotation && value == username {
			continue
		}
		if _, ok := allowed[key]; !ok {
			return solutionDenied("the action server may set only the %s annotations, not %q", actionrules.AnnotationPrefix, key)
		}
	}
	owner := instance.ObjectMeta.Annotations[actionrules.OwnerAnnotation]
	if owner == "" || owner != strings.TrimSpace(owner) || owner == "system:anonymous" || owner == "system:unauthenticated" ||
		!actionrules.PrintableText(owner) || !actionrules.PrintableText(instance.ObjectMeta.Annotations[actionrules.OwnerUIDAnnotation]) {
		return solutionDenied("an invocation needs the %s annotation set to the username of an authenticated person", actionrules.OwnerAnnotation)
	}
	spec := instance.Spec
	if spec.AgentRef.Name == "" {
		return solutionDenied("an invocation names an Agent")
	}
	if spec.Revision != 0 || spec.AgentRevision != nil {
		return solutionDenied("an invocation pins no revision")
	}
	// The controller overwrites identity-related session keys only for an Agent that has an identity,
	// so any key but these two would let a caller inject them otherwise.
	for key, value := range spec.SessionContext {
		switch key {
		case "input":
		case "conversation_id":
			if value != "" && !actionrules.IsDerivedConversationID(value) {
				return solutionDenied("an invocation's conversation_id is empty or derived from its owner")
			}
		default:
			return solutionDenied("an invocation's sessionContext holds only input and conversation_id, not %q", key)
		}
	}
	return &Response{Allowed: true}
}

// reservedAnnotationChanged reports whether a request sets, changes or removes an annotation under
// the prefix only the action server may use.
func reservedAnnotationChanged(before, after map[string]string) (string, bool) {
	return annotationChanged(before, after, actionrules.IsReservedAnnotation)
}

// annotationChanged reports the first annotation matching reserved that differs between the two.
func annotationChanged(before, after map[string]string, reserved func(string) bool) (string, bool) {
	for key, value := range after {
		if reserved(key) {
			if old, ok := before[key]; !ok || old != value {
				return key, true
			}
		}
	}
	for key := range before {
		if _, ok := after[key]; !ok && reserved(key) {
			return key, true
		}
	}
	return "", false
}

// reservedFieldsChanged reports whether a request sets, changes or removes what only the action
// server may set on an instance: an annotation under its prefix, or a conversation id that looks
// derived.
func reservedFieldsChanged(previous *v1alpha1.AgentInstance, current *v1alpha1.AgentInstance) (string, bool) {
	var before map[string]string
	var beforeContext map[string]string
	if previous != nil {
		before, beforeContext = previous.ObjectMeta.Annotations, previous.Spec.SessionContext
	}
	if key, changed := reservedAnnotationChanged(before, current.ObjectMeta.Annotations); changed {
		return key, true
	}
	const conversation = "conversation_id"
	if id := current.Spec.SessionContext[conversation]; actionrules.IsDerivedConversationID(id) && beforeContext[conversation] != id {
		return conversation, true
	}
	return "", false
}
