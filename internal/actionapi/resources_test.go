// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apiserver/pkg/authentication/user"
	genericrequest "k8s.io/apiserver/pkg/endpoints/request"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
)

const (
	actInvocationsPath = groupVersionPath + "/namespaces/team-a/agentinvocations"
	actDecisionsPath   = groupVersionPath + "/namespaces/team-a/runtimeapprovaldecisions"
	actReconcilesPath  = groupVersionPath + "/namespaces/team-a/runtimeapprovalreconciliations"
)

var instanceResource = schema.GroupResource{Group: "kognition.dev", Resource: "agentinstances"}

// fakeInstances is the cluster as the action server sees it: it creates, reads and lists, and does
// nothing else.
type fakeInstances struct {
	mu        sync.Mutex
	items     map[string]*k8s.AgentInstance
	order     []string
	createErr error
	getErr    error
	listErr   error
	listDelay time.Duration
	creates   int
	lists     int
}

func newFakeInstances() *fakeInstances { return &fakeInstances{items: map[string]*k8s.AgentInstance{}} }

func (f *fakeInstances) key(namespace, name string) string { return namespace + "/" + name }

func (f *fakeInstances) Create(_ context.Context, instance *k8s.AgentInstance) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	if f.createErr != nil {
		return f.createErr
	}
	key := f.key(instance.Namespace, instance.Name)
	if _, exists := f.items[key]; exists {
		return apierrors.NewAlreadyExists(instanceResource, instance.Name)
	}
	stored := instance.DeepCopy()
	stored.CreationTimestamp = metav1.Now()
	f.items[key] = stored
	f.order = append(f.order, key)
	return nil
}

func (f *fakeInstances) Get(_ context.Context, namespace, name string) (*k8s.AgentInstance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	item, ok := f.items[f.key(namespace, name)]
	if !ok {
		return nil, apierrors.NewNotFound(instanceResource, name)
	}
	return item.DeepCopy(), nil
}

func (f *fakeInstances) ListOwned(ctx context.Context, namespace, ownerHash, token string, limit int64) ([]k8s.AgentInstance, string, error) {
	if f.listDelay > 0 {
		time.Sleep(f.listDelay)
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	if f.listErr != nil {
		return nil, "", f.listErr
	}
	var matching []k8s.AgentInstance
	for _, key := range f.order {
		item := f.items[key]
		if item.Namespace == namespace && item.Labels[actionrules.OwnerLabel] == ownerHash {
			matching = append(matching, *item.DeepCopy())
		}
	}
	start, _ := strconv.Atoi(token)
	end := start + int(limit)
	next := ""
	if end < len(matching) {
		next = strconv.Itoa(end)
	} else {
		end = len(matching)
	}
	if start > end {
		start = end
	}
	return matching[start:end], next, nil
}

// put adds an object as if the cluster held it already.
func (f *fakeInstances) put(instance *k8s.AgentInstance) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := f.key(instance.Namespace, instance.Name)
	f.items[key] = instance
	f.order = append(f.order, key)
}

func (f *fakeInstances) only(t *testing.T) *k8s.AgentInstance {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.items) != 1 {
		t.Fatalf("the cluster holds %d instances, want 1", len(f.items))
	}
	return f.items[f.order[0]]
}

type fakeReviewer struct {
	mu      sync.Mutex
	allowed bool
	err     error
	asked   []actionrules.Access
	callers []actionrules.Caller
}

func (r *fakeReviewer) Allowed(_ context.Context, caller actionrules.Caller, access actionrules.Access) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, access)
	r.callers = append(r.callers, caller)
	return r.allowed && r.err == nil, r.err
}

type fakeApprovals struct {
	outcome   ApprovalOutcome
	refusal   *actionrules.Error
	decisions []DecisionCall
	recons    []ReconciliationCall
	people    []Person
}

func (f *fakeApprovals) Decide(_ context.Context, person Person, call DecisionCall) (ApprovalOutcome, *actionrules.Error) {
	f.people = append(f.people, person)
	f.decisions = append(f.decisions, call)
	return f.outcome, f.refusal
}

func (f *fakeApprovals) Reconcile(_ context.Context, person Person, call ReconciliationCall) (ApprovalOutcome, *actionrules.Error) {
	f.people = append(f.people, person)
	f.recons = append(f.recons, call)
	return f.outcome, f.refusal
}

type actionFixture struct {
	handler   http.Handler
	instances *fakeInstances
	reviewer  *fakeReviewer
	approvals *fakeApprovals
	logs      *logRecorder
	metrics   *Metrics
}

