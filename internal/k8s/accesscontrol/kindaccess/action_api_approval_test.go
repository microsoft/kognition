// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package kindaccess

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/accesscatalog"
	k8saudit "github.com/kognition-ai/kognition/internal/k8s/audit"
	"github.com/kognition-ai/kognition/internal/observability"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

// A decision made through the action API is recorded as the person who made it, by the resource
// webhook, against a real RuntimeApproval in a real cluster. The approvals are made the way the
// controller makes them (as its identity, through the same admission rules), because nothing in this
// cluster raises one: there is no model and no tool gateway. Everything after that is real: the access
// reviews, the TokenReview of the server's own token, the owner and the autonomy class the facts are
// read from, and the status write.
//
// A person here is a client-certificate principal. The webhook accepts an attested identity only if it
// is a person's (no `system:` username), so a ServiceAccount cannot decide through the action API by
// design (ADR-0035, OD-7q): it stays on the bearer-token endpoint, which is what the ServiceAccount
// principals use below. A person with a bearer token (an OIDC user) would have both channels; kind has
// no identity provider, so no principal here has both.

var approvalSeq atomic.Int64

// approvalIssuer is what every channel records as the issuer of a person's identity.
const approvalIssuer = "kubernetes.io/tokenreview"

// approvalFixture is one RuntimeApproval the test can decide.
type approvalFixture struct {
	invocationID string
	name         string
}

// asController speaks as the identity the chart configures as the controller. The controller is not
// running in this tier and its role is not granted until it is activated, so RBAC is bypassed with
// system:masters (see asUsername); the deployed webhook's admission rules are what decide.
func asController(t *testing.T) dynamic.Interface {
	t.Helper()
	return asUsername(t, controllerUsername(t))
}

var (
	approvalsResource = kognitionResource("runtimeapprovals")
	classesResource   = kognitionResource("autonomyclasses")
)

// autonomyClass makes a cluster-wide class that says whether the owner of an invocation may approve
// its actions, and returns the reference an approval pins.
func autonomyClass(t *testing.T, independent bool) map[string]any {
	t.Helper()
	name := fmt.Sprintf("e2e-%s-%s-%d", map[bool]string{true: "independent", false: "open"}[independent], runTag, approvalSeq.Add(1))
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": accesscatalog.APIGroup + "/v1alpha1", "kind": "AutonomyClass",
		"metadata": map[string]any{"name": name},
		"spec": map[string]any{
			"level": int64(10), "requiresApproval": true, "maxCostPerAction": int64(10),
			"approvalPolicy": map[string]any{
				"toolInvocation": "always", "memoryWrite": "never", "externalCommunication": "always", "costThreshold": int64(5),
				"requireIndependentApprover": independent,
			},
			"constraints": map[string]any{"maxConcurrentActions": int64(3), "maxTokenBudgetPerAction": int64(4096)},
		},
	}}
	created, err := s.dyn.Resource(classesResource).Create(testContext(t), object, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("create the autonomy class: %v", err)
	}
	t.Cleanup(func() { _ = s.dyn.Resource(classesResource).Delete(context.Background(), name, metav1.DeleteOptions{}) })
	return map[string]any{"kind": "AutonomyClass", "scope": "Cluster", "name": name, "uid": string(created.GetUID()), "resourceVersion": resourceVersion(t, created)}
}

func resourceVersion(t *testing.T, object *unstructured.Unstructured) int64 {
	t.Helper()
	version, err := strconv.ParseInt(object.GetResourceVersion(), 10, 64)
	if err != nil || version <= 0 {
		t.Fatalf("%s has no usable resourceVersion %q", object.GetName(), object.GetResourceVersion())
	}
	return version
}

