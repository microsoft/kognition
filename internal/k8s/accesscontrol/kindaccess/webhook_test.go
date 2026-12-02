// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package kindaccess

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

const webhookEnv = "KOGNITION_ACCESS_WEBHOOK"

// withWebhook skips a test unless the chart, and so its admission webhook, is
// installed: the script sets the variable for a full-chart run.
func withWebhook(t *testing.T) {
	t.Helper()
	if os.Getenv(webhookEnv) != "1" {
		t.Skip("the chart's admission webhook is not installed in this run")
	}
	withRoles(t)
}

// username is the identity the API server puts in the admission request.
func (p *principal) username() string {
	if p.cred == token {
		return fmt.Sprintf("system:serviceaccount:%s:%s", p.subject.Namespace, p.name)
	}
	return p.name
}

func kognitionResource(resource string) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: accesscatalog.APIGroup, Version: "v1alpha1", Resource: resource}
}

func newObject(kind, name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": accesscatalog.APIGroup + "/v1alpha1",
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": nsA},
		"spec":       spec,
	}}
}

// dryRunCreate asks the cluster to admit the object without storing it, so the real
// RBAC check and the deployed webhook both run and nothing is left behind.
func (p *principal) dryRunCreate(resource string, namespace string, object *unstructured.Unstructured) error {
	return retryThroughWebhookOutage(func(ctx context.Context) error {
		_, err := p.dyn.Resource(kognitionResource(resource)).Namespace(namespace).Create(ctx, object.DeepCopy(), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err
	})
}

// outcome separates the two ways a request can be refused. RBAC says "... is
// forbidden: ..." before admission; the chart's webhook says `admission webhook
// "..." denied the request: <reason>` after RBAC allowed it.
type outcome struct {
	admitted bool
	byRBAC   bool
	reason   string
}

func classifyRefusal(err error) outcome {
	switch {
	case err == nil:
		return outcome{admitted: true}
	case apierrors.IsForbidden(err) && strings.Contains(err.Error(), "admission webhook"):
		return outcome{reason: err.Error()}
	case apierrors.IsForbidden(err):
		return outcome{byRBAC: true, reason: err.Error()}
	default:
		return outcome{reason: "unexpected error: " + err.Error()}
	}
}

func expectAdmitted(t *testing.T, what string, err error) {
	t.Helper()
	if got := classifyRefusal(err); !got.admitted {
		t.Errorf("%s was refused: %s", what, got.reason)
	}
}

func expectWebhookDenial(t *testing.T, what string, err error, wantReason string) {
	t.Helper()
	got := classifyRefusal(err)
	switch {
	case got.admitted:
		t.Errorf("%s was admitted, the webhook must refuse it", what)
	case got.byRBAC:
		t.Errorf("%s was refused by RBAC, not by the webhook, so the webhook check was not exercised: %s", what, got.reason)
	case !strings.Contains(got.reason, wantReason):
		t.Errorf("%s was refused for the wrong reason: want %q in %s", what, wantReason, got.reason)
	}
}

func TestForgedApprovalDecisionApproverIsRejectedByTheDeployedWebhook(t *testing.T) {
	withWebhook(t)
	for _, cred := range credentials {
		approver, viewer := s.byRole["kognition-approver"][cred], s.byRole["kognition-viewer"][cred]
		t.Run(string(cred), func(t *testing.T) {
			vote := func(who string) *unstructured.Unstructured {
				return newObject("ApprovalDecision", "e2e-vote", map[string]any{
					"workflowRunRef": map[string]any{"name": "run"}, "step": "gate", "decision": "approve", "approver": who,
				})
			}
			expectAdmitted(t, "a vote recorded under the caller's own identity", approver.dryRunCreate("approvaldecisions", nsA, vote(approver.username())))
			expectWebhookDenial(t, "a vote forged in another person's name", approver.dryRunCreate("approvaldecisions", nsA, vote("the-ceo")), "must match the requesting user")
			expectWebhookDenial(t, "a vote forged in the name of the other credential type's principal", approver.dryRunCreate("approvaldecisions", nsA, vote(s.byRole["kognition-approver"][otherCredential(cred)].username())), "must match the requesting user")
			if got := classifyRefusal(viewer.dryRunCreate("approvaldecisions", nsA, vote(viewer.username()))); !got.byRBAC {
				t.Errorf("a viewer must not be able to vote at all: %+v", got)
			}
		})
	}
}

func otherCredential(cred credential) credential {
	if cred == certificate {
		return token
	}
	return certificate
}

func TestForgedAutonomyReviewDeciderIsRejectedByTheDeployedWebhook(t *testing.T) {
	withWebhook(t)
	for _, cred := range credentials {
		approver, viewer := s.byRole["kognition-autonomy-reviewer"][cred], s.byRole["kognition-viewer"][cred]
		t.Run(string(cred), func(t *testing.T) {
			ctx := testContext(t)
			name := "e2e-review-" + string(cred)
			reviews := s.dyn.Resource(kognitionResource("autonomyreviews")).Namespace(nsA)
			if err := retryThroughWebhookOutage(func(ctx context.Context) error {
				_, createErr := reviews.Create(ctx, newObject("AutonomyReview", name, map[string]any{
					"agentRef": map[string]any{"name": "agent"}, "actionDescription": "raise the autonomy class",
				}), metav1.CreateOptions{})
				return createErr
			}); err != nil && !apierrors.IsAlreadyExists(err) {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = reviews.Delete(context.Background(), name, metav1.DeleteOptions{})
			})
			eventually(t, 20*time.Second, "the approver may update the review status", func() (bool, error) {
				return approver.can(ctx, authorizationv1.ResourceAttributes{Namespace: nsA, Group: accesscatalog.APIGroup, Resource: "autonomyreviews", Subresource: "status", Verb: "update", Name: name})
			})

			decide := func(ctx context.Context, decision, by, reason string) *unstructured.Unstructured {
				review, err := reviews.Get(ctx, name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				review = review.DeepCopy()
				_ = unstructured.SetNestedField(review.Object, decision, "status", "decision")
				_ = unstructured.SetNestedField(review.Object, by, "status", "decidedBy")
				_ = unstructured.SetNestedField(review.Object, time.Now().UTC().Format(time.RFC3339), "status", "decidedAt")
				if reason != "" {
					_ = unstructured.SetNestedField(review.Object, reason, "status", "reason")
				}
				return review
			}
			status := func(p *principal, decision, by, reason string) error {
				return retryThroughWebhookOutage(func(ctx context.Context) error {
					_, err := p.dyn.Resource(kognitionResource("autonomyreviews")).Namespace(nsA).UpdateStatus(ctx, decide(ctx, decision, by, reason), metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
					return err
				})
			}
			expectAdmitted(t, "a decision recorded under the caller's own identity", status(approver, "Approved", approver.username(), ""))
			expectWebhookDenial(t, "a decision forged in another person's name", status(approver, "Approved", "the-ceo", ""), "must match the authenticated reviewer")
			expectWebhookDenial(t, "an approval claiming to be the platform's TTL expiry", status(approver, "Approved", "system/ttl", ""), "must match the authenticated reviewer")
			if got := classifyRefusal(status(viewer, "Approved", viewer.username(), "")); !got.byRBAC {
				t.Errorf("a viewer must not be able to decide at all: %+v", got)
			}

			// A TTL denial is the platform's own record of an expiry, so the webhook
			// accepts it from the controller's identity alone: not from a person's
			// client certificate, and not from a ServiceAccount such as the token
			// principal. The controller's own TTL denial is covered by
			// TestControllerRecordsAutonomyReviewExpiryAndTTLDenialThroughTheDeployedWebhook.
			expectWebhookDenial(t, "a TTL denial from this principal", status(approver, "Denied", "system/ttl", "TTL expired"), "only the controller may apply a TTL denial")
			expectWebhookDenial(t, "a TTL denial from this principal in its own name", status(approver, "Denied", approver.username(), "TTL expired"), "only the controller may apply a TTL denial")
		})
	}
}

// customRole binds a principal to a namespaced Role the test creates, so the
// requests below hold exactly the rights listed and nothing else.
func customRole(t *testing.T, cred credential, name string, rules []rbacv1.PolicyRule) *principal {
	t.Helper()
	ctx := testContext(t)
	p, err := s.newPrincipal(ctx, name+"-"+string(cred), cred)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.kube.RbacV1().Roles(nsA).Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: p.name}, Rules: rules}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	if _, err := s.kube.RbacV1().RoleBindings(nsA).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: p.name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: p.name},
		Subjects:   []rbacv1.Subject{p.subject},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = s.kube.RbacV1().RoleBindings(nsA).Delete(context.Background(), p.name, metav1.DeleteOptions{})
		_ = s.kube.RbacV1().Roles(nsA).Delete(context.Background(), p.name, metav1.DeleteOptions{})
	})
	eventually(t, 30*time.Second, "the custom role is observed", func() (bool, error) {
		return p.can(ctx, authorizationv1.ResourceAttributes{Namespace: nsA, Group: accesscatalog.APIGroup, Resource: rules[0].Resources[0], Verb: rules[0].Verbs[0]})
	})
	return p
}