func newActionFixture(t *testing.T, limits Limits) *actionFixture {
	t.Helper()
	f := &actionFixture{instances: newFakeInstances(), reviewer: &fakeReviewer{allowed: true}, approvals: &fakeApprovals{
		outcome: ApprovalOutcome{DecisionState: "Approved", ExecutionState: "Pending"},
	}, logs: newLogRecorder(), metrics: NewMetrics()}
	handler, err := NewResources(ResourcesConfig{Instances: f.instances, Reviewer: f.reviewer, Approvals: f.approvals, Logger: f.logs.logger(), Metrics: f.metrics, Limits: limits})
	if err != nil {
		t.Fatal(err)
	}
	f.handler = handler
	return f
}

var alice = &user.DefaultInfo{Name: "alice@example.com", UID: "uid-1", Groups: []string{"team-a", "system:authenticated"}, Extra: map[string][]string{"scope": {"read"}}}

// do sends a request to the action handlers as NewHandler would hand it over: with the user and the
// request information in the context.
func (f *actionFixture) do(t *testing.T, who user.Info, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	info, err := requestInfoFactory.NewRequestInfo(request)
	if err != nil {
		t.Fatal(err)
	}
	request = request.WithContext(genericrequest.WithRequestInfo(genericrequest.WithUser(request.Context(), who), info))
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, request)
	return response
}

func invokeBody(agent, message, conversationID, token string) string {
	spec := map[string]any{"agentRef": map[string]any{"name": agent}, "message": message}
	if conversationID != "" {
		spec["conversationID"] = conversationID
	}
	if token != "" {
		spec["clientToken"] = token
	}
	raw, _ := json.Marshal(map[string]any{"apiVersion": groupVersion, "kind": kindInvocation, "spec": spec})
	return string(raw)
}

func decodeInvocation(t *testing.T, response *httptest.ResponseRecorder) invocation {
	t.Helper()
	var out invocation
	if err := json.Unmarshal(response.Body.Bytes(), &out); err != nil {
		t.Fatalf("not an invocation: %v\n%s", err, response.Body.String())
	}
	return out
}

func wantStatus(t *testing.T, response *httptest.ResponseRecorder, code int, reason metav1.StatusReason) {
	t.Helper()
	if response.Code != code {
		t.Fatalf("status %d, want %d: %s", response.Code, code, response.Body.String())
	}
	if reason != "" {
		var status metav1.Status
		if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil || status.Reason != reason || status.Kind != "Status" {
			t.Fatalf("body %s, want a Status with reason %s", response.Body.String(), reason)
		}
	}
}

// An invocation is an AgentInstance the server creates for the person after the cluster said they
// may. What it creates is what admission lets the server's account set and nothing else: the owner
// and the caller's own ids under the reserved prefix, an input, and a conversation id derived from the
// owner. The id the caller sent never reaches the runtime.
func TestCreateInvocationCreatesTheInstanceForTheOwner(t *testing.T) {
	f := newActionFixture(t, Limits{})
	response := f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("support", "hello", "chat-1", "tok-1"))
	wantStatus(t, response, http.StatusCreated, "")
	instance := f.instances.only(t)

	owner := actionrules.Owner{Username: "alice@example.com", UID: "uid-1"}
	if instance.Name != actionrules.InvocationName(owner, "tok-1") || instance.Namespace != "team-a" {
		t.Errorf("name %q in %q", instance.Name, instance.Namespace)
	}
	wantAnnotations := map[string]string{
		actionrules.OwnerAnnotation: "alice@example.com", actionrules.OwnerUIDAnnotation: "uid-1",
		actionrules.ConversationIDAnnotation: "chat-1", actionrules.ClientTokenAnnotation: "tok-1",
	}
	if len(instance.Annotations) != len(wantAnnotations) {
		t.Errorf("annotations %v, want exactly %v", instance.Annotations, wantAnnotations)
	}
	for key, want := range wantAnnotations {
		if instance.Annotations[key] != want {
			t.Errorf("annotation %s = %q, want %q", key, instance.Annotations[key], want)
		}
	}
	if instance.Spec.AgentRef.Name != "support" || instance.Spec.Revision != 0 || instance.Spec.AgentRevision != nil || len(instance.OwnerReferences) != 0 {
		t.Errorf("spec %+v", instance.Spec)
	}
	effective := actionrules.ConversationID("team-a", "support", owner, "chat-1")
	if len(instance.Spec.SessionContext) != 2 || instance.Spec.SessionContext["input"] != "hello" || instance.Spec.SessionContext["conversation_id"] != effective {
		t.Errorf("sessionContext %v, want input and the derived conversation id %q", instance.Spec.SessionContext, effective)
	}
	if instance.Spec.SessionContext["conversation_id"] == "chat-1" {
		t.Error("the id the caller sent reached the runtime")
	}
	if instance.Labels[actionrules.OwnerLabel] != actionrules.OwnerHash("alice@example.com") {
		t.Errorf("labels %v", instance.Labels)
	}

	// The invoke right is asked for the person, on the Agent they named, in the namespace of the URL.
	if len(f.reviewer.asked) != 1 || f.reviewer.asked[0] != (actionrules.Access{Namespace: "team-a", Group: "kognition.dev", Resource: "agents", Verb: "invoke", Name: "support"}) {
		t.Errorf("asked %+v", f.reviewer.asked)
	}
	if got := f.reviewer.callers[0]; got.Username != "alice@example.com" || got.UID != "uid-1" || len(got.Groups) != 2 || got.Extra["scope"][0] != "read" {
		t.Errorf("reviewed as %+v: the whole forwarded identity must be reviewed", got)
	}

	// The answer is a projection: the caller's own ids, never the derived one, annotations or labels.
	body := response.Body.String()
	for _, hidden := range []string{effective, "own1:", "dev/owner", "owner-hash", "uid-1", "labels", "annotations"} {
		if strings.Contains(body, hidden) {
			t.Errorf("the response carries %q: %s", hidden, body)
		}
	}
	out := decodeInvocation(t, response)
	if out.Kind != kindInvocation || out.APIVersion != groupVersion || out.Metadata.Name != instance.Name || out.Spec.ConversationID != "chat-1" || out.Spec.ClientToken != "tok-1" {
		t.Errorf("response %+v", out)
	}
}

