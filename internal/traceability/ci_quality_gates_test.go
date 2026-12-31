// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package traceability

import (
	"fmt"
	"go/version"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestReleaseGoToolchainIncludesSecurityFixes(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	for _, path := range []string{"go.mod", "Dockerfile", "runtime/ingester/Dockerfile", "e2e/sg08-provider.Dockerfile"} {
		test.Run(path, func(test *testing.T) {
			body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
			if err != nil {
				test.Fatal(err)
			}
			pattern := `golang:([0-9]+\.[0-9]+\.[0-9]+)-alpine@`
			if path == "go.mod" {
				pattern = `(?m)^go ([0-9]+\.[0-9]+\.[0-9]+)$`
			}
			match := regexp.MustCompile(pattern).FindStringSubmatch(string(body))
			if len(match) != 2 || !version.IsValid("go"+match[1]) || version.Compare("go"+match[1], "go1.26.12") < 0 {
				test.Fatal("release toolchain must include the Go 1.26.12 security fixes (the five fixable standard-library HIGH advisories CVE-2026-97044, -97047, -97048, -97049 and -97053)")
			}
		})
	}
}

func TestReleaseImagesPinBasesAndCrossCompileGo(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	pinned := regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	for _, path := range []string{"Dockerfile", "runtime/agent/Dockerfile", "runtime/ingester/Dockerfile"} {
		test.Run(path, func(test *testing.T) {
			body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
			if err != nil {
				test.Fatal(err)
			}
			stages := map[string]bool{}
			for _, line := range strings.Split(string(body), "\n") {
				fields := strings.Fields(line)
				if len(fields) < 2 || !strings.EqualFold(fields[0], "FROM") {
					continue
				}
				image := fields[1]
				if strings.HasPrefix(image, "--platform=") && len(fields) > 2 {
					image = fields[2]
				}
				if !stages[strings.ToLower(image)] && !pinned.MatchString(image) {
					test.Errorf("release base is not digest-pinned: %s", line)
				}
				if len(fields) >= 4 && strings.EqualFold(fields[len(fields)-2], "AS") {
					stages[strings.ToLower(fields[len(fields)-1])] = true
				}
			}
			if path != "runtime/agent/Dockerfile" {
				for _, contract := range []string{"FROM --platform=$BUILDPLATFORM golang:", "ARG TARGETOS", "ARG TARGETARCH", "GOOS=$TARGETOS", "GOARCH=$TARGETARCH"} {
					if !strings.Contains(string(body), contract) {
						test.Errorf("Go release builder is missing target-platform contract %q", contract)
					}
				}
			}
		})
	}
}

func TestPythonReleaseFeedsRequireTLSWithoutPersistingConfiguration(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	for _, path := range []string{"runtime/agent/Dockerfile", "runtime/ingester/Dockerfile"} {
		test.Run(path, func(test *testing.T) {
			body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
			if err != nil {
				test.Fatal(err)
			}
			text := string(body)
			if !strings.Contains(text, "ARG PIP_INDEX_URL=https://pypi.org/simple") || !strings.Contains(text, `case "$PIP_INDEX_URL" in https://*)`) {
				test.Fatal("release package feed must retain the verified public default and require HTTPS")
			}
			if !strings.Contains(text, "https://deb.debian.org") || !strings.Contains(text, "apt-get update --error-on=any") {
				test.Error("OS update indexes must use verified HTTPS and fail on incomplete downloads")
			}
			if !strings.Contains(text, "python -m pip uninstall --yes pip") {
				test.Error("release runtime must remove the build-only installer and its vendored dependencies")
			}
			for _, forbidden := range []string{"ENV PIP_INDEX_URL", "--trusted-host", "PIP_TRUSTED_HOST", "packagefeedproxy.microsoft.io"} {
				if strings.Contains(text, forbidden) {
					test.Errorf("release recipe persists, hardcodes or weakens package feed configuration: %s", forbidden)
				}
			}
		})
	}
}

func TestWorkflowActionsArePinnedToFullLengthCommitSHAs(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.y*ml"))
	if err != nil || len(files) == 0 {
		test.Fatalf("no workflows found: %v", err)
	}
	pinned := regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_./-]+@[0-9a-f]{40}$`)
	for _, file := range files {
		contents, err := os.ReadFile(file)
		if err != nil {
			test.Fatal(err)
		}
		var workflow struct {
			Jobs map[string]struct {
				Uses  string `json:"uses"`
				Steps []struct {
					Uses string `json:"uses"`
				} `json:"steps"`
			} `json:"jobs"`
		}
		if err := yaml.Unmarshal(contents, &workflow); err != nil {
			test.Fatalf("%s: %v", filepath.Base(file), err)
		}
		for name, job := range workflow.Jobs {
			references := []string{job.Uses}
			for _, step := range job.Steps {
				references = append(references, step.Uses)
			}
			for _, reference := range references {
				// Local actions and docker:// images are not resolved through a mutable tag on GitHub.
				if reference == "" || strings.HasPrefix(reference, "./") {
					continue
				}
				if !pinned.MatchString(reference) {
					test.Errorf("%s job %s uses mutable action reference %q; pin it to a full-length commit SHA", filepath.Base(file), name, reference)
				}
			}
		}
	}
}

// An unauthenticated pull from Docker Hub is rate limited per runner address, and a shared runner pool shares that
// budget: service containers are pulled before any step runs, so when the limit is hit the whole job fails without
// executing a test. A service or job container therefore names its registry and a digest, which also makes the image
// the tests run against reproducible and checks the bytes whatever mirror served them.
func TestWorkflowContainerImagesArePinnedAndAvoidAnonymousDockerHub(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.y*ml"))
	if err != nil || len(files) == 0 {
		test.Fatalf("no workflows found: %v", err)
	}
	pinned := regexp.MustCompile(`^([a-z0-9-]+(\.[a-z0-9-]+)+|localhost)(:[0-9]+)?/[a-z0-9._/-]+(:[A-Za-z0-9_.-]+)?@sha256:[0-9a-f]{64}$`)
	dockerHub := []string{"docker.io/", "index.docker.io/", "registry-1.docker.io/"}
	for _, file := range files {
		contents, err := os.ReadFile(file)
		if err != nil {
			test.Fatal(err)
		}
		var workflow struct {
			Jobs map[string]struct {
				Container interface{} `json:"container"`
				Services  map[string]struct {
					Image string `json:"image"`
				} `json:"services"`
			} `json:"jobs"`
		}
		if err := yaml.Unmarshal(contents, &workflow); err != nil {
			test.Fatalf("%s: %v", filepath.Base(file), err)
		}
		for name, job := range workflow.Jobs {
			images := map[string]string{}
			for service, definition := range job.Services {
				images["service "+service] = definition.Image
			}
			switch container := job.Container.(type) {
			case string:
				images["container"] = container
			case map[string]interface{}:
				image, _ := container["image"].(string)
				images["container"] = image
			}
			for what, image := range images {
				if strings.Contains(image, "${{") {
					continue
				}
				anonymous := false
				for _, prefix := range dockerHub {
					anonymous = anonymous || strings.HasPrefix(image, prefix)
				}
				if anonymous || !pinned.MatchString(image) {
					test.Errorf("%s job %s %s uses %q; name a registry other than anonymous Docker Hub and pin a sha256 digest", filepath.Base(file), name, what, image)
				}
			}
		}
	}
}

func TestCISecurityScannerPinsReviewedVersion(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		test.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Uses string            `json:"uses"`
				With map[string]string `json:"with"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(contents, &workflow); err != nil {
		test.Fatal(err)
	}
	for _, step := range workflow.Jobs["security"].Steps {
		if !strings.HasPrefix(step.Uses, "aquasecurity/trivy-action@") {
			continue
		}
		if step.With["version"] != "v0.74.0" || step.With["scanners"] != "vuln,secret,misconfig" || step.With["exit-code"] != "1" {
			test.Fatalf("scanner version or strict failure contract drifted: %+v", step.With)
		}
		return
	}
	test.Fatal("required repository security scanner missing")
}