// invocationOf makes the owner start an invocation through the action API and returns the
// AgentInstance behind it, which is what the approval names as the invocation it was raised for.
func invocationOf(t *testing.T, owner *principal) *unstructured.Unstructured {
	t.Helper()
	made := owner.call(t, http.MethodPost, actionPath(nsA, "agentinvocations", ""), invocationBody("approved", promptMarker+" for an approval", fmt.Sprintf("approval-%d", approvalSeq.Add(1))))
	if made.code != http.StatusCreated {
		t.Fatalf("%s starting an invocation: %s", owner.name, made)
	}
	instance, err := s.dyn.Resource(kognitionResource("agentinstances")).Namespace(nsA).Get(testContext(t), nameOf(t, made), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the instance behind the invocation: %v", err)
	}
	return instance
}

// newApproval creates a pending RuntimeApproval for the invocation, under the class, as the controller.
func newApproval(t *testing.T, instance *unstructured.Unstructured, class map[string]any) approvalFixture {
	t.Helper()
	invocationID := fmt.Sprintf("e2e-approval-%s-%d", runTag, approvalSeq.Add(1))
	name := runtimeapproval.CanonicalName(nsA, invocationID)
	reference := func(kind, name, uid string) map[string]any {
		return map[string]any{"kind": kind, "scope": "Namespaced", "namespace": nsA, "name": name, "uid": uid, "resourceVersion": int64(1)}
	}
	instanceRef := reference("AgentInstance", instance.GetName(), string(instance.GetUID()))
	instanceRef["resourceVersion"] = resourceVersion(t, instance)
	now := time.Now().UTC()
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": accesscatalog.APIGroup + "/v1alpha1", "kind": "RuntimeApproval",
		"metadata": map[string]any{"name": name, "namespace": nsA, "finalizers": []any{k8s.RuntimeApprovalCompactionFinalizer}},
		"spec": map[string]any{
			"workspace": nsA, "invocationID": invocationID, "initialDecision": "Pending", "plane": "Tool", "operation": "invoke",
			"agentRef":         reference("Agent", "approved", "agent-uid-"+runTag),
			"agentIdentityRef": reference("AgentIdentity", "e2e-identity", "identity-uid-"+runTag),
			"agentInstanceRef": instanceRef,
			"sessionRef":       "e2e-session-" + runTag,
			"targetRef":        reference("Tool", "e2e-tool", "tool-uid-"+runTag),
			"autonomyClassRef": class,
			// The key and epoch are the ones the chart's key Secret holds; the tag is checked for its shape
			// when a decision is made, and for its value only when an action is claimed.
			"binding": map[string]any{
				"format": "kognition-runtime-action-v1", "algorithm": "HMAC-SHA-256", "domain": "kognition.dev/runtime-approval/action/v1",
				"epoch": int64(1), "keyVersion": int64(1), "tag": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
			},
			"createdAt": now.Add(-time.Minute).Format(time.RFC3339), "expiresAt": now.Add(time.Hour).Format(time.RFC3339),
		},
	}}
	controller := asController(t)
	created, err := controller.Resource(approvalsResource).Namespace(nsA).Create(testContext(t), object, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("create the RuntimeApproval as the controller: %v", err)
	}
	// There is no cleanup, on purpose: the validator refuses to delete an approval until its decision
	// evidence is delivered and its execution is terminal, and removing the compaction finalizer to get
	// round that would be the controller's job, done wrongly. The names are unique to the run, and the
	// cluster is disposable.
	created.Object["status"] = map[string]any{"decisionState": "Pending", "executionState": "NotStarted"}
	if _, err := controller.Resource(approvalsResource).Namespace(nsA).UpdateStatus(testContext(t), created, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("give the RuntimeApproval its initial status as the controller: %v", err)
	}
	return approvalFixture{invocationID: invocationID, name: name}
}

// read is the approval as the cluster holds it.
func (f approvalFixture) read(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	object, err := s.dyn.Resource(approvalsResource).Namespace(nsA).Get(testContext(t), f.name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read RuntimeApproval %s: %v", f.name, err)
	}
	return object
}

func (f approvalFixture) version(t *testing.T) int64 { return resourceVersion(t, f.read(t)) }

func (f approvalFixture) status(t *testing.T) map[string]any {
	t.Helper()
	status, _, _ := unstructured.NestedMap(f.read(t).Object, "status")
	return status
}