func TestCreateInvocationWithoutATokenGetsAnUnguessableNameAndNoHistoryWithoutAnID(t *testing.T) {
	f := newActionFixture(t, Limits{})
	for i := 0; i < 2; i++ {
		wantStatus(t, f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("support", "hi", "", "")), http.StatusCreated, "")
	}
	names := map[string]bool{}
	for _, key := range f.instances.order {
		instance := f.instances.items[key]
		if !strings.HasPrefix(instance.Name, "inv-") || len(instance.Name) != len("inv-")+32 {
			t.Errorf("name %q is not 128 random bits", instance.Name)
		}
		names[instance.Name] = true
		if _, has := instance.Spec.SessionContext["conversation_id"]; has {
			t.Errorf("an omitted conversation id became %q: it means no history", instance.Spec.SessionContext["conversation_id"])
		}
		if _, has := instance.Annotations[actionrules.ClientTokenAnnotation]; has {
			t.Error("a client token was recorded that was never sent")
		}
	}
	if len(names) != 2 {
		t.Error("two creates without a token reached one name")
	}
}

// Two owners who send the same conversation id have different conversations.
func TestCreateInvocationScopesConversationsToTheOwner(t *testing.T) {
	f := newActionFixture(t, Limits{})
	bob := &user.DefaultInfo{Name: "bob@example.com", UID: "uid-2"}
	f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("support", "a", "shared", ""))
	f.do(t, bob, http.MethodPost, actInvocationsPath, invokeBody("support", "b", "shared", ""))
	var ids []string
	for _, key := range f.instances.order {
		ids = append(ids, f.instances.items[key].Spec.SessionContext["conversation_id"])
	}
	if len(ids) != 2 || ids[0] == "" || ids[0] == ids[1] {
		t.Errorf("ids %v: owners who send the same id must not share a conversation", ids)
	}
}

func TestCreateInvocationRefusesWhatTheCallerMayNotDo(t *testing.T) {
	f := newActionFixture(t, Limits{})
	f.reviewer.allowed = false
	wantStatus(t, f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("support", "hi", "", "")), http.StatusForbidden, metav1.StatusReasonForbidden)
	f.reviewer.allowed, f.reviewer.err = true, errors.New("authorizer down at 10.0.0.9")
	response := f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("support", "hi", "", ""))
	wantStatus(t, response, http.StatusServiceUnavailable, metav1.StatusReasonServiceUnavailable)
	if strings.Contains(response.Body.String(), "10.0.0.9") {
		t.Errorf("the cause reached the caller: %s", response.Body.String())
	}
	if f.instances.creates != 0 {
		t.Error("an instance was created for a caller the cluster did not allow")
	}
}

