// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/kube-openapi/pkg/handler3"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/accesscatalog"
	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

const (
	openAPIRoot         = "/openapi/v3"
	openAPIGroupVersion = "apis/" + accesscatalog.ActionAPIGroup + "/" + Version
	openAPIDocumentPath = openAPIRoot + "/" + openAPIGroupVersion
	schemaPrefix        = "dev.kognition.actions.v1alpha1."
	protobufContentType = "application/com.github.proto-openapi.spec.v3@v1.0+protobuf"
)

// openAPIDocument fetches the document the way the aggregator and a client do: the root lists the
// group version with a hash, and the document is read from the URL the root gives.
func openAPIDocument(t *testing.T, f *serverFixture) (raw []byte, doc map[string]any) {
	t.Helper()
	response, body := f.do(t, http.MethodGet, openAPIRoot, true, "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d %s", openAPIRoot, response.StatusCode, body)
	}
	var root handler3.OpenAPIV3Discovery
	if err := json.Unmarshal(body, &root); err != nil {
		t.Fatalf("the root is not an OpenAPI v3 discovery document: %v\n%s", err, body)
	}
	entry, ok := root.Paths[openAPIGroupVersion]
	if !ok || len(root.Paths) != 1 {
		t.Fatalf("the root lists %v, want exactly %s", root.Paths, openAPIGroupVersion)
	}
	response, raw = f.do(t, http.MethodGet, entry.ServerRelativeURL, true, "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d %s", entry.ServerRelativeURL, response.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("the document is not JSON: %v", err)
	}
	return raw, doc
}

// rawResponse is a response with the body read, for the tests that look at headers the fixture's
// do does not return.
type rawResponse struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// requestWith is do for an authenticated GET that sets request headers, such as Accept.
func (f *serverFixture) requestWith(t *testing.T, method, path string, headers map[string]string) rawResponse {
	t.Helper()
	config := &tls.Config{RootCAs: f.serverCA.pool(), MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{f.aggregator}}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: config}, Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	request, err := http.NewRequest(method, f.server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-Remote-User", "alice@example.com")
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return rawResponse{StatusCode: response.StatusCode, Header: response.Header, Body: raw}
}

func asMap(t *testing.T, where string, value any) map[string]any {
	t.Helper()
	m, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("%s is %T, want an object", where, value)
	}
	return m
}

func schemas(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	return asMap(t, "components.schemas", asMap(t, "components", doc["components"])["schemas"])
}

func TestOpenAPIRootListsTheGroupVersionWithAHashTheDocumentMatches(t *testing.T) {
	f := newServerFixture(t, nil)
	_, body := f.do(t, http.MethodGet, openAPIRoot, true, "")
	var root handler3.OpenAPIV3Discovery
	if err := json.Unmarshal(body, &root); err != nil {
		t.Fatal(err)
	}
	url := root.Paths[openAPIGroupVersion].ServerRelativeURL
	if !strings.HasPrefix(url, openAPIDocumentPath+"?hash=") || strings.HasSuffix(url, "hash=") {
		t.Fatalf("serverRelativeURL = %q, want %s?hash=<hash>", url, openAPIDocumentPath)
	}
	response, raw := f.do(t, http.MethodGet, url, true, "")
	if response.StatusCode != http.StatusOK || len(raw) == 0 {
		t.Fatalf("the document at the URL the root gave: %d, %d bytes", response.StatusCode, len(raw))
	}
	hash := strings.TrimPrefix(url, openAPIDocumentPath+"?hash=")
	if got := strings.Trim(response.Header.Get("Etag"), `"`); got != hash {
		t.Errorf("Etag = %q, the root says the hash is %q", got, hash)
	}
	if !strings.Contains(response.Header.Get("Cache-Control"), "immutable") {
		t.Errorf("a document fetched by its hash must be cacheable for good, Cache-Control = %q", response.Header.Get("Cache-Control"))
	}
}

