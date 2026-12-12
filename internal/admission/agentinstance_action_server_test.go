// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
)

const actionServerAccount = "system:serviceaccount:kognition-system:kognition-action-server"

// invocation is the instance the action server creates for a person (ADR-0035 decision 5).
func invocation(mutate func(*v1alpha1.AgentInstance)) func(*v1alpha1.AgentInstance) {
	return func(i *v1alpha1.AgentInstance) {
		i.Spec.Revision = 0
		i.ObjectMeta.Annotations = map[string]string{
			actionrules.OwnerAnnotation: "alice@example.com", actionrules.OwnerUIDAnnotation: "uid-1",
			actionrules.ConversationIDAnnotation: "chat-7", actionrules.ClientTokenAnnotation: "token-1",
		}
		i.Spec.SessionContext = map[string]string{"input": "hello", "conversation_id": actionrules.ConversationIDPrefix + "abc"}
		if mutate != nil {
			mutate(i)
		}
	}
}

func newActionServerHook(reviewer AccessReviewer, exempt ...string) *AgentInstanceAuthorizer {
	return NewAgentInstanceAuthorizer(reviewer, exempt...).WithActionServer(actionServerAccount)
}

// The action server has already authorized the person, and admission does not run on the
// aggregated request, so it creates the instance as its own account. That account is not in the
// controller's exemption list: it gets a rule that constrains the whole spec and its annotations.
func TestActionServerAccountMayCreateOnlyAnInvocationWithAnOwner(t *testing.T) {
	reviewer := allowOnly()
	hook := newActionServerHook(reviewer)
	create := func(mutate func(*v1alpha1.AgentInstance)) *Response {
		return hook.Validate(context.Background(), instanceChange(actionServerAccount, OperationCreate, instanceWith(t, "payroll", invocation(mutate)), nil))
	}
	if response := create(nil); !response.Allowed {
		t.Fatalf("a well-formed invocation was refused: %s", response.Reason)
	}
	if len(reviewer.calls) != 0 {
		t.Fatalf("the server's account is not reviewed for invoke (the person was, by the server): %v", reviewer.calls)
	}
	if response := create(func(i *v1alpha1.AgentInstance) {
		delete(i.ObjectMeta.Annotations, actionrules.OwnerUIDAnnotation)
		delete(i.ObjectMeta.Annotations, actionrules.ConversationIDAnnotation)
		delete(i.ObjectMeta.Annotations, actionrules.ClientTokenAnnotation)
		i.Spec.SessionContext = map[string]string{"input": "hello"}
	}); !response.Allowed {
		t.Fatalf("an invocation with only an owner and no conversation id was refused: %s", response.Reason)
	}

	for name, mutate := range map[string]func(*v1alpha1.AgentInstance){
		"no annotations at all": func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations = nil },
		"no owner":              func(i *v1alpha1.AgentInstance) { delete(i.ObjectMeta.Annotations, actionrules.OwnerAnnotation) },
		"an empty owner":        func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations[actionrules.OwnerAnnotation] = "" },
		"a blank owner":         func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations[actionrules.OwnerAnnotation] = "  " },
		"an owner with a space": func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations[actionrules.OwnerAnnotation] = "alice " },
		"the anonymous owner": func(i *v1alpha1.AgentInstance) {
			i.ObjectMeta.Annotations[actionrules.OwnerAnnotation] = "system:anonymous"
		},
		"the unauthenticated owner": func(i *v1alpha1.AgentInstance) {
			i.ObjectMeta.Annotations[actionrules.OwnerAnnotation] = "system:unauthenticated"
		},
		"an owner with an invisible character": func(i *v1alpha1.AgentInstance) {
			i.ObjectMeta.Annotations[actionrules.OwnerAnnotation] = "al\u034fice"
		},
		"an owner with the braille blank": func(i *v1alpha1.AgentInstance) {
			i.ObjectMeta.Annotations[actionrules.OwnerAnnotation] = "alice\u2800"
		},
		"an owner UID with a variation selector": func(i *v1alpha1.AgentInstance) {
			i.ObjectMeta.Annotations[actionrules.OwnerUIDAnnotation] = "uid\ufe0f"
		},
		"the routing annotation": withRouting("someone-elses-service"),
		"another annotation":     func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations["note"] = "x" },
		"a kognition annotation": func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations["kognition.dev/owner-agent"] = "x" },
		"an unknown reserved key": func(i *v1alpha1.AgentInstance) {
			i.ObjectMeta.Annotations[actionrules.AnnotationPrefix+"admin"] = "true"
		},
		"a context key besides input": func(i *v1alpha1.AgentInstance) { i.Spec.SessionContext["identity"] = "admin" },
		"a context with an identity":  func(i *v1alpha1.AgentInstance) { i.Spec.SessionContext["agent_identity"] = "x" },
		"a pinned agent revision": func(i *v1alpha1.AgentInstance) {
			pinned := int64(2)
			i.Spec.AgentRevision = &pinned
		},
		"an instance revision":        func(i *v1alpha1.AgentInstance) { i.Spec.Revision = 1 },
		"a raw conversation id":       func(i *v1alpha1.AgentInstance) { i.Spec.SessionContext["conversation_id"] = "chat-7" },
		"another owner's id spelling": func(i *v1alpha1.AgentInstance) { i.Spec.SessionContext["conversation_id"] = "OWN1:abc" },
		"no Agent":                    func(i *v1alpha1.AgentInstance) { i.Spec.AgentRef.Name = "" },
		"an owner reference to an Agent": func(i *v1alpha1.AgentInstance) {
			i.ObjectMeta.OwnerReferences = []v1alpha1.OwnerReference{{Kind: "Agent", Name: "payroll", UID: "u"}}
		},
	} {
		if response := create(mutate); response.Allowed {
			t.Errorf("the server's account created an instance with %s", name)
		}
	}
}

