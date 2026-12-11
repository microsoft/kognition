// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
	intadmission "github.com/kognition-ai/kognition/internal/admission"
	"github.com/kognition-ai/kognition/internal/observability"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
	"github.com/kognition-ai/kognition/internal/store"
)

// fakeCluster serves the RuntimeApproval, AgentInstance and AutonomyClass a facts lookup reads, and
// records what it was asked for. It is a client.Reader, so a lookup cannot write through it. The
// approval it serves has no status, as one that is still waiting for its initial status does: the
// store's own lookup would write that status and change the version the caller is about to decide
// against.
type fakeCluster struct {
	client.Reader
	approval    *k8s.RuntimeApproval
	approvalErr error
	instance    *k8s.AgentInstance
	instanceErr error
	class       *k8s.AutonomyClass
	classErr    error
	approvals   []client.ObjectKey
	instances   []client.ObjectKey
	classes     []client.ObjectKey
}

func (f *fakeCluster) Get(_ context.Context, key client.ObjectKey, object client.Object, _ ...client.GetOption) error {
	switch typed := object.(type) {
	case *k8s.RuntimeApproval:
		f.approvals = append(f.approvals, key)
		if f.approvalErr != nil {
			return f.approvalErr
		}
		if f.approval == nil {
			return apierrors.NewNotFound(schema.GroupResource{Group: "kognition.dev", Resource: "runtimeapprovals"}, key.Name)
		}
		f.approval.DeepCopyInto(typed)
	case *k8s.AgentInstance:
		f.instances = append(f.instances, key)
		if f.instanceErr != nil {
			return f.instanceErr
		}
		if f.instance == nil {
			return apierrors.NewNotFound(schema.GroupResource{Group: "kognition.dev", Resource: "agentinstances"}, key.Name)
		}
		f.instance.DeepCopyInto(typed)
	case *k8s.AutonomyClass:
		f.classes = append(f.classes, key)
		if f.classErr != nil {
			return f.classErr
		}
		if f.class == nil {
			return apierrors.NewNotFound(schema.GroupResource{Group: "kognition.dev", Resource: "autonomyclasses"}, key.Name)
		}
		f.class.DeepCopyInto(typed)
	default:
		return errors.New("unexpected kind")
	}
	return nil
}

func approvalFor(instance, uid string) *k8s.RuntimeApproval {
	approval := &k8s.RuntimeApproval{}
	approval.Namespace, approval.Name = "team-a", runtimeapproval.CanonicalName("team-a", "inv-1")
	approval.Spec.Workspace, approval.Spec.InvocationID = "team-a", "inv-1"
	approval.Spec.AgentInstanceRef = k8s.RuntimeApprovalReference{Kind: "AgentInstance", Scope: "Namespaced", Namespace: "team-a", Name: instance, UID: uid}
	approval.Spec.AutonomyClassRef = k8s.RuntimeApprovalReference{Kind: "AutonomyClass", Scope: "Cluster", Name: "supervised", UID: "class-uid"}
	return approval
}

func instanceOwnedBy(uid string, annotations map[string]string) *k8s.AgentInstance {
	instance := &k8s.AgentInstance{}
	instance.Namespace, instance.Name, instance.UID, instance.Annotations = "team-a", "chat-1", types.UID(uid), annotations
	return instance
}

func classWith(uid string, requireIndependent bool) *k8s.AutonomyClass {
	class := &k8s.AutonomyClass{}
	class.Name, class.UID = "supervised", types.UID(uid)
	class.Spec.ApprovalPolicy = &k8s.ApprovalPolicy{ToolInvocation: "always", RequireIndependentApprover: requireIndependent}
	return class
}

