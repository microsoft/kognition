// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"encoding/json"
	"net/http"
	"strings"

	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	genericrequest "k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

// Version is the one API version the server serves.
const Version = "v1alpha1"

const (
	groupPath        = "/apis/" + accesscatalog.ActionAPIGroup
	groupVersionPath = groupPath + "/" + Version
	namespacesPath   = groupVersionPath + "/namespaces/"
	groupVersion     = accesscatalog.ActionAPIGroup + "/" + Version
)

// ServerOptions configures the HTTP handler.
type ServerOptions struct {
	// Guard authenticates every request. It is required.
	Guard *Guard
	// Logger receives the handler's messages. Nil logs nothing.
	Logger *zap.Logger
	// Metrics counts refusals. Nil counts nothing.
	Metrics *Metrics
	// Resources handles an authenticated request for one of the action resources. Nil answers
	// 501: the handlers arrive in later changes. The request carries the user in its context.
	Resources http.Handler
}

type handler struct {
	guard     *Guard
	logger    *zap.Logger
	metrics   *Metrics
	resources http.Handler
	known     map[string]bool
	catalog   accesscatalog.Catalog
}

// NewHandler returns the handler for the main, TLS listener. It refuses a request while the
// platform's trust is not loaded (503), then one that did not come through the aggregator
// (401), and only then looks at the path. Nothing it answers before authentication depends
// on what the caller asked for.
func NewHandler(options ServerOptions) http.Handler {
	h := &handler{guard: options.Guard, logger: options.Logger, metrics: options.Metrics, resources: options.Resources, catalog: accesscatalog.Default(), known: map[string]bool{}}
	if h.logger == nil {
		h.logger = zap.NewNop()
	}
	for _, action := range h.catalog.Actions {
		h.known[action.Resource] = true
	}
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := h.guard.Ready(); err != nil {
		// The cause is logged when the trust changes (Guard.Refresh) and is on /readyz. It is not
		// logged per request: anyone with a network path could otherwise fill the logs.
		h.metrics.refuse(refusedNotReady)
		writeStatus(w, http.StatusServiceUnavailable, metav1.StatusReasonServiceUnavailable, "the action API is not ready")
		return
	}
	response, ok, err := h.guard.Authenticator().AuthenticateRequest(r)
	if err != nil || !ok {
		h.metrics.refuse(refusedUnauthenticated)
		writeStatus(w, http.StatusUnauthorized, metav1.StatusReasonUnauthorized, "Unauthorized")
		return
	}
	r = r.WithContext(genericrequest.WithUser(r.Context(), response.User))

	switch r.URL.Path {
	case "/apis":
		h.discovery(w, r, h.groupList())
	case groupPath:
		h.discovery(w, r, h.group())
	case groupVersionPath:
		h.discovery(w, r, h.resourceList())
	default:
		h.resource(w, r)
	}
}

// resource routes .../namespaces/{namespace}/{resource}[/{name}] for a resource the catalog lists.
func (h *handler) resource(w http.ResponseWriter, r *http.Request) {
	rest, found := strings.CutPrefix(r.URL.Path, namespacesPath)
	if !found {
		writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound, "the requested resource was not found")
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || !h.known[parts[1]] || (len(parts) == 3 && parts[2] == "") {
		writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound, "the requested resource was not found")
		return
	}
	if h.resources == nil {
		writeStatus(w, http.StatusNotImplemented, metav1.StatusReason("NotImplemented"), "this action is not implemented yet")
		return
	}
	h.resources.ServeHTTP(w, r)
}

func (h *handler) discovery(w http.ResponseWriter, r *http.Request, body any) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeStatus(w, http.StatusMethodNotAllowed, metav1.StatusReasonMethodNotAllowed, "discovery supports only GET")
		return
	}
	writeJSON(w, http.StatusOK, body)
}

func (h *handler) groupList() metav1.APIGroupList {
	return metav1.APIGroupList{TypeMeta: metav1.TypeMeta{Kind: "APIGroupList", APIVersion: "v1"}, Groups: []metav1.APIGroup{h.group()}}
}

func (h *handler) group() metav1.APIGroup {
	version := metav1.GroupVersionForDiscovery{GroupVersion: groupVersion, Version: Version}
	return metav1.APIGroup{
		TypeMeta: metav1.TypeMeta{Kind: "APIGroup", APIVersion: "v1"}, Name: accesscatalog.ActionAPIGroup,
		Versions: []metav1.GroupVersionForDiscovery{version}, PreferredVersion: version,
	}
}

// resourceList is built from the access catalog, so the resources and verbs the server
// advertises are the ones the roles are generated for.
func (h *handler) resourceList() metav1.APIResourceList {
	resources := make([]metav1.APIResource, 0, len(h.catalog.Actions))
	for _, action := range h.catalog.Actions {
		resources = append(resources, metav1.APIResource{
			Name: action.Resource, SingularName: strings.ToLower(action.Name), Namespaced: true, Kind: action.Name,
			Verbs: metav1.Verbs(append([]string(nil), action.Verbs...)),
		})
	}
	return metav1.APIResourceList{TypeMeta: metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"}, GroupVersion: groupVersion, APIResources: resources}
}

func writeStatus(w http.ResponseWriter, code int, reason metav1.StatusReason, message string) {
	writeJSON(w, code, metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure, Message: message, Reason: reason, Code: int32(code),
	})
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
