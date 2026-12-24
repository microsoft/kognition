// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/zap/zaptest"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	k8sv1alpha1 "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/collaboration"
	intctrl "github.com/kognition-ai/kognition/internal/controller"
	k8sctrl "github.com/kognition-ai/kognition/internal/k8s/controller"
	"github.com/kognition-ai/kognition/internal/store"
)

// Drives the shipped team samples through the production WorkflowRun adapter,
// collaboration runner, AgentJob transport and communication policy engine.
// Every reconcile pass uses a fresh process, so state must survive restarts.
func TestTeamSamplesCompleteAcrossControllerRestarts(t *testing.T) {
	const findings = "analyst-findings: the migration needs a rehearsed rollback"
	const review = "reviewer-findings: verify the backup restore time"
	const final = `{"summary":"Coordinate with kognition.collaboration/v1 and rehearse rollback"}`
	for _, tc := range []struct {
		workflow string
		jobs     int
	}{
		{workflow: "wfdemo-team-supervisor", jobs: 5},
		{workflow: "wfdemo-team-parallel", jobs: 3},
	} {
		t.Run(tc.workflow, func(t *testing.T) {
			ctx := context.Background()
			client := ctrlfake.NewClientBuilder().WithScheme(k8sctrl.SetupScheme()).
				WithStatusSubresource(&k8sv1alpha1.WorkflowRun{}, &k8sv1alpha1.AgentJob{}).Build()
			st := k8sctrl.NewStoreAdapter(client)
			createSampleResources(t, st, "../../samples/workflows/collaboration.yaml", tc.workflow)
			createJSON(t, st, "WorkflowRun", "run-1", api.WorkflowRun{
				TypeMeta:   api.TypeMeta{APIVersion: api.APIVersion, Kind: "WorkflowRun"},
				ObjectMeta: api.ObjectMeta{Name: "run-1", Namespace: "default", UID: "run-1-uid"},
				Spec:       api.WorkflowRunSpec{WorkflowRef: api.LocalObjectReference{Name: tc.workflow}, Input: "Assess moving billing to a new database."},
			})
			configMaps := versionedConfigMaps()
			reconcile := func() {
				logger := zaptest.NewLogger(t)
				policy := intctrl.NewCommunicationPolicyEngine(st, logger)
				runner, err := newWorkflowCollaborationRunner(st, configMaps.CoreV1().ConfigMaps, policy, nil)
				if err != nil {
					t.Fatal(err)
				}
				adapter := k8sctrl.NewWorkflowRunReconcilerAdapter(st, logger)
				adapter.SetCollaborationRunner(runner)
				adapter.SetCommunicationPolicyAuthorizer(policy)
				if _, err := adapter.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "run-1"}}); err != nil {
					t.Fatal(err)
				}
			}

			writerTurns := 0
			var run api.WorkflowRun
			for pass := 0; pass < 40; pass++ {
				reconcile()
				data, err := st.Get(ctx, "WorkflowRun", "default", "run-1")
				if err != nil || json.Unmarshal(data, &run) != nil {
					t.Fatalf("read run: %v", err)
				}
				if run.Status.Phase == api.PhaseReady || run.Status.Phase == api.PhaseFailed {
					break
				}
				for _, job := range listAgentJobs(t, st) {
					if job.Status.Phase == api.PhaseReady {
						continue
					}
					status := api.AgentJobStatus{Phase: api.PhaseReady, CompletionReason: "Stop", TokenUsage: &api.TokenUsage{TotalTokens: 100}}
					// Only the Parallel synthesizer writes the step's output, so only it is asked.
					asked := tc.workflow == "wfdemo-team-parallel" && job.Spec.AgentRef.Name == "wfteam-writer"
					if (job.Spec.OutputContract != nil) != asked {
						t.Fatalf("job %s for %s has output contract %+v, asked=%t", job.Name, job.Spec.AgentRef.Name, job.Spec.OutputContract, asked)
					}
					if asked {
						// What the AgentJob reconciler records from the runtime.
						status.Validation = &api.OutputValidation{Status: "Passed", Reason: "ContractSatisfied", FormatRequest: "JSONMode"}
					}
					switch job.Spec.AgentRef.Name {
					case "wfteam-analyst":
						status.Output = findings
					case "wfteam-reviewer":
						status.Output = review
					case "wfteam-writer":
						writerTurns++
						switch {
						case tc.workflow == "wfdemo-team-supervisor" && writerTurns == 1:
							status.Output = delegation(t, "facts", "analyst", "Gather the key facts.")
						case tc.workflow == "wfdemo-team-supervisor" && writerTurns == 2:
							if !strings.Contains(job.Spec.Input, findings) {
								t.Fatalf("writer did not receive the analyst findings: %s", job.Spec.Input)
							}
							status.Output = delegation(t, "check", "reviewer", "Check: "+findings)
						default:
							if !strings.Contains(job.Spec.Input, findings) || !strings.Contains(job.Spec.Input, review) {
								t.Fatalf("final writer is missing specialist results: %s", job.Spec.Input)
							}
							status.Output, status.CompletionReason = final, "TokenLimit"
						}
					default:
						t.Fatalf("unexpected member %q", job.Spec.AgentRef.Name)
					}
					setAgentJobStatus(t, st, job, status)
				}
			}

			if run.Status.Phase != api.PhaseReady || run.Status.Output != final {
				t.Fatalf("run = %s %q: %+v", run.Status.Phase, run.Status.Output, run.Status.StepStatuses)
			}
			if v := run.Status.Validation; v == nil || v.Status != "Passed" {
				t.Fatalf("validation = %+v", v)
			}
			wantRequest := ""
			if tc.workflow == "wfdemo-team-parallel" {
				wantRequest = "JSONMode"
			}
			if len(run.Status.StepStatuses) != 1 || run.Status.StepStatuses[0].CompletionReason != "TokenLimit" {
				t.Fatalf("step statuses = %+v", run.Status.StepStatuses)
			}
			if got := run.Status.Validation.FormatRequest; got != wantRequest || run.Status.StepStatuses[0].FormatRequest != wantRequest {
				t.Fatalf("format request = %q step=%q, want %q", got, run.Status.StepStatuses[0].FormatRequest, wantRequest)
			}
			if jobs := listAgentJobs(t, st); len(jobs) != tc.jobs {
				t.Fatalf("restarts changed the dispatch count: %d jobs, want %d", len(jobs), tc.jobs)
			}
			ledgers, err := configMaps.CoreV1().ConfigMaps("default").List(ctx, metav1.ListOptions{})
			if err != nil || len(ledgers.Items) == 0 {
				t.Fatalf("ledger ConfigMaps: %v", err)
			}
			for _, ledger := range ledgers.Items {
				for key, value := range ledger.Data {
					if strings.Contains(value, "completionReason") {
						t.Fatalf("ledger %s/%s persisted observational data", ledger.Name, key)
					}
				}
			}
		})
	}
}

