// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"net/http"

	"k8s.io/kube-openapi/pkg/handler3"
	"k8s.io/kube-openapi/pkg/spec3"
	"k8s.io/kube-openapi/pkg/validation/spec"

	"github.com/kognition-ai/kognition/internal/accesscatalog"
	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

// The aggregator asks an APIService for its OpenAPI v3 root, and a client then reads each document the
// root lists. Both are served by the library's OpenAPI service, so the hash, the redirect for a stale
// hash, the caching headers and the protobuf form are the ones every API server has. Only these two
// paths are part of the API: anything else under /openapi is a 404 that does not ask the cluster.
const (
	openAPIV3Root         = "/openapi/v3"
	openAPIV3GroupVersion = "apis/" + accesscatalog.ActionAPIGroup + "/" + Version
	openAPIV3Document     = openAPIV3Root + "/" + openAPIV3GroupVersion
	// schemaNamePrefix is the reversed group, as the platform names the schemas of its own groups.
	schemaNamePrefix = "dev.kognition.actions.v1alpha1."
)

func schemaName(name string) string { return schemaNamePrefix + name }

func schemaRef(name string) *spec.Schema {
	return spec.RefSchema("#/components/schemas/" + schemaName(name))
}

// newOpenAPIService publishes the one document this server has. It is a pure function of the catalog
// and of constants, so every replica publishes the same hash.
func newOpenAPIService() *handler3.OpenAPIService {
	service := handler3.NewOpenAPIService()
	service.UpdateGroupVersion(openAPIV3GroupVersion, buildOpenAPI(accesscatalog.Default()))
	return service
}

// openAPIHandler returns the library's handler for an OpenAPI path this server serves, and nil for
// every other path.
func (h *handler) openAPIHandler(path string) http.HandlerFunc {
	switch path {
	case openAPIV3Root:
		return h.openAPI.HandleDiscovery
	case openAPIV3Document:
		return h.openAPI.HandleGroupVersion
	}
	return nil
}

// kindSchemas says, for each action in the catalog, what its spec and its status look like. An action
// the catalog gains without an entry here stops the server at start, and the tests with it: a document
// that left a resource out would hide it from kubectl explain.
type kindSchemas struct {
	description  string
	spec, status *spec.Schema
	// repeatIsOK is set where a repeated create answers 200 with the first result, as an invocation does.
	repeatIsOK bool
	// retryAdvice says how to retry a create that failed with a 500 or a 503: the server can fail after
	// it wrote, so the outcome is unknown, and what is safe to repeat depends on the command.
	retryAdvice string
}

func commandSchemas() map[string]kindSchemas {
	return map[string]kindSchemas{
		"AgentInvocation": {
			description: "One turn with an Agent, made as the person who sends it. Create one to ask the Agent something, and read it to get the answer. Only its owner can read it.",
			spec:        invocationSpecSchema(), status: invocationStatusSchema().AsReadOnly(), repeatIsOK: true,
			retryAdvice: "Repeat the request with the same clientToken: it answers the invocation if it was made and starts it if not. Without a clientToken a repeat can start a second invocation, so send one.",
		},
		"RuntimeApprovalDecision": {
			description: "A decision, made as the person who sends it, on a runtime approval an Agent is waiting for. It is a command: it is answered and not stored, and the approval is what is read back.",
			spec:        decisionSpecSchema(), status: commandStatusSchema().AsReadOnly(),
			retryAdvice: "Read the RuntimeApproval to see where it stands, or repeat the same decision as the same person, which answers what was recorded; if the approval has changed meanwhile the answer is 409.",
		},
		"RuntimeApprovalReconciliation": {
			description: "An operator's conclusion about a runtime approval whose execution is Uncertain. It is a command: it is answered and not stored, and the approval is what is read back.",
			spec:        reconciliationSpecSchema(), status: commandStatusSchema().AsReadOnly(),
			retryAdvice: "Read the RuntimeApproval before repeating: once a reconciliation is recorded a repeat is a 409, because only an Uncertain execution can be reconciled.",
		},
	}
}

func text(description string) *spec.Schema { return spec.StringProperty().WithDescription(description) }

func clientText(description string, max int) *spec.Schema {
	return text(description).WithMaxLength(int64(max)).WithPattern(`^[A-Za-z0-9._-]*$`)
}

