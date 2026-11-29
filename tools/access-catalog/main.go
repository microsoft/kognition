// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Command access-catalog renders the human-role Helm template and the role
// reference in the access-control guide from the access catalog, and verifies
// that neither has drifted.
//
//	go run ./tools/access-catalog          # write the template and the guide's generated region
//	go run ./tools/access-catalog --check  # fail if either is out of date
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

const (
	defaultOutput = "deploy/helm/kognition/templates/human-roles.yaml"
	defaultDocs   = "docs/concepts/access-control.md"

	beginMarker = "<!-- BEGIN GENERATED: access-catalog (go run ./tools/access-catalog) -->"
	endMarker   = "<!-- END GENERATED: access-catalog -->"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("access-catalog", flag.ContinueOnError)
	flags.SetOutput(stderr)
	out := flags.String("out", defaultOutput, "path of the generated Helm template")
	docs := flags.String("docs", defaultDocs, "path of the guide whose generated region is rendered")
	check := flags.Bool("check", false, "fail if a generated file differs from the catalog instead of writing it")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	catalog := accesscatalog.Default()
	wantTemplate, err := catalog.RenderChartTemplate()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "access-catalog: render: %v\n", err)
		return 1
	}
	reference := catalog.RenderReferenceMarkdown()

	if *check {
		stale := false
		for _, target := range []struct {
			path  string
			build func(have []byte) ([]byte, error)
		}{
			{*out, func([]byte) ([]byte, error) { return wantTemplate, nil }},
			{*docs, func(have []byte) ([]byte, error) { return replaceRegion(have, reference) }},
		} {
			have, err := os.ReadFile(target.path)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "access-catalog: read %s: %v\n", target.path, err)
				return 1
			}
			have = normalizeLineEndings(have)
			want, err := target.build(have)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "access-catalog: %s: %v\n", target.path, err)
				return 1
			}
			if !bytes.Equal(have, want) {
				_, _ = fmt.Fprintf(stderr, "access-catalog: %s is out of date; run `go run ./tools/access-catalog` and commit the result\n", target.path)
				stale = true
			}
		}
		if stale {
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "access-catalog: %s and %s are up to date\n", *out, *docs)
		return 0
	}

	page, err := os.ReadFile(*docs)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "access-catalog: read %s: %v\n", *docs, err)
		return 1
	}
	updated, err := replaceRegion(normalizeLineEndings(page), reference)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "access-catalog: %s: %v\n", *docs, err)
		return 1
	}
	if err := os.WriteFile(*out, wantTemplate, 0o644); err != nil {
		_, _ = fmt.Fprintf(stderr, "access-catalog: write %s: %v\n", *out, err)
		return 1
	}
	if err := os.WriteFile(*docs, updated, 0o644); err != nil {
		_, _ = fmt.Fprintf(stderr, "access-catalog: write %s: %v\n", *docs, err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "access-catalog: wrote %s and %s\n", *out, *docs)
	return 0
}

// replaceRegion replaces the text between the generated-region markers. The page
// must contain exactly one begin marker followed by exactly one end marker.
func replaceRegion(page, reference []byte) ([]byte, error) {
	begin, end := []byte(beginMarker), []byte(endMarker)
	if bytes.Count(page, begin) != 1 || bytes.Count(page, end) != 1 {
		return nil, errors.New("the page must contain exactly one begin and one end generated-region marker")
	}
	start := bytes.Index(page, begin) + len(begin)
	stop := bytes.Index(page, end)
	if stop < start {
		return nil, errors.New("the end generated-region marker comes before the begin marker")
	}
	var out bytes.Buffer
	out.Write(page[:start])
	out.WriteString("\n\n")
	out.Write(reference)
	out.WriteString("\n")
	out.Write(page[stop:])
	return out.Bytes(), nil
}


// normalizeLineEndings makes the drift check independent of checkout settings:
// git on Windows can check out text files with CRLF line endings.
func normalizeLineEndings(content []byte) []byte {
	return bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))
}