// Two replicas must publish the same hash, or a client that reads the root from one and the document
// from the other is redirected for no reason on every request.
func TestOpenAPIDocumentIsTheSameOnEveryReplica(t *testing.T) {
	first, second := newServerFixture(t, nil), newServerFixture(t, nil)
	_, a := first.do(t, http.MethodGet, openAPIRoot, true, "")
	_, b := second.do(t, http.MethodGet, openAPIRoot, true, "")
	if string(a) != string(b) {
		t.Fatalf("two servers publish different roots:\n%s\n%s", a, b)
	}
}

// The protobuf form is parsed by the library when it is asked for, and a document it cannot parse is
// answered with an empty body, so a non-empty protobuf answer shows the JSON is a valid OpenAPI v3
// document and not only valid JSON.
func TestOpenAPIDocumentIsValidOpenAPIV3(t *testing.T) {
	f := newServerFixture(t, nil)
	raw, doc := openAPIDocument(t, f)
	if doc["openapi"] != "3.0.0" {
		t.Errorf("openapi = %v", doc["openapi"])
	}
	_, body := f.do(t, http.MethodGet, openAPIRoot, true, "")
	var root handler3.OpenAPIV3Discovery
	_ = json.Unmarshal(body, &root)
	client := f.requestWith(t, http.MethodGet, root.Paths[openAPIGroupVersion].ServerRelativeURL, map[string]string{"Accept": protobufContentType})
	if client.StatusCode != http.StatusOK || len(client.Body) == 0 {
		t.Fatalf("the protobuf form: %d, %d bytes; the library could not parse the document (%d bytes of JSON)", client.StatusCode, len(client.Body), len(raw))
	}
	if !strings.Contains(client.Header.Get("Content-Type"), "protobuf") {
		t.Errorf("Content-Type = %q", client.Header.Get("Content-Type"))
	}
}

func TestOpenAPIDocumentDescribesExactlyTheCatalogsActions(t *testing.T) {
	f := newServerFixture(t, nil)
	_, doc := openAPIDocument(t, f)
	paths := asMap(t, "paths", doc["paths"])
	catalog := accesscatalog.Default()
	known := schemas(t, doc)

	wantPaths := map[string]bool{}
	seenIDs := map[string]bool{}
	for _, action := range catalog.Actions {
		collection := groupVersionPath + "/namespaces/{namespace}/" + action.Resource
		named := collection + "/{name}"
		for path, verb := range map[string]string{collection: "create", named: "get"} {
			operations := map[string]bool{}
			if entry, ok := paths[path]; ok {
				for method := range asMap(t, path, entry) {
					if method != "parameters" {
						operations[method] = true
					}
				}
			}
			wantMethod := map[string]string{"create": "post", "get": "get"}[verb]
			hasVerb := false
			for _, v := range action.Verbs {
				hasVerb = hasVerb || v == verb
			}
			if hasVerb {
				wantPaths[path] = true
				if len(operations) != 1 || !operations[wantMethod] {
					t.Errorf("%s serves %v, the catalog says only %s", path, operations, wantMethod)
					continue
				}
				operation := asMap(t, path, asMap(t, path, paths[path])[wantMethod])
				id, _ := operation["operationId"].(string)
				if id == "" || seenIDs[id] {
					t.Errorf("%s %s has operationId %q, which is missing or not unique", wantMethod, path, id)
				}
				seenIDs[id] = true
				// kubectl explain reads the kind from the operation as one object and then finds the schema
				// whose list holds it, so the two extensions have different shapes.
				gvk := asMap(t, "x-kubernetes-group-version-kind", operation["x-kubernetes-group-version-kind"])
				if gvk["group"] != accesscatalog.ActionAPIGroup || gvk["version"] != Version || gvk["kind"] != action.Name {
					t.Errorf("%s %s names %v", wantMethod, path, gvk)
				}
				if operation["x-kubernetes-action"] != wantMethod {
					t.Errorf("%s %s: x-kubernetes-action = %v", wantMethod, path, operation["x-kubernetes-action"])
				}
				// Every kind of refusal a handler can make is a status the operation documents. A create can
				// meet all of them (a namespace that does not exist is a 404 even for an invocation); a read
				// can be refused, not found, or fail, and has nothing to conflict with or limit.
				kinds := []actionrules.Kind{actionrules.KindInvalid, actionrules.KindUnauthenticated, actionrules.KindForbidden,
					actionrules.KindNotFound, actionrules.KindConflict, actionrules.KindRateLimited, actionrules.KindUnavailable, actionrules.KindInternal}
				if verb == "get" {
					kinds = []actionrules.Kind{actionrules.KindUnauthenticated, actionrules.KindForbidden, actionrules.KindNotFound, actionrules.KindUnavailable}
				}
				responses := asMap(t, "responses", operation["responses"])
				for _, kind := range kinds {
					code := strconv.Itoa((&actionrules.Error{Kind: kind}).HTTPStatus())
					if _, ok := responses[code]; !ok {
						t.Errorf("%s %s does not document %s, which a %s refusal answers with", wantMethod, path, code, kind)
					}
				}
			} else if len(operations) != 0 {
				t.Errorf("%s serves %v, which the catalog does not", path, operations)
			}
		}

		schema, ok := known[schemaPrefix+action.Name]
		if !ok {
			t.Errorf("no schema for %s", action.Name)
			continue
		}
		gvk := asMap(t, "x-kubernetes-group-version-kind", firstOf(t, asMap(t, action.Name, schema)["x-kubernetes-group-version-kind"]))
		if gvk["group"] != accesscatalog.ActionAPIGroup || gvk["version"] != Version || gvk["kind"] != action.Name {
			t.Errorf("%s's schema names %v, which is how kubectl explain finds it", action.Name, gvk)
		}
	}
	for path := range paths {
		if !wantPaths[path] {
			t.Errorf("the document has a path %s for nothing the catalog serves", path)
		}
	}
}

