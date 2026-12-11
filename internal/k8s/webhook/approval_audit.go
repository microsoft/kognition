// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/observability"
)

// maxAuditIdentity bounds the identity of an approval audit entry, as the store bounds the actor it
// records for the same decision.
const maxAuditIdentity = 512

// approvalAuditSink writes the platform audit entry for a person's decision or reconciliation
// (ADR-0035 decision 8), through the same write-ahead log the admission audit uses. The decision's
// evidence lives in the approval, which is compacted after its retention; this entry outlives it and
// names the person where an auditor reads.
//
// The entry holds identifiers and references only (ADR-0033: no content), and carries no
// `schemaVersion`, which would claim the trust-decision contract. When the request came through the
// action server, `actor` is the server's account: the API server authenticated only that.
type approvalAuditSink struct {
	log *observability.CognitiveAuditLog
	// actor is the account that relays the request, empty for a person's own token.
	actor string
	// limiter records an identical refusal once per window; nil records every one.
	limiter *refusalLimiter
}

// newApprovalAuditSink returns nil without a log, so a handler built without one records nothing.
func newApprovalAuditSink(log *observability.CognitiveAuditLog, actor string, limiter *refusalLimiter) actionrules.AuditSink {
	if log == nil {
		return nil
	}
	return approvalAuditSink{log: log, actor: actor, limiter: limiter}
}

// refusalKey names a refusal for the limiter: the same person, through the same channel, refused for
// the same reason on the same action at the same version of the same approval. The UID is left out
// on purpose: it is forwarded by the action server, so a compromised server could vary it to make
// every refusal look new. The username is what the platform compares, and what the attempt limit
// (attempt_limiter.go) bounds.
func refusalKey(record actionrules.AuditRecord) string {
	return strings.Join([]string{record.Channel, record.Action, record.ReasonCode, record.Namespace, record.Name,
		strconv.FormatInt(record.ExpectedResourceVersion, 10), record.Caller.Username}, "\x00")
}

func (s approvalAuditSink) RecordApprovalAction(ctx context.Context, record actionrules.AuditRecord) error {
	var key string
	// A refusal changes nothing, so an identical one inside the window is not written again. The
	// request is still refused: only the record is skipped, and the sink says so (ErrRecordSkipped),
	// because nothing was recorded and the attempt limit must not count it. An attempt is never skipped.
	if record.Outcome == actionrules.AuditOutcomeRefused && s.limiter != nil {
		key = refusalKey(record)
		if !s.limiter.allow(key) {
			return actionrules.ErrRecordSkipped
		}
	}
	err := s.record(ctx, record)
	if err != nil && key != "" {
		s.limiter.forget(key)
	}
	return err
}

func (s approvalAuditSink) record(ctx context.Context, record actionrules.AuditRecord) error {
	event := observability.AuditApprovalDecision
	if record.Action == actionrules.AuditActionReconcile {
		event = observability.AuditApprovalReconciliation
	}
	verb := "attempt_" + record.Action
	if record.Outcome == actionrules.AuditOutcomeRefused {
		verb = "refuse_" + record.Action
	}
	details := map[string]any{
		"phase": "approval-endpoint", "outcome": record.Outcome, "channel": record.Channel,
		"issuer": actionrules.TokenReviewIssuer, "invocationID": record.InvocationID, "expectedResourceVersion": record.ExpectedResourceVersion,
	}
	if s.actor != "" {
		details["actor"] = s.actor
	}
	if record.Caller.UID != "" {
		details["subjectUID"] = record.Caller.UID
	}
	if record.ReasonCode != "" {
		details["reasonCode"] = record.ReasonCode
	}
	if record.Action == actionrules.AuditActionReconcile {
		details["disposition"] = record.Disposition
		details["evidenceRef"] = record.EvidenceRef
	} else {
		details["selfApproved"] = record.SelfApproved
		if record.OwnerUnknown {
			details["ownerUnknown"] = true
		}
	}
	encoded, err := json.Marshal(details)
	if err != nil {
		return fmt.Errorf("%w: marshal approval audit details: %w", actionrules.ErrRecordNotWritten, err)
	}
	entry := observability.AuditEntry{
		Workspace:     record.Namespace,
		AgentIdentity: record.Caller.Username,
		EventType:     event,
		SubjectKind:   "RuntimeApproval",
		SubjectRef:    record.Namespace + "/" + record.Name,
		Verb:          verb,
		Details:       encoded,
	}
	// The shared rules bound what a request and a caller may name, so this holds; it is the backstop.
	// An entry the evidence class would refuse is not appended: the projector would leave it in the
	// ledger, unseen by auditors, and the person's change would proceed on a record nobody can read.
	// An entry refused here is refused before any write is attempted, so nothing was persisted for
	// certain (ErrRecordNotWritten). What the store itself says is classified: only an answer that
	// proves nothing was written is marked so, because a write that failed with a cancelled context, a
	// timeout or a reset may have been committed all the same.
	if len(entry.AgentIdentity) > maxAuditIdentity {
		return fmt.Errorf("%w: approval audit identity is %d bytes; the limit is %d", actionrules.ErrRecordNotWritten, len(entry.AgentIdentity), maxAuditIdentity)
	}
	if err := observability.CheckAuditEntryContent(entry); err != nil {
		return fmt.Errorf("%w: %w", actionrules.ErrRecordNotWritten, err)
	}
	if err := s.log.RecordBeforeExec(ctx, entry); err != nil {
		if definitelyNotPersisted(err) {
			return fmt.Errorf("%w: %w", actionrules.ErrRecordNotWritten, err)
		}
		return err
	}
	return nil
}