// Anything that cannot be an invocation is refused before the cluster is asked or written.
func TestCreateInvocationRefusesAMalformedRequestBeforeAnythingElse(t *testing.T) {
	long := strings.Repeat("a", 129)
	for name, body := range map[string]string{
		"not JSON":                   `{`,
		"an unknown field":           `{"spec":{"agentRef":{"name":"a"},"message":"m","revision":3}}`,
		"an unknown top-level key":   `{"spec":{"agentRef":{"name":"a"},"message":"m"},"status":{}}`,
		"a duplicate key":            `{"spec":{"agentRef":{"name":"a"},"message":"m","message":"n"}}`,
		"trailing text":              invokeBody("a", "m", "", "") + `{}`,
		"another kind":               `{"kind":"AgentInstance","spec":{"agentRef":{"name":"a"},"message":"m"}}`,
		"another apiVersion":         `{"apiVersion":"kognition.dev/v1alpha1","spec":{"agentRef":{"name":"a"},"message":"m"}}`,
		"a chosen name":              `{"metadata":{"name":"mine"},"spec":{"agentRef":{"name":"a"},"message":"m"}}`,
		"a generateName":             `{"metadata":{"generateName":"x-"},"spec":{"agentRef":{"name":"a"},"message":"m"}}`,
		"another namespace":          `{"metadata":{"namespace":"team-b"},"spec":{"agentRef":{"name":"a"},"message":"m"}}`,
		"no agent":                   invokeBody("", "m", "", ""),
		"an agent that is no name":   invokeBody("Not A Name", "m", "", ""),
		"no message":                 invokeBody("a", "", "", ""),
		"a blank message":            invokeBody("a", "  \n", "", ""),
		"a conversation id with /":   invokeBody("a", "m", "a/b", ""),
		"a conversation id too long": invokeBody("a", "m", long, ""),
		"a token with a space":       invokeBody("a", "m", "", "a b"),
		"a token too long":           invokeBody("a", "m", "", strings.Repeat("t", 65)),
		"a message too large":        invokeBody("a", strings.Repeat("m", 4096), "", ""),
	} {
		f := newActionFixture(t, Limits{MaxMessageBytes: 1024})
		response := f.do(t, alice, http.MethodPost, actInvocationsPath, body)
		if response.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400: %s", name, response.Code, response.Body.String())
			continue
		}
		if f.instances.creates != 0 || len(f.reviewer.asked) != 0 {
			t.Errorf("%s: the cluster was asked or written (%d creates, %d reviews)", name, f.instances.creates, len(f.reviewer.asked))
		}
	}
}

func TestCreateRefusesDryRunAndABodyOverTheLimit(t *testing.T) {
	f := newActionFixture(t, Limits{MaxBodyBytes: 512})
	good := invokeBody("a", "m", "", "")
	for name, path := range map[string]string{
		"dryRun": actInvocationsPath + "?dryRun=All", "dryRun spelled differently": actInvocationsPath + "?DRYRUN=All",
		"a malformed query that hides dryRun": actInvocationsPath + "?dryRun=All%ZZ", "dryRun after a semicolon": actInvocationsPath + "?x=1;dryRun=All",
	} {
		if response := f.do(t, alice, http.MethodPost, path, good); response.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400: a dry run would otherwise be committed", name, response.Code)
		}
	}
	if response := f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("a", strings.Repeat("m", 2000), "", "")); response.Code != http.StatusBadRequest {
		t.Errorf("a body over the limit: status %d", response.Code)
	}
	if f.instances.creates != 0 {
		t.Error("something was created")
	}
}

// A caller the platform could not record as an owner is refused: admission would refuse the instance.
func TestCreateInvocationRefusesACallerThatCannotOwn(t *testing.T) {
	for name, who := range map[string]*user.DefaultInfo{
		"anonymous": {Name: "system:anonymous"}, "unauthenticated": {Name: "system:unauthenticated"}, "no name": {},
		"a trailing space": {Name: "alice "}, "an invisible character": {Name: "ali\u200bce"}, "an invisible UID": {Name: "alice", UID: "u\u200b1"},
	} {
		f := newActionFixture(t, Limits{})
		if response := f.do(t, who, http.MethodPost, actInvocationsPath, invokeBody("a", "m", "", "")); response.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, response.Code)
		}
		if f.instances.creates != 0 || len(f.reviewer.asked) != 0 {
			t.Errorf("%s: the cluster was asked or written", name)
		}
	}
}

// A repeat with the same token is the same invocation, not a second model run; a repeat that asks for
// something else, or an object that is not the owner's, is a conflict and is never handed back.
func TestCreateInvocationIsIdempotentPerOwnerAndToken(t *testing.T) {
	f := newActionFixture(t, Limits{})
	body := invokeBody("support", "hello", "chat-1", "tok-1")
	first := f.do(t, alice, http.MethodPost, actInvocationsPath, body)
	wantStatus(t, first, http.StatusCreated, "")
	again := f.do(t, alice, http.MethodPost, actInvocationsPath, body)
	wantStatus(t, again, http.StatusOK, "")
	if decodeInvocation(t, first).Metadata.Name != decodeInvocation(t, again).Metadata.Name || f.instances.creates != 1 {
		t.Errorf("a repeat made a second invocation (%d creates)", f.instances.creates)
	}
	for name, other := range map[string]string{
		"another message": invokeBody("support", "different", "chat-1", "tok-1"),
		"another agent":   invokeBody("sales", "hello", "chat-1", "tok-1"),
		"another id":      invokeBody("support", "hello", "chat-2", "tok-1"),
		"no id":           invokeBody("support", "hello", "", "tok-1"),
	} {
		if response := f.do(t, alice, http.MethodPost, actInvocationsPath, other); response.Code != http.StatusConflict {
			t.Errorf("%s: status %d, want 409", name, response.Code)
		}
	}
	if f.instances.creates != 1 {
		t.Errorf("a conflicting repeat created something (%d creates)", f.instances.creates)
	}
	// Another owner with the same token never collides with this one and never learns of it.
	bob := &user.DefaultInfo{Name: "bob@example.com", UID: "uid-2"}
	wantStatus(t, f.do(t, bob, http.MethodPost, actInvocationsPath, body), http.StatusCreated, "")
	if f.instances.creates != 2 {
		t.Errorf("another owner's create was not made (%d)", f.instances.creates)
	}
}

