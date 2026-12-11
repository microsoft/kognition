// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

const (
	RuntimeApprovalReconciliationPath   = "/runtimeapprovals/reconcile"
	maxReconciliationRequestEvidenceRef = actionrules.MaxReconciliationEvidenceRef
)

type runtimeApprovalReconciliationStore interface {
	ReconcileRuntimeApprovalExecution(context.Context, string, string, int64, string, string, string, string) (api.RuntimeApproval, error)
}

type RuntimeApprovalReconciliationHandler struct {
	tokenReviews tokenReviewer
	reconciler   *actionrules.ApprovalReconciler
}

type runtimeApprovalReconciliationRequest struct {
	Namespace               string `json:"namespace"`
	Name                    string `json:"name"`
	InvocationID            string `json:"invocationID"`
	Disposition             string `json:"disposition"`
	EvidenceRef             string `json:"evidenceRef"`
	ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
}

// rules is the request the shared function takes. The channel is the endpoint's, never the caller's.
func (r runtimeApprovalReconciliationRequest) rules(channel string) actionrules.ReconcileRequest {
	return actionrules.ReconcileRequest{
		Namespace: r.Namespace, Name: r.Name, InvocationID: r.InvocationID, Disposition: r.Disposition,
		EvidenceRef: r.EvidenceRef, ExpectedResourceVersion: r.ExpectedResourceVersion, Channel: channel,
	}
}

// WithAudit makes the handler record each authorized reconciliation in the platform's audit log
// before it is written.
func (h *RuntimeApprovalReconciliationHandler) WithAudit(audit actionrules.AuditSink) *RuntimeApprovalReconciliationHandler {
	h.reconciler.WithAudit(audit)
	return h
}

// WithFacts lets the handler see the approval first: a 404 for one that is not there, and a conflict
// for one whose execution is not Uncertain, so only a reconciliation that can change something is
// recorded and written.
func (h *RuntimeApprovalReconciliationHandler) WithFacts(facts actionrules.ApprovalFactsLookup) *RuntimeApprovalReconciliationHandler {
	h.reconciler.WithFacts(facts)
	return h
}

// NewRuntimeApprovalReconciliationHandler serves the bearer-token reconciliation endpoint. It
// authenticates the token and then calls the shared reconciliation function (actionrules), the
// same one the aggregated action server reaches.
func NewRuntimeApprovalReconciliationHandler(tokenReviews tokenReviewer, accessReviews subjectAccessReviewer, reconciliationStore runtimeApprovalReconciliationStore, forbiddenSubjects ...string) *RuntimeApprovalReconciliationHandler {
	return &RuntimeApprovalReconciliationHandler{
		tokenReviews: tokenReviews,
		reconciler:   actionrules.NewApprovalReconciler(decisionReviewer{accessReviews}, reconciliationStore, forbiddenSubjects...),
	}
}

func (h *RuntimeApprovalReconciliationHandler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		response.Header().Set("Allow", http.MethodPost)
		http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var input runtimeApprovalReconciliationRequest
	raw, err := io.ReadAll(io.LimitReader(request.Body, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 {
		http.Error(response, "invalid reconciliation request", http.StatusBadRequest)
		return
	}
	if err := runtimeapproval.DecodeStrictJSON(raw, &input); err != nil {
		http.Error(response, "invalid reconciliation request", http.StatusBadRequest)
		return
	}
	reconcileRequest := input.rules(runtimeapproval.ChannelBearerToken)
	// A malformed request is refused before the credential is even looked at.
	if refusal := reconcileRequest.Validate(); refusal != nil {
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
	approval, refusal := h.reconciler.Reconcile(request.Context(), caller, reconcileRequest)
	if refusal != nil {
		http.Error(response, refusal.Message, refusal.HTTPStatus())
		return
	}
	response.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(response).Encode(approval); err != nil {
		return
	}
}