// undecided reports an approval that someone's decision was recorded on.
func (f approvalFixture) undecided(t *testing.T, why string) {
	t.Helper()
	status := f.status(t)
	if status["decisionState"] != "Pending" || status["decidedBySubject"] != nil {
		t.Errorf("%s, but the approval was changed: %v", why, status)
	}
}

func decisionRequest(f approvalFixture, decision string, version int64) map[string]any {
	return map[string]any{
		"apiVersion": accesscatalog.ActionAPIGroup + "/v1alpha1", "kind": "RuntimeApprovalDecision", "metadata": map[string]any{"namespace": nsA},
		"spec": map[string]any{"approvalName": f.name, "invocationID": f.invocationID, "decision": decision, "expectedResourceVersion": version},
	}
}

func (f approvalFixture) decide(t *testing.T, person *principal, decision string, version int64) reply {
	t.Helper()
	return person.call(t, http.MethodPost, actionPath(nsA, "runtimeapprovaldecisions", ""), decisionRequest(f, decision, version))
}

// decideAs is decide for a goroutine: it reports an error instead of failing the test.
func (f approvalFixture) decideAs(person *principal, decision string, version int64) (reply, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return call(ctx, person.kube, http.MethodPost, actionPath(nsA, "runtimeapprovaldecisions", ""), decisionRequest(f, decision, version))
}

// ---- the older, bearer-token endpoint -----------------------------------------------------------------

// webhookAddress forwards a local port to a ready resource webhook pod and returns its address. The
// connection is to a loopback port the test opened itself, so the certificate is not what is tested.
func webhookAddress(t *testing.T) string {
	t.Helper()
	pods, err := s.kube.CoreV1().Pods(actionNamespace).List(testContext(t), metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=resource-webhooks"})
	if err != nil || len(pods.Items) == 0 {
		t.Fatalf("the resource webhook's pods: %v (%d found)", err, len(pods.Items))
	}
	url := s.kube.CoreV1().RESTClient().Post().Resource("pods").Namespace(actionNamespace).Name(pods.Items[0].Name).SubResource("portforward").URL()
	transport, upgrader, err := spdy.RoundTripperFor(s.admin)
	if err != nil {
		t.Fatal(err)
	}
	stop, ready := make(chan struct{}), make(chan struct{})
	forwarder, err := portforward.New(spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, url), []string{"0:9443"}, stop, ready, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	failed := make(chan error, 1)
	go func() { failed <- forwarder.ForwardPorts() }()
	t.Cleanup(func() { close(stop) })
	select {
	case <-ready:
	case err := <-failed:
		t.Fatalf("port-forward to the webhook: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("port-forward to the webhook did not become ready")
	}
	ports, err := forwarder.GetPorts()
	if err != nil || len(ports) == 0 {
		t.Fatalf("forwarded ports: %v", err)
	}
	return fmt.Sprintf("127.0.0.1:%d", ports[0].Local)
}

// decideWithToken decides through the webhook's own endpoint, with a bearer token.
func (f approvalFixture) decideWithToken(t *testing.T, address string, person *principal, decision string, version int64) (int, string) {
	t.Helper()
	if person.cfg.BearerToken == "" {
		t.Fatalf("%s has no bearer token: the older endpoint takes nothing else", person.name)
	}
	body, err := json.Marshal(map[string]any{"namespace": nsA, "name": f.name, "invocationID": f.invocationID, "decision": decision, "expectedResourceVersion": version})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(testContext(t), http.MethodPost, "https://"+address+"/runtimeapprovals/decision", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+person.cfg.BearerToken)
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}}} //nolint:gosec // a loopback port the test opened
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("the bearer-token endpoint: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 1<<16))
	return response.StatusCode, string(raw)
}

// ---- people -----------------------------------------------------------------------------------------------