// The server creates instances and never changes them. Its RBAC has no update either; this is the
// second lock.
func TestActionServerAccountCannotUpdateAnInstance(t *testing.T) {
	hook := newActionServerHook(allowOnly())
	before := instanceWith(t, "payroll", invocation(nil))
	after := instanceWith(t, "payroll", invocation(func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations[actionrules.OwnerAnnotation] = "mallory" }))
	if hook.Validate(context.Background(), instanceChange(actionServerAccount, OperationUpdate, after, before)).Allowed {
		t.Fatal("the server's account changed the owner of an instance")
	}
	labelled := instanceWith(t, "payroll", invocation(func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Labels = map[string]string{"a": "b"} }))
	if hook.Validate(context.Background(), instanceChange(actionServerAccount, OperationUpdate, labelled, before)).Allowed {
		t.Fatal("the server's account updated an instance")
	}
}

// Listing the account among the controller's exempt usernames would skip every rule. The rule for
// the server's account comes first, so a mistake in that list does not open the door.
func TestActionServerAccountIsNeverExempt(t *testing.T) {
	hook := newActionServerHook(allowOnly(), actionServerAccount)
	noOwner := instanceWith(t, "payroll", invocation(func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations = nil }))
	if hook.Validate(context.Background(), instanceChange(actionServerAccount, OperationCreate, noOwner, nil)).Allowed {
		t.Fatal("an exemption let the server's account create an instance without an owner")
	}
}

