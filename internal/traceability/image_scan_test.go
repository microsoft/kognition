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
		RunsOn   string `json:"runs-on"`
		Strategy struct {
			Matrix struct {
				Name    []string            `json:"name"`
				Arch    []string            `json:"arch"`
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

// The release publishes linux/amd64 and linux/arm64, and a vulnerability that exists in only one of them is still a
// vulnerability in a published image, so every image is built and scanned for both. Each platform is built on a runner
// of its own architecture, so the scan reads what the release would run and not an emulated approximation.
func TestImageScanCoversBothReleasePlatformsOnNativeRunners(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	releaseRaw, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		test.Fatal(err)
	}
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		if !strings.Contains(string(releaseRaw), platform) {
			test.Errorf("release.yml no longer builds %s; revisit the platforms the image scan covers", platform)
		}
	}

	job := loadScanWorkflow(test, "image-scan.yml").Jobs["scan"]
	matrix := job.Strategy.Matrix
	if got := append([]string(nil), matrix.Arch...); len(got) != 2 || !(got[0] == "amd64" && got[1] == "arm64" || got[0] == "arm64" && got[1] == "amd64") {
		test.Errorf("the scan matrix must cover exactly amd64 and arm64, got %v", matrix.Arch)
	}
	// The images are the cross product of the name axis and the arch axis; the include list only describes each name.
	axis, described := map[string]bool{}, map[string]bool{}
	for _, name := range matrix.Name {
		axis[name] = true
	}
	for _, entry := range matrix.Include {
		described[entry["name"]] = true
	}
	if missing, extra := difference(axis, described), difference(described, axis); len(missing) != 0 || len(extra) != 0 {
		test.Errorf("the name axis and the include list disagree: no description for %v, no axis entry for %v", missing, extra)
	}
	if !strings.Contains(job.RunsOn, "matrix.arch") || !strings.Contains(job.RunsOn, "ubuntu-24.04-arm") {
		test.Errorf("each platform must build on a runner of its own architecture, got runs-on %q", job.RunsOn)
	}
	builds := 0
	for _, step := range job.Steps {
		if strings.HasPrefix(step.Uses, "docker/build-push-action@") {
			builds++
			if step.With["platforms"] != "linux/${{ matrix.arch }}" {
				test.Errorf("%s builds %q, want the platform of the matrix architecture", step.Name, step.With["platforms"])
			}
		}
		if strings.HasPrefix(step.Uses, "actions/upload-artifact@") && !strings.Contains(step.With["name"], "matrix.arch") {
			test.Errorf("the report artifact %q would collide between architectures", step.With["name"])
		}
		if strings.HasPrefix(step.Uses, "aquasecurity/trivy-action@") && step.With["output"] != "" && !strings.Contains(step.With["output"], "matrix.arch") {
			test.Errorf("the report file %q does not say which architecture it covers", step.With["output"])
		}
	}
	if builds != 3 {
		test.Errorf("want one build step per image kind, found %d", builds)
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