// decisionRules are the right to decide an approval and the right to use the action API to say so. The
// first rule is for customRole's probe, which needs one it can observe.
func decisionRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{APIGroups: []string{accesscatalog.APIGroup}, Resources: []string{"agents"}, Verbs: []string{"get"}},
		{APIGroups: []string{accesscatalog.APIGroup}, Resources: []string{"runtimeapprovals/decision"}, Verbs: []string{"approve", "reject"}},
		{APIGroups: []string{accesscatalog.ActionAPIGroup}, Resources: []string{"runtimeapprovaldecisions"}, Verbs: []string{"create"}},
	}
}

// ownerRules are a person who can start an invocation of the Agent "approved" and also decide.
func ownerRules() []rbacv1.PolicyRule { return append(chatRules(), decisionRules()[1:]...) }

// approver is the shipped approver role as a person (a certificate principal).
func approver() *principal { return s.byRole["kognition-approver"][certificate] }

// anotherApprover is a second person who may decide, with the same rights through a Role of the test's.
func anotherApprover(t *testing.T, name string) *principal {
	t.Helper()
	return customRole(t, certificate, name, decisionRules())
}

// approvalAuditEntries are the platform's audit entries about one approval, from the ledger the deployed
// webhook writes before it changes anything.
func approvalAuditEntries(t *testing.T, f approvalFixture) []auditedApprovalAction {
	t.Helper()
	ledger, err := k8saudit.NewConfigMapStore(evidenceClient(t, s.admin), chartNamespace)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := ledger.Query(testContext(t), observability.AuditFilter{Workspace: nsA, Limit: 5000})
	if err != nil {
		t.Fatal(err)
	}
	var out []auditedApprovalAction
	for _, entry := range entries {
		if entry.SubjectKind != "RuntimeApproval" || entry.SubjectRef != nsA+"/"+f.name {
			continue
		}
		action := auditedApprovalAction{person: entry.AgentIdentity, verb: entry.Verb}
		if err := json.Unmarshal(entry.Details, &action.details); err != nil {
			t.Fatalf("an audit entry's details are not JSON: %v", err)
		}
		out = append(out, action)
	}
	return out
}

type auditedApprovalAction struct {
	person  string
	verb    string
	details map[string]any
}

// auditedAs finds the entry with the verb, or fails with what the ledger held.
func auditedAs(t *testing.T, entries []auditedApprovalAction, verb string) auditedApprovalAction {
	t.Helper()
	for _, entry := range entries {
		if entry.verb == verb {
			return entry
		}
	}
	t.Fatalf("the ledger has no %s entry for the approval: %v", verb, entries)
	return auditedApprovalAction{}
}

// ---- the tests ---------------------------------------------------------------------------------------------

// What the cluster records is the person's own name under the issuer every channel records, the channel
// the decision arrived by, and that the person is not the invocation's owner. It is never the action
// server's account, which relayed it. The platform's audit log names the person too, with the server's
// account as the actor that relayed it.
func TestActionAPIDecisionIsRecordedAsThePersonWhoMadeIt(t *testing.T) {
	withActionAPI(t)
	waitForAvailable(t, 3*time.Minute)
	server := serverUser(t)
	person := approver()
	owner := customRole(t, certificate, "e2e-appr-owner", chatRules())
	f := newApproval(t, invocationOf(t, owner), autonomyClass(t, true))

	if got := f.decide(t, person, "approve", f.version(t)); got.code != http.StatusCreated {
		t.Fatalf("%s approving: %s", person.name, got)
	}
	status := f.status(t)
	subject, _ := status["decidedBySubject"].(string)
	if status["decisionState"] != "Approved" || subject != person.username() || status["decidedByIssuer"] != approvalIssuer {
		t.Errorf("the approval records %v; want Approved by %s under %s", status, person.username(), approvalIssuer)
	}
	if subject == server {
		t.Errorf("the decision is recorded against the action server's own account")
	}
	payload, _, _ := unstructured.NestedMap(status, "decisionAudit", "payload")
	if payload["channel"] != runtimeapproval.ChannelActionAPI || payload["subject"] != person.username() || payload["selfApproved"] == true {
		t.Errorf("the decision's evidence is %v; want the action-api channel, %s, and not self-approved", payload, person.username())
	}

	entry := auditedAs(t, approvalAuditEntries(t, f), "attempt_approve")
	if entry.person != person.username() || entry.details["channel"] != runtimeapproval.ChannelActionAPI || entry.details["actor"] != server || entry.details["selfApproved"] != false {
		t.Errorf("the audit entry is %+v; want the person %s, the action-api channel, %s as the actor that relayed it, and not self-approved", entry, person.username(), server)
	}
}

