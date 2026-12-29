// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package kindaccess

import (
	"context"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

const submittedBy = "kognition.dev/submitted-by"

// dryRunCreateObject is dryRunCreate that also returns the object the cluster would
// have stored, which shows what admission wrote into it.
func (p *principal) dryRunCreateObject(resource, namespace string, object *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	var created *unstructured.Unstructured
	err := retryThroughWebhookOutage(func(ctx context.Context) error {
		var createErr error
		created, createErr = p.dyn.Resource(kognitionResource(resource)).Namespace(namespace).Create(ctx, object.DeepCopy(), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return createErr
	})
	return created, err
}

// create stores the object as the principal, through the deployed webhook, and
// removes it as the administrator when the test ends.
func (p *principal) create(t *testing.T, resource string, object *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	var created *unstructured.Unstructured
	err := retryThroughWebhookOutage(func(ctx context.Context) error {
		var createErr error
		created, createErr = p.dyn.Resource(kognitionResource(resource)).Namespace(object.GetNamespace()).Create(ctx, object.DeepCopy(), metav1.CreateOptions{})
		return createErr
	})
	if err != nil {
		t.Fatalf("%s creating %s %s: %v", p.name, resource, object.GetName(), err)
	}
	t.Cleanup(func() {
		_ = s.dyn.Resource(kognitionResource(resource)).Namespace(object.GetNamespace()).Delete(context.Background(), object.GetName(), metav1.DeleteOptions{})
	})
	return created
}

func submitterOf(object *unstructured.Unstructured) string {
	return object.GetAnnotations()[submittedBy]
}

func withAnnotation(object *unstructured.Unstructured, key, value string) *unstructured.Unstructured {
	object.SetAnnotations(map[string]string{key: value})
	return object
}

// The deployed webhook, not the caller, decides who submitted a run or authored a
// Solution: the value is the authenticated requester, whatever the request says, and
// no later update changes it.
func TestTheDeployedWebhookRecordsWhoSubmittedARunAndAuthoredASolution(t *testing.T) {
	withWebhook(t)
	for _, cred := range credentials {
		t.Run(string(cred), func(t *testing.T) {
			group := []string{"kognition.dev"}
			person := customRole(t, cred, "e2e-stamp", []rbacv1.PolicyRule{
				{APIGroups: group, Resources: []string{"workflowruns"}, Verbs: []string{"create", "update", "get"}},
				{APIGroups: group, Resources: []string{"solutions"}, Verbs: []string{"create"}},
				{APIGroups: group, Resources: []string{"agentjobs"}, Verbs: []string{"create"}},
				{APIGroups: group, Resources: []string{"workflows"}, Verbs: []string{"use"}, ResourceNames: []string{"approved"}},
			})
			run := newObject("WorkflowRun", "e2e-stamped-run-"+string(cred), map[string]any{"workflowRef": map[string]any{"name": "approved"}})

			// A forged value is replaced, not honored and not refused.
			forged, err := person.dryRunCreateObject("workflowruns", nsA, withAnnotation(run.DeepCopy(), submittedBy, "the-ceo"))
			if err != nil {
				t.Fatalf("a run with a forged submitter was refused instead of corrected: %v", err)
			}
			if got := submitterOf(forged); got != person.username() {
				t.Errorf("a forged submitter became %q, want the requester %q", got, person.username())
			}
			plain, err := person.dryRunCreateObject("workflowruns", nsA, run.DeepCopy())
			if err != nil || submitterOf(plain) != person.username() {
				t.Errorf("a run's submitter = %q (err %v), want %q", submitterOf(plain), err, person.username())
			}

			solution := newObject("Solution", "e2e-stamped-solution-"+string(cred), map[string]any{
				"goal": "ship it", "target": map[string]any{"kind": "Workflow", "ref": map[string]any{"name": "approved"}},
			})
			authored, err := person.dryRunCreateObject("solutions", nsA, withAnnotation(solution.DeepCopy(), submittedBy, "the-ceo"))
			if err != nil || submitterOf(authored) != person.username() {
				t.Errorf("a Solution's author = %q (err %v), want %q", submitterOf(authored), err, person.username())
			}

			// Once recorded it cannot be rewritten, even by someone who may update the run.
			stored := person.create(t, "workflowruns", run)
			if submitterOf(stored) != person.username() {
				t.Fatalf("the stored run's submitter = %q, want %q", submitterOf(stored), person.username())
			}
			rewrite := stored.DeepCopy()
			rewrite.SetAnnotations(map[string]string{submittedBy: "mallory"})
			var updated *unstructured.Unstructured
			if err := retryThroughWebhookOutage(func(ctx context.Context) error {
				var updateErr error
				updated, updateErr = person.dyn.Resource(kognitionResource("workflowruns")).Namespace(nsA).Update(ctx, rewrite, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
				return updateErr
			}); err != nil {
				t.Fatalf("an update that rewrites the submitter was refused instead of corrected: %v", err)
			}
			if got := submitterOf(updated); got != person.username() {
				t.Errorf("a rewritten submitter became %q, want %q to stay", got, person.username())
			}
		})
	}
}

// The deployed webhook lets only the controller record a run's progress, so nobody
// can submit a run already approved or approve a pending one without a vote.
func TestTheDeployedWebhookRefusesRunProgressFromAnyoneButTheController(t *testing.T) {
	withWebhook(t)
	const approvedSteps = "kognition.dev/approved-steps"
	for _, cred := range credentials {
		t.Run(string(cred), func(t *testing.T) {
			workflow := "e2e-gate-progress-" + string(cred)
			adminCreate(t, "workflows", workflowWithGate(workflow, false))
			group := []string{"kognition.dev"}
			person := customRole(t, cred, "e2e-gate-progress", []rbacv1.PolicyRule{
				{APIGroups: group, Resources: []string{"workflowruns"}, Verbs: []string{"create", "update", "get"}},
				{APIGroups: group, Resources: []string{"workflows"}, Verbs: []string{"use"}, ResourceNames: []string{workflow}},
			})
			run := newObject("WorkflowRun", "e2e-progress-run-"+string(cred), map[string]any{"workflowRef": map[string]any{"name": workflow}})

			expectWebhookDenial(t, "submitting a run already approved",
				person.dryRunCreate("workflowruns", nsA, withAnnotation(run.DeepCopy(), approvedSteps, "publisher")), "create an ApprovalDecision")

			stored := person.create(t, "workflowruns", run)
			approve := stored.DeepCopy()
			annotations := approve.GetAnnotations()
			annotations[approvedSteps] = "publisher"
			approve.SetAnnotations(annotations)
			update := func(client dynamic.Interface) error {
				return retryThroughWebhookOutage(func(ctx context.Context) error {
					_, err := client.Resource(kognitionResource("workflowruns")).Namespace(nsA).Update(ctx, approve, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
					return err
				})
			}
			expectWebhookDenial(t, "approving a pending run by editing it", update(person.dyn), "create an ApprovalDecision")
			expectAdmitted(t, "the controller recording an approval", update(asUsername(t, controllerUsername(t))))
		})
	}
}

// The deployed webhook records on every vote the run it names, whatever the request
// says, so a later run that reuses the name inherits nothing.
func TestTheDeployedWebhookBindsAVoteToItsRun(t *testing.T) {
	withWebhook(t)
	const runUID = "kognition.dev/workflow-run-uid"
	for _, cred := range credentials {
		t.Run(string(cred), func(t *testing.T) {
			workflow := "e2e-gate-bound-" + string(cred)
			adminCreate(t, "workflows", workflowWithGate(workflow, false))
			group := []string{"kognition.dev"}
			person := customRole(t, cred, "e2e-gate-bound", []rbacv1.PolicyRule{
				{APIGroups: group, Resources: []string{"workflowruns", "approvaldecisions"}, Verbs: []string{"create"}},
				{APIGroups: group, Resources: []string{"workflows"}, Verbs: []string{"use"}, ResourceNames: []string{workflow}},
			})
			name := "e2e-bound-run-" + string(cred)
			run := person.create(t, "workflowruns", newObject("WorkflowRun", name, map[string]any{"workflowRef": map[string]any{"name": workflow}}))

			eventually(t, 60*time.Second, "the webhook binds a vote to the run", func() (bool, error) {
				vote, err := person.dryRunCreateObject("approvaldecisions", nsA, withAnnotation(approvalVote(name, person.username(), "approve"), runUID, "another-run"))
				if err != nil {
					return false, err
				}
				return vote.GetAnnotations()[runUID] == string(run.GetUID()), nil
			})
		})
	}
}

func workflowWithGate(name string, independent bool) *unstructured.Unstructured {
	gate := map[string]any{"from": "drafter", "to": "publisher", "requiredApprovers": int64(1)}
	if independent {
		gate["requireIndependentApprover"] = true
	}
	return newObject("Workflow", name, map[string]any{
		"steps": []any{
			map[string]any{"name": "drafter", "agentRef": map[string]any{"name": "agent"}, "input": "draft"},
			map[string]any{"name": "publisher", "agentRef": map[string]any{"name": "agent"}, "input": "publish"},
		},
		"edges":         []any{map[string]any{"from": "drafter", "to": "publisher"}},
		"approvalGates": []any{gate},
	})
}

func approvalVote(run, approver, decision string) *unstructured.Unstructured {
	return newObject("ApprovalDecision", "e2e-gate-vote", map[string]any{
		"workflowRunRef": map[string]any{"name": run}, "step": "publisher", "decision": decision, "approver": approver,
	})
}

// A gate that asks for an independent approver refuses the approval of the person who
// submitted the run, on the deployed webhook, with both credential types. Another
// person's approval, the submitter's rejection, and an approval at a gate that does not
// ask are all accepted.
func TestAnApprovalByTheRunsSubmitterIsRefusedWhereTheGateAsksForIndependence(t *testing.T) {
	withWebhook(t)
	for _, cred := range credentials {
		t.Run(string(cred), func(t *testing.T) {
			ctx := testContext(t)
			strict, open := "e2e-gate-strict-"+string(cred), "e2e-gate-open-"+string(cred)
			adminCreate(t, "workflows", workflowWithGate(strict, true))
			adminCreate(t, "workflows", workflowWithGate(open, false))
			// The cluster keeps the field the CRD declares: a CRD that did not know it
			// would drop it and every gate would silently stop asking.
			workflow, err := s.dyn.Resource(kognitionResource("workflows")).Namespace(nsA).Get(ctx, strict, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			gates, _, _ := unstructured.NestedSlice(workflow.Object, "spec", "approvalGates")
			if len(gates) != 1 || gates[0].(map[string]any)["requireIndependentApprover"] != true {
				t.Fatalf("the stored gate lost requireIndependentApprover: %#v", gates)
			}

			group := []string{"kognition.dev"}
			submitter := customRole(t, cred, "e2e-gate-submitter", []rbacv1.PolicyRule{
				{APIGroups: group, Resources: []string{"workflowruns", "approvaldecisions"}, Verbs: []string{"create"}},
				{APIGroups: group, Resources: []string{"workflows"}, Verbs: []string{"use"}, ResourceNames: []string{strict, open}},
			})
			strictRun, openRun := "e2e-gate-run-strict-"+string(cred), "e2e-gate-run-open-"+string(cred)
			submitter.create(t, "workflowruns", newObject("WorkflowRun", strictRun, map[string]any{"workflowRef": map[string]any{"name": strict}}))
			submitter.create(t, "workflowruns", newObject("WorkflowRun", openRun, map[string]any{"workflowRef": map[string]any{"name": open}}))
			approver := s.byRole["kognition-approver"][cred]

			// The webhook reads the run from the cluster, which may take a moment to
			// show a run that was just created; until it does, a vote is not refused.
			eventually(t, 60*time.Second, "the webhook refuses the submitter's approval of the strict run", func() (bool, error) {
				err := submitter.dryRunCreate("approvaldecisions", nsA, approvalVote(strictRun, submitter.username(), "approve"))
				return err != nil && apierrors.IsForbidden(err) && strings.Contains(err.Error(), "other than the person who submitted the run"), nil
			})
			expectWebhookDenial(t, "the submitter approving their own run",
				submitter.dryRunCreate("approvaldecisions", nsA, approvalVote(strictRun, submitter.username(), "approve")), "other than the person who submitted the run")
			expectAdmitted(t, "another person approving the strict run",
				approver.dryRunCreate("approvaldecisions", nsA, approvalVote(strictRun, approver.username(), "approve")))
			expectAdmitted(t, "the submitter rejecting their own strict run",
				submitter.dryRunCreate("approvaldecisions", nsA, approvalVote(strictRun, submitter.username(), "deny")))
			expectAdmitted(t, "the submitter approving a run whose gate does not ask for independence",
				submitter.dryRunCreate("approvaldecisions", nsA, approvalVote(openRun, submitter.username(), "approve")))
		})
	}
}