func object(description string, required []string, properties map[string]*spec.Schema) *spec.Schema {
	schema := &spec.Schema{}
	schema.Typed("object", "").WithDescription(description)
	for name, property := range properties {
		schema.SetProperty(name, *property)
	}
	if len(required) > 0 {
		schema.WithRequired(required...)
	}
	return schema
}

func invocationSpecSchema() *spec.Schema {
	return object("What to ask the Agent.", []string{"agentRef"}, map[string]*spec.Schema{
		"agentRef": object("The Agent to talk to, in the namespace of the request. The caller must hold `invoke` on it.", []string{"name"}, map[string]*spec.Schema{
			"name": text("The Agent's name."),
		}),
		// Required on a create, and never answered back, so a schema that said required would be wrong
		// for every response: the document has no way to say "required in a request only".
		"message": text("The prompt. Required when you create an invocation, and never returned: only the Agent sees it. It must be text. The server refuses one larger than its limit (128 KiB unless the operator changed it)."),
		"conversationID": clientText("Names a conversation of the caller's own, so a later request continues it. Another person who sends the same value gets a conversation of their own. Without it the Agent keeps no history.",
			actionrules.MaxConversationID),
		"clientToken": clientText("Makes the request repeatable: the same token with the same request answers the invocation made the first time, and with a different request answers 409. Two people with one token do not collide.",
			actionrules.MaxClientToken),
	})
}

func invocationStatusSchema() *spec.Schema {
	return object("Where the invocation stands. Set by the server, and only its owner reads it.", nil, map[string]*spec.Schema{
		"phase": text("The Agent instance's phase."),
		"conditions": spec.ArrayProperty(object("One condition of the invocation.", []string{"type", "status"}, map[string]*spec.Schema{
			"type":   text("The condition's type."),
			"status": text("True, False or Unknown."),
			"reason": text("A short reason in CamelCase."),
		})),
		"output": text("The Agent's answer, once it is ready."),
		"tokenUsage": object("What the answer cost in tokens.", nil, map[string]*spec.Schema{
			"promptTokens":     spec.Int64Property(),
			"completionTokens": spec.Int64Property(),
			"totalTokens":      spec.Int64Property(),
		}),
		"toolCalls": spec.Int32Property().WithDescription("How many tool calls the answer made."),
		"toolCallsDetail": spec.ArrayProperty(object("One tool call.", []string{"name"}, map[string]*spec.Schema{
			"name":       text("The tool's name."),
			"args":       text("The arguments the tool was called with."),
			"result":     text("What the tool returned."),
			"durationMs": spec.Int64Property().WithDescription("How long the call took, in milliseconds."),
			"error":      text("Why the call failed, when it did."),
		})),
		"validation": object("The answer checked against its output contract.", []string{"status", "reason"}, map[string]*spec.Schema{
			"status":        text("Passed or Failed.").WithEnum("Passed", "Failed"),
			"reason":        text("Why, in CamelCase."),
			"missingFields": spec.ArrayProperty(spec.StringProperty()).WithDescription("Required keys the answer did not have."),
			"formatRequest": text("How the model was asked for the format.").WithEnum("JSONMode", "Instruction"),
		}),
	})
}

func approvalTargetProperties() map[string]*spec.Schema {
	return map[string]*spec.Schema{
		"approvalName": text("The RuntimeApproval's name, as `kubectl get runtimeapprovals` lists it (ra-<hash>)."),
		"invocationID": text("The invocation the approval was raised for, as the approval records it.").WithMaxLength(128),
		"expectedResourceVersion": spec.Int64Property().WithMinimum(1, false).
			WithDescription("The resourceVersion of the approval the caller saw. A decision on an approval that has moved on is refused with 409."),
	}
}

func decisionSpecSchema() *spec.Schema {
	properties := approvalTargetProperties()
	properties["decision"] = text("approve or reject.").WithEnum("approve", "reject")
	return object("A decision on a runtime approval. The server relays it with the caller's identity, and the approval's own rules (who may approve, independence) decide it.",
		[]string{"approvalName", "invocationID", "decision", "expectedResourceVersion"}, properties)
}

func reconciliationSpecSchema() *spec.Schema {
	properties := approvalTargetProperties()
	properties["disposition"] = text("What the operator concluded about an execution whose outcome is unknown.").
		WithEnum(runtimeapproval.ExecutionDispositionReconciledCompleted, runtimeapproval.ExecutionDispositionReconciledNotExecuted)
	properties["evidenceRef"] = text("Where the evidence for the conclusion is kept, such as a ticket or a log reference.").
		WithMinLength(1).WithMaxLength(actionrules.MaxReconciliationEvidenceRef)
	return object("An operator's reconciliation of an approval whose execution is Uncertain.",
		[]string{"approvalName", "invocationID", "disposition", "evidenceRef", "expectedResourceVersion"}, properties)
}