// A ServiceAccount is not a person, and the action API does not take its decision, however the cluster's
// roles are bound: it stays on the bearer-token endpoint, which the same account can use. Nothing is
// changed by the refusal.
func TestActionAPIDoesNotTakeAServiceAccountsDecision(t *testing.T) {
	withActionAPI(t)
	waitForAvailable(t, 3*time.Minute)
	address := webhookAddress(t)
	account := s.byRole["kognition-approver"][token]
	owner := customRole(t, certificate, "e2e-appr-sa-owner", chatRules())
	f := newApproval(t, invocationOf(t, owner), autonomyClass(t, true))

	if got := f.decide(t, account, "approve", f.version(t)); got.code != http.StatusBadRequest {
		t.Errorf("a ServiceAccount deciding through the action API: %s, want 400 (an identity that is not a person's)", got)
	}
	f.undecided(t, "a ServiceAccount's decision through the action API was refused")
	code, body := f.decideWithToken(t, address, account, "approve", f.version(t))
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("the same ServiceAccount through the bearer-token endpoint: %d %s", code, body)
	}
	if status := f.status(t); status["decidedBySubject"] != account.username() || status["decisionState"] != "Approved" {
		t.Errorf("the bearer-token decision is recorded as %v", status)
	}
}

// Where the approval's class requires an independent approver, the invocation's owner cannot approve it
// (and may reject it); where it does not, they may, and the decision says so. A ServiceAccount owner is
// held to the same rule on the older endpoint, which is the only one it has.
func TestActionAPIOwnerCannotApproveWhereAnIndependentApproverIsRequired(t *testing.T) {
	withActionAPI(t)
	waitForAvailable(t, 3*time.Minute)
	owner := customRole(t, certificate, "e2e-appr-self", ownerRules())
	instance := invocationOf(t, owner)
	independent, open := autonomyClass(t, true), autonomyClass(t, false)

	required := newApproval(t, instance, independent)
	if got := required.decide(t, owner, "approve", required.version(t)); got.code != http.StatusForbidden {
		t.Errorf("the owner approving under a class that requires an independent approver: %s, want 403", got)
	}
	required.undecided(t, "the owner's approval was refused")
	// The refusal is on the platform's record too, naming the owner and why.
	refusal := auditedAs(t, approvalAuditEntries(t, required), "refuse_approve")
	if refusal.person != owner.username() || refusal.details["reasonCode"] != "independent-approver-required" || refusal.details["selfApproved"] != true {
		t.Errorf("the refusal is audited as %+v; want %s, independent-approver-required and selfApproved", refusal, owner.username())
	}
	if got := required.decide(t, owner, "reject", required.version(t)); got.code != http.StatusCreated {
		t.Fatalf("the owner rejecting: %s", got)
	}
	status := required.status(t)
	payload, _, _ := unstructured.NestedMap(status, "decisionAudit", "payload")
	if status["decisionState"] != "Rejected" || payload["selfApproved"] != true {
		t.Errorf("the owner's rejection is recorded as %v, want Rejected with selfApproved", status)
	}
	// It is the owner's own decision, under the same issuer as any other, and on the ledger as theirs.
	if status["decidedBySubject"] != owner.username() || status["decidedByIssuer"] != approvalIssuer || payload["channel"] != runtimeapproval.ChannelActionAPI {
		t.Errorf("the owner's rejection is recorded against %v under %v on %v, want %s under %s on %s",
			status["decidedBySubject"], status["decidedByIssuer"], payload["channel"], owner.username(), approvalIssuer, runtimeapproval.ChannelActionAPI)
	}
	if entry := auditedAs(t, approvalAuditEntries(t, required), "attempt_reject"); entry.person != owner.username() || entry.details["selfApproved"] != true {
		t.Errorf("the rejection is audited as %+v, want %s and selfApproved", entry, owner.username())
	}

	permitted := newApproval(t, instance, open)
	if got := permitted.decide(t, owner, "approve", permitted.version(t)); got.code != http.StatusCreated {
		t.Fatalf("the owner approving under a class that does not require independence: %s", got)
	}
	payload, _, _ = unstructured.NestedMap(permitted.status(t), "decisionAudit", "payload")
	if payload["selfApproved"] != true {
		t.Errorf("an approval by the owner is not marked selfApproved: %v", payload)
	}

	// The same rule through the older endpoint, for an owner that has a bearer token.
	address := webhookAddress(t)
	account := customRole(t, token, "e2e-appr-sa-self", ownerRules())
	accountInstance := invocationOf(t, account)
	byToken := newApproval(t, accountInstance, independent)
	if code, body := byToken.decideWithToken(t, address, account, "approve", byToken.version(t)); code != http.StatusForbidden {
		t.Errorf("the owner approving through the bearer-token endpoint: %d %s, want 403", code, body)
	}
	byToken.undecided(t, "the owner's approval through the older endpoint was refused")
	// A 403 is not enough to show it was this rule: the ledger says why, as it does for the person above.
	tokenRefusal := auditedAs(t, approvalAuditEntries(t, byToken), "refuse_approve")
	if tokenRefusal.person != account.username() || tokenRefusal.details["reasonCode"] != "independent-approver-required" ||
		tokenRefusal.details["selfApproved"] != true || tokenRefusal.details["channel"] != runtimeapproval.ChannelBearerToken {
		t.Errorf("the refusal on the older endpoint is audited as %+v; want %s, independent-approver-required, selfApproved, bearer-token", tokenRefusal, account.username())
	}
}