// versionedConfigMaps adds the API server's resourceVersion checks, which the fake lacks.
func versionedConfigMaps() *kubefake.Clientset {
	cs := kubefake.NewSimpleClientset()
	cs.PrependReactor("create", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		a.(k8stesting.CreateAction).GetObject().(metav1.Object).SetResourceVersion("1")
		return false, nil, nil
	})
	cs.PrependReactor("update", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		update := a.(k8stesting.UpdateAction)
		object := update.GetObject().(metav1.Object)
		current, err := cs.Tracker().Get(update.GetResource(), update.GetNamespace(), object.GetName())
		if err != nil {
			return true, nil, err
		}
		version := current.(metav1.Object).GetResourceVersion()
		if object.GetResourceVersion() != version {
			return true, nil, apierrors.NewConflict(update.GetResource().GroupResource(), object.GetName(), errors.New("stale"))
		}
		n, _ := strconv.Atoi(version)
		object.SetResourceVersion(strconv.Itoa(n + 1))
		return false, nil, nil
	})
	return cs
}

func createSampleResources(t *testing.T, st store.Store, path, workflow string) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	decoder := yaml.NewYAMLOrJSONDecoder(file, 4096)
	for {
		var resource map[string]any
		if err := decoder.Decode(&resource); errors.Is(err, io.EOF) {
			return
		} else if err != nil {
			t.Fatal(err)
		}
		if resource == nil {
			continue
		}
		kind, _ := resource["kind"].(string)
		metadata, _ := resource["metadata"].(map[string]any)
		name, _ := metadata["name"].(string)
		if kind == "Workflow" {
			if name != workflow {
				continue
			}
			spec, _ := resource["spec"].(map[string]any)
			spec["outputContract"] = map[string]any{"format": "JSON", "requiredFields": []string{"summary"}}
		}
		createJSON(t, st, kind, name, resource)
	}
}

func createJSON(t *testing.T, st store.Store, kind, name string, resource any) {
	t.Helper()
	data, err := json.Marshal(resource)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Create(context.Background(), kind, "default", name, data); err != nil {
		t.Fatalf("create %s/%s: %v", kind, name, err)
	}
}

func listAgentJobs(t *testing.T, st store.Store) []api.AgentJob {
	t.Helper()
	items, err := st.List(context.Background(), "AgentJob", store.ListOptions{Namespace: "default"})
	if err != nil {
		t.Fatal(err)
	}
	jobs := make([]api.AgentJob, len(items))
	for i, item := range items {
		if err := json.Unmarshal(item, &jobs[i]); err != nil {
			t.Fatal(err)
		}
	}
	return jobs
}

func setAgentJobStatus(t *testing.T, st store.Store, job api.AgentJob, status api.AgentJobStatus) {
	t.Helper()
	job.Status = status
	data, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Update(context.Background(), "AgentJob", "default", job.ObjectMeta.Name, data, job.ObjectMeta.ResourceVersion); err != nil {
		t.Fatal(err)
	}
}

func delegation(t *testing.T, id, member, goal string) string {
	t.Helper()
	raw, err := collaboration.EncodeOperations([]collaboration.Operation{{Kind: collaboration.OpDelegate, OperationID: id, To: member, Goal: goal}}, 131072)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
