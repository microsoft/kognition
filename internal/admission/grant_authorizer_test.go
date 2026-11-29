// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kognition-ai/kognition/api/v1alpha1"
)

func grantObject(t *testing.T, kind, name string, spec any) json.RawMessage {
	t.Helper()
	meta := v1alpha1.ObjectMeta{Name: name, Namespace: "team-a"}
	tm := v1alpha1.TypeMeta{APIVersion: v1alpha1.APIVersion, Kind: kind}
	var object any
	switch s := spec.(type) {
	case v1alpha1.ToolGrantSpec:
		object = v1alpha1.ToolGrant{TypeMeta: tm, ObjectMeta: meta, Spec: s}
	case v1alpha1.ModelGrantSpec:
		object = v1alpha1.ModelGrant{TypeMeta: tm, ObjectMeta: meta, Spec: s}
	case v1alpha1.MemoryGrantSpec:
		object = v1alpha1.MemoryGrant{TypeMeta: tm, ObjectMeta: meta, Spec: s}
	case v1alpha1.ExternalAgentGrantSpec:
		object = v1alpha1.ExternalAgentGrant{TypeMeta: tm, ObjectMeta: meta, Spec: s}
	case v1alpha1.CrossNamespaceGrantSpec:
		object = v1alpha1.CrossNamespaceGrant{TypeMeta: tm, ObjectMeta: meta, Spec: s}
	case v1alpha1.AgentRoleBindingSpec:
		object = v1alpha1.AgentRoleBinding{TypeMeta: tm, ObjectMeta: meta, Spec: s}
	case []v1alpha1.PolicyRule:
		object = v1alpha1.AgentRole{TypeMeta: tm, ObjectMeta: meta, Rules: s}
	default:
		t.Fatalf("unsupported spec %T", spec)
	}
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func grantRequest(t *testing.T, kind string, op Operation, user string, object, old json.RawMessage) *Request {
	t.Helper()
	return &Request{Operation: op, Kind: kind, Namespace: "team-a", Name: "g", Object: object, OldObject: old,
		UserInfo: UserInfo{Username: user, UID: "u-1", Groups: []string{"grant-admins"}}}
}

func ref(name string) v1alpha1.LocalObjectReference { return v1alpha1.LocalObjectReference{Name: name} }

func clusterWide(resource, name string) AccessAttributes {
	return AccessAttributes{Group: "kognition.dev", Resource: resource, Verb: "grant", Name: name}
}

func grantAttrs(resource, name string) AccessAttributes { return attrs(resource, "grant", name) }

func allowOnly(required ...AccessAttributes) *recordingAccessReviewer {
	reviewer := &recordingAccessReviewer{allow: map[AccessAttributes]bool{}}
	for _, attributes := range required {
		reviewer.allow[attributes] = true
	}
	return reviewer
}

func TestGrantAuthorizerHandlesGrantKindsOnCreateAndUpdateOnly(t *testing.T) {
	hook := NewGrantAuthorizer(&recordingAccessReviewer{})
	for _, kind := range []string{"ToolGrant", "ModelGrant", "MemoryGrant", "ExternalAgentGrant", "CrossNamespaceGrant", "AgentRole", "AgentRoleBinding"} {
		for _, op := range []Operation{OperationCreate, OperationUpdate} {
			if !hook.Handles(kind, op) {
				t.Errorf("must handle %s %s", op, kind)
			}
		}
		if hook.Handles(kind, OperationDelete) {
			t.Errorf("must not handle delete of %s: revocation stays available", kind)
		}
	}
	if hook.Handles("Tool", OperationCreate) || hook.Handles("Agent", OperationCreate) {
		t.Fatal("must not handle non-grant kinds")
	}
}

func TestGrantAuthorizerRequiresTheGrantVerbOnTheTarget(t *testing.T) {
	tests := []struct {
		name     string
		kind     string
		spec     any
		required []AccessAttributes
	}{
		{"tool", "ToolGrant", v1alpha1.ToolGrantSpec{ToolRef: ref("search"), AgentRef: ref("a")}, []AccessAttributes{grantAttrs("tools", "search")}},
		{"model", "ModelGrant", v1alpha1.ModelGrantSpec{ModelRef: ref("gpt"), AgentRef: ref("a")}, []AccessAttributes{grantAttrs("models", "gpt")}},
		{"memory", "MemoryGrant", v1alpha1.MemoryGrantSpec{MemoryClaimRef: ref("notes"), AgentRef: ref("a"), AccessMode: "ReadOnly"}, []AccessAttributes{grantAttrs("memoryclaims", "notes")}},
		{"external agent", "ExternalAgentGrant", v1alpha1.ExternalAgentGrantSpec{ExternalAgentRef: ref("partner")}, []AccessAttributes{grantAttrs("externalagents", "partner")}},
		{"role binding", "AgentRoleBinding", v1alpha1.AgentRoleBindingSpec{RoleRef: ref("reader")}, []AccessAttributes{grantAttrs("agentroles", "reader")}},
		{"role", "AgentRole", []v1alpha1.PolicyRule{{Resources: []string{"Tool"}, Verbs: []string{"get", "invoke"}}, {Resources: []string{"Memory"}, Verbs: []string{"read"}}},
			[]AccessAttributes{grantAttrs("agentroles", "r"), grantAttrs("tools", ""), grantAttrs("memories", "")}},
		{"same-namespace share", "CrossNamespaceGrant", v1alpha1.CrossNamespaceGrantSpec{From: "team-a", To: "team-b", Resources: []v1alpha1.GrantResource{{Kind: "Tool", Name: "search"}, {Kind: "Model", Name: "gpt"}}},
			[]AccessAttributes{grantAttrs("tools", "search"), grantAttrs("models", "gpt")}},
		{"share to every namespace", "CrossNamespaceGrant", v1alpha1.CrossNamespaceGrantSpec{From: "team-a", To: "*", Resources: []v1alpha1.GrantResource{{Kind: "Tool", Name: "search"}}},
			[]AccessAttributes{clusterWide("tools", "search")}},
		{"share every object of a kind", "CrossNamespaceGrant", v1alpha1.CrossNamespaceGrantSpec{From: "team-a", To: "team-b", Resources: []v1alpha1.GrantResource{{Kind: "Tool", Name: "*"}}},
			[]AccessAttributes{clusterWide("tools", "")}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			object := grantObject(t, test.kind, "r", test.spec)

			reviewer := allowOnly(test.required...)
			if response := NewGrantAuthorizer(reviewer).Validate(context.Background(), grantRequest(t, test.kind, OperationCreate, "alice", object, nil)); !response.Allowed {
				t.Fatalf("denied with every permission: %s", response.Reason)
			}
			if len(reviewer.calls) != len(test.required) {
				t.Fatalf("reviews = %v, want exactly %v", reviewer.calls, test.required)
			}
			for index, want := range test.required {
				if reviewer.calls[index] != want {
					t.Errorf("review %d = %+v, want %+v", index, reviewer.calls[index], want)
				}
				if reviewer.users[index].Username != "alice" || reviewer.users[index].UID != "u-1" || len(reviewer.users[index].Groups) != 1 {
					t.Errorf("review %d did not carry the requester identity: %+v", index, reviewer.users[index])
				}
			}

			for skipped := range test.required {
				partial := allowOnly(append(append([]AccessAttributes{}, test.required[:skipped]...), test.required[skipped+1:]...)...)
				response := NewGrantAuthorizer(partial).Validate(context.Background(), grantRequest(t, test.kind, OperationCreate, "alice", object, nil))
				if response.Allowed {
					t.Errorf("allowed without %+v", test.required[skipped])
				}
			}
		})
	}
}