func firstOf(t *testing.T, value any) any {
	t.Helper()
	list, ok := value.([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("%v is not a list of one", value)
	}
	return list[0]
}

// A 500 or a 503 on a create does not say the request did nothing: the server can fail after the
// write, as when it cannot read the webhook's answer to a decision that was recorded, or when a create
// times out after it persisted. A client that believed "nothing was done" and retried an invocation with
// no clientToken would start it twice, so the document says the outcome is unknown and how to retry.
func TestOpenAPIDoesNotPromiseThatAFailedCreateDidNothing(t *testing.T) {
	f := newServerFixture(t, nil)
	_, doc := openAPIDocument(t, f)
	paths := asMap(t, "paths", doc["paths"])
	advice := map[string]string{
		"agentinvocations":               "clientToken",
		"runtimeapprovaldecisions":       "RuntimeApproval",
		"runtimeapprovalreconciliations": "RuntimeApproval",
	}
	for resource, mustMention := range advice {
		operation := asMap(t, resource, asMap(t, resource, paths[groupVersionPath+"/namespaces/{namespace}/"+resource])["post"])
		responses := asMap(t, "responses", operation["responses"])
		for _, code := range []string{"500", "503"} {
			description, _ := asMap(t, code, responses[code])["description"].(string)
			if strings.Contains(strings.ToLower(description), "nothing was done") {
				t.Errorf("%s %s says nothing was done: %q", resource, code, description)
			}
			if !strings.Contains(description, "unknown") {
				t.Errorf("%s %s does not say the outcome may be unknown: %q", resource, code, description)
			}
		}
		description, _ := asMap(t, "503", responses["503"])["description"].(string)
		if !strings.Contains(description, mustMention) {
			t.Errorf("%s 503 does not say how to retry safely (it should mention %s): %q", resource, mustMention, description)
		}
	}
	// A read changes nothing, so there the claim is true and a retry is always safe.
	read := asMap(t, "read", asMap(t, "read", paths[groupVersionPath+"/namespaces/{namespace}/agentinvocations/{name}"])["get"])
	if description, _ := asMap(t, "503", asMap(t, "responses", read["responses"])["503"])["description"].(string); !strings.Contains(description, "changes nothing") {
		t.Errorf("a read's 503 should say a read changes nothing: %q", description)
	}
}

// Every reference in the document must resolve inside it: a client resolves them locally.
func TestOpenAPIReferencesAllResolve(t *testing.T) {
	f := newServerFixture(t, nil)
	_, doc := openAPIDocument(t, f)
	known := schemas(t, doc)
	var walk func(where string, value any)
	refs := 0
	walk = func(where string, value any) {
		switch v := value.(type) {
		case map[string]any:
			if ref, ok := v["$ref"].(string); ok {
				refs++
				name := strings.TrimPrefix(ref, "#/components/schemas/")
				if name == ref {
					t.Errorf("%s: %q is not a reference into components.schemas", where, ref)
				} else if _, ok := known[name]; !ok {
					t.Errorf("%s: %q does not resolve", where, ref)
				}
			}
			for key, child := range v {
				walk(where+"."+key, child)
			}
		case []any:
			for _, child := range v {
				walk(where, child)
			}
		}
	}
	walk("$", doc)
	if refs == 0 {
		t.Fatal("the document has no references, so this check proves nothing")
	}
}

// ---- the schemas match the Go types the server decodes and answers with -------------------------

func jsonFieldNames(typ reflect.Type) (all map[string]bool, required map[string]bool) {
	all, required = map[string]bool{}, map[string]bool{}
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		tag := field.Tag.Get("json")
		name, options, _ := strings.Cut(tag, ",")
		if field.Anonymous && (name == "" || strings.Contains(options, "inline")) {
			inner, innerRequired := jsonFieldNames(field.Type)
			for key := range inner {
				all[key] = true
			}
			for key := range innerRequired {
				required[key] = true
			}
			continue
		}
		if name == "" || name == "-" {
			continue
		}
		all[name] = true
		if !strings.Contains(options, "omitempty") {
			required[name] = true
		}
	}
	return all, required
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func resolveSchema(t *testing.T, known map[string]any, schema map[string]any) map[string]any {
	t.Helper()
	if ref, ok := schema["$ref"].(string); ok {
		return asMap(t, ref, known[strings.TrimPrefix(ref, "#/components/schemas/")])
	}
	return schema
}

var timeType = reflect.TypeOf(metav1.Time{})

// matchesType checks a schema against the Go type the server uses for it: the same fields, the same
// shapes, and the fields without omitempty required. A field the schema lacks would be one a client
// could not discover; a field it has that the type lacks would be refused by the strict decoder.
func matchesType(t *testing.T, known map[string]any, where string, schema map[string]any, typ reflect.Type, extraRequired ...string) {
	t.Helper()
	schema = resolveSchema(t, known, schema)
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch {
	case typ == timeType:
		if schema["type"] != "string" || schema["format"] != "date-time" {
			t.Errorf("%s: a time is a string with format date-time, got %v", where, schema)
		}
	case typ.Kind() == reflect.Struct:
		if schema["type"] != "object" {
			t.Errorf("%s: type = %v, want object", where, schema["type"])
		}
		properties := asMap(t, where+".properties", schema["properties"])
		have := map[string]bool{}
		for name := range properties {
			have[name] = true
		}
		want, required := jsonFieldNames(typ)
		if !reflect.DeepEqual(keys(have), keys(want)) {
			t.Errorf("%s: the schema has properties %v, the Go type has %v", where, keys(have), keys(want))
		}
		fields := map[string]reflect.Type{}
		collectFields(typ, fields)
		for name, property := range properties {
			if fieldType, ok := fields[name]; ok {
				matchesType(t, known, where+"."+name, asMap(t, where+"."+name, property), fieldType)
			}
		}
		for _, name := range extraRequired {
			required[name] = true
		}
		gotRequired := map[string]bool{}
		if list, ok := schema["required"].([]any); ok {
			for _, name := range list {
				gotRequired[name.(string)] = true
			}
		}
		if !reflect.DeepEqual(keys(gotRequired), keys(required)) {
			t.Errorf("%s: required = %v, want %v", where, keys(gotRequired), keys(required))
		}
	case typ.Kind() == reflect.Slice:
		if schema["type"] != "array" {
			t.Errorf("%s: type = %v, want array", where, schema["type"])
			return
		}
		matchesType(t, known, where+"[]", asMap(t, where+".items", schema["items"]), typ.Elem())
	case typ.Kind() == reflect.String:
		if schema["type"] != "string" {
			t.Errorf("%s: type = %v, want string", where, schema["type"])
		}
	case typ.Kind() == reflect.Int32 || typ.Kind() == reflect.Int64:
		format := map[reflect.Kind]string{reflect.Int32: "int32", reflect.Int64: "int64"}[typ.Kind()]
		if schema["type"] != "integer" || schema["format"] != format {
			t.Errorf("%s: want integer %s, got %v", where, format, schema)
		}
	case typ.Kind() == reflect.Interface:
		// a field that holds whatever the request held
	default:
		t.Errorf("%s: no rule for %s", where, typ)
	}
}

func collectFields(typ reflect.Type, into map[string]reflect.Type) {
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		if field.Anonymous && (name == "" || strings.Contains(options, "inline")) {
			collectFields(field.Type, into)
			continue
		}
		if name != "" && name != "-" {
			into[name] = field.Type
		}
	}
}

