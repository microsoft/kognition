// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
)

// AgentInstanceAuthorizer authorizes the person who starts a conversation with an
// Agent (T-0468, OD-1). Chat creates an AgentInstance, and the controller then runs
// the Agent on that person's behalf, so the person must hold `invoke` on the Agent,
// the same right AgentJob submission needs. Without this check the create right on
// agentinstances would let a holder run any Agent in the namespace.
//
// The check runs on creation and when an update changes anything in the spec: the
// Agent, a pinned revision or the session context that carries the prompt. It also
// refuses the routing annotation from anyone but the controller. It fails closed on
// an anonymous user, a missing reviewer, a review error and an unnamed Agent. The
// controller's own service account, which creates instances for replicas and jobs
// after their own checks, is the only exemption, and only when configured.
type AgentInstanceAuthorizer struct {
	reviewer     AccessReviewer
	exempt       map[string]struct{}
	actionServer string
}

// NewAgentInstanceAuthorizer creates the hook.
func NewAgentInstanceAuthorizer(reviewer AccessReviewer, exemptUsernames ...string) *AgentInstanceAuthorizer {
	exempt := make(map[string]struct{}, len(exemptUsernames))
	for _, username := range exemptUsernames {
		if username = strings.TrimSpace(username); username != "" {
			exempt[username] = struct{}{}
		}
	}
	return &AgentInstanceAuthorizer{reviewer: reviewer, exempt: exempt}
}

func (a *AgentInstanceAuthorizer) Name() string { return "agentinstance-authorizer" }

func (a *AgentInstanceAuthorizer) Handles(kind string, op Operation) bool {
	return kind == "AgentInstance" && (op == OperationCreate || op == OperationUpdate)
}

func (a *AgentInstanceAuthorizer) Validate(ctx context.Context, req *Request) *Response {
	var instance v1alpha1.AgentInstance
	if err := json.Unmarshal(req.Object, &instance); err != nil {
		return solutionDenied("invalid agent instance JSON: %v", err)
	}
	var previous *v1alpha1.AgentInstance
	if req.Operation == OperationUpdate && len(req.OldObject) > 0 {
		previous = &v1alpha1.AgentInstance{}
		if err := json.Unmarshal(req.OldObject, previous); err != nil {
			return solutionDenied("invalid previous agent instance JSON: %v", err)
		}
	}
	// The action server's account is judged by its own rule before the exemption, so listing it
	// among the exempt usernames by mistake does not skip the rule.
	if a.actionServer != "" && req.UserInfo.Username == a.actionServer {
		return validateActionServer(req.Operation, req.UserInfo.Username, &instance)
	}
	if _, exempt := a.exempt[req.UserInfo.Username]; exempt {
		return &Response{Allowed: true}
	}
	var before map[string]string
	if previous != nil {
		before = previous.ObjectMeta.Annotations
	}
	if routingAnnotationChanged(before, instance.ObjectMeta.Annotations) {
		return solutionDenied("the %s annotation routes execution and is set only by the controller", AgentServiceExecutionAnnotation)
	}
	if field, changed := reservedFieldsChanged(previous, &instance); changed {
		return solutionDenied("%s is set only by the action server", field)
	}
	// Every field of the spec decides what runs: the Agent, the pinned revision and
	// the session context that carries the prompt. Only an update that changes none
	// of them, such as a label or a status write, skips the review.
	if previous != nil && reflect.DeepEqual(previous.Spec, instance.Spec) {
		return &Response{Allowed: true}
	}
	// The rule itself lives in actionrules, where the aggregated action server applies it too.
	var reviewer actionrules.Reviewer
	if a.reviewer != nil {
		reviewer = admissionReviewer{a.reviewer}
	}
	caller := actionrules.Caller{Username: req.UserInfo.Username, UID: req.UserInfo.UID, Groups: req.UserInfo.Groups, Extra: req.UserInfo.Extra}
	if refusal := actionrules.CheckInvoke(ctx, reviewer, caller, req.Namespace, instance.Spec.AgentRef.Name); refusal != nil {
		return solutionDenied("%s", refusal.Message)
	}
	return &Response{Allowed: true}
}

// admissionReviewer lets the admission package's reviewer answer the shared rules' questions.
type admissionReviewer struct{ reviewer AccessReviewer }

func (r admissionReviewer) Allowed(ctx context.Context, caller actionrules.Caller, access actionrules.Access) (bool, error) {
	return r.reviewer.Allowed(ctx, UserInfo{Username: caller.Username, UID: caller.UID, Groups: caller.Groups, Extra: caller.Extra},
		AccessAttributes{Namespace: access.Namespace, Group: access.Group, Resource: access.Resource, Verb: access.Verb, Name: access.Name})
}