// An object under the derived name that the server did not create for this owner and token is a
// conflict. It is never returned as the caller's own, whatever it holds.
func TestCreateInvocationNeverReturnsAnObjectItDidNotCreateForTheCaller(t *testing.T) {
	owner := actionrules.Owner{Username: "alice@example.com", UID: "uid-1"}
	name := actionrules.InvocationName(owner, "tok-1")
	effective := actionrules.ConversationID("team-a", "support", owner, "chat-1")
	same := func() *k8s.AgentInstance {
		return &k8s.AgentInstance{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-a", Annotations: map[string]string{
				actionrules.OwnerAnnotation: "alice@example.com", actionrules.OwnerUIDAnnotation: "uid-1",
				actionrules.ConversationIDAnnotation: "chat-1", actionrules.ClientTokenAnnotation: "tok-1"}},
			Spec: k8s.AgentInstanceSpec{AgentRef: k8s.LocalObjectReference{Name: "support"}, SessionContext: map[string]string{"input": "hello", "conversation_id": effective}},
		}
	}
	for label, mutate := range map[string]func(*k8s.AgentInstance){
		"one with no owner (made through the CRD path)": func(i *k8s.AgentInstance) { i.Annotations = nil },
		"another owner":                func(i *k8s.AgentInstance) { i.Annotations[actionrules.OwnerAnnotation] = "bob" },
		"another UID":                  func(i *k8s.AgentInstance) { i.Annotations[actionrules.OwnerUIDAnnotation] = "uid-9" },
		"another token":                func(i *k8s.AgentInstance) { i.Annotations[actionrules.ClientTokenAnnotation] = "tok-2" },
		"another input":                func(i *k8s.AgentInstance) { i.Spec.SessionContext["input"] = "other" },
		"another derived conversation": func(i *k8s.AgentInstance) { i.Spec.SessionContext["conversation_id"] = "own1:abc" },
	} {
		f := newActionFixture(t, Limits{})
		existing := same()
		mutate(existing)
		f.instances.put(existing)
		if response := f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("support", "hello", "chat-1", "tok-1")); response.Code != http.StatusConflict {
			t.Errorf("%s: status %d, want 409: %s", label, response.Code, response.Body.String())
		}
	}
	f := newActionFixture(t, Limits{})
	f.instances.put(same())
	if response := f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("support", "hello", "chat-1", "tok-1")); response.Code != http.StatusOK {
		t.Errorf("the owner's own object: status %d, want 200", response.Code)
	}
}

func TestCreateInvocationRacingReplicasAgree(t *testing.T) {
	f := newActionFixture(t, Limits{})
	body := invokeBody("support", "hello", "", "tok-1")
	// The other replica creates the object between this one's read and its create.
	racing := &raceInstances{fakeInstances: f.instances, body: body, f: f, t: t}
	handler, _ := NewResources(ResourcesConfig{Instances: racing, Reviewer: f.reviewer, Logger: f.logs.logger()})
	f.handler = handler
	wantStatus(t, f.do(t, alice, http.MethodPost, actInvocationsPath, body), http.StatusOK, "")
	if f.instances.creates != 2 {
		t.Errorf("%d creates", f.instances.creates)
	}
}

// raceInstances makes the first Get miss and lets another create win before this one's.
type raceInstances struct {
	*fakeInstances
	body string
	f    *actionFixture
	t    *testing.T
	done bool
}

func (r *raceInstances) Get(ctx context.Context, namespace, name string) (*k8s.AgentInstance, error) {
	if !r.done {
		r.done = true
		inner, _ := NewResources(ResourcesConfig{Instances: r.fakeInstances, Reviewer: r.f.reviewer})
		request := httptest.NewRequest(http.MethodPost, actInvocationsPath, strings.NewReader(r.body))
		info, _ := requestInfoFactory.NewRequestInfo(request)
		request = request.WithContext(genericrequest.WithRequestInfo(genericrequest.WithUser(request.Context(), alice), info))
		response := httptest.NewRecorder()
		inner.ServeHTTP(response, request)
		if response.Code != http.StatusCreated {
			r.t.Fatalf("the winning create: %d", response.Code)
		}
		return nil, apierrors.NewNotFound(instanceResource, name)
	}
	return r.fakeInstances.Get(ctx, namespace, name)
}