// A failing scan used to end the security job, so the scans after it never ran and could hide new findings.
func TestCISecurityScansRunAfterAnEarlierFailure(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		test.Fatal(err)
	}
	type ciStep struct {
		Name string `json:"name"`
		Uses string `json:"uses"`
		If   string `json:"if"`
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []ciStep `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(contents, &workflow); err != nil {
		test.Fatal(err)
	}
	steps := workflow.Jobs["security"].Steps
	first := slices.IndexFunc(steps, func(step ciStep) bool { return strings.HasPrefix(step.Uses, "golang/govulncheck-action@") })
	if first < 0 || first == len(steps)-1 {
		test.Fatal("security job no longer starts its scans with govulncheck")
	}
	for _, step := range steps[first+1:] {
		if step.If != "${{ !cancelled() }}" {
			test.Errorf("step %q is skipped when an earlier scan fails", step.Name+step.Uses)
		}
	}
}

type dispatchTrigger struct {
	Dispatch struct {
		Inputs map[string]struct {
			Default interface{} `json:"default"`
		} `json:"inputs"`
	} `json:"workflow_dispatch"`
}

// A manual dispatch is a dry run unless it says otherwise, and in a dry run nothing may log in to a registry or
// push: a dispatch that published (the `latest` tag included) was the only way to try the workflow before.
func TestReleaseDispatchIsADryRunThatNeverPublishes(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		test.Fatal(err)
	}
	var workflow struct {
		// YAML reads the unquoted key `on` as the boolean true, which sigs.k8s.io/yaml spells "true".
		On   dispatchTrigger `json:"on"`
		True dispatchTrigger `json:"true"`
		Jobs map[string]struct {
			Steps []struct {
				Name string            `json:"name"`
				If   string            `json:"if"`
				Uses string            `json:"uses"`
				With map[string]string `json:"with"`
				Run  string            `json:"run"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(contents, &workflow); err != nil {
		test.Fatal(err)
	}
	inputs := workflow.On.Dispatch.Inputs
	if len(inputs) == 0 {
		inputs = workflow.True.Dispatch.Inputs
	}
	if dryRun, ok := inputs["dry_run"]; !ok || dryRun.Default != true {
		test.Fatalf("dry_run input = %+v, want one that defaults to true", dryRun)
	}
	const dry = "needs.resolve-tag.outputs.dry_run"
	checked := 0
	for name, job := range workflow.Jobs {
		for _, step := range job.Steps {
			label := name + " / " + step.Name + step.Uses
			switch {
			case strings.HasPrefix(step.Uses, "docker/login-action"),
				strings.Contains(step.Run, "helm push"), strings.Contains(step.Run, "helm registry login"):
				checked++
				if !strings.Contains(step.If, dry) || !strings.Contains(step.If, "!= 'true'") {
					test.Errorf("%s logs in or pushes but is not skipped in a dry run (if: %q)", label, step.If)
				}
			case strings.HasPrefix(step.Uses, "docker/build-push-action"):
				checked++
				for _, key := range []string{"push", "provenance", "sbom"} {
					if !strings.Contains(step.With[key], dry) {
						test.Errorf("%s: %s = %q does not depend on the dry run", label, key, step.With[key])
					}
				}
				if !strings.Contains(step.With["outputs"], "cacheonly") {
					test.Errorf("%s: a dry run must not export the image (outputs = %q)", label, step.With["outputs"])
				}
			case strings.Contains(step.Name, "Verify exact"):
				checked++
				if !strings.Contains(step.If, dry) {
					test.Errorf("%s needs a pushed digest but is not skipped in a dry run", label)
				}
			}
		}
	}
	if checked < 10 {
		test.Fatalf("only %d publishing steps were found; the test no longer sees the workflow", checked)
	}
}

