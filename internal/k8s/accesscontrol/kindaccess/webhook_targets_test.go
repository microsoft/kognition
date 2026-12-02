// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package kindaccess

import (
	"context"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

func kognitionRules(verbs []string, resources ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{accesscatalog.APIGroup}, Resources: resources, Verbs: verbs}
}

func named(verbs []string, resource string, names ...string) rbacv1.PolicyRule {
	rule := kognitionRules(verbs, resource)
	rule.ResourceNames = names
	return rule
}

// adminCreate stores an object as the cluster administrator, through the deployed
// webhook like any other write, and removes it when the test ends.
func adminCreate(t *testing.T, resource string, object *unstructured.Unstructured) {
	t.Helper()
	client := s.dyn.Resource(kognitionResource(resource)).Namespace(object.GetNamespace())
	err := retryThroughWebhookOutage(func(ctx context.Context) error {
		_, createErr := client.Create(ctx, object.DeepCopy(), metav1.CreateOptions{})
		return createErr
	})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create %s %s: %v", resource, object.GetName(), err)
	}
	t.Cleanup(func() { _ = client.Delete(context.Background(), object.GetName(), metav1.DeleteOptions{}) })
}

func adminDelete(t *testing.T, resource, name string) {
	t.Helper()
	client := s.dyn.Resource(kognitionResource(resource)).Namespace(nsA)
	err := retryThroughWebhookOutage(func(ctx context.Context) error { return client.Delete(ctx, name, metav1.DeleteOptions{}) })
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("delete %s %s: %v", resource, name, err)
	}
}

func solution(name, kind, target string) *unstructured.Unstructured {
	return newObject("Solution", name, map[string]any{"goal": "get it done", "target": map[string]any{"kind": kind, "ref": map[string]any{"name": target}}})
}

func agentService(name, agent string) *unstructured.Unstructured {
	return newObject("AgentService", name, map[string]any{"agentRef": map[string]any{"name": agent}})
}

// A Solution starts work later, as the controller, so its author must hold the
// rights to start that work now: create on the job or run, and invoke or use on the
// named target. A service target is judged by the Agent the service reaches
// (TC-0416), on the deployed webhook, with both credential types.
func TestSolutionTargetsAreAuthorizedByTheDeployedWebhook(t *testing.T) {
	withWebhook(t)
	for _, cred := range credentials {
		t.Run(string(cred), func(t *testing.T) {
			serviceName := "e2e-target-svc-" + string(cred)
			adminCreate(t, "agentservices", agentService(serviceName, "approved"))
			// A service whose Agent the solver may not invoke.
			otherServiceName := "e2e-target-other-svc-" + string(cred)
			adminCreate(t, "agentservices", agentService(otherServiceName, "payroll"))

			solver := customRole(t, cred, "e2e-solver", []rbacv1.PolicyRule{
				kognitionRules([]string{"create"}, "solutions", "agentjobs", "workflowruns"),
				named([]string{"invoke"}, "agents", "approved"),
				named([]string{"use"}, "workflows", "approved"),
			})
			// May write Solutions and invoke the Agent, but may not start a job.
			writer := customRole(t, cred, "e2e-solution-writer", []rbacv1.PolicyRule{
				kognitionRules([]string{"create"}, "solutions"),
				named([]string{"invoke"}, "agents", "approved"),
			})
			// May write Solutions and use the Workflow, but may not start a run.
			runless := customRole(t, cred, "e2e-solution-runless", []rbacv1.PolicyRule{
				kognitionRules([]string{"create"}, "solutions"),
				named([]string{"use"}, "workflows", "approved"),
			})

			expectAdmitted(t, "a Solution that targets the Agent its author may invoke", solver.dryRunCreate("solutions", nsA, solution("e2e-sol", "Agent", "approved")))
			expectWebhookDenial(t, "a Solution that targets another Agent", solver.dryRunCreate("solutions", nsA, solution("e2e-sol", "Agent", "payroll")), "may not invoke agents payroll")
			expectAdmitted(t, "a Solution that targets the Workflow its author may use", solver.dryRunCreate("solutions", nsA, solution("e2e-sol", "Workflow", "approved")))
			expectWebhookDenial(t, "a Solution that targets another Workflow", solver.dryRunCreate("solutions", nsA, solution("e2e-sol", "Workflow", "payroll")), "may not use workflows payroll")
			expectAdmitted(t, "a Solution that targets a service of the Agent its author may invoke", solver.dryRunCreate("solutions", nsA, solution("e2e-sol", "AgentService", serviceName)))
			// The service exists and the author may create jobs, so only the Agent
			// behind the service decides: the reason names that Agent, not the service.
			expectWebhookDenial(t, "a Solution that targets a service of an Agent its author may not invoke", solver.dryRunCreate("solutions", nsA, solution("e2e-sol", "AgentService", otherServiceName)), "may not invoke agents payroll")
			expectWebhookDenial(t, "a Solution that targets a service that does not exist", solver.dryRunCreate("solutions", nsA, solution("e2e-sol", "AgentService", "no-such-service")), "cannot be resolved")
			expectWebhookDenial(t, "a Solution from an author who may not start a job", writer.dryRunCreate("solutions", nsA, solution("e2e-sol", "Agent", "approved")), "may not create agentjobs")
			expectWebhookDenial(t, "a Solution that targets a Workflow from an author who may not start a run", runless.dryRunCreate("solutions", nsA, solution("e2e-sol", "Workflow", "approved")), "may not create workflowruns")
		})
	}
}

