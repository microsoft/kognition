// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericrequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/kube-openapi/pkg/handler3"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
)

// Version is the one API version the server serves.
const Version = "v1alpha1"

const (
	groupPath        = "/apis/" + accesscatalog.ActionAPIGroup
	groupVersionPath = groupPath + "/" + Version
	groupVersion     = accesscatalog.ActionAPIGroup + "/" + Version
)

// ServerOptions configures the HTTP handler.
type ServerOptions struct {
	// Guard authenticates every request. It is required.
	Guard *Guard
	// Authorizer decides whether the authenticated caller may do what they asked. It is required:
	// without one every authenticated request for this API, and for discovery, is answered 503 and
	// nothing is allowed. A path that is not part of the API is still answered 404 first.
	Authorizer authorizer.Authorizer
	// Logger receives the handler's messages. Nil logs nothing.
	Logger *zap.Logger
	// Metrics counts refusals. Nil counts nothing.
	Metrics *Metrics
	// Resources handles an authenticated, authorized request for one of the action resources whose
	// verb the API serves. Nil answers 501: the handlers arrive in later changes. The request
	// carries the user and the request information in its context.
	Resources http.Handler
}

// requestInfoFactory parses a request the way every Kubernetes API server does, so the verb,
// namespace, resource and name the authorizer is asked about are the ones the library derives.
var requestInfoFactory = &genericrequest.RequestInfoFactory{APIPrefixes: sets.NewString("apis"), GrouplessAPIPrefixes: sets.NewString()}

type handler struct {
	guard      *Guard
	authorizer authorizer.Authorizer
	logger     *zap.Logger
	metrics    *Metrics
	resources  http.Handler
	actions    map[string]accesscatalog.Action
	catalog    accesscatalog.Catalog
	openAPI    *handler3.OpenAPIService
}

// NewHandler returns the handler for the main, TLS listener. It refuses a request while the
// platform's trust is not loaded (503), then one that did not come through the aggregator (401).
// It then works out what the request is for, and answers 404 for anything that is not part of this
// API before it asks the cluster anything. For the rest it authorizes the caller (403, or 503 when
// the cluster cannot say), and only then answers 405 for a verb the API does not serve or hands the
// request to the action. Authorization comes before the verb check, as in a Kubernetes API server,
// so a caller without rights learns nothing about which verbs exist.
func NewHandler(options ServerOptions) http.Handler {
	h := &handler{
		guard: options.Guard, authorizer: options.Authorizer, logger: options.Logger, metrics: options.Metrics,
		resources: options.Resources, catalog: accesscatalog.Default(), actions: map[string]accesscatalog.Action{},
		openAPI: newOpenAPIService(),
	}
	if h.logger == nil {
		h.logger = zap.NewNop()
	}
	for _, action := range h.catalog.Actions {
		h.actions[action.Resource] = action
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
	info, err := requestInfoFactory.NewRequestInfo(r)
	if err != nil {
		writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound, "the requested resource was not found")
		return
	}
	ctx := genericrequest.WithRequestInfo(genericrequest.WithUser(r.Context(), response.User), info)
	r = r.WithContext(ctx)

	var discovery any
	var serveOpenAPI http.HandlerFunc
	var action accesscatalog.Action
	switch {
	case !info.IsResourceRequest:
		switch info.Path {
		case "/apis":
			discovery = h.groupList()
		case groupPath:
			discovery = h.group()
		case groupVersionPath:
			discovery = h.resourceList()
		default:
			if serveOpenAPI = h.openAPIHandler(info.Path); serveOpenAPI == nil {
				writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound, "the requested resource was not found")
				return
			}
		}
	default:
		action, ok = h.actions[info.Resource]
		// Anything that cannot be a namespace, an object name or a canonical path is answered before the
		// cluster is asked: the library keeps every distinct review it makes, so a caller with no rights
		// could otherwise pin memory with long names, and an empty path segment (which the library only
		// trims at the ends) would be served as a read of the name before it while a later handler
		// reading the URL disagreed with what was authorized.
		if !ok || info.APIPrefix != "apis" || info.APIGroup != accesscatalog.ActionAPIGroup || info.APIVersion != Version ||
			info.Namespace == "" || info.Subresource != "" || len(info.Parts) > 2 || strings.Contains(info.Path, "//") ||
			len(validation.IsDNS1123Label(info.Namespace)) > 0 || (info.Name != "" && len(validation.IsDNS1123Subdomain(info.Name)) > 0) {
			writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound, "the requested resource was not found")
			return
		}
	}

	if !h.authorize(w, r, response.User, info) {
		return
	}
	if discovery != nil {
		h.discoveryResponse(w, r, discovery)
		return
	}
	if serveOpenAPI != nil {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeStatus(w, http.StatusMethodNotAllowed, metav1.StatusReasonMethodNotAllowed, "OpenAPI supports only GET")
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		serveOpenAPI(w, r)
		return
	}
	if !serves(action, info, r.Method) {
		w.Header().Set("Allow", allowedMethods(action, info))
		writeStatus(w, http.StatusMethodNotAllowed, metav1.StatusReasonMethodNotAllowed, "this verb is not served for "+action.Resource)
		return
	}
	if h.resources == nil {
		writeStatus(w, http.StatusNotImplemented, metav1.StatusReason("NotImplemented"), "this action is not implemented yet")
		return
	}
	h.resources.ServeHTTP(w, r)
}