// A decision is made once. A stale version is a conflict; the person repeating their own decision (a lost
// response) is answered and changes nothing; anyone else, with either outcome, is a conflict.
func TestActionAPIDecisionIsAppliedOnceAndTheRestAreConflicts(t *testing.T) {
	withActionAPI(t)
	waitForAvailable(t, 3*time.Minute)
	first, second := approver(), anotherApprover(t, "e2e-appr-second")
	owner := customRole(t, certificate, "e2e-appr-once-owner", chatRules())
	f := newApproval(t, invocationOf(t, owner), autonomyClass(t, true))
	version := f.version(t)

	if got := f.decide(t, first, "approve", version+1000); got.code != http.StatusConflict {
		t.Errorf("a decision at a version the approval is not at: %s, want 409", got)
	}
	f.undecided(t, "a decision at the wrong version was refused")

	if got := f.decide(t, first, "approve", version); got.code != http.StatusCreated {
		t.Fatalf("the first person approving: %s", got)
	}
	decided := f.read(t)
	// The retry of a response that was lost carries the version from before the decision.
	if got := f.decide(t, first, "approve", version); got.code != http.StatusCreated {
		t.Errorf("the same person repeating their decision: %s, want the recorded result", got)
	}
	if again := f.read(t); again.GetResourceVersion() != decided.GetResourceVersion() || !reflect.DeepEqual(again.Object["status"], decided.Object["status"]) {
		t.Errorf("repeating a decision changed the approval:\n before %v\n after  %v", decided.Object["status"], again.Object["status"])
	}
	// Once at the version from before the decision, and once at the decided object's own version, so the
	// once-only rule holds without leaning on the version being stale.
	for _, at := range []int64{version, resourceVersion(t, decided)} {
		for _, decision := range []string{"approve", "reject"} {
			if got := f.decide(t, second, decision, at); got.code != http.StatusConflict {
				t.Errorf("a second person's %s of a decided approval at version %d: %s, want 409", decision, at, got)
			}
		}
	}
	if got := f.decide(t, first, "approve", resourceVersion(t, decided)); got.code != http.StatusCreated {
		t.Errorf("the same person repeating their decision at the decided version: %s, want the recorded result", got)
	}
	if status := f.status(t); status["decidedBySubject"] != first.username() || status["decisionState"] != "Approved" {
		t.Errorf("the first person's decision did not stand: %v", status)
	}
}