func commandStatusSchema() *spec.Schema {
	return object("Where the approval stands after the command.", nil, map[string]*spec.Schema{
		"decisionState":        text("The approval's decision state."),
		"executionState":       text("The approval's execution state."),
		"executionDisposition": text("How the execution ended, when it has."),
	})
}

func objectMetaSchema() *spec.Schema {
	return object("The part of an object's metadata this API uses. On a create only namespace may be set, and it must match the URL: the server names what it creates, and labels, annotations and owners are the platform's.", nil, map[string]*spec.Schema{
		"name":              text("Set by the server; must be empty on a create."),
		"generateName":      text("Must be empty on a create."),
		"namespace":         text("Must match the namespace in the URL when it is set."),
		"creationTimestamp": spec.DateTimeProperty().AsReadOnly(),
	})
}

func statusSchema() *spec.Schema {
	return object("What the API answers with when it refuses or cannot do a request.", nil, map[string]*spec.Schema{
		"kind":       text("Status."),
		"apiVersion": text("v1."),
		"metadata":   object("Always empty.", nil, nil),
		"status":     text("Failure."),
		"message":    text("Why."),
		"reason":     text("A machine-readable reason, such as Forbidden or NotFound."),
		"code":       spec.Int32Property(),
		"details": object("Present on a 429.", nil, map[string]*spec.Schema{
			"retryAfterSeconds": spec.Int32Property().WithDescription("How long to wait, as in the Retry-After header."),
		}),
	})
}

// withKind marks a schema with its kind the way the platform's API servers do: a list, because a
// schema can serve several kinds. kubectl explain reads the kind from an operation, where it is one
// object, and then looks for the schema whose list holds it.
func withKind(schema *spec.Schema, kind string) *spec.Schema {
	schema.AddExtension("x-kubernetes-group-version-kind", []any{map[string]any{"group": accesscatalog.ActionAPIGroup, "version": Version, "kind": kind}})
	return schema
}

func kindSchema(action accesscatalog.Action, description string) *spec.Schema {
	schema := object(description, []string{"spec"}, map[string]*spec.Schema{
		"apiVersion": text("actions.kognition.dev/v1alpha1."),
		"kind":       text(action.Name + "."),
		"metadata":   schemaRef("ObjectMeta"),
		"spec":       schemaRef(action.Name + "Spec"),
		"status":     schemaRef(action.Name + "Status"),
	})
	return withKind(schema, action.Name)
}

func jsonContent(schema *spec.Schema) map[string]*spec3.MediaType {
	return map[string]*spec3.MediaType{"application/json": {MediaTypeProps: spec3.MediaTypeProps{Schema: schema}}}
}

func response(description string, schema *spec.Schema) *spec3.Response {
	return &spec3.Response{ResponseProps: spec3.ResponseProps{Description: description, Content: jsonContent(schema)}}
}

func namespaceParameter() *spec3.Parameter {
	return &spec3.Parameter{ParameterProps: spec3.ParameterProps{Name: "namespace", In: "path", Required: true, Description: "The namespace.", Schema: spec.StringProperty()}}
}

func nameParameter(kind string) *spec3.Parameter {
	return &spec3.Parameter{ParameterProps: spec3.ParameterProps{Name: "name", In: "path", Required: true, Description: "The name of the " + kind + ".", Schema: spec.StringProperty()}}
}

// refusals are the answers every operation can give, and the ones this one adds.
func refusals(codes ...int) map[int]*spec3.Response {
	descriptions := map[int]string{
		400: "The request is not valid: a field is missing or out of bounds, the body names an object, or dryRun was sent.",
		401: "The request did not come through the cluster's API server, or has no identity the platform could record.",
		403: "The caller may not do this. The cluster's authorization, not the server, decided it.",
		404: "There is no such object (the namespace, or the approval a command names), or it is not the caller's.",
		409: "The request conflicts with what was recorded: the same clientToken with a different request, or a decision on an approval that has moved on or was decided.",
		429: "Too many requests; Retry-After says when to come back.",
		503: "The server, or something it depends on, cannot answer now. A read changes nothing, so it is always safe to try again. Nothing falls back to another path.",
	}
	out := map[int]*spec3.Response{}
	for _, code := range codes {
		out[code] = response(descriptions[code], schemaRef("Status"))
	}
	return out
}