// Every pushed image tag lives under the chart's repository name (kognition-<x>). A second, unprefixed name would claim
// a generic package such as ghcr.io/microsoft/tool-gateway, which can already exist with another owner and then fails
// the whole publish with permission_denied.
func TestReleaseImagesAreOnlyPushedUnderTheirKognitionRepository(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		test.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Uses string            `json:"uses"`
				With map[string]string `json:"with"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(contents, &workflow); err != nil {
		test.Fatal(err)
	}
	checked := 0
	for name, job := range workflow.Jobs {
		for _, step := range job.Steps {
			if !strings.HasPrefix(step.Uses, "docker/build-push-action@") || step.With["push"] == "" {
				continue
			}
			for _, line := range strings.Split(step.With["tags"], "\n") {
				if strings.TrimSpace(line) == "" {
					continue
				}
				checked++
				if strings.Contains(line, "matrix.name") {
					test.Errorf("%s pushes an unprefixed image name: %q", name, strings.TrimSpace(line))
				}
			}
		}
	}
	if checked < 4 {
		test.Fatalf("only %d image tags were found; the test no longer sees the workflow", checked)
	}
}

// `latest` is what an unpinned pull resolves to, so only a final release may move it: a prerelease such as 0.1.0-rc.1
// must not. Every build step must gate each `latest` tag on the resolve-tag output, and that output must be false
// for any tag with a prerelease part.
func TestOnlyAFinalReleaseMovesLatest(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		test.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Outputs     map[string]string `json:"outputs"`
			Permissions map[string]string `json:"permissions"`
			Steps       []struct {
				ID   string            `json:"id"`
				Uses string            `json:"uses"`
				With map[string]string `json:"with"`
				Run  string            `json:"run"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(contents, &workflow); err != nil {
		test.Fatal(err)
	}
	resolve := workflow.Jobs["resolve-tag"]
	if resolve.Outputs["latest"] != "${{ steps.t.outputs.latest }}" {
		test.Errorf("resolve-tag must expose a latest output, has %q", resolve.Outputs["latest"])
	}
	// The decision is the script that TestReleaseLatestMovesOnlyForwardAndOnlyForFinalReleases runs. Here: the job
	// must call it with the tags that exist (and fail rather than guess if they cannot be listed), and publish its answer.
	checkedOut := false
	for _, step := range resolve.Steps {
		checkedOut = checkedOut || strings.HasPrefix(step.Uses, "actions/checkout@")
		if step.ID != "t" {
			continue
		}
		for _, want := range []string{
			`existing="$(gh api "repos/$GITHUB_REPOSITORY/git/matching-refs/tags/v" --paginate --jq '.[].ref')"`,
			// The API rejects a "tags/<name>" ref with 422; only the full ref or the bare name resolves.
			`tagged="$(gh api "repos/$GITHUB_REPOSITORY/commits/refs/tags/v$tag" --jq .sha)"`,
			`latest="$(bash .github/scripts/release-latest.sh "$tag" $existing)"`,
			`"latest=$latest" >> "$GITHUB_OUTPUT"`,
		} {
			if !strings.Contains(step.Run, want) {
				test.Errorf("resolve-tag does not decide latest from the existing tags (missing %q)", want)
			}
		}
	}
	if !checkedOut || resolve.Permissions["contents"] != "read" {
		test.Errorf("resolve-tag needs the script (checkout) and read access to list tags: checkout=%v permissions=%v", checkedOut, resolve.Permissions)
	}
	const gate = "needs.resolve-tag.outputs.latest == 'true'"
	checked := 0
	for name, job := range workflow.Jobs {
		for _, step := range job.Steps {
			if !strings.HasPrefix(step.Uses, "docker/build-push-action@") {
				continue
			}
			for _, line := range strings.Split(step.With["tags"], "\n") {
				if !strings.Contains(line, ":latest") {
					continue
				}
				checked++
				if !strings.Contains(line, gate) {
					test.Errorf("%s: a latest tag is not gated on a final release: %q", name, strings.TrimSpace(line))
				}
			}
		}
	}
	if checked < 3 {
		test.Fatalf("only %d latest tags were found; the test no longer sees the workflow", checked)
	}
}

