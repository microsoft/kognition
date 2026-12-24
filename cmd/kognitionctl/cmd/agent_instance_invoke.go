// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/controller"
)

type interactiveAgentResult struct {
	SessionID       string
	Output          string
	TokenUsage      map[string]any
	ToolCalls       int64
	ToolCallsDetail []map[string]any
	Validation      *v1alpha1.OutputValidation
}

// invokeInteractiveAgentK8s starts one chat turn. When the cluster serves the action API it goes there,
// and only there: a person then reads only their own result. It chooses from root discovery, so a
// client needs no right on apiservices, and an unavailable action API is an error and never a reason to
// fall back (ADR-0035, decisions 6 and 7). Without the action API it creates and reads an AgentInstance.
func invokeInteractiveAgentK8s(ctx context.Context, namespace, agentName, message, conversationID, createdBy string) (interactiveAgentResult, error) {
	return invokeAgentWithContract(ctx, namespace, agentName, message, conversationID, createdBy, nil)
}

// invokeAgentWithContract is invokeInteractiveAgentK8s with an output contract for this turn only.
func invokeAgentWithContract(ctx context.Context, namespace, agentName, message, conversationID, createdBy string, contract *v1alpha1.OutputContract) (interactiveAgentResult, error) {
	listed, err := actionAPIListed(ctx)
	if err != nil {
		return interactiveAgentResult{}, fmt.Errorf("find out whether this cluster serves the Kognition action API: %w", err)
	}
	if listed {
		if contract != nil {
			return interactiveAgentResult{}, fmt.Errorf("this cluster serves the action API, which does not take an output contract per call; set spec.outputContract on the Agent instead")
		}
		return invokeThroughActionAPI(ctx, namespace, agentName, message, conversationID)
	}
	return invokeThroughInstances(ctx, namespace, agentName, message, conversationID, createdBy, contract)
}

func invokeThroughInstances(ctx context.Context, namespace, agentName, message, conversationID, createdBy string, contract *v1alpha1.OutputContract) (interactiveAgentResult, error) {
	revision, err := interactiveAgentRevision(ctx, namespace, agentName)
	if err != nil {
		return interactiveAgentResult{}, explainChatForbidden(err, namespace, "get", "agents", "read the Agent it will talk to")
	}
	instanceName := interactiveAgentInstanceName(agentName, createdBy)
	sessionContext := map[string]any{"input": message}
	if conversationID != "" {
		sessionContext["conversation_id"] = conversationID
	}
	if contract != nil {
		raw, err := json.Marshal(contract)
		if err != nil {
			return interactiveAgentResult{}, fmt.Errorf("encode output contract: %w", err)
		}
		sessionContext[controller.OutputContractContextKey] = string(raw)
	}
	obj := map[string]any{
		"apiVersion": "kognition.dev/v1alpha1",
		"kind":       "AgentInstance",
		"metadata": map[string]any{
			"name":      instanceName,
			"namespace": namespace,
			"labels": map[string]any{
				"kognition.dev/agent":      agentName,
				"kognition.dev/created-by": createdBy,
			},
		},
		"spec": map[string]any{
			"agentRef":       map[string]any{"name": agentName},
			"revision":       revision,
			"sessionContext": sessionContext,
		},
	}
	if _, err := k8sCreateCtx(ctx, namespace, obj); err != nil {
		return interactiveAgentResult{}, explainChatForbidden(fmt.Errorf("create AgentInstance: %w", err), namespace, "create", "agentinstances", "start the conversation")
	}
	return awaitInvocation(ctx, "AgentInstance", func(ctx context.Context) ([]byte, error) {
		return k8sGetCtx(ctx, namespace, "agentinstances", instanceName)
	}, func(err error) error {
		return explainChatForbidden(err, namespace, "get", "agentinstances", "read the answer")
	})
}