// A person who may create runs and jobs but holds use and invoke only on named
// objects must not be able to run anything else through the controller's
// identity. These are the checks that need the deployed webhook (TC-0414, TC-0416,
// TC-0417 and the controller-only routing rule), with both credential types.
func TestSubmissionsAreAuthorizedByTheDeployedWebhook(t *testing.T) {
	withWebhook(t)
	for _, cred := range credentials {
		t.Run(string(cred), func(t *testing.T) {
			group := []string{accesscatalog.APIGroup}
			submitter := customRole(t, cred, "e2e-submitter", []rbacv1.PolicyRule{
				{APIGroups: group, Resources: []string{"workflowruns", "agentjobs", "agentinstances"}, Verbs: []string{"create"}},
				{APIGroups: group, Resources: []string{"workflows"}, Verbs: []string{"use"}, ResourceNames: []string{"approved"}},
				{APIGroups: group, Resources: []string{"agents"}, Verbs: []string{"invoke"}, ResourceNames: []string{"approved"}},
			})

			run := func(workflow string) *unstructured.Unstructured {
				return newObject("WorkflowRun", "e2e-run", map[string]any{"workflowRef": map[string]any{"name": workflow}})
			}
			job := func(agent string) *unstructured.Unstructured {
				return newObject("AgentJob", "e2e-job", map[string]any{"agentRef": map[string]any{"name": agent}, "input": "go"})
			}
			chat := func(agent string) *unstructured.Unstructured {
				return newObject("AgentInstance", "e2e-chat", map[string]any{"agentRef": map[string]any{"name": agent}, "revision": int64(1)})
			}
			routed := func(object *unstructured.Unstructured) *unstructured.Unstructured {
				object.SetAnnotations(map[string]string{"kognition.dev/agent-service": "payroll-api"})
				return object
			}

			expectAdmitted(t, "a run of the workflow the person may use", submitter.dryRunCreate("workflowruns", nsA, run("approved")))
			expectWebhookDenial(t, "a run of another workflow", submitter.dryRunCreate("workflowruns", nsA, run("payroll")), "may not use workflow payroll")

			expectAdmitted(t, "a job for the agent the person may invoke", submitter.dryRunCreate("agentjobs", nsA, job("approved")))
			expectWebhookDenial(t, "a job for another agent", submitter.dryRunCreate("agentjobs", nsA, job("payroll")), "may not invoke agents payroll")
			expectWebhookDenial(t, "a job with the controller-only routing annotation", submitter.dryRunCreate("agentjobs", nsA, routed(job("approved"))), "set only by the controller")

			expectAdmitted(t, "a conversation with the agent the person may invoke", submitter.dryRunCreate("agentinstances", nsA, chat("approved")))
			expectWebhookDenial(t, "a conversation with another agent", submitter.dryRunCreate("agentinstances", nsA, chat("payroll")), "may not invoke agents payroll")
			expectWebhookDenial(t, "an instance with the controller-only routing annotation", submitter.dryRunCreate("agentinstances", nsA, routed(chat("approved"))), "set only by the controller")

			// RBAC still stops a request in another namespace before the webhook runs.
			if got := classifyRefusal(submitter.dryRunCreate("workflowruns", nsB, run("approved"))); !got.byRBAC {
				t.Errorf("a binding in team-a reached team-b: %+v", got)
			}
		})
	}
}

func TestGrantsAreAuthorizedByTheDeployedWebhook(t *testing.T) {
	withWebhook(t)
	for _, cred := range credentials {
		t.Run(string(cred), func(t *testing.T) {
			role := func() *unstructured.Unstructured {
				object := newObject("AgentRole", "e2e-role", nil)
				object.Object["rules"] = []any{map[string]any{"resources": []any{"Tool"}, "verbs": []any{"get"}}}
				delete(object.Object, "spec")
				return object
			}
			// A person who may create agent roles but holds no grant verb cannot delegate.
			author := customRole(t, cred, "e2e-author", []rbacv1.PolicyRule{
				{APIGroups: []string{accesscatalog.APIGroup}, Resources: []string{"agentroles"}, Verbs: []string{"create"}},
			})
			expectWebhookDenial(t, "an agent role from a person without the grant verb", author.dryRunCreate("agentroles", nsA, role()), "may not grant")
			expectAdmitted(t, "an agent role from the shipped grant-admin", s.byRole["kognition-grant-admin"][cred].dryRunCreate("agentroles", nsA, role()))
		})
	}
}