// The tag becomes a Docker tag and a Helm chart version. Helm rejects what is not SemVer, but only after the images
// were pushed and `latest` moved, so the first job must reject every non-SemVer tag.
func TestReleaseTagMustBeStrictSemVer(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		test.Fatal(err)
	}
	var workflow struct {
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
	var pattern string
	for _, step := range workflow.Jobs["resolve-tag"].Steps {
		if step.ID != "t" {
			continue
		}
		for _, line := range strings.Split(step.Run, "\n") {
			if _, after, found := strings.Cut(line, `"$tag" =~ `); found {
				pattern = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(after), "]]; then"))
			}
		}
	}
	if pattern == "" {
		test.Fatal("resolve-tag no longer validates the tag with a regular expression")
	}
	expression, err := regexp.Compile(pattern)
	if err != nil {
		test.Fatalf("tag pattern %q: %v", pattern, err)
	}
	for _, valid := range []string{"0.1.0", "1.20.300", "0.1.0-rc.1", "0.1.0-rc-1", "0.0.0-dryrun.2", "1.0.0-0", "1.0.0-alpha.beta.1", "1.0.0-0a"} {
		if !expression.MatchString(valid) {
			test.Errorf("valid SemVer %q is rejected", valid)
		}
	}
	for _, invalid := range []string{"0.1", "01.1.0", "1.01.0", "1.0.01", "0.1.0-", "0.1.0-rc..1", "0.1.0-rc.", "0.1.0-.rc", "0.1.0-01", "0.1.0-rc.01", "0.1.0+build", "v0.1.0", "0.1.0-rc_1", "latest", "0.1.0\n"} {
		if expression.MatchString(invalid) {
			test.Errorf("invalid SemVer %q is accepted", invalid)
		}
	}
}