func TestOpenAPISchemasMatchTheTypesTheServerUses(t *testing.T) {
	f := newServerFixture(t, nil)
	_, doc := openAPIDocument(t, f)
	known := schemas(t, doc)

	// The objects: what a create decodes and what the server answers with share one schema, so its
	// metadata is the union of the two Go metadata types.
	metaFields, _ := jsonFieldNames(reflect.TypeOf(createMeta{}))
	responseMeta, _ := jsonFieldNames(reflect.TypeOf(objectMeta{}))
	for key := range responseMeta {
		metaFields[key] = true
	}
	for _, tc := range []struct {
		kind    string
		object  reflect.Type
		request reflect.Type
		spec    reflect.Type
		status  reflect.Type
		// answer is the spec the server answers with, as it marshals it.
		answer func() any
	}{
		{kindInvocation, reflect.TypeOf(invocation{}), reflect.TypeOf(invocationRequest{}), reflect.TypeOf(invocationSpec{}), reflect.TypeOf(invocationStatus{}),
			func() any {
				instance := &k8s.AgentInstance{}
				instance.Spec.AgentRef.Name = "approved"
				instance.Spec.SessionContext = map[string]string{"input": "the prompt, which is never answered back"}
				return project(instance)
			}},
		{kindDecision, reflect.TypeOf(commandResult{}), reflect.TypeOf(decisionRequest{}), reflect.TypeOf(decisionSpec{}), reflect.TypeOf(commandStatus{}),
			func() any { return commandResult{Spec: decisionSpec{}} }},
		{kindReconciliation, reflect.TypeOf(commandResult{}), reflect.TypeOf(reconciliationRequest{}), reflect.TypeOf(reconciliationSpec{}), reflect.TypeOf(commandStatus{}),
			func() any { return commandResult{Spec: reconciliationSpec{}} }},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			object := asMap(t, tc.kind, known[schemaPrefix+tc.kind])
			properties := asMap(t, tc.kind+".properties", object["properties"])
			wantTop, _ := jsonFieldNames(tc.object)
			have := map[string]bool{}
			for name := range properties {
				have[name] = true
			}
			if !reflect.DeepEqual(keys(have), keys(wantTop)) {
				t.Errorf("properties = %v, the Go type has %v", keys(have), keys(wantTop))
			}
			meta := resolveSchema(t, known, asMap(t, "metadata", properties["metadata"]))
			metaProperties := asMap(t, "metadata.properties", meta["properties"])
			haveMeta := map[string]bool{}
			for name := range metaProperties {
				haveMeta[name] = true
			}
			if !reflect.DeepEqual(keys(haveMeta), keys(metaFields)) {
				t.Errorf("metadata properties = %v, the Go types have %v", keys(haveMeta), keys(metaFields))
			}
			matchesType(t, known, tc.kind+".spec", asMap(t, "spec", properties["spec"]), tc.spec)
			matchesType(t, known, tc.kind+".status", asMap(t, "status", properties["status"]), tc.status)
			if !reflect.DeepEqual(object["required"], []any{"spec"}) {
				t.Errorf("required = %v, want [spec]: a request without a spec is refused", object["required"])
			}

			// One schema serves for the request and the answer, so what only the answer has is readOnly
			// and a client does not send it: the strict decoder would refuse it.
			requestTop, _ := jsonFieldNames(tc.request)
			for name, property := range properties {
				readOnly := resolveSchema(t, known, asMap(t, name, property))["readOnly"] == true
				if inRequest := requestTop[name]; inRequest == readOnly {
					t.Errorf("%s: the request type accepts it = %v, and the schema says readOnly = %v", name, inRequest, readOnly)
				}
			}
			requestMeta, _ := jsonFieldNames(reflect.TypeOf(createMeta{}))
			answerMeta, _ := jsonFieldNames(reflect.TypeOf(objectMeta{}))
			for name, property := range metaProperties {
				readOnly := asMap(t, name, property)["readOnly"] == true
				if wantReadOnly := answerMeta[name] && !requestMeta[name]; readOnly != wantReadOnly {
					t.Errorf("metadata.%s: readOnly = %v, but the request type accepts it = %v", name, readOnly, requestMeta[name])
				}
			}

			// What the schema requires of the spec is what the server answers with. A field it never
			// returns, such as the prompt, cannot be required of a response.
			raw, err := json.Marshal(tc.answer())
			if err != nil {
				t.Fatal(err)
			}
			var answered struct {
				Spec map[string]any `json:"spec"`
			}
			if err := json.Unmarshal(raw, &answered); err != nil {
				t.Fatal(err)
			}
			specSchema := resolveSchema(t, known, asMap(t, "spec", properties["spec"]))
			if list, ok := specSchema["required"].([]any); ok {
				for _, name := range list {
					if _, ok := answered.Spec[name.(string)]; !ok {
						t.Errorf("spec.%s is required by the schema and the server's answer has no such field: %s", name, raw)
					}
				}
			}
		})
	}
}