// Two people deciding at once apply exactly one decision, and the approval records the one that won.
func TestActionAPITwoPeopleDecidingAtOnceApplyExactlyOne(t *testing.T) {
	withActionAPI(t)
	waitForAvailable(t, 3*time.Minute)
	people := []*principal{approver(), anotherApprover(t, "e2e-appr-race-b")}
	owner := customRole(t, certificate, "e2e-appr-race-owner", chatRules())
	instance, class := invocationOf(t, owner), autonomyClass(t, true)
	for round := 0; round < 5; round++ {
		f := newApproval(t, instance, class)
		version := f.version(t)
		type result struct {
			got reply
			err error
		}
		results := make([]result, len(people))
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, who := range people {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				got, err := f.decideAs(who, "approve", version)
				results[i] = result{got: got, err: err}
			}()
		}
		close(start)
		wg.Wait()
		created, winner := 0, ""
		for i, r := range results {
			if r.err != nil {
				t.Fatalf("round %d: %s: %v", round, people[i].name, r.err)
			}
			switch r.got.code {
			case http.StatusCreated:
				created++
				winner = people[i].username()
			case http.StatusConflict:
			default:
				t.Errorf("round %d: %s got %s, want 201 or 409", round, people[i].name, r.got)
			}
		}
		if created != 1 {
			t.Errorf("round %d: %d of 2 concurrent decisions were applied, want exactly 1", round, created)
		}
		if status := f.status(t); status["decidedBySubject"] != winner {
			t.Errorf("round %d: the approval records %v, but %s's call was the one that succeeded", round, status["decidedBySubject"], winner)
		}
	}
}