// authorize asks the cluster whether the caller may do what the request is for, and writes the
// refusal when they may not. It returns whether the request may go on. An answer that is not an
// allow, and a failure to get one, both stop the request.
func (h *handler) authorize(w http.ResponseWriter, r *http.Request, who user.Info, info *genericrequest.RequestInfo) bool {
	attrs := authorizer.AttributesRecord{
		User: who, Verb: info.Verb, Path: info.Path, ResourceRequest: info.IsResourceRequest,
		Namespace: info.Namespace, APIGroup: info.APIGroup, APIVersion: info.APIVersion,
		Resource: info.Resource, Subresource: info.Subresource, Name: info.Name,
	}
	if h.authorizer == nil {
		h.metrics.refuse(refusedAuthorizationUnavailable)
		writeStatus(w, http.StatusServiceUnavailable, metav1.StatusReasonServiceUnavailable, "authorization is not available")
		return false
	}
	decision, _, err := h.authorizer.Authorize(r.Context(), attrs)
	if err != nil {
		// The cause (an address, a timeout) is for the operator's logs and never for the caller.
		h.metrics.refuse(refusedAuthorizationUnavailable)
		h.logger.Warn("authorization failed", zap.String("verb", info.Verb), zap.Error(err))
		writeStatus(w, http.StatusServiceUnavailable, metav1.StatusReasonServiceUnavailable, "authorization is not available")
		return false
	}
	if decision != authorizer.DecisionAllow {
		h.metrics.refuse(refusedForbidden)
		writeStatus(w, http.StatusForbidden, metav1.StatusReasonForbidden, forbiddenMessage(who, attrs))
		return false
	}
	return true
}

// forbiddenMessage says what was refused in the words a Kubernetes API server uses. It names the
// caller to themselves and the request they made, and nothing about why.
func forbiddenMessage(who user.Info, attrs authorizer.AttributesRecord) string {
	if !attrs.ResourceRequest {
		return fmt.Sprintf("User %q cannot %s path %q", who.GetName(), attrs.Verb, attrs.Path)
	}
	return fmt.Sprintf("User %q cannot %s resource %q in API group %q in the namespace %q", who.GetName(), attrs.Verb, attrs.Resource, attrs.APIGroup, attrs.Namespace)
}

// serves reports whether the API serves the request on the resource, in the shape it is served in:
// a command is created with a POST on its collection, and an invocation is read with a GET on its
// name. A create on a named object, a get without a name (a list) and any other method are not
// served; in particular the library parses a HEAD as a get, which the API does not serve.
func serves(action accesscatalog.Action, info *genericrequest.RequestInfo, method string) bool {
	if !slices.Contains(action.Verbs, info.Verb) {
		return false
	}
	switch info.Verb {
	case "create":
		return method == http.MethodPost && info.Name == ""
	case "get":
		return method == http.MethodGet && info.Name != ""
	}
	return false
}

// allowedMethods lists the methods the API serves at the URL that was asked for, which is what an
// Allow header on a 405 says: a collection takes a POST to create, and a named object takes a GET
// to read. A command is never read, so its named URL has none.
func allowedMethods(action accesscatalog.Action, info *genericrequest.RequestInfo) string {
	switch {
	case info.Name == "" && slices.Contains(action.Verbs, "create"):
		return http.MethodPost
	case info.Name != "" && slices.Contains(action.Verbs, "get"):
		return http.MethodGet
	}
	return ""
}

func (h *handler) discoveryResponse(w http.ResponseWriter, r *http.Request, body any) {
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
