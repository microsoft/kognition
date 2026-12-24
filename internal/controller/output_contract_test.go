// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"reflect"
	"testing"

	"go.uber.org/zap/zaptest"

	"github.com/kognition-ai/kognition/api/v1alpha1"
)

func TestAgentJobContractReachesTheInstance(t *testing.T) {
	contract := &v1alpha1.OutputContract{Format: "JSON", RequiredFields: []string{"summary"}}
	for _, tc := range []struct {
		name     string
		contract *v1alpha1.OutputContract
		owner    string
		want     string
		present  bool
	}{
		{"job contract", contract, "", `{"format":"JSON","requiredFields":["summary"]}`, true},
		{"no contract leaves the agent default in play", nil, "", "", false},
		{"workflow step without contract ignores the agent default", nil, "WorkflowRun", "null", true},
		{"team member without contract ignores the agent default", nil, "Workflow", "null", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMemStore()
			job := makeAgentJob("default", "job")
			job.Spec.OutputContract = tc.contract
			if tc.owner != "" {
				job.ObjectMeta.OwnerReferences = []v1alpha1.OwnerReference{{Kind: tc.owner, Name: "owner", UID: "u"}}
			}
			storeJob(t, s, job)
			r := NewAgentJobReconciler(s, zaptest.NewLogger(t))
			for range 2 {
				if _, err := r.Reconcile(context.Background(), Request{Namespace: "default", Name: "job"}); err != nil {
					t.Fatal(err)
				}
			}
			instances := listJobInstances(t, s, "default")
			if len(instances) != 1 {
				t.Fatalf("instances = %d", len(instances))
			}
			got, present := instances[0].Spec.SessionContext[OutputContractContextKey]
			if present != tc.present || got != tc.want {
				t.Fatalf("output_contract = %q (present=%t), want %q (present=%t)", got, present, tc.want, tc.present)
			}
		})
	}
}

func TestInstanceAsksForAndChecksTheEffectiveContract(t *testing.T) {
	agentDefault := &v1alpha1.OutputContract{Format: "JSON", RequiredFields: []string{"summary"}}
	for _, tc := range []struct {
		name       string
		call       string
		dispatched string
		validation *v1alpha1.OutputValidation
	}{
		{"agent default applies to a direct call", "", `{"format":"JSON","requiredFields":["summary"]}`,
			&v1alpha1.OutputValidation{Status: "Passed", Reason: "ContractSatisfied", FormatRequest: "JSONMode"}},
		{"null suppresses the agent default", "null", "", nil},
		{"call contract replaces the default and can be check-only", `{"format":"JSON","requiredFields":["title"],"validateOnly":true}`, "",
			&v1alpha1.OutputValidation{Status: "Failed", Reason: "MissingRequiredFields", MissingFields: []string{"title"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMemStore()
			storeUpdatedAgent(t, s, v1alpha1.Agent{
				ObjectMeta: v1alpha1.ObjectMeta{Namespace: "default", Name: "writer"},
				Spec: v1alpha1.AgentSpec{
					ModelRef: v1alpha1.LocalObjectReference{Name: "m"}, Instructions: v1alpha1.AgentInstructions{Inline: "write"},
					OutputContract: agentDefault,
				},
			})
			inst := makeInstance("default", "call", "writer", v1alpha1.PhasePending)
			inst.ObjectMeta.Finalizers = []string{AgentInstanceFinalizer}
			if tc.call != "" {
				inst.Spec.SessionContext[OutputContractContextKey] = tc.call
			}
			storeInstance(t, s, inst)
			dispatcher := &mockDispatcher{sessionID: "s1", statusSet: true, status: RuntimeStatus{
				Alive: true, Completed: true, Output: `{"summary":"ok"}`, FormatRequest: "JSONMode",
			}}
			r := NewAgentInstanceReconcilerWithDispatcher(s, dispatcher, zaptest.NewLogger(t))
			for range 2 {
				if _, err := r.Reconcile(context.Background(), Request{Namespace: "default", Name: "call", Kind: "AgentInstance"}); err != nil {
					t.Fatal(err)
				}
			}
			if dispatcher.lastInstance == nil {
				t.Fatal("not dispatched")
			}
			if got := dispatcher.lastInstance.Spec.SessionContext[OutputContractContextKey]; got != tc.dispatched {
				t.Fatalf("dispatched contract = %q, want %q", got, tc.dispatched)
			}
			got := getInstance(t, s, "default", "call").Status
			if got.Phase != v1alpha1.PhaseReady || !reflect.DeepEqual(got.Validation, tc.validation) {
				t.Fatalf("phase=%s validation=%+v, want %+v", got.Phase, got.Validation, tc.validation)
			}
		})
	}
}

func TestWorkflowAsksOnlyTheStepThatWritesTheOutput(t *testing.T) {
	es := newEventMemStore()
	wf := makeWorkflow("default", "review")
	wf.Spec.OutputContract = &v1alpha1.OutputContract{Format: "JSON"}
	storeWorkflow(t, es.memStore, wf)
	storeWorkflowRun(t, es, makeWorkflowRun("default", "run", "review"))
	r := NewWorkflowRunReconciler(es, zaptest.NewLogger(t))
	reconcileRunN(t, r, "default", "run", 3)
	markWorkflowRunStepReady(t, es, "default", "run", "plan", "draft")
	reconcileRunN(t, r, "default", "run", 5)

	var asked []string
	for _, job := range listWorkflowJobs(t, es.memStore, "default") {
		step := job.ObjectMeta.Labels[workflowStepLabel]
		if job.Spec.OutputContract != nil {
			asked = append(asked, step)
		}
		if step == "execute" {
			job.Status.Phase, job.Status.Output = v1alpha1.PhaseReady, `{}`
			job.Status.Validation = &v1alpha1.OutputValidation{Status: "Passed", Reason: "ContractSatisfied", FormatRequest: "Instruction"}
			updateJob(t, es.memStore, job)
		}
	}
	if !reflect.DeepEqual(asked, []string{"execute"}) {
		t.Fatalf("steps asked for the contract = %v, want [execute]", asked)
	}
	reconcileRunN(t, r, "default", "run", 5)
	got := getWorkflowRun(t, es, "default", "run").Status.Validation
	want := &v1alpha1.OutputValidation{Status: "Passed", Reason: "ContractSatisfied", FormatRequest: "Instruction"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("validation = %+v, want %+v", got, want)
	}
}
