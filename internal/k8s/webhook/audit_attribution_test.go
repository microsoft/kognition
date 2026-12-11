// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
	intadmission "github.com/kognition-ai/kognition/internal/admission"
	"github.com/kognition-ai/kognition/internal/observability"
)

const auditActionServer = "system:serviceaccount:kognition-system:kognition-action-server"

func instanceAuditRequest(t *testing.T, operation admissionv1.Operation, requester string, annotations map[string]string) admission.Request {
	t.Helper()
	instance := k8s.AgentInstance{
		TypeMeta:   metav1.TypeMeta{Kind: "AgentInstance", APIVersion: "kognition.dev/v1alpha1"},
		ObjectMeta: metav1.ObjectMeta{Name: "chat-1", Namespace: "team-a", Annotations: annotations},
		Spec:       k8s.AgentInstanceSpec{AgentRef: k8s.LocalObjectReference{Name: "assistant"}},
	}
	raw, err := json.Marshal(instance)
	if err != nil {
		t.Fatal(err)
	}
	request := admissionv1.AdmissionRequest{
		UID: "audit-attribution", Operation: operation, Namespace: "team-a", Name: "chat-1",
		Kind:     metav1.GroupVersionKind{Group: "kognition.dev", Version: "v1alpha1", Kind: "AgentInstance"},
		UserInfo: authenticationv1.UserInfo{Username: requester},
	}
	if operation == admissionv1.Delete {
		request.OldObject = runtime.RawExtension{Raw: raw}
	} else {
		request.Object = runtime.RawExtension{Raw: raw}
	}
	return admission.Request{AdmissionRequest: request}
}

// An instance the action server creates is attributed to the person it was created for: the owner
// the server recorded is the identity of the entry, and the creating account is kept as the actor.
// The annotation is believed only from the server's own account: anyone else who sets it (admission
// refuses that) is recorded as themselves, and an owner that is not a clean person's name is not
// used, so an entry never carries a name that was not authenticated.
func TestAuditHandlerAttributesAnActionServerRequestToThePerson(t *testing.T) {
	owned := map[string]string{actionrules.OwnerAnnotation: "alice@example.com", actionrules.OwnerUIDAnnotation: "uid-alice"}
	for name, test := range map[string]struct {
		configured  string
		requester   string
		operation   admissionv1.Operation
		annotations map[string]string
		wantWho     string
		wantActor   string // "" when the entry carries no actor
	}{
		"the server creates for a person":      {auditActionServer, auditActionServer, admissionv1.Create, owned, "alice@example.com", auditActionServer},
		"the owner has no UID":                 {auditActionServer, auditActionServer, admissionv1.Create, map[string]string{actionrules.OwnerAnnotation: "alice@example.com"}, "alice@example.com", auditActionServer},
		"the server deletes an owned instance": {auditActionServer, auditActionServer, admissionv1.Delete, owned, auditActionServer, ""},
		"the server updates an owned instance": {auditActionServer, auditActionServer, admissionv1.Update, owned, auditActionServer, ""},
		"the server sets no owner":             {auditActionServer, auditActionServer, admissionv1.Create, nil, auditActionServer, ""},
		"another account sets the annotation":  {auditActionServer, "system:serviceaccount:team-a:mallory", admissionv1.Create, owned, "system:serviceaccount:team-a:mallory", ""},
		"a person sets the annotation":         {auditActionServer, "mallory", admissionv1.Create, owned, "mallory", ""},
		"a look-alike of the server's account": {auditActionServer, auditActionServer + "-2", admissionv1.Create, owned, auditActionServer + "-2", ""},
		"the server is not configured":         {"", auditActionServer, admissionv1.Create, owned, auditActionServer, ""},
		"an owner with a trailing space":       {auditActionServer, auditActionServer, admissionv1.Create, map[string]string{actionrules.OwnerAnnotation: "alice "}, auditActionServer, ""},
		"an owner with a control character":    {auditActionServer, auditActionServer, admissionv1.Create, map[string]string{actionrules.OwnerAnnotation: "ali\nce"}, auditActionServer, ""},
		"an owner with a zero-width character": {auditActionServer, auditActionServer, admissionv1.Create, map[string]string{actionrules.OwnerAnnotation: "ali\u200bce"}, auditActionServer, ""},
		"an owner with a combining joiner":     {auditActionServer, auditActionServer, admissionv1.Create, map[string]string{actionrules.OwnerAnnotation: "ali\u034fce"}, auditActionServer, ""},
		"an owner with the braille blank":      {auditActionServer, auditActionServer, admissionv1.Create, map[string]string{actionrules.OwnerAnnotation: "alice\u2800"}, auditActionServer, ""},
		"an owner UID with a variation select": {auditActionServer, auditActionServer, admissionv1.Create, map[string]string{actionrules.OwnerAnnotation: "alice", actionrules.OwnerUIDAnnotation: "u\ufe0f"}, auditActionServer, ""},
		"an owner that is a system account":    {auditActionServer, auditActionServer, admissionv1.Create, map[string]string{actionrules.OwnerAnnotation: "system:masters"}, auditActionServer, ""},
		"an owner that is far too long":        {auditActionServer, auditActionServer, admissionv1.Create, map[string]string{actionrules.OwnerAnnotation: strings.Repeat("a", 513)}, auditActionServer, ""},
		"an owner UID that is far too long":    {auditActionServer, auditActionServer, admissionv1.Create, map[string]string{actionrules.OwnerAnnotation: "alice", actionrules.OwnerUIDAnnotation: strings.Repeat("u", 257)}, auditActionServer, ""},
	} {
		store := &auditStore{}
		handler := NewAuditHandler(observability.NewCognitiveAuditLog(store), testLogger()).WithActionServer(test.configured)
		response := handler.Handle(context.Background(), instanceAuditRequest(t, test.operation, test.requester, test.annotations))
		if !response.Allowed || len(store.entries) != 1 {
			t.Errorf("%s: allowed %v, entries %d", name, response.Allowed, len(store.entries))
			continue
		}
		entry := store.entries[0]
		if entry.AgentIdentity != test.wantWho {
			t.Errorf("%s: the entry names %q, want %q", name, entry.AgentIdentity, test.wantWho)
		}
		if entry.EventType != observability.AuditAdmissionAttempt || entry.SubjectKind != "AgentInstance" || entry.SubjectRef != "team-a/chat-1" ||
			entry.Verb != "attempt_"+strings.ToLower(string(test.operation)) {
			t.Errorf("%s: the entry is no longer an admission attempt on the instance: %+v", name, entry)
		}
		var details map[string]string
		if err := json.Unmarshal(entry.Details, &details); err != nil {
			t.Errorf("%s: details %q: %v", name, entry.Details, err)
			continue
		}
		if details["phase"] != "admission" || details["outcome"] != "attempt" {
			t.Errorf("%s: details lost the phase and outcome: %v", name, details)
		}
		if details["actor"] != test.wantActor {
			t.Errorf("%s: actor = %q, want %q", name, details["actor"], test.wantActor)
		}
		if test.wantActor != "" && details["channel"] != "action-api" {
			t.Errorf("%s: channel = %q, want action-api", name, details["channel"])
		}
		if test.wantActor == "" && (details["channel"] != "" || details["ownerUID"] != "") {
			t.Errorf("%s: an unattributed entry carries attribution details: %v", name, details)
		}
		if got, want := details["ownerUID"], test.annotations[actionrules.OwnerUIDAnnotation]; test.wantActor != "" && got != want {
			t.Errorf("%s: ownerUID = %q, want %q", name, got, want)
		}
	}
}

