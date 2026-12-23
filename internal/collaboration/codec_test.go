// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package collaboration

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A released controller decodes version-1 ledgers with DisallowUnknownFields, so a
// new persisted key strands in-flight runs across a rollback or a mixed rollout.
// Keep observational data out of the ledger, or bump StateVersion deliberately.
func TestVersionOneLedgerFieldSetIsFrozen(t *testing.T) {
	want := []string{
		"Content.origins", "Content.text",
		"Counters.delegations", "Counters.messages", "Counters.tokensReserved", "Counters.tokensUsed", "Counters.turns",
		"Dispatch.allowance", "Dispatch.allowed", "Dispatch.epoch", "Dispatch.id", "Dispatch.inputs", "Dispatch.kind", "Dispatch.note",
		"Dispatch.payloadError", "Dispatch.reason", "Dispatch.recipient", "Dispatch.status", "Dispatch.taskId", "Dispatch.transferId", "Dispatch.turn",
		"ManifestEntry.member", "ManifestEntry.optional", "ManifestEntry.reason", "ManifestEntry.state", "ManifestEntry.taskId",
		"Outcome.phase", "Outcome.reason", "Outcome.result",
		"State.counters", "State.dispatches", "State.epoch", "State.handoffs", "State.input", "State.manifest", "State.nextTask", "State.nextTransfer",
		"State.outcome", "State.owner", "State.phase", "State.strategy", "State.synthStarted", "State.tasks", "State.transfer", "State.version",
		"Task.cancelRequested", "Task.children", "Task.clientOp", "Task.delivered", "Task.depth", "Task.epoch", "Task.final", "Task.goal", "Task.id",
		"Task.inputs", "Task.lineage", "Task.parentId", "Task.payloadRetries", "Task.reason", "Task.recipient", "Task.requester", "Task.required",
		"Task.result", "Task.retryOf", "Task.state", "Task.transferId", "Task.turns",
		"Transfer.context", "Transfer.contextDigest", "Transfer.from", "Transfer.fromEpoch", "Transfer.id", "Transfer.status", "Transfer.taskId",
		"Transfer.to", "Transfer.toEpoch",
	}
	var got []string
	seen := map[reflect.Type]bool{}
	var walk func(reflect.Type)
	walk = func(typ reflect.Type) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct || seen[typ] {
			return
		}
		seen[typ] = true
		for i := range typ.NumField() {
			field := typ.Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == "-" {
				continue
			}
			got = append(got, typ.Name()+"."+name)
			walk(field.Type)
		}
	}
	walk(reflect.TypeOf(State{}))
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("version-%d ledger schema changed:\n got %v\nwant %v", StateVersion, got, want)
	}
}
