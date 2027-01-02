// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package installation

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"testing"
)

func chartArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	compressed := gzip.NewWriter(&buffer)
	archive := tar.NewWriter(compressed)
	for name, content := range files {
		if err := archive.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := archive.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(archive.Close(), compressed.Close()); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestNewerChartFollowsSemanticVersionOrder(t *testing.T) {
	chart := func(version string) []byte {
		// A subchart's version must not be read as the chart's.
		return chartArchive(t, map[string]string{
			"kognition/charts/dependency/Chart.yaml": "version: 9.9.9\n",
			"kognition/Chart.yaml":                   "name: kognition\nversion: " + version + "\n",
		})
	}
	for _, scenario := range []struct {
		from, to string
		newer    bool
	}{
		{"0.1.0-rc.5", "0.1.0-rc.10", true},
		{"0.1.0-rc.10", "0.1.0-rc.5", false},
		{"0.1.0-rc.5", "0.1.0", true},
		{"0.1.0", "0.1.0-rc.1", false},
		{"0.1.0", "0.1.0", false},
		{"0.1.0", "0.2.0", true},
	} {
		if err := newerChart(chart(scenario.from), chart(scenario.to)); (err == nil) != scenario.newer {
			t.Errorf("%s to %s: %v", scenario.from, scenario.to, err)
		}
	}
	for name, content := range map[string][]byte{
		"not an archive":  []byte("chart"),
		"no Chart.yaml":   chartArchive(t, map[string]string{"kognition/values.yaml": "a: 1\n"}),
		"invalid version": chart("latest"),
	} {
		if err := newerChart(chart("0.1.0"), content); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