func TestCreateInvocationMapsClusterFailuresWithoutTellingTheCaller(t *testing.T) {
	for name, test := range map[string]struct {
		err    error
		code   int
		reason metav1.StatusReason
		header string
	}{
		"the namespace is gone":         {apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "team-a"), 404, metav1.StatusReasonNotFound, ""},
		"quota":                         {apierrors.NewForbidden(instanceResource, "x", errors.New("exceeded quota: compute, requested: count/agentinstances=1")), 429, metav1.StatusReasonTooManyRequests, "30"},
		"admission refused it":          {apierrors.NewForbidden(instanceResource, "x", errors.New("denied by 10.0.0.5/webhook")), 500, metav1.StatusReasonInternalError, ""},
		"the schema refused it":         {apierrors.NewBadRequest("secret detail"), 500, metav1.StatusReasonInternalError, ""},
		"the API server is unavailable": {errors.New("dial tcp 10.0.0.1:443: connection refused"), 503, metav1.StatusReasonServiceUnavailable, ""},
	} {
		f := newActionFixture(t, Limits{})
		f.instances.createErr = test.err
		response := f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("support", "a prompt only the caller knows", "", ""))
		wantStatus(t, response, test.code, test.reason)
		if test.header != "" && response.Header().Get("Retry-After") != test.header {
			t.Errorf("%s: Retry-After %q, want %q", name, response.Header().Get("Retry-After"), test.header)
		}
		for _, leak := range []string{"10.0.0.", "secret detail", "webhook"} {
			if strings.Contains(response.Body.String(), leak) {
				t.Errorf("%s: the response carries %q: %s", name, leak, response.Body.String())
			}
		}
		// The log says what failed, and never what the caller said or who they are.
		for _, line := range f.logs.all() {
			for _, secret := range []string{"a prompt only the caller knows", "alice@example.com", "uid-1"} {
				if strings.Contains(line, secret) {
					t.Errorf("%s: the log carries %q: %s", name, secret, line)
				}
			}
		}
		if test.code >= 500 && len(f.logs.all()) == 0 {
			t.Errorf("%s: a failure left nothing in the log", name)
		}
	}
}

func phased(name, owner, phase string) *k8s.AgentInstance {
	return &k8s.AgentInstance{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-a", Annotations: map[string]string{actionrules.OwnerAnnotation: owner},
			Labels: map[string]string{actionrules.OwnerLabel: actionrules.OwnerHash(owner)}},
		Status: k8s.AgentInstanceStatus{Phase: phase},
	}
}

// Each invocation runs a model and costs money, so a person may have only so many running. A queued
// one counts, a finished one does not, and an instance that merely copies the owner label does not
// raise anyone's count.
func TestCreateInvocationLimitsWhatIsInFlight(t *testing.T) {
	f := newActionFixture(t, Limits{MaxInFlight: 3})
	me := "alice@example.com"
	f.instances.put(phased("a", me, ""))        // queued
	f.instances.put(phased("b", me, "Pending")) // waiting for an identity or model access
	f.instances.put(phased("c", me, "Ready"))   // done
	f.instances.put(phased("d", me, "Failed"))  // done
	forged := phased("e", "mallory", "Running") // copies the label, is not alice's
	forged.Labels[actionrules.OwnerLabel] = actionrules.OwnerHash(me)
	f.instances.put(forged)
	f.instances.put(phased("f", "bob@example.com", "Running")) // someone else's

	wantStatus(t, f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("a", "m", "", "")), http.StatusCreated, "")
	response := f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("a", "m", "", ""))
	wantStatus(t, response, http.StatusTooManyRequests, metav1.StatusReasonTooManyRequests)
	if response.Header().Get("Retry-After") == "" {
		t.Error("an over-limit refusal does not say when to come back")
	}
	var status metav1.Status
	_ = json.Unmarshal(response.Body.Bytes(), &status)
	if status.Details == nil || status.Details.RetryAfterSeconds < 1 {
		t.Errorf("details %+v", status.Details)
	}
	if f.instances.creates != 1 {
		t.Errorf("%d creates", f.instances.creates)
	}
	// Someone else is not held back by alice's count.
	wantStatus(t, f.do(t, &user.DefaultInfo{Name: "carol"}, http.MethodPost, actInvocationsPath, invokeBody("a", "m", "", "")), http.StatusCreated, "")
}

