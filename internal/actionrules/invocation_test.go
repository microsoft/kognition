// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionrules

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"
)

// The conversation id a caller sends never reaches the runtime. The id that does is derived from the
// owner, so two owners who send the same id have different conversations and nobody can produce
// another owner's effective id (ADR-0035, OD-7m).
func TestConversationIDIsScopedToTheOwner(t *testing.T) {
	alice := Owner{Username: "alice", UID: "u-1"}
	base := ConversationID("team-a", "support", alice, "chat-1")
	if !IsDerivedConversationID(base) || len(base) != len(ConversationIDPrefix)+64 {
		t.Fatalf("id = %q, want the reserved prefix and a SHA-256", base)
	}
	if again := ConversationID("team-a", "support", alice, "chat-1"); again != base {
		t.Fatalf("the derivation is not deterministic: %q then %q", base, again)
	}
	for name, other := range map[string]string{
		"another namespace": ConversationID("team-b", "support", alice, "chat-1"),
		"another agent":     ConversationID("team-a", "sales", alice, "chat-1"),
		"another owner":     ConversationID("team-a", "support", Owner{Username: "bob", UID: "u-1"}, "chat-1"),
		"another UID":       ConversationID("team-a", "support", Owner{Username: "alice", UID: "u-2"}, "chat-1"),
		"no UID":            ConversationID("team-a", "support", Owner{Username: "alice"}, "chat-1"),
		"another id":        ConversationID("team-a", "support", alice, "chat-2"),
	} {
		if other == base {
			t.Errorf("%s derives the same id", name)
		}
	}
}

// Without framing, a concatenation is ambiguous: a person who can choose a username could read another
// owner's history by moving the boundary between two fields.
func TestConversationIDFramingHasNoAmbiguity(t *testing.T) {
	pairs := [][2][4]string{
		{{"ns", "agent", "a", "bc"}, {"ns", "agent", "ab", "c"}},
		{{"ns", "agent", "alice:u", "1"}, {"ns", "agent", "alice", "u:1"}},
		{{"ns", "agent", "", "x"}, {"ns", "agent", "x", ""}},
		{{"n", "sagent", "o", "i"}, {"ns", "agent", "o", "i"}},
	}
	for _, pair := range pairs {
		a, b := pair[0], pair[1]
		first := ConversationID(a[0], a[1], Owner{Username: a[2], UID: "u"}, a[3])
		second := ConversationID(b[0], b[1], Owner{Username: b[2], UID: "u"}, b[3])
		if first != "" && first == second {
			t.Errorf("%v and %v derive the same id", a, b)
		}
	}
	// The same, across the owner's name and UID.
	if ConversationID("ns", "agent", Owner{Username: "a", UID: "bc"}, "i") == ConversationID("ns", "agent", Owner{Username: "ab", UID: "c"}, "i") {
		t.Error("moving a character between the owner's name and UID derives the same id")
	}
}

// An omitted or empty id means no history: the runtime keeps none for an empty id, and hashing an empty
// one would give every such call by the same owner on the same Agent one shared key, replaying their
// earlier prompts into each new call.
func TestAnEmptyConversationIDStaysEmpty(t *testing.T) {
	if id := ConversationID("team-a", "support", Owner{Username: "alice", UID: "u-1"}, ""); id != "" {
		t.Errorf("id = %q, want none", id)
	}
}

func TestClientTextIsBoundedAndPlain(t *testing.T) {
	for value, want := range map[string]bool{
		"chat-1": true, "A.b_c-9": true, strings.Repeat("a", 64): true, strings.Repeat("a", 65): false,
		"": false, "has space": false, "slash/": false, "new\nline": false, "ünï": false, "own1:x": false,
	} {
		if got := ValidClientText(value, 64); got != want {
			t.Errorf("ValidClientText(%q, 64) = %v, want %v", value, got, want)
		}
	}
}

