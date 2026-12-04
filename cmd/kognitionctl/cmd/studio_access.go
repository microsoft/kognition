// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"net/http"
	"regexp"
	"time"

	"github.com/kognition-ai/kognition/internal/accesscheck"
)

var studioNamespacePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

const studioAccessTimeout = 15 * time.Second

// registerStudioAccessAPI serves the advisory access view that lets Studio disable
// controls its user cannot use. It only reads; the API server and Kognition's
// admission checks still decide every request Studio sends.
func registerStudioAccessAPI(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/access", handleStudioAccess)
}

// studioAccessResponse is either advice or an explanation of why there is none. A
// client must treat "unavailable" as "do not disable anything".
type studioAccessResponse struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	*accesscheck.Advice
}

func handleStudioAccess(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	namespaceName := r.URL.Query().Get("namespace")
	if !studioNamespacePattern.MatchString(namespaceName) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "namespace must be a valid Kubernetes namespace name"})
		return
	}
	if !k8sMode || kubeCore(r.Context()) == nil {
		writeJSON(w, http.StatusOK, studioAccessResponse{Reason: "Access advice uses the cluster's authorization and is only available in Kubernetes mode; standalone mode has its own role model."})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), studioAccessTimeout)
	defer cancel()
	advice, err := accesscheck.Advise(ctx, kubeCore(ctx).AuthorizationV1(), namespaceName)
	if err != nil {
		writeJSON(w, http.StatusOK, studioAccessResponse{Reason: "The cluster could not describe your access: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, studioAccessResponse{Available: true, Advice: &advice})
}
