// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
)

// actionAPIGroup is the aggregated action API (ADR-0035). Chat starts a conversation there, where a
// person can read only their own result, when the cluster serves it.
const actionAPIGroup = "actions.kognition.dev"

var agentInvocationsGVR = schema.GroupVersionResource{Group: actionAPIGroup, Version: "v1alpha1", Resource: "agentinvocations"}

// actionAPIListed reports whether the cluster serves the action API. A variable so a test can say.
var actionAPIListed = discoverActionAPI

// discoverActionAPI reads root discovery, GET /apis, which every authenticated person may read, so the
// client needs no right on apiservices. A group that is listed but unavailable is still listed, so an
// outage reads as "served" and is never mistaken for an installation without the action API (ADR-0035,
// decisions 6 and 7). A failed discovery is an error: it does not say the group is absent.
func discoverActionAPI(ctx context.Context) (bool, error) {
	config := kubeREST(ctx)
	if config == nil {
		return false, errNoKubeClient
	}
	client, err := discovery.NewDiscoveryClientForConfig(config)
	if err != nil {
		return false, fmt.Errorf("create discovery client: %w", err)
	}
	var groups metav1.APIGroupList
	if err := client.RESTClient().Get().AbsPath("/apis").Do(ctx).Into(&groups); err != nil {
		return false, fmt.Errorf("read API discovery: %w", err)
	}
	for _, group := range groups.Groups {
		if group.Name == actionAPIGroup {
			return true, nil
		}
	}
	return false, nil
}

// invokeThroughActionAPI starts the conversation as an AgentInvocation and polls it. It reads nothing
// else: the server checks the right to invoke the Agent itself, on every call.
func invokeThroughActionAPI(ctx context.Context, namespace, agentName, message, conversationID string) (interactiveAgentResult, error) {
	dyn := kubeDyn(ctx)
	if dyn == nil {
		return interactiveAgentResult{}, errNoKubeClient
	}
	token, err := newClientToken()
	if err != nil {
		return interactiveAgentResult{}, err
	}
	spec := map[string]any{
		"agentRef": map[string]any{"name": agentName},
		"message":  message,
		// A repeated create with the same token returns the same invocation instead of running the
		// model twice, so a retry after a timeout is safe. Each turn is a new request, so a new token.
		"clientToken": token,
	}
	if conversationID != "" {
		spec["conversationID"] = conversationID
	}
	invocations := dyn.Resource(agentInvocationsGVR).Namespace(namespace)
	created, err := invocations.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": agentInvocationsGVR.GroupVersion().String(),
		"kind":       "AgentInvocation",
		"metadata":   map[string]any{"namespace": namespace},
		"spec":       spec,
	}}, metav1.CreateOptions{})
	if err != nil {
		return interactiveAgentResult{}, explainActionFailure(fmt.Errorf("create AgentInvocation: %w", err), namespace, "create", "start the conversation")
	}
	return awaitInvocation(ctx, "AgentInvocation", func(ctx context.Context) ([]byte, error) {
		return getInvocation(ctx, invocations, created.GetName())
	}, func(err error) error {
		return explainActionFailure(err, namespace, "get", "read the answer")
	})
}

func getInvocation(ctx context.Context, invocations dynamic.ResourceInterface, name string) ([]byte, error) {
	object, err := invocations.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return object.MarshalJSON()
}

// explainActionFailure names what a person needs when the action API refuses them, and says plainly that
// an unavailable action API is not worked around: the direct path it replaces is not scoped to the caller.
func explainActionFailure(err error, namespace, verb, purpose string) error {
	switch {
	case err == nil:
		return nil
	case apierrors.IsForbidden(err):
		return fmt.Errorf("you are not allowed to %s agentinvocations in namespace %q, which chat needs to %s. "+
			"This cluster serves the Kognition action API (%s), so chat uses it, and reads nothing from AgentInstances. "+
			"Starting a conversation needs the kognition-chat role and the invoke right on that Agent (kognition-consumer includes it). "+
			"Ask your platform administrator for access. Check with: kubectl auth can-i %s agentinvocations.%s -n %s: %w",
			verb, namespace, purpose, actionAPIGroup, verb, actionAPIGroup, namespace, err)
	case apierrors.IsServiceUnavailable(err) && verb == "create":
		return fmt.Errorf("the Kognition action API (%s) is listed by this cluster but did not answer. "+
			"Chat does not fall back to reading AgentInstances directly, which is not scoped to you. "+
			"Try again, or ask your platform administrator to check the action server: %w", actionAPIGroup, err)
	}
	return err
}

// newClientToken is 128 random bits: the server derives the invocation's name from it, so it must not be
// guessable by another person, and it is one of the characters the server accepts (at most 64).
func newClientToken() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", errors.New("create a client token: no randomness available")
	}
	return hex.EncodeToString(raw[:]), nil
}
