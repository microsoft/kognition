// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package traceability

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

type scanWorkflow struct {
	Jobs map[string]struct {
		Strategy struct {
			Matrix struct {
				Include []map[string]string `json:"include"`
			} `json:"matrix"`
		} `json:"strategy"`
		Steps []struct {
			Name string            `json:"name"`
			Uses string            `json:"uses"`
			With map[string]string `json:"with"`
			Env  map[string]string `json:"env"`
		} `json:"steps"`
	} `json:"jobs"`
}

func loadScanWorkflow(test *testing.T, name string) scanWorkflow {
	test.Helper()
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(root, ".github", "workflows", name))
	if err != nil {
		test.Fatal(err)
	}
	var workflow scanWorkflow
	if err := yaml.Unmarshal(contents, &workflow); err != nil {
		test.Fatal(err)
	}
	return workflow
}

// The image scan must look at exactly the images the release publishes, and it must not hide findings: no ignore
// file, and a fixable HIGH or CRITICAL vulnerability fails it.
func TestImageScanCoversEveryReleaseImageUnsuppressed(test *testing.T) {
	release := loadScanWorkflow(test, "release.yml")
	want := map[string]bool{}
	for _, entry := range release.Jobs["images"].Strategy.Matrix.Include {
		want["go:"+entry["target"]] = true
	}
	for _, entry := range release.Jobs["runtime-agent-image"].Strategy.Matrix.Include {
		want["runtime:"+entry["profile"]] = true
	}
	want["ingester"] = true

	scan := loadScanWorkflow(test, "image-scan.yml")
	job := scan.Jobs["scan"]
	got := map[string]bool{}
	for _, entry := range job.Strategy.Matrix.Include {
		switch entry["kind"] {
		case "go":
			got["go:"+entry["target"]] = true
		case "runtime":
			got["runtime:"+entry["profile"]] = true
		case "ingester":
			got["ingester"] = true
		default:
			test.Errorf("unknown scan entry %v", entry)
		}
	}
	missing, extra := difference(want, got), difference(got, want)
	if len(missing) != 0 || len(extra) != 0 {
		test.Errorf("the image scan has drifted from the release images: missing %v, unexpected %v", missing, extra)
	}

	gating, report := false, false
	scanned := map[string]bool{}
	for _, step := range job.Steps {
		if strings.HasPrefix(step.Uses, "docker/build-push-action@") {
			scanned[step.With["tags"]] = true
		}
	}
	for _, step := range job.Steps {
		if !strings.HasPrefix(step.Uses, "aquasecurity/trivy-action@") {
			continue
		}
		if _, ignored := step.Env["TRIVY_IGNOREFILE"]; ignored || step.With["trivyignores"] != "" {
			test.Errorf("%s suppresses findings; the scan must be unsuppressed", step.Name)
		}
		if step.With["scan-type"] != "image" || step.With["version"] != "v0.74.0" {
			test.Errorf("%s: scan-type %q, version %q", step.Name, step.With["scan-type"], step.With["version"])
		}
		if !scanned[step.With["image-ref"]] {
			test.Errorf("%s scans %q, which no build step produces", step.Name, step.With["image-ref"])
		}
		if step.With["exit-code"] == "1" {
			gating = true
			if step.With["severity"] != "HIGH,CRITICAL" || step.With["ignore-unfixed"] != "true" {
				test.Errorf("the gating scan must fail on fixable HIGH and CRITICAL findings: %v", step.With)
			}
		}
		if step.With["exit-code"] == "0" && step.With["ignore-unfixed"] == "false" {
			report = true
			// The report is what is kept as evidence, so it holds every severity, fixed or not.
			if step.With["severity"] != "UNKNOWN,LOW,MEDIUM,HIGH,CRITICAL" || step.With["format"] != "json" || step.With["output"] == "" {
				test.Errorf("the report must keep every finding as JSON: %v", step.With)
			}
		}
	}
	if !gating || !report {
		test.Errorf("want one gating scan and one full report (gating=%v, report=%v)", gating, report)
	}

	// No suppression anywhere, whatever the spelling: not in a step, a job, the workflow, or a default ignore file.
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "image-scan.yml"))
	if err != nil {
		test.Fatal(err)
	}
	for _, forbidden := range []string{"TRIVY_IGNOREFILE", "trivyignores", "trivy-config", "TRIVY_CONFIG", "skip-dirs", "skip-files"} {
		if strings.Contains(string(raw), forbidden) {
			test.Errorf("image-scan.yml mentions %s, which can hide findings", forbidden)
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".trivyignore")); err == nil {
		test.Error("a .trivyignore in the repository root would suppress findings in this scan")
	}
	// Dependencies age, so the scan must also run on a schedule, on demand, and when an image's inputs change.
	for _, trigger := range []string{"schedule:", "workflow_dispatch:", "pull_request:"} {
		if !strings.Contains(string(raw), "\n  "+trigger) {
			test.Errorf("image-scan.yml no longer has the %s trigger", strings.TrimSuffix(trigger, ":"))
		}
	}
}

func difference(left, right map[string]bool) []string {
	var result []string
	for key := range left {
		if !right[key] {
			result = append(result, key)
		}
	}
	sort.Strings(result)
	return result
}
