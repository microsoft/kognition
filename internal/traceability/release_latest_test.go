// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package traceability

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// `latest` is what an unpinned pull resolves to. Only a final release may move it, and only forward: a backport
// (0.1.1 after 0.2.0) or a re-run of an old release must not take it back. The decision is a script, so it is run.
func TestReleaseLatestMovesOnlyForwardAndOnlyForFinalReleases(test *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		test.Skip("bash is not available")
	}
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	script, err := os.ReadFile(filepath.Join(root, ".github", "scripts", "release-latest.sh"))
	if err != nil {
		test.Fatal(err)
	}
	for _, scenario := range []struct {
		name, tag, existing, want string
	}{
		{"first final release", "0.1.0", "", "true"},
		{"prerelease", "0.1.0-rc.1", "", "false"},
		{"prerelease newer than every final release", "1.0.0-rc.1", "v0.9.0", "false"},
		{"newest final release", "0.2.0", "v0.1.0", "true"},
		{"re-run of the newest release", "0.2.0", "v0.1.0\nv0.2.0", "true"},
		{"backport after a newer release", "0.1.1", "v0.1.0\nv0.2.0", "false"},
		{"re-run of an older release", "0.1.0", "v0.1.0\nv0.2.0", "false"},
		{"versions compare as numbers", "0.10.0", "v0.9.0", "true"},
		{"older than a double-digit version", "0.9.0", "v0.10.0", "false"},
		{"prereleases of a newer version do not count", "0.2.0", "v0.3.0-rc.1\nv0.1.0", "true"},
		{"refs as the API returns them", "0.3.0", "refs/tags/v0.2.0", "true"},
		{"other tags are ignored", "0.2.0", "tutorial-2026-11-14\nv0.1.0", "true"},
		{"empty lines are ignored", "0.2.0", "\n\nv0.1.0\n", "true"},
	} {
		arguments := append([]string{"-s", "--", scenario.tag}, strings.Fields(scenario.existing)...)
		command := exec.Command(bash, arguments...)
		command.Stdin = strings.NewReader(string(script))
		output, err := command.CombinedOutput()
		if err != nil {
			test.Errorf("%s: %v: %s", scenario.name, err, output)
			continue
		}
		if got := strings.TrimSpace(string(output)); got != scenario.want {
			test.Errorf("%s: latest for %s given %q = %q, want %q", scenario.name, scenario.tag, scenario.existing, got, scenario.want)
		}
	}
}
