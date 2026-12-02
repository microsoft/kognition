// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"io"
	"os"

	"github.com/kognition-ai/kognition/cmd/kognitionctl/cmd"
)

func main() {
	os.Exit(run(cmd.Execute, os.Stderr))
}

func run(execute func() error, stderr io.Writer) int {
	return cmd.ExitCode(execute(), stderr)
}
