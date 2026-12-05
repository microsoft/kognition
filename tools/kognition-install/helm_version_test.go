// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestCheckHelmVersionAcceptsOnlyHelm3(t *testing.T) {
	for _, output := range []string{"v3.19.0+g3d8990f", "v3.14.4", " v3.0.0\n"} {
		if err := checkHelmVersion(output); err != nil {
			t.Fatalf("supported Helm %q refused: %v", output, err)
		}
	}
	for _, output := range []string{"v4.3.1+gc0d08d0", "v4.0.0", "v2.17.0", "v5.0.0"} {
		err := checkHelmVersion(output)
		if err == nil {
			t.Fatalf("unsupported Helm %q accepted", output)
		}
		if !strings.Contains(err.Error(), "Helm 3") || !strings.Contains(err.Error(), strings.TrimSpace(output)) {
			t.Fatalf("error for %q must name the supported major and the version found: %v", output, err)
		}
	}
	for _, output := range []string{"", "helm", "3.19.0", "vX.Y.Z", "v.1"} {
		if err := checkHelmVersion(output); err == nil {
			t.Fatalf("unparseable Helm version %q accepted", output)
		}
	}
}

func TestEnsureSupportedHelmReportsFailureToRunHelm(t *testing.T) {
	failure := errors.New("exec failed")
	err := ensureSupportedHelm(context.Background(), "helm", func(context.Context, string) (string, error) { return "", failure })
	if !errors.Is(err, failure) {
		t.Fatalf("version command failure not reported: %v", err)
	}
	if err := ensureSupportedHelm(context.Background(), "helm", func(context.Context, string) (string, error) { return "v3.19.0", nil }); err != nil {
		t.Fatal(err)
	}
	err = ensureSupportedHelm(context.Background(), "helm", func(context.Context, string) (string, error) { return "v4.3.1", nil })
	if err == nil || !strings.Contains(err.Error(), "--post-renderer") {
		t.Fatalf("Helm 4 refusal must explain the post-renderer incompatibility: %v", err)
	}
}
