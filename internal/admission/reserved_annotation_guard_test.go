// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
)

func jobWithAnnotations(t *testing.T, annotations map[string]string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v1alpha1.AgentJob{
		TypeMeta:   v1alpha1.TypeMeta{APIVersion: v1alpha1.APIVersion, Kind: "AgentJob"},
		ObjectMeta: v1alpha1.ObjectMeta{Name: "job", Namespace: "team-a", Annotations: annotations},
		Spec:       v1alpha1.AgentJobSpec{AgentRef: &v1alpha1.LocalObjectReference{Name: "analyst"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func instanceWithAnnotations(t *testing.T, annotations map[string]string, conversationID string) json.RawMessage {
	t.Helper()
	return instanceWith(t, "analyst", func(i *v1alpha1.AgentInstance) {
		i.ObjectMeta.Annotations = annotations
		if conversationID != "" {
			i.Spec.SessionContext["conversation_id"] = conversationID
		}
	})
}

// Where no action server exists (the standalone API server) nobody may set what only the action
// server sets, whoever they are and whatever rights they hold. There is no reviewer and no
// exemption: the platform stamps nothing under the prefix, so a value there is always forged.
func TestReservedAnnotationGuardRefusesEveryoneWhereThereIsNoActionServer(t *testing.T) {
	guard := NewReservedAnnotationGuard()
	for _, kind := range []string{"AgentInstance", "AgentJob"} {
		for _, op := range []Operation{OperationCreate, OperationUpdate} {
			if !guard.Handles(kind, op) {
				t.Errorf("the guard must handle %s %s", op, kind)
			}
		}
		if guard.Handles(kind, OperationDelete) {
			t.Errorf("the guard must not handle delete of %s", kind)
		}
	}
	if guard.Handles("Agent", OperationCreate) {
		t.Error("the guard must not handle other kinds")
	}

	for _, kind := range []string{"AgentInstance", "AgentJob"} {
		object := func(annotations map[string]string) json.RawMessage {
			if kind == "AgentJob" {
				return jobWithAnnotations(t, annotations)
			}
			return instanceWithAnnotations(t, annotations, "")
		}
		plain, owned := object(nil), object(map[string]string{actionrules.OwnerAnnotation: "victim"})
		for _, user := range []string{"mallory", controllerAccount, actionServerAccount, ""} {
			for name, request := range map[string]*Request{
				"creates with the owner":  {Operation: OperationCreate, Kind: kind, Object: owned},
				"adds the owner":          {Operation: OperationUpdate, Kind: kind, Object: owned, OldObject: plain},
				"changes the owner":       {Operation: OperationUpdate, Kind: kind, Object: object(map[string]string{actionrules.OwnerAnnotation: "b"}), OldObject: owned},
				"removes the owner":       {Operation: OperationUpdate, Kind: kind, Object: plain, OldObject: owned},
				"sets a key under prefix": {Operation: OperationCreate, Kind: kind, Object: object(map[string]string{actionrules.AnnotationPrefix + "x": "1"})},
			} {
				request.UserInfo = UserInfo{Username: user}
				if guard.Validate(context.Background(), request).Allowed {
					t.Errorf("%s as %q %s", kind, user, name)
				}
			}
		}
		allowed := map[string]*Request{
			"a plain create":               {Operation: OperationCreate, Kind: kind, Object: plain},
			"another annotation":           {Operation: OperationCreate, Kind: kind, Object: object(map[string]string{"kognition.dev/x": "1"})},
			"an update that keeps the key": {Operation: OperationUpdate, Kind: kind, Object: object(map[string]string{actionrules.OwnerAnnotation: "victim", "note": "x"}), OldObject: owned},
		}
		for name, request := range allowed {
			request.UserInfo = UserInfo{Username: "alice"}
			if response := guard.Validate(context.Background(), request); !response.Allowed {
				t.Errorf("%s %s was refused: %s", kind, name, response.Reason)
			}
		}
	}

	derived := instanceWithAnnotations(t, nil, actionrules.ConversationIDPrefix+"abc")
	if guard.Validate(context.Background(), &Request{Operation: OperationCreate, Kind: "AgentInstance", Object: derived, UserInfo: UserInfo{Username: "mallory"}}).Allowed {
		t.Error("a derived conversation id was accepted from a caller")
	}
	if response := guard.Validate(context.Background(), &Request{Operation: OperationCreate, Kind: "AgentInstance", Object: json.RawMessage(`{`)}); response.Allowed {
		t.Error("invalid JSON was accepted")
	}
	if response := guard.Validate(context.Background(), &Request{Operation: OperationUpdate, Kind: "AgentJob", Object: jobWithAnnotations(t, nil), OldObject: json.RawMessage(`{`)}); response.Allowed {
		t.Error("an invalid previous object was accepted")
	}
}
