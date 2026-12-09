// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"fmt"
	"os"
	"strings"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/kognition-ai/kognition/internal/admission"
	"github.com/kognition-ai/kognition/internal/k8s/webhook"
	"github.com/kognition-ai/kognition/internal/store"
)

// submissionAuthorizationHooks authorize the author of anything the controller
// later starts on their behalf: a Solution target (T-0469), an AgentJob (T-0470),
// every WorkflowRun (T-0467), a conversation with an Agent (T-0468) and the grants
// that delegate capability (T-0452, T-0474).
func submissionAuthorizationHooks(config *rest.Config, st store.Store) ([]admission.ValidatingHook, error) {
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("configure submission access reviews: %w", err)
	}
	reviewer := webhook.NewSubjectAccessReviewer(clientset.AuthorizationV1().SubjectAccessReviews())
	return []admission.ValidatingHook{
		admission.NewSolutionTargetAuthorizer(reviewer, st, solutionTargetExemptUsernamesFromEnv()...),
		admission.NewAgentJobAuthorizer(reviewer, controllerUsernamesFromEnv()...),
		admission.NewAgentServiceRepointAuthorizer(reviewer, st),
		admission.NewGrantAuthorizer(reviewer, controllerUsernamesFromEnv()...),
		admission.NewAgentInstanceAuthorizer(reviewer, controllerUsernamesFromEnv()...).WithActionServer(actionServerUsernameFromEnv()),
		admission.NewWorkflowRunAuthorizer(reviewer, controllerUsernamesFromEnv()...),
	}, nil
}

// controllerUsernamesFromEnv is the controller service account, the only platform
// identity that creates AgentJobs and WorkflowRuns (for Solutions, Workflows and
// Evaluations, after their own authorization).
func controllerUsernamesFromEnv() []string {
	namespace := strings.TrimSpace(os.Getenv("KOGNITION_CONTROLLER_NAMESPACE"))
	account := strings.TrimSpace(os.Getenv("KOGNITION_CONTROLLER_SERVICE_ACCOUNT"))
	if namespace == "" || account == "" || strings.ContainsAny(account, ":/") {
		return nil
	}
	return []string{fmt.Sprintf("system:serviceaccount:%s:%s", namespace, account)}
}

// actionServerUsernameFromEnv is the aggregated action server's service account (ADR-0035), which
// lives in the controller's namespace. Admission lets only this account set the owner of an
// instance. Unset, nobody may, which is the right default where the server is not deployed.
func actionServerUsernameFromEnv() string {
	namespace := strings.TrimSpace(os.Getenv("KOGNITION_CONTROLLER_NAMESPACE"))
	account := strings.TrimSpace(os.Getenv("KOGNITION_ACTION_SERVER_SERVICE_ACCOUNT"))
	if namespace == "" || account == "" || strings.ContainsAny(account, ":/") {
		return ""
	}
	return fmt.Sprintf("system:serviceaccount:%s:%s", namespace, account)
}

// actionServerTokenAudienceFromEnv is the audience of the projected token the aggregated action
// server presents to the delegated approval endpoints. It is the server's own, never the API
// server's default, so a token minted for the account's default audience is refused. Unset or
// malformed, it is empty, and the delegated endpoints are not registered.
func actionServerTokenAudienceFromEnv() string {
	audience := os.Getenv("KOGNITION_ACTION_SERVER_TOKEN_AUDIENCE")
	if audience == "" || audience != strings.TrimSpace(audience) || strings.ContainsAny(audience, " \t\r\n") || strings.Contains(audience, "://") {
		return ""
	}
	return audience
}

// delegatedApprovalsFromEnv is the action server's account and token audience. The webhook
// registers the delegated endpoints only when both are set (and well formed).
func delegatedApprovalsFromEnv() webhook.DelegatedApprovalConfig {
	return webhook.DelegatedApprovalConfig{Username: actionServerUsernameFromEnv(), Audience: actionServerTokenAudienceFromEnv()}
}

// solutionTargetExemptUsernamesFromEnv names the operator-bound service accounts
// (for example the intent gateway) that may create Solution targets without
// holding the run permissions themselves. Only unqualified names in the
// controller namespace are accepted.
func solutionTargetExemptUsernamesFromEnv() []string {
	namespace := strings.TrimSpace(os.Getenv("KOGNITION_CONTROLLER_NAMESPACE"))
	if namespace == "" {
		return nil
	}
	var usernames []string
	for _, account := range strings.Split(os.Getenv("KOGNITION_SOLUTION_TARGET_EXEMPT_SERVICE_ACCOUNTS"), ",") {
		account = strings.TrimSpace(account)
		if account == "" || strings.ContainsAny(account, ":/") {
			continue
		}
		usernames = append(usernames, fmt.Sprintf("system:serviceaccount:%s:%s", namespace, account))
	}
	return usernames
}