// The chart job must test with the Helm that CI tests with (error text differs between versions, and a dry run on
// 3.16 showed three regression failures), must fail when either regression suite fails (a PowerShell step reports
// only its last command's exit code), and must be able to keep the packages, which live in a hidden directory.
func TestReleaseChartJobGatesOnItsOwnTests(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	type steps struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string            `json:"name"`
				Uses string            `json:"uses"`
				With map[string]string `json:"with"`
				Run  string            `json:"run"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	load := func(name string) steps {
		contents, err := os.ReadFile(filepath.Join(root, ".github", "workflows", name))
		if err != nil {
			test.Fatal(err)
		}
		var workflow steps
		if err := yaml.Unmarshal(contents, &workflow); err != nil {
			test.Fatal(err)
		}
		return workflow
	}
	ciHelm := ""
	for _, job := range load("ci.yml").Jobs {
		for _, step := range job.Steps {
			if strings.HasPrefix(step.Uses, "azure/setup-helm@") {
				ciHelm = step.With["version"]
			}
		}
	}
	if ciHelm == "" {
		test.Fatal("ci.yml no longer pins a Helm version")
	}
	seen := map[string]bool{}
	for _, step := range load("release.yml").Jobs["helm-chart"].Steps {
		switch {
		case strings.HasPrefix(step.Uses, "azure/setup-helm@"):
			seen["helm"] = true
			if step.With["version"] != ciHelm {
				test.Errorf("release pins Helm %q, CI pins %q", step.With["version"], ciHelm)
			}
		case strings.Contains(step.Run, "helm-regression-tests.ps1"):
			seen["suites"] = true
			lines := strings.Split(strings.TrimSpace(step.Run), "\n")
			suites := 0
			for index, line := range lines {
				if !strings.Contains(line, "helm-regression-tests.ps1") {
					continue
				}
				suites++
				if index+1 >= len(lines) || strings.TrimSpace(lines[index+1]) != "if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }" {
					test.Errorf("the suite on line %d is not followed by its own exit-code guard:\n%s", index+1, step.Run)
				}
			}
			if suites != 2 {
				test.Errorf("found %d regression suites, want 2", suites)
			}
		case strings.HasPrefix(step.Uses, "actions/upload-artifact@"):
			seen["upload"] = true
			if step.With["include-hidden-files"] != "true" || !strings.HasPrefix(step.With["path"], ".out/") {
				test.Errorf("the chart upload must include hidden files for %q: %+v", step.With["path"], step.With)
			}
		}
	}
	for _, want := range []string{"helm", "suites", "upload"} {
		if !seen[want] {
			test.Errorf("the chart job no longer has its %s step", want)
		}
	}
}

// Pushing a chart to GHCR can fail transiently (the first 0.1.0-rc.1 publish failed with "failed to perform Tag on
// destination ... not found" and only a full re-run fixed it), and a failed push stops the whole release. The step
// retries each push a few times, and still fails when a push keeps failing. The step's shell is run with a stand-in helm.
func TestReleaseChartPushRetriesTransientFailures(test *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		test.Skip("bash is not available")
	}
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		test.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `json:"name"`
				Run  string `json:"run"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(contents, &workflow); err != nil {
		test.Fatal(err)
	}
	script := ""
	for _, step := range workflow.Jobs["helm-chart"].Steps {
		if step.Name == "Push charts as OCI artifacts" {
			script = strings.NewReplacer(
				"${{ needs.resolve-tag.outputs.tag }}", "0.1.0-rc.1",
				"${{ env.REGISTRY }}", "ghcr.io",
				"${{ env.IMAGE_NAMESPACE }}", "microsoft",
			).Replace(step.Run)
		}
	}
	if script == "" || strings.Contains(script, "${{") {
		test.Fatalf("the chart push step is missing or has expressions this test does not resolve:\n%s", script)
	}
	run := func(failing string, failures int) (string, error) {
		prelude := fmt.Sprintf(`LOG=$(mktemp)
trap 'cat "$LOG"' EXIT
sleep() { :; }
helm() {
  echo "$*" >> "$LOG"
  case "$*" in
    *%s*) if [ "$(grep -c -F -- "$*" "$LOG")" -le %d ]; then echo "simulated push failure" >&2; return 1; fi ;;
  esac
  return 0
}
`, failing, failures)
		command := exec.Command(bash, "-e", "-s")
		command.Stdin = strings.NewReader(prelude + script)
		output, err := command.CombinedOutput()
		return string(output), err
	}
	attempts := func(output, chart string) int {
		return strings.Count(output, "push .out/"+chart+"-0.1.0-rc.1.tgz oci://ghcr.io/microsoft/charts\n")
	}
	charts := []string{"kognition", "kognition-knowledge-azuresearch", "kognition-knowledge-pgvector"}

	output, err := run("kognition-knowledge-azuresearch", 1)
	if err != nil {
		test.Fatalf("a push that fails once must not fail the release: %v\n%s", err, output)
	}
	for _, chart := range charts {
		if attempts(output, chart) < 1 {
			test.Errorf("%s was never pushed:\n%s", chart, output)
		}
	}
	if attempts(output, "kognition-knowledge-azuresearch") != 2 {
		test.Errorf("the failed push was attempted %d times, want 2:\n%s", attempts(output, "kognition-knowledge-azuresearch"), output)
	}

	output, err = run("kognition-knowledge-pgvector", 1000)
	if err == nil {
		test.Fatalf("a push that never succeeds must fail the release:\n%s", output)
	}
	if got := attempts(output, "kognition-knowledge-pgvector"); got < 2 || got > 5 {
		test.Errorf("a failing push was attempted %d times, want a few (2 to 5):\n%s", got, output)
	}
}