// ---- the limits the schemas state are the ones the validators enforce -----------------------------

func property(t *testing.T, doc map[string]any, kind, spec, name string) map[string]any {
	t.Helper()
	object := asMap(t, kind, schemas(t, doc)[schemaPrefix+kind])
	specSchema := resolveSchema(t, schemas(t, doc), asMap(t, "spec", asMap(t, "properties", object["properties"])["spec"]))
	return asMap(t, spec+"."+name, asMap(t, "spec.properties", specSchema["properties"])[name])
}

func enumOf(t *testing.T, schema map[string]any) []string {
	t.Helper()
	var out []string
	for _, value := range schema["enum"].([]any) {
		out = append(out, value.(string))
	}
	return out
}

func number(t *testing.T, schema map[string]any, key string) int {
	t.Helper()
	value, ok := schema[key].(float64)
	if !ok {
		t.Fatalf("%v has no %s", schema, key)
	}
	return int(value)
}

func TestOpenAPILimitsAreTheOnesTheValidatorsEnforce(t *testing.T) {
	f := newServerFixture(t, nil)
	_, doc := openAPIDocument(t, f)
	const namespace, invocationID = "team-a", "inv-1"
	name := runtimeapproval.CanonicalName(namespace, invocationID)

	t.Run("a decision", func(t *testing.T) {
		decision := property(t, doc, kindDecision, "spec", "decision")
		values := enumOf(t, decision)
		if len(values) == 0 {
			t.Fatal("the decision has no enum, so a client could not tell what to send")
		}
		for _, value := range values {
			rules := actionrules.ApprovalRequest{Namespace: namespace, Name: name, InvocationID: invocationID, Decision: value, ExpectedResourceVersion: 1, Channel: runtimeapproval.ChannelActionAPI}
			if _, refusal := rules.Validate(); refusal != nil {
				t.Errorf("the schema allows decision %q and the rules refuse it: %v", value, refusal.Message)
			}
		}
		rules := actionrules.ApprovalRequest{Namespace: namespace, Name: name, InvocationID: invocationID, Decision: "abstain", ExpectedResourceVersion: 1, Channel: runtimeapproval.ChannelActionAPI}
		if _, refusal := rules.Validate(); refusal == nil {
			t.Error("a value outside the enum is accepted, so the enum says less than the rules")
		}
		version := property(t, doc, kindDecision, "spec", "expectedResourceVersion")
		minimum := number(t, version, "minimum")
		rules.Decision = "approve"
		for _, tc := range []struct {
			version int64
			ok      bool
		}{{int64(minimum), true}, {int64(minimum) - 1, false}} {
			rules.ExpectedResourceVersion = tc.version
			if _, refusal := rules.Validate(); (refusal == nil) != tc.ok {
				t.Errorf("expectedResourceVersion %d: refused=%v, the schema's minimum is %d", tc.version, refusal != nil, minimum)
			}
		}
		maxID := number(t, property(t, doc, kindDecision, "spec", "invocationID"), "maxLength")
		for _, tc := range []struct {
			length int
			ok     bool
		}{{maxID, true}, {maxID + 1, false}} {
			id := strings.Repeat("i", tc.length)
			rules := actionrules.ApprovalRequest{Namespace: namespace, Name: runtimeapproval.CanonicalName(namespace, id), InvocationID: id, Decision: "approve", ExpectedResourceVersion: 1, Channel: runtimeapproval.ChannelActionAPI}
			if _, refusal := rules.Validate(); (refusal == nil) != tc.ok {
				t.Errorf("an invocationID of %d characters: refused=%v, the schema's maxLength is %d", tc.length, refusal != nil, maxID)
			}
		}
	})

	t.Run("a reconciliation", func(t *testing.T) {
		values := enumOf(t, property(t, doc, kindReconciliation, "spec", "disposition"))
		if len(values) == 0 {
			t.Fatal("no dispositions")
		}
		valid := func(disposition, evidence string) bool {
			rules := actionrules.ReconcileRequest{Namespace: namespace, Name: name, InvocationID: invocationID, Disposition: disposition, EvidenceRef: evidence, ExpectedResourceVersion: 1, Channel: runtimeapproval.ChannelActionAPI}
			return rules.Validate() == nil
		}
		for _, value := range values {
			if !valid(value, "ticket-1") {
				t.Errorf("the schema allows disposition %q and the rules refuse it", value)
			}
		}
		if valid("Succeeded", "ticket-1") {
			t.Error("a disposition outside the enum is accepted, so the enum says less than the rules")
		}
		evidence := property(t, doc, kindReconciliation, "spec", "evidenceRef")
		minimum, maximum := number(t, evidence, "minLength"), number(t, evidence, "maxLength")
		for _, tc := range []struct {
			length int
			ok     bool
		}{{minimum, true}, {minimum - 1, false}, {maximum, true}, {maximum + 1, false}} {
			if got := valid(values[0], strings.Repeat("e", tc.length)); got != tc.ok {
				t.Errorf("an evidenceRef of %d characters: valid=%v, the schema says min %d max %d", tc.length, got, minimum, maximum)
			}
		}
	})

	t.Run("a conversation id and a client token", func(t *testing.T) {
		for _, tc := range []struct {
			field string
			max   int
		}{{"conversationID", actionrules.MaxConversationID}, {"clientToken", actionrules.MaxClientToken}} {
			schema := property(t, doc, kindInvocation, "spec", tc.field)
			if got := number(t, schema, "maxLength"); got != tc.max {
				t.Errorf("%s maxLength = %d, the rules allow %d", tc.field, got, tc.max)
			}
			pattern := regexp.MustCompile(schema["pattern"].(string))
			for _, sample := range []string{"a", "A-z_0.9", "with space", "tilde~", "ünï", "a/b", "x\n", strings.Repeat("a", tc.max)} {
				if got, want := pattern.MatchString(sample), actionrules.ValidClientText(sample, tc.max); got != want {
					t.Errorf("%s %q: the schema's pattern says %v, the rules say %v", tc.field, sample, got, want)
				}
			}
		}
	})
}

