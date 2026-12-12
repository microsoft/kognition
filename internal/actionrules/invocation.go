// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionrules

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
)

const (
	// OwnerLabel carries a hash of the owner's username on every instance the action server creates,
	// so the in-flight count can select a person's instances without listing the namespace. A
	// username is not a valid label value, and the label is only a selector: anyone who can create an
	// instance can set it, so the count also compares the owner annotation, which only the server can set.
	OwnerLabel = AnnotationPrefix + "owner-hash"

	// MaxConversationID and MaxClientToken bound what a caller may send as either.
	MaxConversationID = 128
	MaxClientToken    = 64

	invocationNamePrefix = "inv-"

	conversationDomain = "kognition.dev/action-api/conversation/v1"
	invocationDomain   = "kognition.dev/action-api/invocation-name/v1"
	ownerHashDomain    = "kognition.dev/action-api/owner-hash/v1"
)

// ValidClientText reports whether a conversation id or a client token is one the API accepts: at most
// max characters, each from [A-Za-z0-9._-], and not empty. The restriction is what keeps either from
// carrying a separator, a space or a character that renders as nothing into a name, a label or a log.
func ValidClientText(value string, max int) bool {
	if value == "" || len(value) > max {
		return false
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// ConversationID derives the effective conversation id for an owner (ADR-0035, OD-7m): a SHA-256 over
// a fixed label, the namespace, the Agent, the owner's username, the owner's UID (empty when the
// aggregator supplied none) and the caller's id, each framed with its length so that moving a character
// from one field to the next changes the result. The id the caller sent never reaches the runtime, so
// two owners who send the same id have different conversations. It carries the reserved prefix, which
// admission refuses from every account but the server's.
//
// An empty caller id gives an empty result and not a hash of nothing: the runtime keeps no history for
// an empty conversation id, and a derived one would give every such call by the same owner on the same
// Agent one shared key, replaying their earlier prompts into each new call.
func ConversationID(namespace, agent string, owner Owner, id string) string {
	if id == "" {
		return ""
	}
	return ConversationIDPrefix + frameAndHash(conversationDomain, namespace, agent, owner.Username, owner.UID, id)
}

// InvocationName derives the name of the invocation a client token stands for. It depends on the owner
// and the token only, so the same owner repeating a create after a timeout reaches the same object, a
// repeat that asks for something else finds that object and is refused as a conflict, and two owners
// who use the same token never collide or learn of each other.
func InvocationName(owner Owner, clientToken string) string {
	return invocationNamePrefix + frameAndHash(invocationDomain, owner.Username, owner.UID, clientToken)[:32]
}

// OwnerHash is the value of OwnerLabel for a username.
func OwnerHash(username string) string {
	return frameAndHash(ownerHashDomain, username)[:32]
}

// OwnsInvocation reports whether the caller is the person the server recorded as the owner of an
// invocation. The usernames must be identical, and when a UID was recorded the caller's must match it
// too, so a deleted and recreated service account that reuses a name does not inherit its
// predecessor's results. Where no UID was recorded the name alone decides, which is as strong as the
// platform's usernames are (ADR-0035, decision 4).
func OwnsInvocation(annotations map[string]string, caller Caller) bool {
	owner := annotations[OwnerAnnotation]
	if owner == "" || caller.Username == "" || owner != caller.Username {
		return false
	}
	if recorded := annotations[OwnerUIDAnnotation]; recorded != "" && recorded != caller.UID {
		return false
	}
	return true
}

// OwnerOf reads the owner the server recorded on an invocation.
func OwnerOf(annotations map[string]string) Owner {
	return Owner{Username: annotations[OwnerAnnotation], UID: annotations[OwnerUIDAnnotation]}
}

// frameAndHash hashes the fields with a length in front of each, so two different lists of fields
// never produce the same input to the hash, and returns the digest in hex.
func frameAndHash(domain string, fields ...string) string {
	hash := sha256.New()
	write := func(value string) {
		_, _ = fmt.Fprintf(hash, "%d:", len(value))
		_, _ = io.WriteString(hash, value)
	}
	write(domain)
	for _, field := range fields {
		write(field)
	}
	return hex.EncodeToString(hash.Sum(nil))
}