// Users download and install the release, so it carries the CLIs and the charts as well as the images. Whatever the
// workflow stamps into a binary must exist (a -X on a missing variable is silently ignored), and the GitHub Release
// and the attestation are publications: they must not happen in a dry run, and must come last.
func TestReleaseAttachesDownloadableBinaries(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		test.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Needs       interface{}       `json:"needs"`
			Permissions map[string]string `json:"permissions"`
			Strategy    struct {
				Matrix map[string]interface{} `json:"matrix"`
			} `json:"strategy"`
			Steps []struct {
				Name string            `json:"name"`
				If   string            `json:"if"`
				Uses string            `json:"uses"`
				With map[string]string `json:"with"`
				Env  map[string]string `json:"env"`
				Run  string            `json:"run"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(contents, &workflow); err != nil {
		test.Fatal(err)
	}
	binaries := workflow.Jobs["binaries"]
	for key, want := range map[string][]string{"goos": {"linux", "darwin", "windows"}, "goarch": {"amd64", "arm64"}} {
		got := map[string]bool{}
		values, _ := binaries.Strategy.Matrix[key].([]interface{})
		for _, value := range values {
			got[fmt.Sprint(value)] = true
		}
		if len(got) != len(want) || len(values) != len(want) {
			test.Errorf("binaries matrix %s = %v, want %v", key, values, want)
		}
		for _, name := range want {
			if !got[name] {
				test.Errorf("binaries matrix %s lacks %s", key, name)
			}
		}
	}
	var build string
	for _, step := range binaries.Steps {
		if strings.Contains(step.Run, "go build") {
			build = step.Run
			if step.Env["CGO_ENABLED"] != "0" {
				test.Errorf("binaries must build without cgo, CGO_ENABLED = %q", step.Env["CGO_ENABLED"])
			}
		}
	}
	module := ""
	if goMod, err := os.ReadFile(filepath.Join(root, "go.mod")); err == nil {
		for _, line := range strings.Split(string(goMod), "\n") {
			if rest, found := strings.CutPrefix(line, "module "); found {
				module = strings.TrimSpace(rest)
			}
		}
	}
	if module == "" {
		test.Fatal("go.mod declares no module")
	}
	for _, want := range []string{
		"-trimpath", "./cmd/kognitionctl", "./tools/kognition-install",
		module + "/cmd/kognitionctl/cmd", ".version=$VERSION", ".gitCommit=$COMMIT", ".buildDate=",
		"-X main.version=$VERSION", "LICENSE.TXT NOTICE PRIVACY",
	} {
		if !strings.Contains(build, want) {
			test.Errorf("the binaries build step lacks %q", want)
		}
	}
	for file, names := range map[string][]string{
		"cmd/kognitionctl/cmd/version.go": {"version", "gitCommit", "buildDate"},
		"tools/kognition-install/main.go": {"version"},
	} {
		source, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			test.Fatal(err)
		}
		for _, name := range names {
			// A package-level variable: at column zero, or one tab deep inside `var (`; not an assignment in a function.
			if !regexp.MustCompile(`(?m)^(var |\t)` + name + `\s+= "`).Match(source) {
				test.Errorf("%s no longer declares the string variable %s that the release stamps", file, name)
			}
		}
	}

	release := workflow.Jobs["release"]
	needs, _ := release.Needs.([]interface{})
	have := map[string]bool{}
	for _, need := range needs {
		have[fmt.Sprint(need)] = true
	}
	for _, want := range []string{"resolve-tag", "images", "runtime-agent-image", "runtime-ingester-image", "helm-chart", "binaries"} {
		if !have[want] {
			test.Errorf("the release job must wait for %s, so no GitHub Release exists before everything is published", want)
		}
	}
	for _, permission := range []string{"contents", "id-token", "attestations"} {
		// id-token and attestations are used only by the attestation, which a dry run skips: losing one breaks the
		// first real release after the images are already pushed.
		if release.Permissions[permission] != "write" {
			test.Errorf("release permissions = %v, want %s: write", release.Permissions, permission)
		}
	}
	const dry = "needs.resolve-tag.outputs.dry_run"
	const publishing = dry + " != 'true'"
	publications := 0
	checksums, attest, create := -1, -1, -1
	for index, step := range release.Steps {
		switch {
		case runsGHRelease(step.Run, "create"):
			create = index
		case strings.Contains(step.Run, "sha256sum --"):
			checksums = index
		case strings.HasPrefix(step.Uses, "actions/attest-build-provenance@"):
			attest = index
		}
	}
	if !(checksums >= 0 && checksums < attest && attest < create) {
		test.Errorf("the release job must write the checksums, then attest (so SHA256SUMS is attested), then create the release: %d, %d, %d", checksums, attest, create)
	}
	for name, job := range workflow.Jobs {
		for _, step := range job.Steps {
			if strings.HasPrefix(step.Uses, "actions/upload-artifact@") && step.With["overwrite"] != "true" {
				// A re-run repeats jobs inside the same run, and a v4 artifact name can be used once per run.
				test.Errorf("%s / %s must overwrite, or a re-run of a failed job cannot upload again", name, step.Name)
			}
			if runsGHRelease(step.Run, "") || strings.HasPrefix(step.Uses, "actions/attest-build-provenance@") {
				publications++
				if name != "release" || step.If != publishing {
					test.Errorf("%s / %s publishes but is not confined to a real release (if: %q)", name, step.Name, step.If)
				}
			}
			if runsGHRelease(step.Run, "create") {
				for _, want := range []string{"--prerelease", "--latest=false", `"$LATEST"`, "SHA256SUMS"} {
					if !strings.Contains(step.Run, want) {
						test.Errorf("the release step lacks %q", want)
					}
				}
				// A release is made public only after every asset is attached, so a failed upload leaves a draft, not a
				// half-published release.
				created, published := strings.Index(step.Run, "gh release create"), strings.Index(step.Run, "gh release edit")
				if published < created || !strings.Contains(step.Run[created:published], "--draft") || !strings.Contains(step.Run[published:], "--draft=false") {
					test.Errorf("the release must be created as a draft and published afterwards:\n%s", step.Run)
				}
			}
		}
	}
	if publications != 2 {
		test.Errorf("found %d release publications, want the release and its attestation", publications)
	}
}