// A job that carries an inline agent authors an Agent through the controller, so
// the submitter needs `create` on agents as well as `create` on agentjobs (TC-0417).
func TestInlineAgentAuthoringThroughAJobIsAuthorizedByTheDeployedWebhook(t *testing.T) {
	withWebhook(t)
	inline := func() *unstructured.Unstructured {
		return newObject("AgentJob", "e2e-inline-job", map[string]any{
			"input": "go",
			"agentSpec": map[string]any{
				"modelRef":     map[string]any{"name": "any-model"},
				"instructions": map[string]any{"inline": "be helpful"},
			},
		})
	}
	byRef := func(agent string) *unstructured.Unstructured {
		return newObject("AgentJob", "e2e-ref-job", map[string]any{"agentRef": map[string]any{"name": agent}, "input": "go"})
	}
	for _, cred := range credentials {
		t.Run(string(cred), func(t *testing.T) {
			consumer := s.byRole["kognition-consumer"][cred]
			author := customRole(t, cred, "e2e-job-author", []rbacv1.PolicyRule{
				kognitionRules([]string{"create"}, "agentjobs", "agents"),
			})

			// The shipped consumer runs any Agent in its namespace but may not define one.
			expectAdmitted(t, "a consumer's job for an existing Agent", consumer.dryRunCreate("agentjobs", nsA, byRef("any-agent")))
			expectWebhookDenial(t, "a consumer's job with an inline Agent", consumer.dryRunCreate("agentjobs", nsA, inline()), "may not create agents")
			// A person who may define Agents may submit one inline, and still may not
			// run an Agent they cannot invoke.
			expectAdmitted(t, "a job with an inline Agent from a person who may create Agents", author.dryRunCreate("agentjobs", nsA, inline()))
			expectWebhookDenial(t, "a job for an existing Agent from a person without invoke", author.dryRunCreate("agentjobs", nsA, byRef("payroll")), "may not invoke agents payroll")
		})
	}
}

// Deleting a service that a Solution targets and creating it again under the same
// name must not let its author point the Solution at an Agent they may not invoke
// (review of #69), on the deployed webhook.
func TestRecreatingATargetedAgentServiceIsAuthorizedByTheDeployedWebhook(t *testing.T) {
	withWebhook(t)
	for _, cred := range credentials {
		t.Run(string(cred), func(t *testing.T) {
			targeted := "e2e-recreate-svc-" + string(cred)
			adminCreate(t, "agentservices", agentService(targeted, "approved"))
			adminCreate(t, "solutions", solution("e2e-recreate-sol-"+string(cred), "AgentService", targeted))
			adminDelete(t, "agentservices", targeted)

			writer := customRole(t, cred, "e2e-service-writer", []rbacv1.PolicyRule{
				kognitionRules([]string{"create"}, "agentservices"),
				named([]string{"invoke"}, "agents", "approved"),
			})

			expectWebhookDenial(t, "a service created again under a Solution's target and pointing at an Agent the writer may not invoke",
				writer.dryRunCreate("agentservices", nsA, agentService(targeted, "payroll")), "may not invoke agents payroll")
			expectAdmitted(t, "a service created again under a Solution's target and pointing at an Agent the writer may invoke",
				writer.dryRunCreate("agentservices", nsA, agentService(targeted, "approved")))
			expectAdmitted(t, "a new service that no Solution targets stays free",
				writer.dryRunCreate("agentservices", nsA, agentService("e2e-untargeted-svc-"+string(cred), "payroll")))
		})
	}
}
