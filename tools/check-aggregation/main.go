// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Command check-aggregation is the read-only platform preflight for the ADR-0035
// action API. It reports what the cluster publishes about the aggregation layer and
// whether the installing identity may create the objects the server needs, and it
// changes nothing: its only write is a server-side dry-run.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"k8s.io/client-go/tools/clientcmd"

	"github.com/kognition-ai/kognition/internal/aggregation"
)

// connector opens a cluster from an explicit kubeconfig and optional context.
type connector func(kubeconfig, kubeContext string) (aggregation.Cluster, error)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, connectKubeconfig)) }

func connectKubeconfig(kubeconfig, kubeContext string) (aggregation.Cluster, error) {
	rules := &clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: kubeContext}).ClientConfig()
	if err != nil {
		return nil, err
	}
	config.Timeout = 15 * time.Second
	return aggregation.NewCluster(config)
}

func run(arguments []string, stdout, stderr io.Writer, connect connector) int {
	flags := flag.NewFlagSet("check-aggregation", flag.ContinueOnError)
	flags.SetOutput(stderr)
	kubeconfig := flags.String("kubeconfig", "", "Explicit kubeconfig for the target cluster (required; the global context is never used)")
	kubeContext := flags.String("context", "", "Context in that kubeconfig (default: its current context)")
	output := flags.String("output", "text", "text or json; json is the record that goes in the support matrix")
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *kubeconfig == "" || (*output != "text" && *output != "json") {
		_, _ = fmt.Fprintln(stderr, "usage: check-aggregation --kubeconfig <file> [--context <name>] [--output text|json]")
		return 2
	}
	cluster, err := connect(*kubeconfig, *kubeContext)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "cannot connect:", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	report := aggregation.Check(ctx, cluster, time.Now())
	if *output == "json" {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(report); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
	} else {
		renderText(stdout, report)
	}
	if report.Blocking() {
		return 1
	}
	return 0
}

func renderText(w io.Writer, report aggregation.Report) {
	_, _ = fmt.Fprintln(w, "Aggregation platform preflight (read-only; it changes nothing: its only write is a server-side dry-run)")
	_, _ = fmt.Fprintf(w, "Kubernetes %s, platform %s, checked %s\n\n", report.KubernetesVersion, report.Platform, report.CheckedAt.Format(time.RFC3339))
	var settings []string
	for _, item := range report.Findings {
		_, _ = fmt.Fprintf(w, "[%s] %s\n    %s\n", strings.ToUpper(string(item.Verdict)), item.Title, item.Detail)
		if item.Setting != "" {
			settings = append(settings, item.Setting)
		}
	}
	_, _ = fmt.Fprintf(w, "\nOverall: %s\n", report.Overall)
	for _, setting := range settings {
		_, _ = fmt.Fprintf(w, "  required setting: %s\n", setting)
	}
	switch {
	case report.PlatformRefused():
		_, _ = fmt.Fprintln(w, "The action API must not be installed on this cluster as it is.")
	case report.Overall == aggregation.Refused:
		_, _ = fmt.Fprintln(w, "An installer check was refused. That can mean the identity running this check lacks a right, or that an admission policy rejects the object even for an administrator; read the detail above.")
		if report.PlatformUnestablished() {
			_, _ = fmt.Fprintln(w, "Some platform checks could not be established, so this is not a clean platform result.")
		} else {
			_, _ = fmt.Fprintln(w, "The platform authentication checks passed.")
		}
		_, _ = fmt.Fprintln(w, "Run the check again as the installing identity; if it is still refused, inspect the admission policies that apply to the object named above.")
	case report.Overall == aggregation.Unknown:
		_, _ = fmt.Fprintln(w, "Something could not be established; do not assume the platform is safe.")
	}
}
