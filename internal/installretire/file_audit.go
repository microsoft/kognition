// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package installretire

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// FileAudit keeps the latest record of a retirement in one file, replaced atomically, so the file always
// holds a complete record: the intent until the outcome replaces it.
type FileAudit struct{ Path string }

func (a FileAudit) Write(report *Report) error {
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the record: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(a.Path), ".retirement-*")
	if err != nil {
		return fmt.Errorf("create the record: %w", err)
	}
	name := temporary.Name()
	if _, err := temporary.Write(append(encoded, '\n')); err != nil {
		_ = temporary.Close()
		_ = os.Remove(name)
		return fmt.Errorf("write the record: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		_ = os.Remove(name)
		return fmt.Errorf("sync the record: %w", err)
	}
	if err := temporary.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("close the record: %w", err)
	}
	if err := os.Rename(name, a.Path); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("replace the record: %w", err)
	}
	return nil
}
