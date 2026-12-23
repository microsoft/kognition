// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package v1alpha1

import "strings"

// NormalizeCompletionReason maps provider finish reasons to stable status values.
// Missing or unrecognized reasons are Unknown, not evidence of a normal stop.
func NormalizeCompletionReason(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "stop", "end_turn", "stop_sequence":
		return "Stop"
	case "tokenlimit", "token_limit", "length", "max_tokens", "max_output_tokens", "model_context_window_exceeded":
		return "TokenLimit"
	case "toolcall", "tool_call", "tool_calls", "tool_use", "function_call", "function_calls":
		return "ToolCall"
	case "filtered", "content_filter", "content_filtered", "safety", "guardrail_intervened", "refusal":
		return "Filtered"
	default:
		return "Unknown"
	}
}
