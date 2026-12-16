// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package traceability

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

type releaseWorkflowFile struct {
	Concurrency struct {
		Group            string `json:"group"`
		Queue            string `json:"queue"`
		CancelInProgress bool   `json:"cancel-in-progress"`
	} `json:"concurrency"`
	Jobs map[string]struct {
		Outputs map[string]string `json:"outputs"`
		Steps   []struct {
			ID   string            `json:"id"`
			Name string            `json:"name"`
			If   string            `json:"if"`
			Env  map[string]string `json:"env"`
			Run  string            `json:"run"`
		} `json:"steps"`
	} `json:"jobs"`
}

func loadReleaseWorkflow(test *testing.T) (releaseWorkflowFile, map[string]interface{}) {
	test.Helper()
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		test.Fatal(err)
	}
	var workflow releaseWorkflowFile
	if err := yaml.Unmarshal(contents, &workflow); err != nil {
		test.Fatal(err)
	}
	var generic map[string]interface{}
	if err := yaml.Unmarshal(contents, &generic); err != nil {
		test.Fatal(err)
	}
	return workflow, generic
}

// runsGHRelease reports whether a run block invokes `gh release <verb>` as a command (any verb when it is empty), as
// opposed to mentioning it in a comment.
func runsGHRelease(run, verb string) bool {
	return regexp.MustCompile(`(?m)^\s*gh release ` + regexp.QuoteMeta(verb)).MatchString(run)
}

// snippet returns the part of a run block from the first line containing start to the line before the first one
// containing end, so that the shell a workflow really runs can be executed here.
func snippet(test *testing.T, run, start, end string) string {
	test.Helper()
	from := strings.Index(run, start)
	if from < 0 {
		test.Fatalf("the workflow no longer contains %q", start)
	}
	length := strings.Index(run[from:], end)
	if length < 0 {
		test.Fatalf("the workflow no longer contains %q after %q", end, start)
	}
	return run[from : from+length]
}

func runBash(test *testing.T, script string, environment ...string) (string, error) {
	test.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		test.Skip("bash is not available")
	}
	// Variables are set in the script, not the process environment, which a Windows-hosted bash may not inherit.
	var prefix strings.Builder
	for _, pair := range environment {
		name, value, _ := strings.Cut(pair, "=")
		prefix.WriteString("export " + name + "='" + value + "'\n")
	}
	command := exec.Command(bash, "-s")
	command.Stdin = strings.NewReader(prefix.String() + script)
	output, err := command.CombinedOutput()
	return strings.TrimSpace(string(output)), err
}