// awaitInvocation polls read until the turn ends. An AgentInstance and an AgentInvocation share the
// fields this reads, except that an invocation has no sessionID, so SessionID is empty for one, and
// no condition message (see failureMessage).
func awaitInvocation(ctx context.Context, what string, read func(context.Context) ([]byte, error), explainForbidden func(error) error) (interactiveAgentResult, error) {
	deadline := time.Now().Add(5 * time.Minute)
	for {
		select {
		case <-ctx.Done():
			return interactiveAgentResult{}, ctx.Err()
		case <-time.After(400 * time.Millisecond):
		}

		raw, err := read(ctx)
		if err != nil {
			// A rejected credential or an ended session does not recover by waiting.
			if credentialEnded(err) {
				return interactiveAgentResult{}, err
			}
			if apierrors.IsForbidden(err) {
				return interactiveAgentResult{}, explainForbidden(fmt.Errorf("get %s status: %w", what, err))
			}
			if time.Now().After(deadline) {
				return interactiveAgentResult{}, fmt.Errorf("get %s status: %w", what, err)
			}
			continue
		}
		var instance struct {
			Status struct {
				Phase           string                     `json:"phase"`
				SessionID       string                     `json:"sessionID"`
				Output          string                     `json:"output"`
				TokenUsage      map[string]any             `json:"tokenUsage"`
				ToolCalls       int64                      `json:"toolCalls"`
				ToolCallsDetail []map[string]any           `json:"toolCallsDetail"`
				Validation      *v1alpha1.OutputValidation `json:"validation"`
				Conditions      []chatCondition            `json:"conditions"`
			} `json:"status"`
		}
		if err := json.Unmarshal(raw, &instance); err != nil {
			return interactiveAgentResult{}, fmt.Errorf("decode %s status: %w", what, err)
		}
		switch strings.ToLower(instance.Status.Phase) {
		case "pending":
			for _, condition := range instance.Status.Conditions {
				if condition.Type == "Ready" && condition.Status == "False" && condition.Reason == "ModelAccessDenied" {
					message := strings.TrimSpace(condition.Message)
					if message == "" {
						message = "model access denied"
					}
					return interactiveAgentResult{}, fmt.Errorf("%s", message)
				}
			}
		case "ready":
			return interactiveAgentResult{
				SessionID:       instance.Status.SessionID,
				Output:          instance.Status.Output,
				TokenUsage:      instance.Status.TokenUsage,
				ToolCalls:       instance.Status.ToolCalls,
				ToolCallsDetail: instance.Status.ToolCallsDetail,
				Validation:      instance.Status.Validation,
			}, nil
		case "failed":
			return interactiveAgentResult{}, fmt.Errorf("%s", failureMessage(instance.Status.Conditions))
		}
		if time.Now().After(deadline) {
			return interactiveAgentResult{}, fmt.Errorf("timed out waiting for agent response")
		}
	}
}

// chatCondition is the part of a status condition that chat reads.
type chatCondition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// failureMessage says why a turn failed. The condition that says so is Ready=False, then any other
// failing condition. SetCondition updates a condition where it already is, so the newest condition is
// not the cause: a passing probe can follow the failure. Within a condition the message wins, but the
// action API leaves every message out, because controllers fill them with internal names, so there the
// reason is what a person gets. Only when no condition is failing is any message used, as before.
func failureMessage(conditions []chatCondition) string {
	describe := func(condition chatCondition) string {
		if text := strings.TrimSpace(condition.Message); text != "" {
			return text
		}
		if reason := strings.TrimSpace(condition.Reason); reason != "" {
			return "agent run failed: " + reason
		}
		return ""
	}
	for _, condition := range conditions {
		if condition.Type == "Ready" && condition.Status == "False" {
			if text := describe(condition); text != "" {
				return text
			}
		}
	}
	for index := len(conditions) - 1; index >= 0; index-- {
		if conditions[index].Status == "False" {
			if text := describe(conditions[index]); text != "" {
				return text
			}
		}
	}
	for index := len(conditions) - 1; index >= 0; index-- {
		if text := strings.TrimSpace(conditions[index].Message); text != "" {
			return text
		}
	}
	return "agent run failed"
}

// explainChatForbidden turns a Forbidden failure on the interactive chat path into
// a message that names the missing permission, why chat needs it and the documented
// limitation. The original error is kept for errors.Is and apierrors checks. Other
// errors are returned unchanged. No credential is read or printed.
func explainChatForbidden(err error, namespace, verb, resource, purpose string) error {
	if err == nil || !apierrors.IsForbidden(err) {
		return err
	}
	return fmt.Errorf("you are not allowed to %s %s in namespace %q, which chat needs to %s. "+
		"Chat creates an AgentInstance for the Agent and polls it. %s "+
		"Ask your platform administrator for access. Check with: kognitionctl auth can-i %s %s -n %s: %w",
		verb, resource, namespace, purpose, chatAccessHint(resource), verb, resource, namespace, err)
}

// chatAccessHint names the role and the right that the failed step needs.
func chatAccessHint(resource string) string {
	if resource == "agents" {
		return "Chat reads the Agent first; the kognition-viewer role includes that access."
	}
	return "Starting a conversation needs the kognition-chat role and the invoke right on that Agent (kognition-consumer includes it)."
}

func interactiveAgentRevision(ctx context.Context, namespace, agentName string) (int64, error) {
	raw, err := k8sGetCtx(ctx, namespace, "agents", agentName)
	if err != nil {
		return 0, fmt.Errorf("get Agent %q: %w", agentName, err)
	}
	var agent struct {
		Status struct {
			RevisionCount int64 `json:"revisionCount"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raw, &agent); err != nil {
		return 0, fmt.Errorf("decode Agent %q: %w", agentName, err)
	}
	if agent.Status.RevisionCount < 1 {
		return 1, nil
	}
	return agent.Status.RevisionCount, nil
}

func interactiveAgentInstanceName(agentName, createdBy string) string {
	prefix := strings.ToLower(agentName + "-" + createdBy)
	if len(prefix) > 200 {
		prefix = prefix[:200]
	}
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}
