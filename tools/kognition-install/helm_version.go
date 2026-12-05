// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

const supportedHelmMajor = 3

// helmVersionCommand reports `helm version --short`; tests replace it.
type helmVersionCommand func(ctx context.Context, helm string) (string, error)

func runHelmVersion(ctx context.Context, helm string) (string, error) {
	output, err := exec.CommandContext(ctx, helm, "version", "--short").Output()
	return string(output), err
}

// ensureSupportedHelm refuses a Helm major version the installation flow has not
// been qualified with, before any claim, namespace or state is created.
func ensureSupportedHelm(ctx context.Context, helm string, version helmVersionCommand) error {
	output, err := version(ctx, helm)
	if err != nil {
		return fmt.Errorf("cannot determine the Helm version: %w", err)
	}
	return checkHelmVersion(output)
}

func checkHelmVersion(output string) error {
	version := strings.TrimSpace(output)
	major, ok := strings.CutPrefix(version, "v")
	if ok {
		major, _, _ = strings.Cut(major, ".")
	}
	number, err := strconv.Atoi(major)
	if !ok || err != nil || number < 0 {
		return fmt.Errorf("cannot parse the Helm version %q; Kognition installation requires Helm %d", version, supportedHelmMajor)
	}
	if number != supportedHelmMajor {
		return fmt.Errorf("unsupported Helm %s: Kognition installation requires Helm %d (Helm 4 changed --post-renderer to name a plugin, which the installer's post-renderer does not use); install Helm %d and put it first on PATH", version, supportedHelmMajor, supportedHelmMajor)
	}
	return nil
}