// ---- who may read it --------------------------------------------------------------------------------

func answering(decision authorizer.Decision, err error) *recordingAuthorizer {
	return &recordingAuthorizer{decide: func(authorizer.Attributes) (authorizer.Decision, error) { return decision, err }}
}

func TestOpenAPIIsServedOnlyToAuthenticatedAuthorizedCallers(t *testing.T) {
	paths := []string{openAPIRoot, openAPIDocumentPath}

	t.Run("without the aggregator's certificate", func(t *testing.T) {
		f := newServerFixture(t, nil)
		for _, path := range paths {
			if response, _ := f.do(t, http.MethodGet, path, false, ""); response.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s: %d, want 401", path, response.StatusCode)
			}
		}
	})

	t.Run("the cluster is asked about the path, as a non-resource request", func(t *testing.T) {
		authz := allowing()
		f := newServerFixtureWith(t, nil, authz)
		for _, path := range paths {
			if response, body := f.do(t, http.MethodGet, path, true, ""); response.StatusCode != http.StatusOK {
				t.Fatalf("%s: %d %s", path, response.StatusCode, body)
			}
		}
		asked := authz.questions()
		if len(asked) != len(paths) {
			t.Fatalf("the cluster was asked %d times for %d requests", len(asked), len(paths))
		}
		for i, question := range asked {
			if question.IsResourceRequest() || question.GetVerb() != "get" || question.GetPath() != paths[i] || question.GetUser().GetName() != "alice@example.com" {
				t.Errorf("asked %v %q (resource request %v) for %s", question.GetVerb(), question.GetPath(), question.IsResourceRequest(), paths[i])
			}
		}
	})

	t.Run("a refusal and a cluster that cannot answer", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			decision authorizer.Decision
			err      error
			want     int
		}{
			{"denied", authorizer.DecisionDeny, nil, http.StatusForbidden},
			{"no opinion", authorizer.DecisionNoOpinion, nil, http.StatusForbidden},
			{"cannot answer", authorizer.DecisionNoOpinion, context.DeadlineExceeded, http.StatusServiceUnavailable},
		} {
			f := newServerFixtureWith(t, nil, answering(tc.decision, tc.err))
			for _, path := range paths {
				response, raw := f.do(t, http.MethodGet, path, true, "")
				if response.StatusCode != tc.want {
					t.Errorf("%s, %s: %d, want %d", tc.name, path, response.StatusCode, tc.want)
				}
				if strings.Contains(string(raw), `"openapi"`) || strings.Contains(string(raw), `"paths"`) {
					t.Errorf("%s, %s: the body carries the document", tc.name, path)
				}
			}
		}
	})

	t.Run("only GET", func(t *testing.T) {
		f := newServerFixture(t, nil)
		for _, path := range paths {
			for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
				response, _ := f.do(t, method, path, true, "{}")
				if response.StatusCode != http.StatusMethodNotAllowed || response.Header.Get("Allow") != http.MethodGet {
					t.Errorf("%s %s: %d Allow=%q, want 405 and GET", method, path, response.StatusCode, response.Header.Get("Allow"))
				}
			}
		}
	})

	// Nothing else under /openapi is part of this API, and the cluster is not asked about it: the library
	// keeps every distinct review it makes, so an arbitrary path would be a way to fill its memory.
	t.Run("nothing else", func(t *testing.T) {
		authz := allowing()
		f := newServerFixtureWith(t, nil, authz)
		for _, path := range []string{
			openAPIRoot + "/", openAPIRoot + "/apis", openAPIRoot + "/apis/other.dev/v1", openAPIRoot + "/apis/" + accesscatalog.ActionAPIGroup,
			openAPIRoot + "/apis/" + accesscatalog.ActionAPIGroup + "/v1beta1", openAPIDocumentPath + "/extra", openAPIDocumentPath + "/", "/openapi/v2", "/openapi",
		} {
			if response, _ := f.do(t, http.MethodGet, path, true, ""); response.StatusCode != http.StatusNotFound {
				t.Errorf("%s: %d, want 404", path, response.StatusCode)
			}
		}
		if asked := len(authz.questions()); asked != 0 {
			t.Errorf("the cluster was asked %d times about paths that are not part of the API", asked)
		}
	})
}
