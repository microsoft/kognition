// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package traceability

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"sigs.k8s.io/yaml"
)

// kubectl prints a printer column of type date as an age, so a time in the future renders as
// <invalid>. Columns that read a deadline are future times and must be plain strings, which show the
// timestamp itself.
var futureTimeField = regexp.MustCompile(`(?i)(retention|expires|expiry|deadline|until|notafter)`)

func TestFutureTimePrinterColumnsAreNotDates(test *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		test.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(root, "deploy", "helm", "*", "crds", "*.yaml"))
	if err != nil || len(files) == 0 {
		test.Fatalf("no CRDs found: %v", err)
	}
	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			test.Fatal(err)
		}
		var crd struct {
			Spec struct {
				Versions []struct {
					Name     string `json:"name"`
					Printers []struct {
						Name     string `json:"name"`
						Type     string `json:"type"`
						JSONPath string `json:"jsonPath"`
					} `json:"additionalPrinterColumns"`
				} `json:"versions"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(content, &crd); err != nil {
			continue
		}
		for _, version := range crd.Spec.Versions {
			for _, column := range version.Printers {
				if column.Type == "date" && futureTimeField.MatchString(column.JSONPath) {
					test.Errorf("%s: column %q reads %s as a date, which kubectl shows as <invalid> for a future time; use type string", filepath.Base(file), column.Name, column.JSONPath)
				}
			}
		}
	}
}
