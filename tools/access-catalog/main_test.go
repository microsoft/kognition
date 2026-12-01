// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

func expectedTemplate(t *testing.T) []byte {
	t.Helper()
	out, err := accesscatalog.Default().RenderChartTemplate()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRunWritesTheGeneratedTemplate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "human-roles.yaml")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--out", path, "--docs", docsFixture(t, "")}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr: %s", code, stderr.String())
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, expectedTemplate(t)) {
		t.Fatal("written template differs from the catalog render")
	}
}

func TestRunCheckPassesOnACleanFileAndDoesNotModifyIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "human-roles.yaml")
	if err := os.WriteFile(path, expectedTemplate(t), 0o600); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--check", "--out", path, "--docs", currentDocs(t)}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr: %s", code, stderr.String())
	}
	after, _ := os.Stat(path)
	if !after.ModTime().Equal(info.ModTime()) {
		t.Fatal("--check must not rewrite the file")
	}
}

func TestRunCheckFailsOnDriftAndLeavesTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "human-roles.yaml")
	drifted := append(expectedTemplate(t), []byte("# manual edit\n")...)
	if err := os.WriteFile(path, drifted, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--check", "--out", path, "--docs", currentDocs(t)}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit %d, want 1 for a drifted file", code)
	}
	if !strings.Contains(stderr.String(), "out of date") || !strings.Contains(stderr.String(), "access-catalog") {
		t.Errorf("stderr should say the file is out of date and how to regenerate it, got %q", stderr.String())
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, drifted) {
		t.Fatal("--check must not modify a drifted file")
	}
}

func TestRunCheckAcceptsAWindowsCheckoutOfACleanFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "human-roles.yaml")
	crlf := bytes.ReplaceAll(expectedTemplate(t), []byte("\n"), []byte("\r\n"))
	if err := os.WriteFile(path, crlf, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--check", "--out", path, "--docs", currentDocs(t)}, &stdout, &stderr); code != 0 {
		t.Fatalf("a CRLF checkout of an unmodified file must pass --check; exit %d, stderr: %s", code, stderr.String())
	}
}

func TestRunCheckFailsWhenTheFileIsMissing(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--check", "--out", filepath.Join(t.TempDir(), "absent.yaml"), "--docs", currentDocs(t)}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit %d, want 1 for a missing file", code)
	}
	stderr.Reset()
	validTemplate := filepath.Join(t.TempDir(), "human-roles.yaml")
	if err := os.WriteFile(validTemplate, expectedTemplate(t), 0o600); err != nil {
		t.Fatal(err)
	}
	missingDocs := filepath.Join(t.TempDir(), "absent.md")
	if code := run([]string{"--check", "--out", validTemplate, "--docs", missingDocs}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "absent.md") {
		t.Fatalf("exit %d, stderr %q; want 1 and a message naming the absent docs page", code, stderr.String())
	}
}

func currentDocs(t *testing.T) string {
	t.Helper()
	page, err := replaceRegion([]byte(docsPage), accesscatalog.Default().RenderReferenceMarkdown())
	if err != nil {
		t.Fatal(err)
	}
	return docsFixture(t, string(page))
}

func TestRunRejectsUnknownFlagsAndUnwritablePaths(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--bogus"}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit %d, want 2 for an unknown flag", code)
	}
	stderr.Reset()
	if code := run([]string{"--out", t.TempDir(), "--docs", docsFixture(t, "")}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit %d, want 1 when the output path is a directory", code)
	}
}

const docsPage = "---\ntitle: T\n---\n\n# Access control\n\nIntro prose.\n\n" +
	beginMarker + "\nstale\n" + endMarker + "\n\nClosing prose.\n"

func docsFixture(t *testing.T, content string) string {
	t.Helper()
	if content == "" {
		content = docsPage
	}
	path := filepath.Join(t.TempDir(), "access-control.md")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunReplacesOnlyTheGeneratedRegionOfTheDocsPage(t *testing.T) {
	docs := docsFixture(t, "")
	out := filepath.Join(t.TempDir(), "human-roles.yaml")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--out", out, "--docs", docs}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr: %s", code, stderr.String())
	}
	got, _ := os.ReadFile(docs)
	text := string(got)
	if !strings.HasPrefix(text, "---\ntitle: T\n---\n\n# Access control\n\nIntro prose.\n\n") ||
		!strings.HasSuffix(text, "\n\nClosing prose.\n") {
		t.Fatalf("prose outside the markers must be preserved:\n%s", text)
	}
	if strings.Contains(text, "stale") || !strings.Contains(text, "`kognition-viewer`") {
		t.Fatalf("the generated region must be replaced with the catalog reference:\n%s", text)
	}
}

func TestRunCheckFailsWhenTheDocsRegionDrifted(t *testing.T) {
	docs := docsFixture(t, "")
	out := filepath.Join(t.TempDir(), "human-roles.yaml")
	if err := os.WriteFile(out, expectedTemplate(t), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--check", "--out", out, "--docs", docs}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit %d, want 1 for a stale docs region", code)
	}
	if !strings.Contains(stderr.String(), docs) || !strings.Contains(stderr.String(), "out of date") {
		t.Errorf("stderr should name the stale docs page, got %q", stderr.String())
	}
	if got, _ := os.ReadFile(docs); string(got) != docsPage {
		t.Fatal("--check must not modify the docs page")
	}
}

func TestRunCheckPassesAfterWritingAndOnACRLFCheckout(t *testing.T) {
	docs := docsFixture(t, "")
	out := filepath.Join(t.TempDir(), "human-roles.yaml")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--out", out, "--docs", docs}, &stdout, &stderr); code != 0 {
		t.Fatalf("write exit %d, stderr: %s", code, stderr.String())
	}
	if code := run([]string{"--check", "--out", out, "--docs", docs}, &stdout, &stderr); code != 0 {
		t.Fatalf("check exit %d, stderr: %s", code, stderr.String())
	}
	written, _ := os.ReadFile(docs)
	crlf := bytes.ReplaceAll(written, []byte("\n"), []byte("\r\n"))
	if err := os.WriteFile(docs, crlf, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"--check", "--out", out, "--docs", docs}, &stdout, &stderr); code != 0 {
		t.Fatalf("a CRLF checkout must pass --check; exit %d, stderr: %s", code, stderr.String())
	}
}

func TestRunFailsWhenTheDocsMarkersAreMissingOrMisordered(t *testing.T) {
	for name, content := range map[string]string{
		"missing":  "# Access control\n",
		"no end":   "# x\n" + beginMarker + "\n",
		"reversed": "# x\n" + endMarker + "\n" + beginMarker + "\n",
		"twice":    docsPage + beginMarker + "\n" + endMarker + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			docs := docsFixture(t, content)
			out := filepath.Join(t.TempDir(), "human-roles.yaml")
			var stdout, stderr bytes.Buffer
			if code := run([]string{"--out", out, "--docs", docs}, &stdout, &stderr); code != 1 {
				t.Fatalf("exit %d, want 1; stderr: %s", code, stderr.String())
			}
			if got, _ := os.ReadFile(docs); string(got) != content {
				t.Fatal("a page with bad markers must not be modified")
			}
		})
	}
}
