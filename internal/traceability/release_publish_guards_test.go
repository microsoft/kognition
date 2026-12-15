// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package traceability

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// A real publish pushes images, moves tags and creates a release, so it must come from a reviewed ref, and two
// publishes must not interleave (two final tags racing would let the older one win `latest`). Dry runs stay free to
// run side by side.
func TestRealPublishComesFromAReviewedRefAndNeverInterleaves(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		test.Fatal(err)
	}
	var workflow struct {
		Concurrency struct {
			Group            string `json:"group"`
			CancelInProgress bool   `json:"cancel-in-progress"`
		} `json:"concurrency"`
		Jobs map[string]struct {
			Steps []struct {
				ID  string `json:"id"`
				Run string `json:"run"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(contents, &workflow); err != nil {
		test.Fatal(err)
	}
	if !strings.Contains(workflow.Concurrency.Group, "release-publish") || !strings.Contains(workflow.Concurrency.Group, "github.run_id") {
		test.Errorf("the concurrency group must serialise publishes and keep dry runs apart: %q", workflow.Concurrency.Group)
	}
	if workflow.Concurrency.CancelInProgress {
		test.Error("a publish in progress must never be cancelled by a newer one")
	}
	found := false
	for _, step := range workflow.Jobs["resolve-tag"].Steps {
		if step.ID != "t" {
			continue
		}
		found = true
		for _, want := range []string{
			`"$dry_run" != true`, `"$GITHUB_REF" != refs/heads/main`, `"$GITHUB_REF" != refs/tags/v*`, "a real publish runs from",
		} {
			if !strings.Contains(step.Run, want) {
				test.Errorf("resolve-tag does not refuse a real publish from an arbitrary ref (missing %q)", want)
			}
		}
		if strings.Index(step.Run, "a real publish runs from") > strings.Index(step.Run, `>> "$GITHUB_OUTPUT"`) {
			test.Error("the ref check must run before anything is written to the job outputs")
		}
	}
	if !found {
		test.Fatal("resolve-tag no longer has its step")
	}
}
