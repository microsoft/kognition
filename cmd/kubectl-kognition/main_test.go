// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/kognition-ai/kognition/cmd/kognitionctl/cmd"
)

// `kubectl kognition auth can-i` must behave exactly like `kognitionctl auth can-i`:
// a denied check has already printed its answer, so the exit is silent (review of #65).
func TestRunStaysSilentForADeniedAccessCheck(t *testing.T) {
	var stderr bytes.Buffer
	pluginCalls := 0
	code := run(func() { pluginCalls++ }, func() error { return fmt.Errorf("denied: %w", cmd.ErrAccessDenied) }, &stderr)
	if code != 1 || stderr.Len() != 0 || pluginCalls != 1 {
		t.Fatalf("code = %d, stderr = %q, plugin calls = %d; want exit 1, no message and plugin mode set", code, stderr.String(), pluginCalls)
	}
}

func TestRun(t *testing.T) {
	var stderr bytes.Buffer
	pluginCalls := 0
	if code := run(func() { pluginCalls++ }, func() error { return nil }, &stderr); code != 0 || pluginCalls != 1 || stderr.Len() != 0 {
		t.Fatalf("success = code %d, plugin calls %d, stderr %q", code, pluginCalls, stderr.String())
	}
	if code := run(func() { pluginCalls++ }, func() error { return errors.New("command failed") }, &stderr); code != 1 || pluginCalls != 2 || stderr.String() != "command failed\n" {
		t.Fatalf("failure = code %d, plugin calls %d, stderr %q", code, pluginCalls, stderr.String())
	}
}