// The owner of an approval is the one the aggregated action API recorded on the exact AgentInstance
// the approval was raised for, or else the creator admission recorded on it. A different incarnation
// of the same name, an instance that is gone, an instance with neither, and one the action server
// created without an owner are "unknown"; an instance the controller created has no person and is
// neither; an approval that names no instance is not an agent invocation. A read that fails is an
// error, never a guess.
func TestApprovalFactsLookupReadsTheOwnerRecordedOnTheExactInstance(t *testing.T) {
	const controller = "system:serviceaccount:kognition-system:kognition-controller"
	owned := map[string]string{actionrules.OwnerAnnotation: "alice", actionrules.OwnerUIDAnnotation: "uid-alice"}
	createdBy := func(who string) map[string]string { return map[string]string{intadmission.CreatedByAnnotation: who} }
	boom := errors.New("api server unavailable")
	otherInvocation := approvalFor("chat-1", "inst-uid")
	otherInvocation.Spec.InvocationID = "another"
	class := classWith("class-uid", false)
	for name, test := range map[string]struct {
		cluster       *fakeCluster
		want          actionrules.Owner
		wantUnknown   bool
		wantErr       bool
		wantInstReads int
	}{
		"an owner with a UID":                                               {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", owned), class: class}, actionrules.Owner{Username: "alice", UID: "uid-alice"}, false, false, 1},
		"an owner without a UID":                                            {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", map[string]string{actionrules.OwnerAnnotation: "alice"}), class: class}, actionrules.Owner{Username: "alice"}, false, false, 1},
		"the owner wins over the creator":                                   {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", map[string]string{actionrules.OwnerAnnotation: "alice", intadmission.CreatedByAnnotation: delegatedUsername}), class: class}, actionrules.Owner{Username: "alice"}, false, false, 1},
		"a stamp from before the creator was recorded names a person":       {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", map[string]string{intadmission.SubmittedByAnnotation: "bob"}), class: class}, actionrules.Owner{}, true, false, 1},
		"a stamp from before the creator was recorded names the controller": {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", map[string]string{intadmission.SubmittedByAnnotation: controller}), class: class}, actionrules.Owner{}, true, false, 1},
		"a person who created it directly":                                  {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", createdBy("bob")), class: class}, actionrules.Owner{Username: "bob"}, false, false, 1},
		"the controller created it":                                         {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", createdBy(controller)), class: class}, actionrules.Owner{}, false, false, 1},
		"the action server created it with no owner":                        {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", createdBy(delegatedUsername)), class: class}, actionrules.Owner{}, true, false, 1},
		"an instance nobody recorded an owner on":                           {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", map[string]string{"note": "x"}), class: class}, actionrules.Owner{}, true, false, 1},
		"another incarnation of the name":                                   {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("recreated", owned), class: class}, actionrules.Owner{}, true, false, 1},
		"the instance is gone":                                              {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), class: class}, actionrules.Owner{}, true, false, 1},
		"an approval that names no instance":                                {&fakeCluster{approval: approvalFor("", ""), instance: instanceOwnedBy("inst-uid", owned), class: class}, actionrules.Owner{}, false, false, 0},
		"an approval that is gone":                                          {&fakeCluster{instance: instanceOwnedBy("inst-uid", owned), class: class}, actionrules.Owner{}, false, true, 0},
		"an approval for another invocation":                                {&fakeCluster{approval: otherInvocation, instance: instanceOwnedBy("inst-uid", owned), class: class}, actionrules.Owner{}, false, true, 0},
		"the approval cannot be read":                                       {&fakeCluster{approvalErr: boom}, actionrules.Owner{}, false, true, 0},
		"the instance cannot be read":                                       {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instanceErr: boom}, actionrules.Owner{}, false, true, 1},
		"the instance read is refused":                                      {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instanceErr: apierrors.NewForbidden(schema.GroupResource{Resource: "agentinstances"}, "chat-1", errors.New("no"))}, actionrules.Owner{}, false, true, 1},
	} {
		facts, err := NewApprovalFactsLookup(test.cluster, []string{controller}, delegatedUsername).ApprovalFacts(context.Background(), "team-a", "inv-1")
		if (err != nil) != test.wantErr {
			t.Errorf("%s: error = %v, want error %v", name, err, test.wantErr)
		}
		if err == nil && (facts.Owner != test.want || facts.OwnerUnknown != test.wantUnknown) {
			t.Errorf("%s: owner = %+v unknown %v, want %+v unknown %v", name, facts.Owner, facts.OwnerUnknown, test.want, test.wantUnknown)
		}
		if len(test.cluster.instances) != test.wantInstReads {
			t.Errorf("%s: the instance was read %d times, want %d", name, len(test.cluster.instances), test.wantInstReads)
		}
		if len(test.cluster.instances) > 0 && (test.cluster.instances[0].Namespace != "team-a" || test.cluster.instances[0].Name != "chat-1") {
			t.Errorf("%s: read %+v, want team-a/chat-1", name, test.cluster.instances[0])
		}
		wantKey := client.ObjectKey{Namespace: "team-a", Name: runtimeapproval.CanonicalName("team-a", "inv-1")}
		if len(test.cluster.approvals) != 1 || test.cluster.approvals[0] != wantKey {
			t.Errorf("%s: the approval was read as %v, want %v", name, test.cluster.approvals, wantKey)
		}
	}
}

// Whether the approval's autonomy class requires an independent approver is read live, from the
// class incarnation the approval pinned, and only when the decision asks (the facts carry a function,
// not an answer): for an invocation that has an owner. A class that is gone, is another incarnation,
// or cannot be read fails that read instead of dropping the rule, and nothing reads the class before
// it is asked.
func TestApprovalFactsLookupReadsTheIndependentApproverPolicyFromThePinnedClass(t *testing.T) {
	owned := instanceOwnedBy("inst-uid", map[string]string{actionrules.OwnerAnnotation: "alice"})
	boom := errors.New("api server unavailable")
	synthetic := approvalFor("chat-1", "inst-uid")
	synthetic.Spec.AutonomyClassRef.UID = runtimeapproval.SyntheticSupervisedUID
	noClass := approvalFor("chat-1", "inst-uid")
	noClass.Spec.AutonomyClassRef = k8s.RuntimeApprovalReference{}
	noPolicy := classWith("class-uid", false)
	noPolicy.Spec.ApprovalPolicy = nil
	for name, test := range map[string]struct {
		cluster    *fakeCluster
		asked      bool // the facts carry a policy to ask for
		want       bool
		wantErr    bool
		wantClassN int
	}{
		"the class requires it":                {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: owned, class: classWith("class-uid", true)}, true, true, false, 1},
		"the class does not":                   {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: owned, class: classWith("class-uid", false)}, true, false, false, 1},
		"the class has no approval policy":     {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: owned, class: noPolicy}, true, false, false, 1},
		"the synthetic class has no policy":    {&fakeCluster{approval: synthetic, instance: owned}, true, false, false, 0},
		"an approval that names no class":      {&fakeCluster{approval: noClass, instance: owned}, true, false, false, 0},
		"the class is gone":                    {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: owned}, true, false, true, 1},
		"the class is another incarnation":     {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: owned, class: classWith("recreated", true)}, true, false, true, 1},
		"the class cannot be read":             {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: owned, classErr: boom}, true, false, true, 1},
		"an instance with no owner is unknown": {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", nil), classErr: boom}, true, false, true, 1},
		"a missing instance is unknown":        {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), classErr: boom}, true, false, true, 1},
		"another instance incarnation unknown": {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("recreated", map[string]string{actionrules.OwnerAnnotation: "alice"}), classErr: boom}, true, false, true, 1},
		"the controller's instance has none":   {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", map[string]string{intadmission.CreatedByAnnotation: "controller"}), classErr: boom}, false, false, false, 0},
		"an approval that names no instance":   {&fakeCluster{approval: approvalFor("", ""), classErr: boom}, false, false, false, 0},
	} {
		facts, err := NewApprovalFactsLookup(test.cluster, []string{"controller"}, delegatedUsername).ApprovalFacts(context.Background(), "team-a", "inv-1")
		if err != nil {
			t.Errorf("%s: the lookup itself failed: %v", name, err)
			continue
		}
		if len(test.cluster.classes) != 0 {
			t.Errorf("%s: the class was read before the policy was asked for", name)
		}
		if (facts.RequireIndependentApprover != nil) != test.asked {
			t.Errorf("%s: policy function present = %v, want %v", name, facts.RequireIndependentApprover != nil, test.asked)
			continue
		}
		if facts.RequireIndependentApprover != nil {
			required, err := facts.RequireIndependentApprover(context.Background())
			if (err != nil) != test.wantErr {
				t.Errorf("%s: error = %v, want error %v", name, err, test.wantErr)
			}
			if err == nil && required != test.want {
				t.Errorf("%s: requireIndependentApprover = %v, want %v", name, required, test.want)
			}
		}
		if len(test.cluster.classes) != test.wantClassN {
			t.Errorf("%s: the class was read %d times, want %d", name, len(test.cluster.classes), test.wantClassN)
		}
		if len(test.cluster.classes) > 0 && (test.cluster.classes[0].Namespace != "" || test.cluster.classes[0].Name != "supervised") {
			t.Errorf("%s: read %+v, want the cluster-scoped class supervised", name, test.cluster.classes[0])
		}
	}
}

