// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionrules

import "strings"

// What the aggregated action server records on the AgentInstance it creates (ADR-0035 decisions 4
// and 5). Admission lets only the server's account set any of it, so the rest of the platform can
// trust it: the owner is what a read of an invocation is compared with, and the derived
// conversation id is what keeps one person's history from another's.
const (
	// AnnotationPrefix is reserved for the action server. No other account may add, change or
	// remove an annotation under it.
	AnnotationPrefix = "actions.kognition.dev/"

	// OwnerAnnotation is the exact authenticated username of the person who asked.
	OwnerAnnotation = AnnotationPrefix + "owner"
	// OwnerUIDAnnotation is the person's UID when the aggregator forwarded one.
	OwnerUIDAnnotation = AnnotationPrefix + "owner-uid"
	// ConversationIDAnnotation is the conversation id the caller sent, echoed back to that caller.
	ConversationIDAnnotation = AnnotationPrefix + "conversation-id"
	// ClientTokenAnnotation is the idempotency token the caller sent.
	ClientTokenAnnotation = AnnotationPrefix + "client-token"
	// CompletedAtAnnotation is when the controller first saw the invocation finished (RFC 3339). It
	// starts the retention window. Only the controller writes it: it is under the reserved prefix, so
	// admission refuses it from every other account, and it is not one of ServerAnnotations because the
	// action server never sets it.
	CompletedAtAnnotation = AnnotationPrefix + "completed-at"

	// ConversationIDPrefix starts every effective conversation id the server derives. The hash is
	// not secret, so any account that could create an instance could otherwise set another owner's
	// effective id; admission refuses this prefix from every account but the server's.
	ConversationIDPrefix = "own1:"
)

// ServerAnnotations are the only annotations the action server may set.
var ServerAnnotations = []string{OwnerAnnotation, OwnerUIDAnnotation, ConversationIDAnnotation, ClientTokenAnnotation}

// IsReservedAnnotation reports whether the key is under the prefix reserved for the action server.
func IsReservedAnnotation(key string) bool { return strings.HasPrefix(key, AnnotationPrefix) }

// IsDerivedConversationID reports whether a conversation id carries the reserved prefix.
func IsDerivedConversationID(id string) bool { return strings.HasPrefix(id, ConversationIDPrefix) }