func TestReleasePublishesChartImagesAndRuntimeProfiles(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		test.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix struct {
					Include []struct {
						Name       string `json:"name"`
						Target     string `json:"target"`
						Repository string `json:"repository"`
						Profile    string `json:"profile"`
					} `json:"include"`
				} `json:"matrix"`
			} `json:"strategy"`
			Steps []struct {
				Uses string            `json:"uses"`
				With map[string]string `json:"with"`
				Run  string            `json:"run"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(contents, &workflow); err != nil {
		test.Fatal(err)
	}
	required := map[string]string{
		"migrate": "kognition-migrate", "apiserver": "kognition-apiserver",
		"controller": "kognition-controller-manager", "ctl": "kognition-ctl",
		"k8s-controller": "kognition-k8s-controller", "memory-service": "kognition-memory-service",
		"memory-policy-gateway": "kognition-memory-policy-gateway", "tool-gateway": "kognition-tool-gateway",
		"model-gateway": "kognition-model-gateway", "agent-communication-gateway": "kognition-agent-communication-gateway",
		"intent-gateway": "kognition-intent-gateway", "knowledge-gateway": "kognition-knowledge-gateway",
		"knowledge-azuresearch":   "kognition-knowledge-azuresearch",
		"knowledge-pgvector":      "kognition-knowledge-pgvector",
		"workload-identity-proxy": "kognition-workload-identity-proxy",
		"action-server":           "kognition-action-server",
	}
	seen := map[string]bool{}
	for _, image := range workflow.Jobs["images"].Strategy.Matrix.Include {
		if seen[image.Target] || required[image.Target] != image.Repository || image.Name == "" {
			test.Errorf("invalid or duplicate release image: %+v", image)
		}
		seen[image.Target] = true
	}
	for target := range required {
		if !seen[target] {
			test.Errorf("production Docker stage %q has no release image", target)
		}
	}
	dockerfile, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		test.Fatal(err)
	}
	for _, line := range strings.Split(string(dockerfile), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 4 && strings.EqualFold(fields[0], "FROM") && strings.EqualFold(fields[2], "AS") &&
			fields[3] != "builder" && fields[3] != "runtime" && !seen[fields[3]] {
			test.Errorf("Dockerfile stage %q is not published", fields[3])
		}
	}
	for _, chart := range []string{"kognition", "kognition-knowledge-azuresearch", "kognition-knowledge-pgvector"} {
		valuesBytes, err := os.ReadFile(filepath.Join(root, "deploy", "helm", chart, "values.yaml"))
		if err != nil {
			test.Fatal(err)
		}
		var values map[string]interface{}
		if err := yaml.Unmarshal(valuesBytes, &values); err != nil {
			test.Fatal(err)
		}
		var checkRepositories func(interface{})
		checkRepositories = func(value interface{}) {
			switch node := value.(type) {
			case map[string]interface{}:
				if repository, ok := node["repository"].(string); ok && strings.HasPrefix(repository, "kognition-") {
					published := repository == "kognition-kb-ingester"
					for _, image := range workflow.Jobs["images"].Strategy.Matrix.Include {
						published = published || image.Repository == repository
					}
					if !published {
						test.Errorf("chart %s uses unpublished repository %s", chart, repository)
					}
				}
				for _, child := range node {
					checkRepositories(child)
				}
			case []interface{}:
				for _, child := range node {
					checkRepositories(child)
				}
			}
		}
		checkRepositories(values)
	}
	runtimeProfiles := map[string]string{"native": "kognition-agent-runtime", "autogen": "kognition-agent-runtime-autogen"}
	for _, image := range workflow.Jobs["runtime-agent-image"].Strategy.Matrix.Include {
		if runtimeProfiles[image.Profile] != image.Repository || image.Name == "" {
			test.Errorf("invalid runtime image: %+v", image)
		}
		delete(runtimeProfiles, image.Profile)
	}
	if len(runtimeProfiles) != 0 {
		test.Errorf("missing runtime profiles: %+v", runtimeProfiles)
	}
	for _, jobName := range []string{"images", "runtime-agent-image"} {
		found := false
		for _, step := range workflow.Jobs[jobName].Steps {
			if !strings.HasPrefix(step.Uses, "docker/build-push-action@") {
				continue
			}
			found = true
			// The unprefixed alias is forbidden by TestReleaseImagesAreOnlyPushedUnderTheirKognitionRepository.
			if !strings.Contains(step.With["tags"], "/${{ matrix.repository }}:${{ needs.resolve-tag.outputs.tag }}") {
				test.Errorf("%s omits the version tag", jobName)
			}
			latest := false
			for _, line := range strings.Split(step.With["tags"], "\n") {
				latest = latest || (strings.Contains(line, ":latest") && strings.Contains(line, "matrix.repository"))
			}
			if !latest {
				test.Errorf("%s omits the latest tag", jobName)
			}
			// Provenance, SBOM and push are all on whenever the workflow publishes; a dry run turns them
			// off together, and TestReleaseDispatchIsADryRunThatNeverPublishes holds that.
			const publishing = "${{ needs.resolve-tag.outputs.dry_run != 'true' }}"
			if step.With["provenance"] != publishing || step.With["sbom"] != publishing || step.With["push"] != publishing {
				test.Errorf("%s weakened publication attestation", jobName)
			}
			if jobName == "runtime-agent-image" &&
				(!strings.Contains(step.With["build-args"], "KOGNITION_RUNTIME_PROFILE=${{ matrix.profile }}") ||
					!strings.Contains(step.With["build-args"], "KOGNITION_NOTICE_STRICT=true")) {
				test.Error("runtime release must select the tested profile and require complete installed-package notices")
			}
		}
		if !found {
			test.Errorf("%s has no build/push action", jobName)
		}
	}
	for _, jobName := range []string{"runtime-agent-image", "runtime-ingester-image"} {
		found := false
		for _, step := range workflow.Jobs[jobName].Steps {
			if strings.HasPrefix(step.Uses, "docker/build-push-action@") &&
				(step.With["context"] != "." || !strings.Contains(step.With["build-args"], "KOGNITION_NOTICE_STRICT=true")) {
				test.Errorf("%s must include root legal inputs and fail incomplete attribution before publishing", jobName)
			}
			if strings.Contains(step.Run, "/tmp/check-runtime-image.py") {
				found = true
				for _, required := range []string{"for architecture in amd64 arm64", "--network none", "--read-only", "--architecture \"$architecture\""} {
					if !strings.Contains(step.Run, required) {
						test.Errorf("%s omits runtime image verification contract %q", jobName, required)
					}
				}
			}
		}
		if !found {
			test.Errorf("%s does not verify the exact built runtime platforms", jobName)
		}
	}
	var chartCommands strings.Builder
	for _, step := range workflow.Jobs["helm-chart"].Steps {
		chartCommands.WriteString(step.Run)
		chartCommands.WriteByte('\n')
	}
	for _, chart := range []string{"kognition", "kognition-knowledge-azuresearch", "kognition-knowledge-pgvector"} {
		for _, command := range []string{"helm lint deploy/helm/" + chart, "deploy/helm/" + chart + " > /dev/null", "helm package deploy/helm/" + chart + " \\", "push_chart .out/" + chart + "-${{ needs.resolve-tag.outputs.tag }}.tgz"} {
			if !strings.Contains(chartCommands.String(), command) {
				test.Errorf("release chart %s omits %s", chart, command)
			}
		}
	}
}

func findScriptsDir(t *testing.T) string {
	t.Helper()
	root, err := findRepoRoot()
	if err != nil {
		t.Fatalf("failed to find repo root: %v", err)
	}
	return filepath.Join(root, ".github", "scripts")
}

// TC-0144 TC-0145
// TestTraceabilityValidators runs the commit-message and PR-description
// validator test script.
func TestTraceabilityValidators(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash scripts not supported on Windows")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}

	sourceDir := findScriptsDir(t)
	scriptsDir := filepath.Join(t.TempDir(), ".github", "scripts")
	if err := os.MkdirAll(scriptsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Run outside the checkout so fixtures cannot rely on its Git history.
	for _, name := range []string{"test-traceability-validators.sh", "validate-commit-messages.sh", "validate-pr-description.sh"} {
		body, err := os.ReadFile(filepath.Join(sourceDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(scriptsDir, name), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cmd := exec.Command("bash", filepath.Join(scriptsDir, "test-traceability-validators.sh"))
	cmd.Dir = scriptsDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("traceability validators failed:\n%s", out)
	}
}

// TC-0146 TC-0147
// TestFRNFRCoverage runs the FR/NFR coverage checker test script.
func TestFRNFRCoverage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash scripts not supported on Windows")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}

	script := filepath.Join(findScriptsDir(t), "test-fr-nfr-coverage.sh")
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("script not found: %v", err)
	}

	cmd := exec.Command("bash", script)
	cmd.Dir = filepath.Dir(script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("FR/NFR coverage test failed:\n%s", out)
	}
}

// TC-0148 TC-0149
// TestTraceCLI runs the trace CLI test script.
func TestTraceCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash scripts not supported on Windows")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}

	script := filepath.Join(findScriptsDir(t), "test-trace-cli.sh")
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("script not found: %v", err)
	}

	cmd := exec.Command("bash", script)
	cmd.Dir = filepath.Dir(script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("trace CLI test failed:\n%s", out)
	}
}