// The two channels record the same decision and differ only in the channel, in the decider's own name, and
// in the values that are about each approval. The older endpoint takes only a bearer token and the action
// API refuses the `system:` names a ServiceAccount token carries (OD-7q), so on kind, which has no identity
// provider to give a person a token, the two deciders are two different principals.
func TestActionAPIDecisionIsRecordedLikeTheOlderEndpointsExceptForTheChannel(t *testing.T) {
	withActionAPI(t)
	waitForAvailable(t, 3*time.Minute)
	address := webhookAddress(t)
	person, account := approver(), s.byRole["kognition-approver"][token]
	owner := customRole(t, certificate, "e2e-appr-parity-owner", chatRules())
	instance, class := invocationOf(t, owner), autonomyClass(t, true)

	viaToken, viaAPI := newApproval(t, instance, class), newApproval(t, instance, class)
	if code, body := viaToken.decideWithToken(t, address, account, "approve", viaToken.version(t)); code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("the bearer-token endpoint: %d %s", code, body)
	}
	if got := viaAPI.decide(t, person, "approve", viaAPI.version(t)); got.code != http.StatusCreated {
		t.Fatalf("the action API: %s", got)
	}

	// What is about the approval, the decider or the channel is dropped (and checked on its own); everything
	// else must be equal.
	normalise := func(f approvalFixture, decider *principal) (map[string]any, string) {
		status := f.status(t)
		if status["decidedBySubject"] != decider.username() {
			t.Errorf("recorded as decided by %v, want %s", status["decidedBySubject"], decider.username())
		}
		payload, _, _ := unstructured.NestedMap(status, "decisionAudit", "payload")
		if payload["subject"] != decider.username() {
			t.Errorf("the evidence names %v, want %s", payload["subject"], decider.username())
		}
		channel, _ := payload["channel"].(string)
		for _, key := range []string{"channel", "approvalUID", "invocationID", "decidedAt", "subject"} {
			delete(payload, key)
		}
		status["decisionAudit"] = map[string]any{"payload": payload}
		delete(status, "decidedAt")
		delete(status, "decidedBySubject")
		return status, channel
	}
	older, olderChannel := normalise(viaToken, account)
	newer, newerChannel := normalise(viaAPI, person)
	if !reflect.DeepEqual(older, newer) {
		t.Errorf("the two channels record different decisions:\n bearer-token %v\n action-api   %v", older, newer)
	}
	if olderChannel != runtimeapproval.ChannelBearerToken || newerChannel != runtimeapproval.ChannelActionAPI {
		t.Errorf("channels = %q and %q, want %q and %q", olderChannel, newerChannel, runtimeapproval.ChannelBearerToken, runtimeapproval.ChannelActionAPI)
	}
	// The audit entries agree too: the same event for the person, and, once what is about the call itself
	// is set aside, the same details. Only the relayed one has an actor.
	olderEntry, newerEntry := auditedAs(t, approvalAuditEntries(t, viaToken), "attempt_approve"), auditedAs(t, approvalAuditEntries(t, viaAPI), "attempt_approve")
	if olderEntry.person != account.username() || newerEntry.person != person.username() {
		t.Errorf("the audit entries name %q and %q, want %s and %s", olderEntry.person, newerEntry.person, account.username(), person.username())
	}
	if _, relayed := olderEntry.details["actor"]; relayed || newerEntry.details["actor"] == nil {
		t.Errorf("only the relayed decision has the server as its actor: bearer-token %v, action-api %v", olderEntry.details["actor"], newerEntry.details["actor"])
	}
	if olderEntry.details["channel"] != runtimeapproval.ChannelBearerToken || newerEntry.details["channel"] != runtimeapproval.ChannelActionAPI {
		t.Errorf("the audit entries' channels are %v and %v", olderEntry.details["channel"], newerEntry.details["channel"])
	}
	for _, entry := range []auditedApprovalAction{olderEntry, newerEntry} {
		for _, key := range []string{"channel", "actor", "invocationID", "expectedResourceVersion", "subjectUID"} {
			delete(entry.details, key)
		}
	}
	if !reflect.DeepEqual(olderEntry.details, newerEntry.details) {
		t.Errorf("the two channels audit the decision differently:\n bearer-token %v\n action-api   %v", olderEntry.details, newerEntry.details)
	}
}

// Holding the action's own right is not holding the right to decide: the cluster is asked about the
// decision itself, for the person the server relayed. A cluster administrator, who could do anything, is
// refused whatever the server says about them.
func TestActionAPIRefusesPeopleWhoMayNotDecideEvenWithTheActionRight(t *testing.T) {
	withActionAPI(t)
	waitForAvailable(t, 3*time.Minute)
	owner := customRole(t, certificate, "e2e-appr-refused-owner", chatRules())
	instance, class := invocationOf(t, owner), autonomyClass(t, true)

	clerk := customRole(t, certificate, "e2e-appr-clerk", []rbacv1.PolicyRule{
		{APIGroups: []string{accesscatalog.APIGroup}, Resources: []string{"agents"}, Verbs: []string{"get"}},
		{APIGroups: []string{accesscatalog.ActionAPIGroup}, Resources: []string{"runtimeapprovaldecisions"}, Verbs: []string{"create"}},
	})
	f := newApproval(t, instance, class)
	if got := f.decide(t, clerk, "approve", f.version(t)); got.code != http.StatusForbidden {
		t.Errorf("a person who may use the action but not decide: %s, want 403", got)
	}
	f.undecided(t, "a person without the right to decide was refused")

	g := newApproval(t, instance, class)
	got := adminCall(t, http.MethodPost, actionPath(nsA, "runtimeapprovaldecisions", ""), decisionRequest(g, "approve", g.version(t)))
	// A 403 and not a 400: the person was not refused as a malformed identity, the wildcard access
	// review refused them. (With the guard disabled the same call is a 201.)
	if got.code != http.StatusForbidden {
		t.Errorf("a cluster administrator deciding: %s, want 403", got)
	}
	g.undecided(t, "a cluster administrator's decision was refused")
}
