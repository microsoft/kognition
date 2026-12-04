// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package observability

import (
	"encoding/json"
	"strings"
	"testing"
)

func contentEntry(details string) AuditEntry {
	return AuditEntry{ID: "e1", Workspace: "team-a", EventType: AuditToolCall, Details: json.RawMessage(details)}
}

func TestCheckAuditEntryContentAcceptsIdentifiersAndJustifications(t *testing.T) {
	for name, details := range map[string]string{
		"no details":      "",
		"trust decision":  `{"schemaVersion":1,"id":"d1","plane":"tool","outcome":"allow","reasonCode":"ok","request":{"operation":"invoke","targetRef":{"kind":"Tool","name":"search"}},"authorization":{"grant":"g1"},"execution":{"status":"completed"}}`,
		"reviewer reason": `{"decision":"Denied","decidedBy":"alice@example.com","reason":"` + strings.Repeat("r", 8192) + `","expiresAt":"2026-01-01T00:00:00Z"}`,
		"digests":         `{"expectedSha256":"` + strings.Repeat("a", 64) + `","actualSha256":"` + strings.Repeat("b", 64) + `","tokens":12}`,
		"null":            `null`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := CheckAuditEntryContent(contentEntry(details)); err != nil {
				t.Fatalf("a legitimate entry was refused: %v", err)
			}
		})
	}
}

func TestCheckAuditEntryContentRefusesContent(t *testing.T) {
	long := strings.Repeat("x", 2049)
	for name, details := range map[string]string{
		"prompt":                  `{"prompt":"summarize the contract"}`,
		"result nested":           `{"request":{"result":{"rows":[1]}}}`,
		"response in array":       `{"steps":[{"Response":"hello"}]}`,
		"record content":          `{"record":"alice likes tea"}`,
		"spelling variants":       `{"Query_Text":"select *"}`,
		"credential":              `{"apiKey":"abc"}`,
		"long free text":          `{"note":"` + long + `"}`,
		"oversized reason":        `{"reason":"` + strings.Repeat("r", 8193) + `"}`,
		"oversized details":       `{"ids":["` + strings.Repeat("i", MaxAuditDetailsBytes) + `"]}`,
		"not json":                `not json`,
		"long text under reason2": `{"reasoning":"` + long + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := CheckAuditEntryContent(contentEntry(details)); err == nil {
				t.Fatalf("content was accepted in %s", details[:min(len(details), 80)])
			}
		})
	}
}
