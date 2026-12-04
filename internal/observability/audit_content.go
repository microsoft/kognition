// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package observability

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	// MaxAuditDetailsBytes bounds an entry's details. An entry holds identifiers
	// and digests, so a large details object is a sign of content.
	MaxAuditDetailsBytes = 64 * 1024
	// maxAuditTextBytes bounds any string outside the justification fields.
	maxAuditTextBytes = 2048
	// maxAuditJustificationBytes bounds the text a reviewer or the system wrote to
	// justify a decision.
	maxAuditJustificationBytes = 8192
)

// justificationKeys are the only detail fields that may hold free text a person or
// the system wrote (ADR-0033, decision 8). They are visible to every holder of the
// evidence class, so they are bounded and documented.
var justificationKeys = map[string]bool{"reason": true, "decidedby": true}

// contentKeys name what the evidence class must never carry: prompts, results,
// record content and credentials. Matching ignores case, underscores and hyphens.
var contentKeys = map[string]bool{
	"prompt": true, "prompts": true, "completion": true, "completions": true,
	"response": true, "responses": true, "result": true, "results": true,
	"output": true, "outputs": true, "content": true, "contents": true,
	"messages": true, "input": true, "inputs": true, "body": true, "payload": true,
	"arguments": true, "parameters": true, "query": true, "querytext": true,
	"text": true, "record": true, "records": true, "data": true,
	"secret": true, "secrets": true, "password": true, "token": true, "apikey": true,
}

// CheckAuditEntryContent reports whether an entry's details carry content the
// audit evidence must not hold. Entries hold identifiers, digests, counts, reason
// codes and bounded justification text; none holds a prompt, a result or record
// content. The projector applies this to every entry it copies, and the writers'
// tests apply it to every entry they write, so a new writer that records content
// fails a test instead of reaching an auditor.
func CheckAuditEntryContent(entry AuditEntry) error {
	if len(entry.Details) == 0 {
		return nil
	}
	if len(entry.Details) > MaxAuditDetailsBytes {
		return fmt.Errorf("audit entry %q details are %d bytes; the limit is %d", entry.ID, len(entry.Details), MaxAuditDetailsBytes)
	}
	decoder := json.NewDecoder(bytes.NewReader(entry.Details))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return fmt.Errorf("audit entry %q details are not JSON: %w", entry.ID, err)
	}
	return checkContentValue(entry.ID, "details", value, false)
}

func checkContentValue(id, path string, value any, justification bool) error {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			normalized := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(key))
			if contentKeys[normalized] {
				return fmt.Errorf("audit entry %q carries content in %s.%s", id, path, key)
			}
			if err := checkContentValue(id, path+"."+key, child, justificationKeys[normalized]); err != nil {
				return err
			}
		}
	case []any:
		for index, child := range typed {
			if err := checkContentValue(id, fmt.Sprintf("%s[%d]", path, index), child, justification); err != nil {
				return err
			}
		}
	case string:
		limit := maxAuditTextBytes
		if justification {
			limit = maxAuditJustificationBytes
		}
		if len(typed) > limit {
			return fmt.Errorf("audit entry %q has a %d byte string at %s; the limit is %d", id, len(typed), path, limit)
		}
	}
	return nil
}