// Whoever else creates or changes an instance cannot say whose it is, and cannot send a
// conversation id that looks derived. Both are checked before any review, so a person who holds
// invoke on the Agent is still refused.
func TestNoOtherAccountSetsTheOwnerOrADerivedConversationID(t *testing.T) {
	invoke := attrs("agents", "invoke", "payroll")
	plain := instanceWith(t, "payroll", nil)
	owned := instanceWith(t, "payroll", invocation(nil))

	type change struct {
		name     string
		user     string
		op       Operation
		new, old json.RawMessage
	}
	var changes []change
	for _, key := range actionrules.ServerAnnotations {
		key := key
		with := func(value string) json.RawMessage {
			return instanceWith(t, "payroll", func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations = map[string]string{key: value} })
		}
		changes = append(changes,
			change{"creates with " + key, "mallory", OperationCreate, with("x"), nil},
			change{"adds " + key, "mallory", OperationUpdate, with("x"), plain},
			change{"changes " + key, "mallory", OperationUpdate, with("y"), with("x")},
			change{"removes " + key, "mallory", OperationUpdate, plain, with("x")},
		)
	}
	reserved := func(i *v1alpha1.AgentInstance) {
		i.ObjectMeta.Annotations = map[string]string{actionrules.AnnotationPrefix + "anything": "x"}
	}
	derived := func(id string) json.RawMessage {
		return instanceWith(t, "payroll", func(i *v1alpha1.AgentInstance) { i.Spec.SessionContext["conversation_id"] = id })
	}
	changes = append(changes,
		change{"creates with a key under the prefix", "mallory", OperationCreate, instanceWith(t, "payroll", reserved), nil},
		change{"takes over an invocation's owner", "mallory", OperationUpdate, instanceWith(t, "payroll", invocation(func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Annotations[actionrules.OwnerAnnotation] = "mallory" })), owned},
		change{"creates with a derived conversation id", "mallory", OperationCreate, derived(actionrules.ConversationIDPrefix + "abc"), nil},
		change{"changes the conversation id to a derived one", "mallory", OperationUpdate, derived(actionrules.ConversationIDPrefix + "abc"), derived("mine")},
		change{"swaps one derived id for another", "mallory", OperationUpdate, derived(actionrules.ConversationIDPrefix + "def"), derived(actionrules.ConversationIDPrefix + "abc")},
	)
	for _, tc := range changes {
		reviewer := allowOnly(invoke)
		hook := newActionServerHook(reviewer)
		if hook.Validate(context.Background(), instanceChange(tc.user, tc.op, tc.new, tc.old)).Allowed {
			t.Errorf("a person who holds invoke %s", tc.name)
		}
		if len(reviewer.calls) != 0 {
			t.Errorf("%s: refused only after asking the cluster: %v", tc.name, reviewer.calls)
		}
		// The same without an action server configured: the rule protects the prefix everywhere.
		if NewAgentInstanceAuthorizer(allowOnly(invoke)).Validate(context.Background(), instanceChange(tc.user, tc.op, tc.new, tc.old)).Allowed {
			t.Errorf("with no action server configured, a person %s", tc.name)
		}
	}

	// What stays allowed: an id that is merely similar, and an update that touches neither.
	for name, id := range map[string]string{"a plain id": "chat-7", "no separator": "own1abc", "other case": "OWN1:abc", "a prefix inside": "x-own1:abc"} {
		hook := NewAgentInstanceAuthorizer(allowOnly(invoke))
		if response := hook.Validate(context.Background(), instanceChange("alice", OperationCreate, derived(id), nil)); !response.Allowed {
			t.Errorf("%s was refused: %s", name, response.Reason)
		}
	}
	labelled := instanceWith(t, "payroll", invocation(func(i *v1alpha1.AgentInstance) { i.ObjectMeta.Labels = map[string]string{"a": "b"} }))
	reviewer := allowOnly()
	if response := NewAgentInstanceAuthorizer(reviewer).Validate(context.Background(), instanceChange("mallory", OperationUpdate, labelled, owned)); !response.Allowed || len(reviewer.calls) != 0 {
		t.Errorf("a label on the server's instance changes neither the owner nor what runs: allowed=%v calls=%v", response.Allowed, reviewer.calls)
	}
}

// The controller starts the retention window of a finished invocation by writing completed-at on it
// (ADR-0035, decision 9), and only the controller may: any other account, the action server included,
// would otherwise be able to move or clear the window.
func TestOnlyTheControllerWritesTheRetentionStamp(t *testing.T) {
	hook := newActionServerHook(allowOnly(), controllerAccount)
	before := instanceWith(t, "payroll", invocation(nil))
	after := instanceWith(t, "payroll", invocation(func(i *v1alpha1.AgentInstance) {
		i.ObjectMeta.Annotations[actionrules.CompletedAtAnnotation] = "2026-12-12T12:00:00Z"
	}))
	if response := hook.Validate(context.Background(), instanceChange(controllerAccount, OperationUpdate, after, before)); !response.Allowed {
		t.Errorf("the controller could not record when an invocation finished: %s", response.Reason)
	}
	for _, account := range []string{"mallory", actionServerAccount} {
		if response := hook.Validate(context.Background(), instanceChange(account, OperationUpdate, after, before)); response.Allowed {
			t.Errorf("%s set the retention stamp", account)
		}
		if response := hook.Validate(context.Background(), instanceChange(account, OperationUpdate, before, after)); response.Allowed {
			t.Errorf("%s cleared the retention stamp", account)
		}
	}
	// Nor can it be there from the start.
	if response := hook.Validate(context.Background(), instanceChange(actionServerAccount, OperationCreate, after, nil)); response.Allowed {
		t.Error("the action server created an instance that already carries a retention stamp")
	}
}

// The controller keeps its exemption, which skips every rule by design; this pins that the new
// rules are not a second way to break it.
func TestControllerExemptionIsUnchangedByTheActionServerRules(t *testing.T) {
	hook := newActionServerHook(allowOnly(), controllerAccount)
	routed := instanceWith(t, "payroll", withRouting("svc"))
	if response := hook.Validate(context.Background(), instanceChange(controllerAccount, OperationCreate, routed, nil)); !response.Allowed {
		t.Fatalf("the controller routes instances for Solutions: %s", response.Reason)
	}
}
