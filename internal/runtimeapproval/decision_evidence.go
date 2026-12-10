// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package runtimeapproval

import api "github.com/kognition-ai/kognition/api/v1alpha1"

// The channels a human decision can arrive by. The decision's evidence records which, so an
// auditor can tell a person who decided with their own token from one the aggregated action
// server relayed (ADR-0035).
const (
	// ChannelBearerToken is the webhook's bearer-token decision endpoint.
	ChannelBearerToken = "bearer-token"
	// ChannelActionAPI is the aggregated action server, through the webhook's delegated endpoint.
	ChannelActionAPI = "action-api"
	// ChannelStandaloneAPI is the standalone API server's decision endpoint.
	ChannelStandaloneAPI = "standalone-api"
)

// ValidDecisionChannel reports whether the value names a channel a human decision can arrive by.
func ValidDecisionChannel(channel string) bool {
	switch channel {
	case ChannelBearerToken, ChannelActionAPI, ChannelStandaloneAPI:
		return true
	}
	return false
}

// SetDecisionEvidence records, in the decision's outbox, the channel the decision arrived by and
// whether the person who made it is the owner of the invocation it is about. It is called by the
// store in the same write as the decision, after PopulateDecisionAudit, and changes nothing else:
// the outbox id is derived from the approval and its state alone. selfApproved is meaningful only
// with a channel; it is not recorded when false.
func SetDecisionEvidence(approval *api.RuntimeApproval, channel string, selfApproved bool) {
	if approval == nil || approval.Status.DecisionAudit == nil {
		return
	}
	approval.Status.DecisionAudit.Payload.Channel = channel
	approval.Status.DecisionAudit.Payload.SelfApproved = selfApproved
}
