// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package v1alpha1

import "testing"

func TestNormalizeCompletionReason(t *testing.T) {
	for want, inputs := range map[string][]string{
		"Stop":       {"Stop", "stop", "end_turn", "stop_sequence"},
		"TokenLimit": {"TokenLimit", "length", " MAX_TOKENS ", "max_output_tokens"},
		"ToolCall":   {"ToolCall", "tool_calls", "tool_use", "function_call"},
		"Filtered":   {"Filtered", "content_filter", "content_filtered", "SAFETY", "guardrail_intervened"},
		"Unknown":    {"Unknown", "", "  ", "unexpected", "not_stop"},
	} {
		for _, raw := range inputs {
			if got := NormalizeCompletionReason(raw); got != want {
				t.Errorf("NormalizeCompletionReason(%q) = %q, want %q", raw, got, want)
			}
		}
	}
}
