// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

// fakeCluster serves the RuntimeApproval and AgentInstance an owner lookup reads, and records what
// it was asked for. It is a client.Reader, so a lookup cannot write through it. The approval it
// serves has no status, as one that is still waiting for its initial status does: the store's own
// lookup would write that status and change the version the caller is about to decide against.
type fakeCluster struct {
	client.Reader
	approval    *k8s.RuntimeApproval
	approvalErr error
	instance    *k8s.AgentInstance
	instanceErr error
	approvals   []client.ObjectKey
	instances   []client.ObjectKey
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
	return approval
}

func instanceOwnedBy(uid string, annotations map[string]string) *k8s.AgentInstance {
	instance := &k8s.AgentInstance{}
	instance.Namespace, instance.Name, instance.UID, instance.Annotations = "team-a", "chat-1", types.UID(uid), annotations
	return instance
}

// The owner of an approval is the one the aggregated action API recorded on the exact AgentInstance
// the approval was raised for. A different incarnation of the same name, an instance that is gone,
// an approval that is gone and an approval that names no instance are no owner; a read that fails
// is an error, never a guess.
func TestApprovalOwnerLookupReadsTheOwnerRecordedOnTheExactInstance(t *testing.T) {
	owned := map[string]string{actionrules.OwnerAnnotation: "alice", actionrules.OwnerUIDAnnotation: "uid-alice"}
	boom := errors.New("api server unavailable")
	otherInvocation := approvalFor("chat-1", "inst-uid")
	otherInvocation.Spec.InvocationID = "another"
	for name, test := range map[string]struct {
		cluster       *fakeCluster
		want          actionrules.Owner
		wantErr       bool
		wantInstReads int
	}{
		"an owner with a UID":                {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", owned)}, actionrules.Owner{Username: "alice", UID: "uid-alice"}, false, 1},
		"an owner without a UID":             {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", map[string]string{actionrules.OwnerAnnotation: "alice"})}, actionrules.Owner{Username: "alice"}, false, 1},
		"an instance nobody owns":            {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", map[string]string{"note": "x"})}, actionrules.Owner{}, false, 1},
		"another incarnation of the name":    {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("recreated", owned)}, actionrules.Owner{}, false, 1},
		"the instance is gone":               {&fakeCluster{approval: approvalFor("chat-1", "inst-uid")}, actionrules.Owner{}, false, 1},
		"an approval that names no instance": {&fakeCluster{approval: approvalFor("", ""), instance: instanceOwnedBy("inst-uid", owned)}, actionrules.Owner{}, false, 0},
		"an approval that is gone":           {&fakeCluster{instance: instanceOwnedBy("inst-uid", owned)}, actionrules.Owner{}, false, 0},
		"an approval for another invocation": {&fakeCluster{approval: otherInvocation, instance: instanceOwnedBy("inst-uid", owned)}, actionrules.Owner{}, false, 0},
		"the approval cannot be read":        {&fakeCluster{approvalErr: boom}, actionrules.Owner{}, true, 0},
		"the instance cannot be read":        {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instanceErr: boom}, actionrules.Owner{}, true, 1},
		"the instance read is refused":       {&fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instanceErr: apierrors.NewForbidden(schema.GroupResource{Resource: "agentinstances"}, "chat-1", errors.New("no"))}, actionrules.Owner{}, true, 1},
	} {
		owner, err := NewApprovalOwnerLookup(test.cluster).ApprovalOwner(context.Background(), "team-a", "inv-1")
		if (err != nil) != test.wantErr {
			t.Errorf("%s: error = %v, want error %v", name, err, test.wantErr)
		}
		if err == nil && owner != test.want {
			t.Errorf("%s: owner = %+v, want %+v", name, owner, test.want)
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

// Each channel records how the decision arrived and whether the person owns the invocation, and a
// lookup that cannot be answered refuses the decision before anything is written.
func TestDecisionsRecordTheirChannelAndWhetherTheDeciderOwnsTheInvocation(t *testing.T) {
	ownedByAlice := func() *fakeCluster {
		return &fakeCluster{approval: approvalFor("chat-1", "inst-uid"), instance: instanceOwnedBy("inst-uid", map[string]string{actionrules.OwnerAnnotation: "alice"})}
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
		configured := &Handler{runtimeApprovalDecisionStore: operations, delegatedApprovals: delegatedTestConfig(), instanceReader: cluster}
		access := &recordingSubjectAccessReviewer{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}}
		f := fixture{decisions: decisions, bearer: &recordingRegistrar{}, delegated: &recordingRegistrar{}}
		registerRuntimeApprovalEndpoints(f.bearer, &recordingTokenReviewer{response: authenticatedTokenReview()}, access, configured)
		serverTokens := &recordingTokenReviewer{response: actionServerReview(), withoutAudience: func() (*authenticationv1.TokenReview, error) { return &authenticationv1.TokenReview{}, nil }}
		registerRuntimeApprovalEndpoints(f.delegated, serverTokens, access, configured)
		return f
	}
	bearer := func(f fixture) *httptest.ResponseRecorder {
		return serveRuntimeApprovalDecision(t, f.bearer.paths[RuntimeApprovalDecisionPath], "token", map[string]any{
			"namespace": "team-a", "name": runtimeapproval.CanonicalName("team-a", "inv-1"), "invocationID": "inv-1", "decision": "approve", "expectedResourceVersion": 7,
		})
	}
	delegated := func(f fixture, person string) *httptest.ResponseRecorder {
		return serveDelegated(t, f.delegated.paths[DelegatedRuntimeApprovalDecisionPath], DelegatedRuntimeApprovalDecisionPath, "", actionServerBearer, delegatedDecisionBody(attestedPerson(person), "inv-1", 7))
	}

	// The bearer endpoint authenticates "alice" (the fixture's person); the delegated one is told who.
	f := setup(ownedByAlice())
	if response := bearer(f); response.Code != http.StatusOK || f.decisions.decision.Channel != runtimeapproval.ChannelBearerToken || !f.decisions.decision.SelfApproved {
		t.Fatalf("the owner through the bearer endpoint: status %d, recorded %+v", response.Code, f.decisions.decision)
	}
	if response := delegated(f, "alice"); response.Code != http.StatusOK || f.decisions.decision.Channel != runtimeapproval.ChannelActionAPI || !f.decisions.decision.SelfApproved {
		t.Fatalf("the owner through the action API: status %d, recorded %+v", response.Code, f.decisions.decision)
	}
	if response := delegated(f, "carol"); response.Code != http.StatusOK || f.decisions.decision.Channel != runtimeapproval.ChannelActionAPI || f.decisions.decision.SelfApproved || f.decisions.decision.Subject != "carol" {
		t.Fatalf("another person through the action API: status %d, recorded %+v", response.Code, f.decisions.decision)
	}

	// With no way to read instances nobody is recorded as the owner, and the channel is still recorded.
	none := setup(nil)
	if response := bearer(none); response.Code != http.StatusOK || none.decisions.decision.SelfApproved || none.decisions.decision.Channel != runtimeapproval.ChannelBearerToken {
		t.Errorf("no instance reader: status %d, recorded %+v", response.Code, none.decisions.decision)
	}

	// A lookup that cannot be answered refuses the decision on both channels, and nothing is written.
	failing := setup(&fakeCluster{approvalErr: errors.New("api server unavailable")})
	if response := bearer(failing); response.Code != http.StatusServiceUnavailable || failing.decisions.calls != 0 {
		t.Errorf("bearer with a failing lookup: status %d, store calls %d", response.Code, failing.decisions.calls)
	}
	if response := delegated(failing, "alice"); response.Code != http.StatusServiceUnavailable || failing.decisions.calls != 0 {
		t.Errorf("action API with a failing lookup: status %d, store calls %d", response.Code, failing.decisions.calls)
	}
}