// With a client token the name is derived from the owner and the token, so the same owner repeating a
// create after a timeout reaches the same object and two owners who use the same token never collide.
// It is a valid object name whatever the owner is called.
func TestInvocationNameIsDerivedFromTheOwnerAndTheToken(t *testing.T) {
	alice := Owner{Username: "alice@example.com", UID: "u-1"}
	name := InvocationName(alice, "token-1")
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		t.Fatalf("name %q is not a valid object name: %v", name, errs)
	}
	if !strings.HasPrefix(name, "inv-") {
		t.Errorf("name %q is not recognisable as an invocation", name)
	}
	if InvocationName(alice, "token-1") != name {
		t.Error("the same owner and token derive different names")
	}
	for label, other := range map[string]string{
		"another token":  InvocationName(alice, "token-2"),
		"another owner":  InvocationName(Owner{Username: "bob", UID: "u-1"}, "token-1"),
		"another UID":    InvocationName(Owner{Username: "alice@example.com", UID: "u-2"}, "token-1"),
		"moved boundary": InvocationName(Owner{Username: "alice@example.co", UID: "mu-1"}, "token-1"),
	} {
		if other == name {
			t.Errorf("%s derives the same name", label)
		}
	}
	if InvocationName(Owner{Username: "a", UID: "bc"}, "t") == InvocationName(Owner{Username: "ab", UID: "c"}, "t") {
		t.Error("moving a character between the owner's name and UID derives the same name")
	}
}

// The in-flight count selects by a label, and a username is not a valid label value.
func TestOwnerHashIsAValidLabelValue(t *testing.T) {
	for _, username := range []string{"alice", "system:serviceaccount:team-a:bot", "ünï@example.com", strings.Repeat("x", 500), "has space"} {
		hash := OwnerHash(username)
		if errs := validation.IsValidLabelValue(hash); len(errs) > 0 || hash == "" {
			t.Errorf("OwnerHash(%q) = %q: %v", username, hash, errs)
		}
	}
	first, second := OwnerHash("alice"), OwnerHash("alice")
	if OwnerHash("alice") == OwnerHash("bob") || first != second {
		t.Error("the hash does not tell owners apart, or is not stable")
	}
}

// A result belongs to the person who asked for it: the exact username, and the UID too when one was
// recorded, so a service account that was deleted and recreated under the same name does not inherit
// its predecessor's results.
func TestInvocationOwnership(t *testing.T) {
	recorded := func(username, uid string) map[string]string {
		annotations := map[string]string{}
		if username != "" {
			annotations[OwnerAnnotation] = username
		}
		if uid != "" {
			annotations[OwnerUIDAnnotation] = uid
		}
		return annotations
	}
	for name, test := range []struct {
		annotations map[string]string
		caller      Caller
		want        bool
	}{
		{recorded("alice", ""), Caller{Username: "alice"}, true},
		{recorded("alice", ""), Caller{Username: "alice", UID: "u-1"}, true},
		{recorded("alice", "u-1"), Caller{Username: "alice", UID: "u-1"}, true},
		{recorded("alice", "u-1"), Caller{Username: "alice", UID: "u-2"}, false},
		{recorded("alice", "u-1"), Caller{Username: "alice"}, false},
		{recorded("alice", ""), Caller{Username: "bob"}, false},
		{recorded("alice", ""), Caller{Username: "Alice"}, false},
		{recorded("alice", ""), Caller{Username: "alice "}, false},
		{recorded("", ""), Caller{Username: "alice"}, false},
		{recorded("", "u-1"), Caller{Username: "", UID: "u-1"}, false},
		{nil, Caller{Username: "alice"}, false},
		{recorded("alice", ""), Caller{}, false},
	} {
		if got := OwnsInvocation(test.annotations, test.caller); got != test.want {
			t.Errorf("case %d: OwnsInvocation(%v, %+v) = %v, want %v", name, test.annotations, test.caller, got, test.want)
		}
	}
}