func TestGrantAuthorizerWildcardsNeedTheWildcard(t *testing.T) {
	object := grantObject(t, "AgentRole", "r", []v1alpha1.PolicyRule{{Resources: []string{"*"}, Verbs: []string{"*"}}})
	narrow := allowOnly(grantAttrs("agentroles", "r"), grantAttrs("tools", ""))
	if NewGrantAuthorizer(narrow).Validate(context.Background(), grantRequest(t, "AgentRole", OperationCreate, "alice", object, nil)).Allowed {
		t.Fatal("a wildcard rule must need the wildcard grant")
	}
	wild := allowOnly(grantAttrs("agentroles", "r"), grantAttrs("*", ""))
	if response := NewGrantAuthorizer(wild).Validate(context.Background(), grantRequest(t, "AgentRole", OperationCreate, "alice", object, nil)); !response.Allowed {
		t.Fatalf("denied with the wildcard grant: %s", response.Reason)
	}
}

func TestCrossNamespaceGrantMustLiveInTheNamespaceThatOwnsTheTarget(t *testing.T) {
	spec := v1alpha1.CrossNamespaceGrantSpec{From: "team-b", To: "team-a", Resources: []v1alpha1.GrantResource{{Kind: "Tool", Name: "search"}}}
	reviewer := allowOnly(grantAttrs("tools", "search"), clusterWide("tools", "search"), attrsIn("team-b", "tools", "search"))
	response := NewGrantAuthorizer(reviewer).Validate(context.Background(), grantRequest(t, "CrossNamespaceGrant", OperationCreate, "alice", grantObject(t, "CrossNamespaceGrant", "g", spec), nil))
	if response.Allowed || !strings.Contains(response.Reason, "from") {
		t.Fatalf("a grant created in another namespace than spec.from must be denied and say why, got allowed=%v reason=%q", response.Allowed, response.Reason)
	}
	if len(reviewer.calls) != 0 {
		t.Fatalf("an inert grant is rejected before any review: %v", reviewer.calls)
	}
}

