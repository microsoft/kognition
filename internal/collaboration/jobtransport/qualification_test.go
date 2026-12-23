// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package jobtransport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/util/yaml"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/collaboration"
	"github.com/kognition-ai/kognition/internal/collaboration/driver"
)

// Exercise the qualification script against actual sample dispatches, not just
// hand-written ledger fixtures. Only the model replies and persistence are fake.
func TestSampleTeamInformationFlow(t *testing.T) {
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		t.Skip("PowerShell 7 is required for the sample verifier")
	}
	samples := filepath.Join("..", "..", "..", "samples")
	file, err := os.Open(filepath.Join(samples, "workflows", "collaboration.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	dec := yaml.NewYAMLOrJSONDecoder(file, 4096)
	seen := map[string]bool{}
	for {
		var wf api.Workflow
		if err := dec.Decode(&wf); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if wf.Kind != "Workflow" {
			continue
		}
		if len(wf.Spec.Steps) != 1 || wf.Spec.Steps[0].Collaboration == nil {
			t.Fatalf("expected one team step in %s", wf.Name)
		}
		step := wf.Spec.Steps[0]
		run := testRun()
		run.Step, run.Spec = step.Name, step.Collaboration
		strategy := string(run.Spec.Strategy)
		seen[strategy] = true
		t.Run(strategy, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			def, err := collaboration.NewDefinition(run.Spec)
			if err != nil {
				t.Fatal(err)
			}
			engine, err := collaboration.New(def)
			if err != nil {
				t.Fatal(err)
			}
			store := newFakeStore()
			tr, err := New(Config{Store: store, Run: run})
			if err != nil {
				t.Fatal(err)
			}
			ledger := driver.NewMemoryLedger()
			const goal = "Compare the synthetic migration risks."
			const finding = "Synthetic finding 472"
			const review = "Independent check 831"
			const answer = "Final migration assessment"
			writerTurns := 0
			for pass := 0; pass < 12; pass++ {
				// Recreate the driver to exercise resumption and replay of Begin.
				d, err := driver.New(engine, ledger, tr)
				if err != nil {
					t.Fatal(err)
				}
				if err := d.Begin(ctx, goal); err != nil {
					t.Fatal(err)
				}
				state, done, err := d.Step(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if done {
					if state.Result() == nil || state.Result().Text != answer || len(store.jobs) != int(state.Counters.Turns) {
						t.Fatalf("unexpected terminal state: %+v", state.Outcome)
					}
					var jobs []json.RawMessage
					for _, raw := range store.jobs {
						jobs = append(jobs, raw)
					}
					payload, err := json.Marshal(map[string]any{"ledger": state, "jobs": jobs, "strategy": strategy, "step": step.Name, "goal": goal, "output": answer, "uid": run.RunUID, "namespace": run.Namespace})
					if err != nil {
						t.Fatal(err)
					}
					cmd := exec.CommandContext(ctx, pwsh, "-NoProfile", "-NonInteractive", "-Command", `
$ErrorActionPreference='Stop'
. .\azure-settings.ps1
$f = [Console]::In.ReadToEnd() | ConvertFrom-Json -AsHashtable
$run = @{metadata=@{namespace=$f.namespace;uid=$f.uid};spec=@{input=$f.goal};status=@{output=$f.output}}
$step = @{name=$f.step;attempts=1;output=$f.output}
Assert-AzureSampleTeamFlow -Run $run -Step $step -Ledger $f.ledger -Jobs $f.jobs -Strategy $f.strategy`)
					cmd.Dir = samples
					cmd.Stdin = bytes.NewReader(payload)
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("sample qualification: %v: %s", err, out)
					}
					return
				}
				for _, raw := range store.jobs {
					var job api.AgentJob
					if err := json.Unmarshal(raw, &job); err != nil {
						t.Fatal(err)
					}
					if job.Status.Phase == api.PhaseReady {
						continue
					}
					var output string
					switch job.Spec.AgentRef.Name {
					case "wfteam-analyst":
						output = finding
					case "wfteam-reviewer":
						output = review
					case "wfteam-writer":
						writerTurns++
						output = answer
						if strategy == "Supervisor" && writerTurns <= 2 {
							to, request := "analyst", goal
							if writerTurns == 2 {
								to, request = "reviewer", "Review: "+finding
							}
							ops, err := collaboration.EncodeOperations([]collaboration.Operation{{Kind: collaboration.OpDelegate, OperationID: to, To: to, Goal: request}}, run.Spec.Limits.MaxContentBytes)
							if err != nil {
								t.Fatal(err)
							}
							output = string(ops)
						}
					default:
						t.Fatalf("unexpected member %s", job.Spec.AgentRef.Name)
					}
					store.setStatus(t, run.Namespace, job.Name, api.AgentJobStatus{Phase: api.PhaseReady, Output: output, TokenUsage: &api.TokenUsage{TotalTokens: 10}})
				}
			}
			t.Fatal("team did not finish within sample budget")
		})
	}
	if !seen["Parallel"] || !seen["Supervisor"] {
		t.Fatal("missing sample strategy")
	}
}