// The facts carry the decision the approval already holds, so that the person who made it can repeat
// it after a lost response without the policy of today being applied to it, and the execution state,
// which a reconciliation needs. They carry both whether or not anyone owns the invocation, and an
// approval that is not there is reported as such, so nothing is recorded or written for it.
func TestApprovalFactsLookupCarriesTheDecisionAlreadyRecorded(t *testing.T) {
	approval := approvalFor("chat-1", "inst-uid")
	approval.Status = k8s.RuntimeApprovalStatus{DecisionState: "Approved", DecidedByIssuer: actionrules.TokenReviewIssuer, DecidedBySubject: "alice", ExecutionState: "Uncertain"}
	for name, instance := range map[string]*k8s.AgentInstance{
		"an owned invocation":      instanceOwnedBy("inst-uid", map[string]string{actionrules.OwnerAnnotation: "alice"}),
		"an unowned invocation":    instanceOwnedBy("inst-uid", nil),
		"an instance that is gone": nil,
	} {
		cluster := &fakeCluster{approval: approval, instance: instance, class: classWith("class-uid", true)}
		facts, err := NewApprovalFactsLookup(cluster, nil, delegatedUsername).ApprovalFacts(context.Background(), "team-a", "inv-1")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if facts.Current.DecisionState != "Approved" || facts.Current.DecidedByIssuer != actionrules.TokenReviewIssuer || facts.Current.DecidedBySubject != "alice" || facts.Current.ExecutionState != "Uncertain" {
			t.Errorf("%s: the recorded decision was not carried: %+v", name, facts.Current)
		}
	}
	if _, err := NewApprovalFactsLookup(&fakeCluster{}, nil, delegatedUsername).ApprovalFacts(context.Background(), "team-a", "inv-1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an approval that is not there: error = %v, want store.ErrNotFound", err)
	}
}