func attrsIn(namespace, resource, name string) AccessAttributes {
	return AccessAttributes{Namespace: namespace, Group: "kognition.dev", Resource: resource, Verb: "grant", Name: name}
}

func TestGrantAuthorizerRejectsTargetsItCannotName(t *testing.T) {
	reviewer := allowOnly()
	hook := NewGrantAuthorizer(reviewer)
	cases := map[string]struct {
		kind string
		spec any
	}{
		"empty tool":        {"ToolGrant", v1alpha1.ToolGrantSpec{}},
		"empty model":       {"ModelGrant", v1alpha1.ModelGrantSpec{}},
		"empty role":        {"AgentRoleBinding", v1alpha1.AgentRoleBindingSpec{}},
		"unknown kind":      {"CrossNamespaceGrant", v1alpha1.CrossNamespaceGrantSpec{From: "team-a", To: "team-b", Resources: []v1alpha1.GrantResource{{Kind: "Nope", Name: "x"}}}},
		"wildcard kind":     {"CrossNamespaceGrant", v1alpha1.CrossNamespaceGrantSpec{From: "team-a", To: "team-b", Resources: []v1alpha1.GrantResource{{Kind: "*", Name: "x"}}}},
		"empty share name":  {"CrossNamespaceGrant", v1alpha1.CrossNamespaceGrantSpec{From: "team-a", To: "team-b", Resources: []v1alpha1.GrantResource{{Kind: "Tool"}}}},
		"unmappable role":   {"AgentRole", []v1alpha1.PolicyRule{{Resources: []string{"Gizmo"}, Verbs: []string{"get"}}}},
		"role empty kind":   {"AgentRole", []v1alpha1.PolicyRule{{Resources: []string{""}, Verbs: []string{"get"}}}},
		"role path-in-kind": {"AgentRole", []v1alpha1.PolicyRule{{Resources: []string{"Tool/x"}, Verbs: []string{"get"}}}},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			response := hook.Validate(context.Background(), grantRequest(t, test.kind, OperationCreate, "alice", grantObject(t, test.kind, "r", test.spec), nil))
			if response.Allowed {
				t.Fatal("a target that cannot be named must be denied")
			}
		})
	}
}

func TestGrantAuthorizerFailsClosed(t *testing.T) {
	object := grantObject(t, "ToolGrant", "g", v1alpha1.ToolGrantSpec{ToolRef: ref("search"), AgentRef: ref("a")})
	allowing := allowOnly(grantAttrs("tools", "search"))
	for name, response := range map[string]*Response{
		"reviewer error": NewGrantAuthorizer(&recordingAccessReviewer{err: errors.New("boom")}).Validate(context.Background(), grantRequest(t, "ToolGrant", OperationCreate, "alice", object, nil)),
		"nil reviewer":   NewGrantAuthorizer(nil).Validate(context.Background(), grantRequest(t, "ToolGrant", OperationCreate, "alice", object, nil)),
		"anonymous":      NewGrantAuthorizer(allowing).Validate(context.Background(), grantRequest(t, "ToolGrant", OperationCreate, "system:anonymous", object, nil)),
		"empty user":     NewGrantAuthorizer(allowing).Validate(context.Background(), grantRequest(t, "ToolGrant", OperationCreate, "", object, nil)),
		"bad json":       NewGrantAuthorizer(allowing).Validate(context.Background(), grantRequest(t, "ToolGrant", OperationCreate, "alice", json.RawMessage(`{`), nil)),
		"bad old json":   NewGrantAuthorizer(allowing).Validate(context.Background(), grantRequest(t, "ToolGrant", OperationUpdate, "alice", object, json.RawMessage(`{`))),
	} {
		if response.Allowed {
			t.Errorf("%s: must fail closed", name)
		}
	}
}

