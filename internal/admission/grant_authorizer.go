// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

// GrantAuthorizer keeps a grant author from delegating more than they may
// delegate (T-0452, OD-2). Kubernetes closes the same hole for RBAC with the bind
// verb; Kognition grants have no equivalent without this hook, so any role that can
// create a grant could delegate any Tool, Model, Memory or cross-namespace share in
// its namespace.
//
// The hook asks the cluster whether the requesting user holds the grant verb on
// what the grant names. The verb scopes with resourceNames like use and invoke do.
// It fails closed on an anonymous user, a missing reviewer, a review error and any
// target it cannot name. Only creation and updates that delegate something new are
// reviewed, so revocation (delete) is never blocked. The controller's own service
// account is the only exemption, and only when configured.
type GrantAuthorizer struct {
	reviewer AccessReviewer
	exempt   map[string]struct{}
}

// NewGrantAuthorizer creates the hook.
func NewGrantAuthorizer(reviewer AccessReviewer, exemptUsernames ...string) *GrantAuthorizer {
	exempt := make(map[string]struct{}, len(exemptUsernames))
	for _, username := range exemptUsernames {
		if username = strings.TrimSpace(username); username != "" {
			exempt[username] = struct{}{}
		}
	}
	return &GrantAuthorizer{reviewer: reviewer, exempt: exempt}
}

func (a *GrantAuthorizer) Name() string { return "grant-authorizer" }

func (a *GrantAuthorizer) Handles(kind string, op Operation) bool {
	switch kind {
	case "ToolGrant", "ModelGrant", "MemoryGrant", "ExternalAgentGrant", "CrossNamespaceGrant", "AgentRole", "AgentRoleBinding":
		return op == OperationCreate || op == OperationUpdate
	}
	return false
}

func (a *GrantAuthorizer) Validate(ctx context.Context, req *Request) *Response {
	required, reason := grantRequirements(req.Kind, req.Namespace, req.Object)
	if reason != "" {
		return solutionDenied("%s", reason)
	}
	if req.Operation == OperationUpdate && len(req.OldObject) > 0 {
		previous, reason := grantRequirements(req.Kind, req.Namespace, req.OldObject)
		if reason != "" {
			return solutionDenied("previous %s: %s", req.Kind, reason)
		}
		required = without(required, previous)
	}
	if len(required) == 0 {
		return &Response{Allowed: true}
	}
	if _, exempt := a.exempt[req.UserInfo.Username]; exempt {
		return &Response{Allowed: true}
	}
	if req.UserInfo.Username == "" || req.UserInfo.Username == "system:anonymous" {
		return solutionDenied("granting access requires an authenticated user")
	}
	if a.reviewer == nil {
		return solutionDenied("grant authorization is unavailable")
	}
	for _, attributes := range required {
		allowed, err := a.reviewer.Allowed(ctx, req.UserInfo, attributes)
		if err != nil {
			return solutionDenied("grant authorization is unavailable")
		}
		if !allowed {
			return solutionDenied("%s may not grant %s%s%s, so it may not delegate it",
				req.UserInfo.Username, attributes.Resource, namedSuffix(attributes.Name), scopeSuffix(attributes))
		}
	}
	return &Response{Allowed: true}
}

func scopeSuffix(attributes AccessAttributes) string {
	if attributes.Namespace == "" {
		return " cluster-wide"
	}
	return ""
}

// without returns the entries of required that are not in previous, in order.
func without(required, previous []AccessAttributes) []AccessAttributes {
	have := make(map[AccessAttributes]bool, len(previous))
	for _, attributes := range previous {
		have[attributes] = true
	}
	var out []AccessAttributes
	for _, attributes := range required {
		if !have[attributes] {
			out = append(out, attributes)
		}
	}
	return out
}