// Each channel records how the decision arrived and whether the person owns the invocation, and a
// lookup that cannot be answered refuses the decision before anything is written. Where the
// approval's class requires an independent approver, the owner cannot approve through either
// channel, can still reject, and nothing is written for the refusal.
func TestDecisionsRecordTheirChannelAndWhetherTheDeciderOwnsTheInvocation(t *testing.T) {
	ownedByAlice := func(requireIndependent bool) *fakeCluster {
		return &fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", map[string]string{actionrules.OwnerAnnotation: "alice"}),
			class: classWith("class-uid", requireIndependent)}
	}
	type fixture struct {
		decisions *recordingRuntimeApprovalDecisionStore
		bearer    *recordingRegistrar // the endpoints, authenticating the person ("alice") by token
		delegated *recordingRegistrar // the endpoints, authenticating the action server
	}
	setup := func(cluster client.Reader) fixture {
		decisions := &recordingRuntimeApprovalDecisionStore{result: api.RuntimeApproval{Status: api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionApproved}}}
		operations := struct {
			*recordingRuntimeApprovalDecisionStore
			*recordingRuntimeApprovalReconciliationStore
		}{decisions, &recordingRuntimeApprovalReconciliationStore{}}
		configured := &Handler{runtimeApprovalDecisionStore: operations, delegatedApprovals: delegatedTestConfig(), approvalFactsReader: cluster, auditLog: observability.NewCognitiveAuditLog(&auditStore{})}
		access := &recordingSubjectAccessReviewer{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}}
		f := fixture{decisions: decisions, bearer: &recordingRegistrar{}, delegated: &recordingRegistrar{}}
		registerRuntimeApprovalEndpoints(f.bearer, &recordingTokenReviewer{response: authenticatedTokenReview()}, access, configured)
		serverTokens := &recordingTokenReviewer{response: actionServerReview(), withoutAudience: func() (*authenticationv1.TokenReview, error) { return &authenticationv1.TokenReview{}, nil }}
		registerRuntimeApprovalEndpoints(f.delegated, serverTokens, access, configured)
		return f
	}
	bearer := func(f fixture, decision string) *httptest.ResponseRecorder {
		return serveRuntimeApprovalDecision(t, f.bearer.paths[RuntimeApprovalDecisionPath], "token", map[string]any{
			"namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", "inv-1"), "invocationID": "inv-1", "decision": decision, "expectedResourceVersion": 7,
		})
	}
	delegated := func(f fixture, person, decision string) *httptest.ResponseRecorder {
		body := delegatedDecisionBody(attestedPerson(person), "inv-1", 7)
		body["decision"] = decision
		return serveDelegated(t, f.delegated.paths[DelegatedRuntimeApprovalDecisionPath], DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, body)
	}

	// The bearer endpoint authenticates "alice" (the fixture's person); the delegated one is told who.
	f := setup(ownedByAlice(false))
	if response := bearer(f, "approve"); response.Code != http.StatusOK || f.decisions.decision.Channel != runtimeapproval.ChannelBearerToken || !f.decisions.decision.SelfApproved {
		t.Fatalf("the owner through the bearer endpoint: status %d, recorded %+v", response.Code, f.decisions.decision)
	}
	if response := delegated(f, "alice", "approve"); response.Code != http.StatusOK || f.decisions.decision.Channel != runtimeapproval.ChannelActionAPI || !f.decisions.decision.SelfApproved {
		t.Fatalf("the owner through the action API: status %d, recorded %+v", response.Code, f.decisions.decision)
	}
	if response := delegated(f, "carol", "approve"); response.Code != http.StatusOK || f.decisions.decision.Channel != runtimeapproval.ChannelActionAPI || f.decisions.decision.SelfApproved || f.decisions.decision.Subject != "carol" {
		t.Fatalf("another person through the action API: status %d, recorded %+v", response.Code, f.decisions.decision)
	}

	// With no way to read the cluster nobody is recorded as the owner, and the channel is still recorded.
	none := setup(nil)
	if response := bearer(none, "approve"); response.Code != http.StatusOK || none.decisions.decision.SelfApproved || none.decisions.decision.Channel != runtimeapproval.ChannelBearerToken {
		t.Errorf("no cluster reader: status %d, recorded %+v", response.Code, none.decisions.decision)
	}

	// A lookup that cannot be answered refuses the decision on both channels, and nothing is written.
	failing := setup(&fakeCluster{approvalErr: errors.New("api server unavailable")})
	if response := bearer(failing, "approve"); response.Code != http.StatusServiceUnavailable || failing.decisions.calls != 0 {
		t.Errorf("bearer with a failing lookup: status %d, store calls %d", response.Code, failing.decisions.calls)
	}
	if response := delegated(failing, "alice", "approve"); response.Code != http.StatusServiceUnavailable || failing.decisions.calls != 0 {
		t.Errorf("action API with a failing lookup: status %d, store calls %d", response.Code, failing.decisions.calls)
	}

	// Where the class requires an independent approver, the owner cannot approve, whichever way the
	// request arrives; the refusal says why and writes nothing. Rejecting stays allowed, and someone
	// else can approve.
	strict := setup(ownedByAlice(true))
	if response := bearer(strict, "approve"); response.Code != http.StatusForbidden || strict.decisions.calls != 0 {
		t.Errorf("the owner approving through the bearer endpoint under the policy: status %d, store calls %d", response.Code, strict.decisions.calls)
	}
	if response := delegated(strict, "alice", "approve"); response.Code != http.StatusForbidden || strict.decisions.calls != 0 || !strings.Contains(response.Body.String(), "other than the invocation's owner") {
		t.Errorf("the owner approving through the action API under the policy: status %d, store calls %d, body %q", response.Code, strict.decisions.calls, response.Body.String())
	}
	if response := delegated(strict, "carol", "approve"); response.Code != http.StatusOK || strict.decisions.decision.SelfApproved {
		t.Errorf("another person approving under the policy: status %d, recorded %+v", response.Code, strict.decisions.decision)
	}
	if response := delegated(strict, "alice", "reject"); response.Code != http.StatusOK || !strict.decisions.decision.SelfApproved {
		t.Errorf("the owner rejecting under the policy: status %d, recorded %+v", response.Code, strict.decisions.decision)
	}

	// Where nobody can be named as the owner (the instance is gone, or never recorded a creator), the
	// policy cannot be satisfied: an approval is refused with nothing written, and says why. Rejecting
	// stays allowed, and so does an approval where the class does not ask.
	for name, instance := range map[string]*k8s.AgentInstance{"the instance is gone": nil, "the instance records no creator": instanceOwnedBy("inst-uid", nil)} {
		cluster := &fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instance, class: classWith("class-uid", true)}
		unknown := setup(cluster)
		if response := delegated(unknown, "carol", "approve"); response.Code != http.StatusForbidden || unknown.decisions.calls != 0 || !strings.Contains(response.Body.String(), "cannot be determined") {
			t.Errorf("%s, approving under the policy: status %d, store calls %d, body %q", name, response.Code, unknown.decisions.calls, response.Body.String())
		}
		if response := bearer(unknown, "approve"); response.Code != http.StatusForbidden || unknown.decisions.calls != 0 {
			t.Errorf("%s, approving through the bearer endpoint under the policy: status %d, store calls %d", name, response.Code, unknown.decisions.calls)
		}
		if response := delegated(unknown, "carol", "reject"); response.Code != http.StatusOK || unknown.decisions.calls != 1 {
			t.Errorf("%s, rejecting under the policy: status %d, store calls %d", name, response.Code, unknown.decisions.calls)
		}
		cluster.class = classWith("class-uid", false)
		if response := delegated(unknown, "carol", "approve"); response.Code != http.StatusOK || unknown.decisions.calls != 2 {
			t.Errorf("%s, approving where the class does not ask: status %d, store calls %d", name, response.Code, unknown.decisions.calls)
		}
	}

	// A class that is gone cannot be read, which refuses only what the rule could have refused: the
	// owner's approval. Rejecting, and someone else's approval, still go through.
	gone := ownedByAlice(true)
	gone.class = nil
	orphaned := setup(gone)
	if response := bearer(orphaned, "approve"); response.Code != http.StatusServiceUnavailable || orphaned.decisions.calls != 0 {
		t.Errorf("the owner approving when the class is gone: status %d, store calls %d", response.Code, orphaned.decisions.calls)
	}
	if response := delegated(orphaned, "alice", "reject"); response.Code != http.StatusOK || orphaned.decisions.calls != 1 {
		t.Errorf("the owner rejecting when the class is gone: status %d, store calls %d", response.Code, orphaned.decisions.calls)
	}
	if response := delegated(orphaned, "carol", "approve"); response.Code != http.StatusOK || orphaned.decisions.calls != 2 {
		t.Errorf("another person approving when the class is gone: status %d, store calls %d", response.Code, orphaned.decisions.calls)
	}

	// The owner approved while the policy was off, and repeats it after a lost response once the policy
	// is on, or the class is gone: the recorded decision is answered, not refused.
	recorded := k8s.RuntimeApprovalStatus{DecisionState: "Approved", DecidedByIssuer: actionrules.TokenReviewIssuer, DecidedBySubject: "alice"}
	for name, cluster := range map[string]*fakeCluster{"the policy is on now": ownedByAlice(true), "the class is gone now": gone} {
		cluster.approval.Status = recorded
		retry := setup(cluster)
		retry.decisions.notApplied = true
		retry.decisions.result = api.RuntimeApproval{Status: api.RuntimeApprovalStatus{DecisionState: "Approved", DecidedByIssuer: actionrules.TokenReviewIssuer, DecidedBySubject: "alice"}}
		if response := bearer(retry, "approve"); response.Code != http.StatusOK || retry.decisions.calls != 1 {
			t.Errorf("the owner repeating a recorded approval when %s: status %d, store calls %d", name, response.Code, retry.decisions.calls)
		}
	}
}