func TestGrantAuthorizerExemptsOnlyTheConfiguredControllerAccount(t *testing.T) {
	object := grantObject(t, "ToolGrant", "g", v1alpha1.ToolGrantSpec{ToolRef: ref("search"), AgentRef: ref("a")})
	const controller = "system:serviceaccount:kognition-system:kognition-controller"
	reviewer := allowOnly()
	if response := NewGrantAuthorizer(reviewer, controller).Validate(context.Background(), grantRequest(t, "ToolGrant", OperationCreate, controller, object, nil)); !response.Allowed || len(reviewer.calls) != 0 {
		t.Fatalf("the controller is exempt without a review: allowed=%v calls=%v", response.Allowed, reviewer.calls)
	}
	if NewGrantAuthorizer(reviewer).Validate(context.Background(), grantRequest(t, "ToolGrant", OperationCreate, controller, object, nil)).Allowed {
		t.Fatal("without configuration nobody is exempt")
	}
	if NewGrantAuthorizer(reviewer, controller).Validate(context.Background(), grantRequest(t, "ToolGrant", OperationCreate, "system:serviceaccount:team-a:builder", object, nil)).Allowed {
		t.Fatal("another service account must not inherit the exemption")
	}
}

func TestGrantUpdatesReviewOnlyWhatTheyNewlyDelegate(t *testing.T) {
	before := grantObject(t, "ToolGrant", "g", v1alpha1.ToolGrantSpec{ToolRef: ref("search"), AgentRef: ref("a"), Verbs: []v1alpha1.ToolGrantVerb{"invoke"}})
	sameTarget := grantObject(t, "ToolGrant", "g", v1alpha1.ToolGrantSpec{ToolRef: ref("search"), AgentRef: ref("b"), Verbs: []v1alpha1.ToolGrantVerb{"invoke"}})
	newTarget := grantObject(t, "ToolGrant", "g", v1alpha1.ToolGrantSpec{ToolRef: ref("payroll"), AgentRef: ref("a"), Verbs: []v1alpha1.ToolGrantVerb{"invoke"}})

	reviewer := allowOnly()
	if response := NewGrantAuthorizer(reviewer).Validate(context.Background(), grantRequest(t, "ToolGrant", OperationUpdate, "alice", sameTarget, before)); !response.Allowed || len(reviewer.calls) != 0 {
		t.Fatalf("an update that delegates nothing new is not reviewed: allowed=%v calls=%v", response.Allowed, reviewer.calls)
	}
	if NewGrantAuthorizer(allowOnly()).Validate(context.Background(), grantRequest(t, "ToolGrant", OperationUpdate, "alice", newTarget, before)).Allowed {
		t.Fatal("retargeting a grant to a tool the user may not grant must be denied")
	}
	if response := NewGrantAuthorizer(allowOnly(grantAttrs("tools", "payroll"))).Validate(context.Background(), grantRequest(t, "ToolGrant", OperationUpdate, "alice", newTarget, before)); !response.Allowed {
		t.Fatalf("retargeting to a tool the user may grant is allowed: %s", response.Reason)
	}
}

func TestAgentRoleUpdateReviewsOnlyNewlyAddedKinds(t *testing.T) {
	before := grantObject(t, "AgentRole", "r", []v1alpha1.PolicyRule{{Resources: []string{"Tool"}, Verbs: []string{"get"}}})
	widened := grantObject(t, "AgentRole", "r", []v1alpha1.PolicyRule{{Resources: []string{"Tool", "Memory"}, Verbs: []string{"get"}}})
	reviewer := allowOnly(grantAttrs("memories", ""))
	if response := NewGrantAuthorizer(reviewer).Validate(context.Background(), grantRequest(t, "AgentRole", OperationUpdate, "alice", widened, before)); !response.Allowed {
		t.Fatalf("denied: %s", response.Reason)
	}
	if len(reviewer.calls) != 1 || reviewer.calls[0] != grantAttrs("memories", "") {
		t.Fatalf("only the newly added kind needs review, got %v", reviewer.calls)
	}
}