// The audit handler the webhook server registers is configured from the same variables as the
// delegated endpoints: naming the action server's account is what turns attribution on, so a
// deployment that sets it gets attributed entries without any other setting.
func TestConfiguredAuditHandlerAttributesTheActionServerNamedInTheConfiguration(t *testing.T) {
	for name, test := range map[string]struct {
		options []Option
		want    string
	}{
		"the account is named": {[]Option{WithDelegatedApprovals(DelegatedApprovalConfig{Username: auditActionServer, Audience: "kognition-webhook"})}, "alice@example.com"},
		"nothing is named":     {nil, auditActionServer},
	} {
		store := &auditStore{}
		options := append([]Option{WithAuditLog(observability.NewCognitiveAuditLog(store))}, test.options...)
		configured := NewHandler(intadmission.NewChain(nil, nil), testScheme(), testLogger(), options...)
		response := newConfiguredAuditHandler(configured, testLogger()).Handle(context.Background(), instanceAuditRequest(t, admissionv1.Create, auditActionServer,
			map[string]string{actionrules.OwnerAnnotation: "alice@example.com"}))
		if !response.Allowed || len(store.entries) != 1 || store.entries[0].AgentIdentity != test.want {
			t.Errorf("%s: response %#v, entries %#v, want the entry to name %q", name, response, store.entries, test.want)
		}
	}
}

// The server only ever creates AgentInstances, and only the AgentInstance rules guard the annotation
// from every other account. So the annotation is believed for that one kind and that one operation:
// on any other kind it is attacker-writable, and a later update or delete by the server (which it
// cannot make today) would otherwise be attributed to whoever the last writer named.
func TestAuditHandlerAttributesOnlyTheInstancesTheActionServerCreates(t *testing.T) {
	owned := map[string]string{actionrules.OwnerAnnotation: "alice@example.com"}
	for name, kind := range map[string]metav1.GroupVersionKind{
		"an Agent":                          {Group: "kognition.dev", Version: "v1alpha1", Kind: "Agent"},
		"an AgentJob":                       {Group: "kognition.dev", Version: "v1alpha1", Kind: "AgentJob"},
		"a RuntimeApproval":                 {Group: "kognition.dev", Version: "v1alpha1", Kind: "RuntimeApproval"},
		"an AgentInstance of another group": {Group: "example.com", Version: "v1", Kind: "AgentInstance"},
	} {
		store := &auditStore{}
		handler := NewAuditHandler(observability.NewCognitiveAuditLog(store), testLogger()).WithActionServer(auditActionServer)
		request := instanceAuditRequest(t, admissionv1.Create, auditActionServer, owned)
		request.Kind = kind
		if response := handler.Handle(context.Background(), request); !response.Allowed || len(store.entries) != 1 || store.entries[0].AgentIdentity != auditActionServer {
			t.Errorf("%s: response %#v, entries %#v, want the entry to name the account", name, response, store.entries)
		}
		if len(store.entries) == 1 && strings.Contains(string(store.entries[0].Details), "actor") {
			t.Errorf("%s: an unattributed entry carries attribution details: %s", name, store.entries[0].Details)
		}
	}
}

// The server's request is audited even when its object cannot be read: the entry names the account
// that made the request, and nothing is guessed.
func TestAuditHandlerStillAuditsAnActionServerRequestItCannotRead(t *testing.T) {
	store := &auditStore{}
	handler := NewAuditHandler(observability.NewCognitiveAuditLog(store), testLogger()).WithActionServer(auditActionServer)
	request := instanceAuditRequest(t, admissionv1.Create, auditActionServer, nil)
	request.Object = runtime.RawExtension{Raw: []byte("{not json")}
	if response := handler.Handle(context.Background(), request); !response.Allowed || len(store.entries) != 1 || store.entries[0].AgentIdentity != auditActionServer {
		t.Fatalf("response %#v, entries %#v", response, store.entries)
	}
}