func buildOpenAPI(catalog accesscatalog.Catalog) *spec3.OpenAPI {
	known := commandSchemas()
	schemas := map[string]*spec.Schema{
		schemaName("ObjectMeta"): objectMetaSchema(),
		schemaName("Status"):     statusSchema(),
	}
	paths := map[string]*spec3.Path{}
	tag := "actions_kognition_dev_v1alpha1"

	for _, action := range catalog.Actions {
		kinds, ok := known[action.Name]
		if !ok {
			panic("the action API has no OpenAPI schema for " + action.Name + "; add it to commandSchemas")
		}
		schemas[schemaName(action.Name)] = kindSchema(action, kinds.description)
		schemas[schemaName(action.Name+"Spec")] = kinds.spec
		schemas[schemaName(action.Name+"Status")] = kinds.status

		collection := groupVersionPath + "/namespaces/{namespace}/" + action.Resource
		for _, verb := range action.Verbs {
			switch verb {
			case "create":
				responses := refusals(400, 401, 403, 404, 409, 429)
				// The server can fail after it wrote: it may be unable to read the webhook's answer to a
				// decision that was recorded, or a create may time out after it persisted. So neither
				// failure says the request did nothing.
				responses[500] = response("The server could not do this, and the caller cannot fix it: a defect, or a platform that refuses what the server asks. The outcome is unknown: the request may have been carried out before the failure. "+kinds.retryAdvice, schemaRef("Status"))
				responses[503] = response("The server, or something it depends on, could not answer. The outcome is unknown: the request may have been carried out before the failure. "+kinds.retryAdvice+" Nothing falls back to another path.", schemaRef("Status"))
				responses[201] = response("Created: "+action.Name+" was accepted.", schemaRef(action.Name))
				if kinds.repeatIsOK {
					responses[200] = response("The same request was made before with this clientToken: the invocation made then.", schemaRef(action.Name))
				}
				operation := &spec3.Operation{OperationProps: spec3.OperationProps{
					Tags: []string{tag}, OperationId: "createNamespaced" + action.Name, Description: "Create a " + action.Name + ".",
					Parameters:  []*spec3.Parameter{namespaceParameter()},
					RequestBody: &spec3.RequestBody{RequestBodyProps: spec3.RequestBodyProps{Required: true, Content: jsonContent(schemaRef(action.Name))}},
					Responses:   &spec3.Responses{ResponsesProps: spec3.ResponsesProps{StatusCodeResponses: responses}},
				}}
				operation.AddExtension("x-kubernetes-action", "post")
				operation.AddExtension("x-kubernetes-group-version-kind", map[string]any{"group": accesscatalog.ActionAPIGroup, "version": Version, "kind": action.Name})
				paths[collection] = &spec3.Path{PathProps: spec3.PathProps{Post: operation}}
			case "get":
				responses := refusals(401, 403, 404, 503)
				responses[200] = response("The "+action.Name+", for the person who made it.", schemaRef(action.Name))
				operation := &spec3.Operation{OperationProps: spec3.OperationProps{
					Tags: []string{tag}, OperationId: "readNamespaced" + action.Name, Description: "Read a " + action.Name + ". Only the caller who made it can.",
					Parameters: []*spec3.Parameter{namespaceParameter(), nameParameter(action.Name)},
					Responses:  &spec3.Responses{ResponsesProps: spec3.ResponsesProps{StatusCodeResponses: responses}},
				}}
				operation.AddExtension("x-kubernetes-action", "get")
				operation.AddExtension("x-kubernetes-group-version-kind", map[string]any{"group": accesscatalog.ActionAPIGroup, "version": Version, "kind": action.Name})
				paths[collection+"/{name}"] = &spec3.Path{PathProps: spec3.PathProps{Get: operation}}
			}
		}
	}

	return &spec3.OpenAPI{
		Version: "3.0.0",
		Info: &spec.Info{InfoProps: spec.InfoProps{
			Title:       "Kognition action API",
			Version:     Version,
			Description: "Commands that act as the person who sends them: start an invocation of an Agent, decide a runtime approval, reconcile one. They are served by an aggregated API server, so the cluster authenticates and authorizes the caller first.",
		}},
		Paths:      &spec3.Paths{Paths: paths},
		Components: &spec3.Components{Schemas: schemas},
	}
}