// grantRequirements lists what a grant delegates, as the authorization questions
// the author must answer yes to. A non-empty reason means the grant cannot be
// understood and must be denied.
func grantRequirements(kind, namespace string, raw json.RawMessage) (required []AccessAttributes, reason string) {
	seen := map[AccessAttributes]bool{}
	add := func(attributes AccessAttributes) {
		if !seen[attributes] {
			seen[attributes] = true
			required = append(required, attributes)
		}
	}
	target := func(resource, name string) string {
		if strings.TrimSpace(name) == "" {
			return fmt.Sprintf("%s must name the %s it delegates", kind, strings.TrimSuffix(resource, "s"))
		}
		add(AccessAttributes{Namespace: namespace, Group: kognitionAPIGroup, Resource: resource, Verb: accesscatalog.VerbGrant, Name: name})
		return ""
	}

	switch kind {
	case "ToolGrant":
		var grant v1alpha1.ToolGrant
		if err := json.Unmarshal(raw, &grant); err != nil {
			return nil, fmt.Sprintf("invalid %s JSON: %v", kind, err)
		}
		reason = target("tools", grant.Spec.ToolRef.Name)
	case "ModelGrant":
		var grant v1alpha1.ModelGrant
		if err := json.Unmarshal(raw, &grant); err != nil {
			return nil, fmt.Sprintf("invalid %s JSON: %v", kind, err)
		}
		reason = target("models", grant.Spec.ModelRef.Name)
	case "MemoryGrant":
		var grant v1alpha1.MemoryGrant
		if err := json.Unmarshal(raw, &grant); err != nil {
			return nil, fmt.Sprintf("invalid %s JSON: %v", kind, err)
		}
		reason = target("memoryclaims", grant.Spec.MemoryClaimRef.Name)
	case "ExternalAgentGrant":
		var grant v1alpha1.ExternalAgentGrant
		if err := json.Unmarshal(raw, &grant); err != nil {
			return nil, fmt.Sprintf("invalid %s JSON: %v", kind, err)
		}
		reason = target("externalagents", grant.Spec.ExternalAgentRef.Name)
	case "AgentRoleBinding":
		var binding v1alpha1.AgentRoleBinding
		if err := json.Unmarshal(raw, &binding); err != nil {
			return nil, fmt.Sprintf("invalid %s JSON: %v", kind, err)
		}
		reason = target("agentroles", binding.Spec.RoleRef.Name)
	case "AgentRole":
		var role v1alpha1.AgentRole
		if err := json.Unmarshal(raw, &role); err != nil {
			return nil, fmt.Sprintf("invalid %s JSON: %v", kind, err)
		}
		if reason = target("agentroles", role.Name); reason != "" {
			return nil, reason
		}
		// The verbs in a rule are agent runtime verbs, not Kubernetes verbs, so the
		// author must hold grant on every kind the role reaches, not the verbs.
		for _, rule := range role.Rules {
			for _, name := range rule.Resources {
				resource := name
				if name != "*" {
					var ok bool
					if resource, ok = accesscatalog.ResolveResource(name); !ok {
						return nil, fmt.Sprintf("AgentRole rule resource %q is not a Kognition kind", name)
					}
				}
				add(AccessAttributes{Namespace: namespace, Group: kognitionAPIGroup, Resource: resource, Verb: accesscatalog.VerbGrant})
			}
		}
	case "CrossNamespaceGrant":
		var grant v1alpha1.CrossNamespaceGrant
		if err := json.Unmarshal(raw, &grant); err != nil {
			return nil, fmt.Sprintf("invalid %s JSON: %v", kind, err)
		}
		if grant.Spec.From != namespace {
			return nil, fmt.Sprintf("CrossNamespaceGrant spec.from %q must be its own namespace %q: the owner of the shared resource creates the grant", grant.Spec.From, namespace)
		}
		for _, shared := range grant.Spec.Resources {
			resolved, ok := accesscatalog.LookupKind(shared.Kind)
			if !ok || resolved.Scope != accesscatalog.ScopeNamespaced {
				return nil, fmt.Sprintf("CrossNamespaceGrant resource kind %q is not a namespaced Kognition kind", shared.Kind)
			}
			if strings.TrimSpace(shared.Name) == "" {
				return nil, fmt.Sprintf("CrossNamespaceGrant must name the %s it shares", resolved.Name)
			}
			attributes := AccessAttributes{Namespace: namespace, Group: kognitionAPIGroup, Resource: resolved.Resource, Verb: accesscatalog.VerbGrant, Name: shared.Name}
			if shared.Name == "*" {
				attributes.Namespace, attributes.Name = "", ""
			} else if grant.Spec.To == "*" {
				attributes.Namespace = ""
			}
			add(attributes)
		}
	}
	if reason != "" {
		return nil, reason
	}
	return required, ""
}