// A real publish pushes images, moves tags and creates a release, so it must come from a reviewed ref, and two
// publishes must not interleave (two final tags racing would let the older one win `latest`). Dry runs stay free to
// run side by side.
func TestRealPublishComesFromAReviewedRefAndNeverInterleaves(test *testing.T) {
	workflow, _ := loadReleaseWorkflow(test)
	if !strings.Contains(workflow.Concurrency.Group, "release-publish") || !strings.Contains(workflow.Concurrency.Group, "github.run_id") {
		test.Errorf("the concurrency group must serialise publishes and keep dry runs apart: %q", workflow.Concurrency.Group)
	}
	if workflow.Concurrency.CancelInProgress {
		test.Error("a publish in progress must never be cancelled by a newer one")
	}
	// By default only one run may wait, and a newer one replaces it: with three release tags in a row the middle
	// one would never publish.
	if workflow.Concurrency.Queue != "max" {
		test.Errorf("pending publishes must all be kept, queue = %q, want max", workflow.Concurrency.Queue)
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

// The release page and the images are built from GITHUB_SHA; `gh release create --target` is ignored when the tag
// exists, so a tag that points elsewhere would carry binaries of one commit and a source tag of another.
func TestRealPublishRefusesATagThatPointsAtAnotherCommit(test *testing.T) {
	workflow, _ := loadReleaseWorkflow(test)
	var run string
	for _, step := range workflow.Jobs["resolve-tag"].Steps {
		if step.ID == "t" {
			run = step.Run
		}
	}
	check := snippet(test, run, `if [[ "$dry_run" != true ]] && grep -qx`, "\nlatest=")
	const build = "1111111111111111111111111111111111111111"
	const other = "2222222222222222222222222222222222222222"
	for _, scenario := range []struct {
		name, dryRun, existing, tagged string
		fails                          bool
	}{
		{"a new tag", "false", "refs/tags/v0.1.0", build, false},
		{"no such tag yet", "false", "refs/tags/v0.0.9", other, false},
		{"the tag is on this commit (a tag push)", "false", "refs/tags/v0.2.0", build, false},
		{"the tag is on another commit", "false", "refs/tags/v0.2.0", other, true},
		{"a dry run does not care", "true", "refs/tags/v0.2.0", other, false},
	} {
		script := "set -euo pipefail\ngh() { echo \"$FAKE_TAGGED\"; }\n" +
			"tag=0.2.0 dry_run=$DRY_RUN existing=\"$EXISTING\" GITHUB_REPOSITORY=o/r GITHUB_SHA=" + build + "\n" + check + "\necho allowed\n"
		output, err := runBash(test, script, "DRY_RUN="+scenario.dryRun, "EXISTING="+scenario.existing, "FAKE_TAGGED="+scenario.tagged)
		if scenario.fails && (err == nil || strings.Contains(output, "allowed")) {
			test.Errorf("%s: a publish from %s over a tag at %s was allowed: %s", scenario.name, build[:4], scenario.tagged[:4], output)
		}
		if !scenario.fails && (err != nil || !strings.Contains(output, "allowed")) {
			test.Errorf("%s: wrongly refused: %v: %s", scenario.name, err, output)
		}
	}
}

// "Re-run failed jobs" keeps the outputs of the jobs that succeeded, so a retried image or release job would reuse
// the `latest` decided in the first attempt, possibly after a newer release moved on. A job that uses that decision
// must therefore refuse to run in a later attempt than resolve-tag did.
func TestRetriedPublishingJobsDoNotReuseAStaleLatestDecision(test *testing.T) {
	workflow, generic := loadReleaseWorkflow(test)
	if workflow.Jobs["resolve-tag"].Outputs["attempt"] != "${{ github.run_attempt }}" {
		test.Errorf("resolve-tag must record the attempt it ran in, outputs = %v", workflow.Jobs["resolve-tag"].Outputs)
	}
	jobs, _ := generic["jobs"].(map[string]interface{})
	guarded := 0
	for name, job := range jobs {
		serialised, _ := json.Marshal(job)
		if name == "resolve-tag" || !strings.Contains(string(serialised), "outputs.latest") {
			continue
		}
		guarded++
		steps := workflow.Jobs[name].Steps
		if len(steps) == 0 {
			test.Fatalf("%s has no steps", name)
		}
		guard := steps[0]
		if guard.If != "needs.resolve-tag.outputs.dry_run != 'true'" ||
			guard.Env["ATTEMPT"] != "${{ needs.resolve-tag.outputs.attempt }}" || guard.Env["CURRENT"] != "${{ github.run_attempt }}" {
			test.Errorf("%s uses the latest decision, so its first step must refuse a stale one: %+v", name, guard)
			continue
		}
		for attempt, current := range map[string]string{"1": "1", "2": "2", "3": "3"} {
			if output, err := runBash(test, "set -euo pipefail\n"+guard.Run+"\necho allowed\n", "ATTEMPT="+attempt, "CURRENT="+current); err != nil || !strings.Contains(output, "allowed") {
				test.Errorf("%s: a job in the same attempt (%s) was refused: %v: %s", name, attempt, err, output)
			}
		}
		if output, err := runBash(test, "set -euo pipefail\n"+guard.Run+"\necho allowed\n", "ATTEMPT=1", "CURRENT=2"); err == nil || strings.Contains(output, "allowed") {
			test.Errorf("%s: a retried job reused the first attempt's decision: %s", name, output)
		}
	}
	if guarded < 4 {
		test.Errorf("only %d jobs use the latest decision (want the three image jobs and release)", guarded)
	}
}

// A prerelease is marked by the tag's suffix, not by whether it may be `latest`: a final backport (0.1.1 after 0.2.0)
// is neither latest nor a prerelease.
func TestReleaseFlagsFollowTheTagSuffixAndLatestEligibility(test *testing.T) {
	workflow, _ := loadReleaseWorkflow(test)
	var run string
	for _, step := range workflow.Jobs["release"].Steps {
		if strings.Contains(step.Run, "gh release create") {
			run = step.Run
		}
	}
	flags := snippet(test, run, "flags=()", "cat > notes.md")
	for _, scenario := range []struct{ tag, latest, want string }{
		{"0.2.0", "true", "--latest"},
		{"0.1.1", "false", "--latest=false"},
		{"0.2.0-rc.1", "false", "--prerelease --latest=false"},
		{"0.3.0-rc-1", "false", "--prerelease --latest=false"},
	} {
		output, err := runBash(test, "set -euo pipefail\n"+flags+"\necho \"${flags[*]}\"\n", "TAG="+scenario.tag, "LATEST="+scenario.latest)
		if err != nil || output != scenario.want {
			test.Errorf("%s (latest=%s): flags = %q (%v), want %q", scenario.tag, scenario.latest, output, err, scenario.want)
		}
	}
}
