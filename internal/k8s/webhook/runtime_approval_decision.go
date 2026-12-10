// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
	"github.com/kognition-ai/kognition/internal/store"
)

const (
	KubernetesTokenReviewIssuer = actionrules.TokenReviewIssuer
	RuntimeApprovalDecisionPath = "/runtimeapprovals/decision"
)

type tokenReviewer interface {
	Create(context.Context, *authenticationv1.TokenReview, metav1.CreateOptions) (*authenticationv1.TokenReview, error)
}

type subjectAccessReviewer interface {
	Create(context.Context, *authorizationv1.SubjectAccessReview, metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error)
}

type runtimeApprovalDecisionStore interface {
	DecideRuntimeApproval(context.Context, string, string, store.RuntimeApprovalDecision) (api.RuntimeApproval, bool, error)
}

type RuntimeApprovalDecisionHandler struct {
	tokenReviews tokenReviewer
	decider      *actionrules.ApprovalDecider
}

type runtimeApprovalDecisionRequest struct {
	Namespace               string `json:"namespace"`
	Name                    string `json:"name"`
	InvocationID            string `json:"invocationID"`
	Decision                string `json:"decision"`
	ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
}

// NewRuntimeApprovalDecisionHandler serves the bearer-token decision endpoint. It
// authenticates the token and then calls the shared decision function (actionrules), the
// same one the aggregated action server reaches, so both channels apply identical rules.
func NewRuntimeApprovalDecisionHandler(tokenReviews tokenReviewer, accessReviews subjectAccessReviewer, decisionStore runtimeApprovalDecisionStore, forbiddenSubjects ...string) *RuntimeApprovalDecisionHandler {
	return &RuntimeApprovalDecisionHandler{
		tokenReviews: tokenReviews,
		decider:      actionrules.NewApprovalDecider(decisionReviewer{accessReviews}, decisionStore, forbiddenSubjects...),
	}
}

// WithFacts makes the handler record, with each decision, whether the person who made it owns the
// invocation the approval was raised for, and refuse the owner where the approval's policy
// requires an independent approver.
func (h *RuntimeApprovalDecisionHandler) WithFacts(facts actionrules.ApprovalFactsLookup) *RuntimeApprovalDecisionHandler {
	h.decider.WithFacts(facts)
	return h
}

// WithAudit makes the handler record each authorized decision, and each refusal of one, in the
// platform's audit log before anything is written.
func (h *RuntimeApprovalDecisionHandler) WithAudit(audit actionrules.AuditSink) *RuntimeApprovalDecisionHandler {
	h.decider.WithAudit(audit)
	return h
}

// decisionReviewer asks the cluster whether a caller holds a verb on a RuntimeApproval's
// decision subresource. An error, an evaluation error or an empty answer is "unavailable",
// and a denial is a denial, as the endpoint has always treated them.
type decisionReviewer struct{ reviews subjectAccessReviewer }

func (r decisionReviewer) Allowed(ctx context.Context, caller actionrules.Caller, access actionrules.Access) (bool, error) {
	review, err := r.reviews.Create(ctx, &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User: caller.Username, UID: caller.UID, Groups: caller.Groups, Extra: authorizationExtraFromCaller(caller.Extra),
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: access.Namespace, Verb: access.Verb, Group: access.Group, Resource: access.Resource, Subresource: access.Subresource, Name: access.Name,
		},
	}}, metav1.CreateOptions{})
	if err != nil || review == nil || review.Status.EvaluationError != "" {
		return false, errors.New("SubjectAccessReview could not be evaluated")
	}
	return review.Status.Allowed && !review.Status.Denied, nil
}

func (h *RuntimeApprovalDecisionHandler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		response.Header().Set("Allow", http.MethodPost)
		http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var input runtimeApprovalDecisionRequest
	raw, err := io.ReadAll(io.LimitReader(request.Body, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 {
		http.Error(response, "invalid decision request", http.StatusBadRequest)
		return
	}
	if err := runtimeapproval.DecodeStrictJSON(raw, &input); err != nil {
		http.Error(response, "invalid decision request", http.StatusBadRequest)
		return
	}
	decisionRequest := actionrules.ApprovalRequest{
		Namespace: input.Namespace, Name: input.Name, InvocationID: input.InvocationID, Decision: input.Decision, ExpectedResourceVersion: input.ExpectedResourceVersion,
		Channel: runtimeapproval.ChannelBearerToken,
	}
	// A malformed request is refused before the credential is even looked at.
	if _, refusal := decisionRequest.Validate(); refusal != nil {
		http.Error(response, refusal.Message, refusal.HTTPStatus())
		return
	}

	token := bearerToken(request.Header.Get("Authorization"))
	if token == "" {
		http.Error(response, "authentication required", http.StatusUnauthorized)
		return
	}
	tokenReview, err := h.tokenReviews.Create(request.Context(), &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{Token: token}}, metav1.CreateOptions{})
	if err != nil {
		http.Error(response, "authentication unavailable", http.StatusServiceUnavailable)
		return
	}
	if tokenReview == nil || !tokenReview.Status.Authenticated || tokenReview.Status.User.Username == "" {
		http.Error(response, "invalid credentials", http.StatusUnauthorized)
		return
	}

	user := tokenReview.Status.User
	caller := actionrules.Caller{Username: user.Username, UID: user.UID, Groups: user.Groups, Extra: callerExtra(user.Extra)}
	approval, refusal := h.decider.Decide(request.Context(), caller, decisionRequest)
	if refusal != nil {
		http.Error(response, refusal.Message, refusal.HTTPStatus())
		return
	}
	response.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(response).Encode(approval); err != nil {
		return
	}
}

func bearerToken(value string) string {
	scheme, token, found := strings.Cut(value, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) != token || token == "" {
		return ""
	}
	return token
}

func callerExtra(extra map[string]authenticationv1.ExtraValue) map[string][]string {
	converted := make(map[string][]string, len(extra))
	for key, values := range extra {
		converted[key] = append([]string(nil), values...)
	}
	return converted
}

func authorizationExtraFromCaller(extra map[string][]string) map[string]authorizationv1.ExtraValue {
	converted := make(map[string]authorizationv1.ExtraValue, len(extra))
	for key, values := range extra {
		converted[key] = authorizationv1.ExtraValue(append([]string(nil), values...))
	}
	return converted
}
