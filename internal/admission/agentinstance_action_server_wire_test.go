// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authentication/user"
	genericrequest "k8s.io/apiserver/pkg/endpoints/request"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionapi"
	"github.com/kognition-ai/kognition/internal/actionrules"
)

type capturingInstances struct{ created []*k8s.AgentInstance }

func (c *capturingInstances) Create(_ context.Context, instance *k8s.AgentInstance) error {
	c.created = append(c.created, instance.DeepCopy())
	return nil
}

func (c *capturingInstances) Get(context.Context, string, string) (*k8s.AgentInstance, error) {
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "agentinstances"}, "x")
}

func (c *capturingInstances) ListOwned(context.Context, string, string, string, int64) ([]k8s.AgentInstance, string, error) {
	return nil, "", nil
}

type allowInvoke struct{}

func (allowInvoke) Allowed(context.Context, actionrules.Caller, actionrules.Access) (bool, error) {
	return true, nil
}

// The action server creates the instance as its own account and admission judges it. What the handler
// builds and what admission lets that account set are written in two places, so this runs the real
// handler and feeds what it creates to the real rule: a drift in either shows up here, and not as a
// refusal on a cluster.
func TestWhatTheActionHandlerCreatesIsWhatAdmissionLetsTheServerCreate(t *testing.T) {
	instances := &capturingInstances{}
	handler, err := actionapi.NewResources(actionapi.ResourcesConfig{Instances: instances, Reviewer: allowInvoke{}})
	if err != nil {
		t.Fatal(err)
	}
	hook := newActionServerHook(allowOnly())
	for name, body := range map[string]string{
		"everything":     `{"spec":{"agentRef":{"name":"payroll"},"message":"hello","conversationID":"chat-7","clientToken":"token-1"}}`,
		"only a message": `{"spec":{"agentRef":{"name":"payroll"},"message":"hello"}}`,
		"a token only":   `{"spec":{"agentRef":{"name":"payroll"},"message":"hello","clientToken":"t"}}`,
	} {
		instances.created = nil
		request := httptest.NewRequest(http.MethodPost, "/apis/actions.kognition.dev/v1alpha1/namespaces/team-a/agentinvocations", strings.NewReader(body))
		info := &genericrequest.RequestInfo{IsResourceRequest: true, APIGroup: "actions.kognition.dev", Namespace: "team-a", Resource: "agentinvocations", Verb: "create"}
		request = request.WithContext(genericrequest.WithRequestInfo(genericrequest.WithUser(request.Context(),
			&user.DefaultInfo{Name: "alice@example.com", UID: "uid-1", Groups: []string{"system:authenticated"}}), info))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusCreated || len(instances.created) != 1 {
			t.Fatalf("%s: status %d, %d created: %s", name, response.Code, len(instances.created), response.Body.String())
		}
		for _, stamped := range []bool{false, true} {
			instance := instances.created[0].DeepCopy()
			if stamped {
				// The mutating step stamps the creator, which is the account itself.
				instance.Annotations[CreatedByAnnotation] = actionServerAccount
			}
			raw, err := json.Marshal(instance)
			if err != nil {
				t.Fatal(err)
			}
			review := instanceChange(actionServerAccount, OperationCreate, raw, nil)
			review.Name, review.Namespace = instance.Name, "team-a"
			if verdict := hook.Validate(context.Background(), review); !verdict.Allowed {
				t.Errorf("%s (creator stamped: %v): admission refused what the handler creates: %s", name, stamped, verdict.Reason)
			}
		}
	}
}