func TestInFlightCountSpansPagesAndFailsClosed(t *testing.T) {
	f := newActionFixture(t, Limits{MaxInFlight: 250})
	for i := 0; i < 250; i++ {
		f.instances.put(phased("p"+strconv.Itoa(i), "alice@example.com", "Running"))
	}
	wantStatus(t, f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("a", "m", "", "")), http.StatusTooManyRequests, "")
	if f.instances.lists < 2 {
		t.Errorf("%d list calls: the count stopped at the first page", f.instances.lists)
	}
	g := newActionFixture(t, Limits{})
	g.instances.listErr = errors.New("boom")
	wantStatus(t, g.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("a", "m", "", "")), http.StatusServiceUnavailable, "")
	if g.instances.creates != 0 {
		t.Error("a create was made without knowing what is running")
	}
}

// Running out of pages is not being over the limit. A person with a long history of finished
// invocations, or objects that copy their label, must still be able to start one: the count goes on
// to the end of the list, bounded by the request's own deadline, and only a count that reaches the
// limit refuses.
func TestInFlightCountIsNotCutOffByAPageBudget(t *testing.T) {
	f := newActionFixture(t, Limits{MaxInFlight: 3})
	for i := 0; i < 2500; i++ {
		f.instances.put(phased("done"+strconv.Itoa(i), "alice@example.com", "Ready"))
	}
	for i := 0; i < 500; i++ {
		forged := phased("forged"+strconv.Itoa(i), "mallory", "Running")
		forged.Labels[actionrules.OwnerLabel] = actionrules.OwnerHash("alice@example.com")
		f.instances.put(forged)
	}
	wantStatus(t, f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("a", "m", "", "")), http.StatusCreated, "")
	// The ones that count are found wherever they are in the list.
	for i := 0; i < 3; i++ {
		f.instances.put(phased("late"+strconv.Itoa(i), "alice@example.com", "Running"))
	}
	wantStatus(t, f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("a", "m", "", "")), http.StatusTooManyRequests, "")
}

// A scan that outlasts the request's deadline is a dependency that is not answering, not a limit.
func TestInFlightCountThatRunsOutOfTimeIsUnavailable(t *testing.T) {
	f := newActionFixture(t, Limits{MaxInFlight: 3, RequestTimeout: 50 * time.Millisecond})
	for i := 0; i < 1000; i++ {
		f.instances.put(phased("done"+strconv.Itoa(i), "alice@example.com", "Ready"))
	}
	f.instances.listDelay = 20 * time.Millisecond
	wantStatus(t, f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody("a", "m", "", "")), http.StatusServiceUnavailable, "")
	if f.instances.creates != 0 {
		t.Error("a create was made without a finished count")
	}
}

// Every label the server sets must be a valid label value, whatever the Agent is called: an Agent
// name is a DNS subdomain of up to 253 characters and a label value is at most 63.
func TestCreatedInstanceCarriesOnlyValidLabels(t *testing.T) {
	f := newActionFixture(t, Limits{})
	longAgent := strings.Repeat("a", 64)
	wantStatus(t, f.do(t, alice, http.MethodPost, actInvocationsPath, invokeBody(longAgent, "m", "", "")), http.StatusCreated, "")
	instance := f.instances.only(t)
	if instance.Spec.AgentRef.Name != longAgent {
		t.Errorf("agent %q", instance.Spec.AgentRef.Name)
	}
	for key, value := range instance.Labels {
		if errs := validation.IsValidLabelValue(value); len(errs) > 0 {
			t.Errorf("label %s=%q is not valid: %v", key, value, errs)
		}
	}
}

// A repeat of a create that already made its invocation is not a new invocation, so the limit does
// not apply to it.
func TestIdempotentRepeatIsNotLimited(t *testing.T) {
	f := newActionFixture(t, Limits{MaxInFlight: 1})
	body := invokeBody("a", "m", "", "tok")
	wantStatus(t, f.do(t, alice, http.MethodPost, actInvocationsPath, body), http.StatusCreated, "")
	wantStatus(t, f.do(t, alice, http.MethodPost, actInvocationsPath, body), http.StatusOK, "")
}

func readableInstance() *k8s.AgentInstance {
	return &k8s.AgentInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "inv-1", Namespace: "team-a", Annotations: map[string]string{
			actionrules.OwnerAnnotation: "alice@example.com", actionrules.OwnerUIDAnnotation: "uid-1",
			actionrules.ConversationIDAnnotation: "chat-1", actionrules.ClientTokenAnnotation: "tok-1", "kognition.dev/owner-agent": "team-a/support"},
			Labels: map[string]string{"internal": "label"}},
		Spec: k8s.AgentInstanceSpec{AgentRef: k8s.LocalObjectReference{Name: "support"}, SessionContext: map[string]string{"input": "secret prompt", "conversation_id": "own1:derived"}},
		Status: k8s.AgentInstanceStatus{
			Phase: "Ready", Output: "the answer", SessionID: "session-9", ToolCalls: 1, DispatchAttempts: 4, RestartCount: 2,
			TokenUsage:      &k8s.TokenUsage{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7},
			ToolCallsDetail: []k8s.ToolCallDetail{{Name: "search", Args: `{"q":"x"}`, Result: `"r"`, DurationMS: 12}},
			Conditions:      []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Done", Message: "dispatched to http://runtime.internal:8080"}},
			Validation:      &k8s.OutputValidation{Status: "Failed", Reason: "InvalidJSON", FormatRequest: "Instruction"},
		},
	}
}

func TestGetInvocationReturnsAProjectionToItsOwner(t *testing.T) {
	f := newActionFixture(t, Limits{})
	f.instances.put(readableInstance())
	response := f.do(t, alice, http.MethodGet, actInvocationsPath+"/inv-1", "")
	wantStatus(t, response, http.StatusOK, "")
	out := decodeInvocation(t, response)
	if out.Status.Phase != "Ready" || out.Status.Output != "the answer" || out.Status.TokenUsage.TotalTokens != 7 || out.Status.ToolCalls != 1 ||
		len(out.Status.ToolCallsDetail) != 1 || out.Status.ToolCallsDetail[0].Name != "search" || len(out.Status.Conditions) != 1 ||
		out.Status.Conditions[0] != (invocationCondition{Type: "Ready", Status: "True", Reason: "Done"}) || out.Spec.ConversationID != "chat-1" || out.Spec.ClientToken != "tok-1" ||
		out.Status.Validation == nil || out.Status.Validation.Reason != "InvalidJSON" || out.Status.Validation.FormatRequest != "Instruction" {
		t.Errorf("projection %+v", out)
	}
	for _, hidden := range []string{"runtime.internal", "own1:", "derived", "secret prompt", "session-9", "owner-agent", "label", "uid-1", "dispatchAttempts", "restartCount", "annotations", "labels", "message\""} {
		if strings.Contains(response.Body.String(), hidden) {
			t.Errorf("the projection carries %q: %s", hidden, response.Body.String())
		}
	}
}

// A result belongs to the person who asked for it. Everyone else gets what a name that does not
// exist gets, so the name does not reveal that someone else's invocation exists.
func TestGetInvocationOfSomeoneElseLooksLikeAMissingOne(t *testing.T) {
	f := newActionFixture(t, Limits{})
	f.instances.put(readableInstance())
	missing := f.do(t, alice, http.MethodGet, actInvocationsPath+"/inv-nothing", "")
	wantStatus(t, missing, http.StatusNotFound, metav1.StatusReasonNotFound)
	for name, who := range map[string]*user.DefaultInfo{
		"another person":         {Name: "bob@example.com", UID: "uid-2", Groups: []string{"team-a"}},
		"the same name, new UID": {Name: "alice@example.com", UID: "uid-9"},
		"the same name, no UID":  {Name: "alice@example.com"},
		"a case difference":      {Name: "Alice@example.com", UID: "uid-1"},
	} {
		response := f.do(t, who, http.MethodGet, actInvocationsPath+"/inv-1", "")
		wantStatus(t, response, http.StatusNotFound, metav1.StatusReasonNotFound)
		var a, b metav1.Status
		_ = json.Unmarshal(response.Body.Bytes(), &a)
		_ = json.Unmarshal(missing.Body.Bytes(), &b)
		if a.Reason != b.Reason || a.Code != b.Code || a.Details != nil != (b.Details != nil) || strings.Contains(response.Body.String(), "the answer") {
			t.Errorf("%s: %s differs from a missing object's %s", name, response.Body.String(), missing.Body.String())
		}
	}
	// An instance made through the CRD path carries no owner, so it is nobody's.
	plain := readableInstance()
	plain.Name, plain.Annotations = "plain", nil
	f.instances.put(plain)
	wantStatus(t, f.do(t, alice, http.MethodGet, actInvocationsPath+"/plain", ""), http.StatusNotFound, "")
	// A read that cannot be answered is not "not found".
	f.instances.getErr = errors.New("down")
	wantStatus(t, f.do(t, alice, http.MethodGet, actInvocationsPath+"/inv-1", ""), http.StatusServiceUnavailable, "")
}

func TestRequestWithoutACallerIsNotServed(t *testing.T) {
	f := newActionFixture(t, Limits{})
	request := httptest.NewRequest(http.MethodPost, actInvocationsPath, strings.NewReader(invokeBody("a", "m", "", "")))
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError || f.instances.creates != 0 {
		t.Errorf("status %d, %d creates", response.Code, f.instances.creates)
	}
}

func TestNewResourcesNeedsTheClusterAndAReviewer(t *testing.T) {
	if _, err := NewResources(ResourcesConfig{Reviewer: &fakeReviewer{}}); err == nil {
		t.Error("no instances")
	}
	if _, err := NewResources(ResourcesConfig{Instances: newFakeInstances()}); err == nil {
		t.Error("no reviewer")
	}
}

var _ = time.Second
