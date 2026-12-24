// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/actionrules"
)

const (
	// inFlightPage is how many instances one list call asks for.
	inFlightPage = 200

	// inFlightRetryAfter is what an over-limit caller is told to wait: an invocation takes seconds to
	// minutes, so a retry sooner would be refused again.
	inFlightRetryAfter = 15 * time.Second
	quotaRetryAfter    = 30 * time.Second

	phaseReady  = "Ready"
	phaseFailed = "Failed"
)

type invocationRequest struct {
	metav1.TypeMeta `json:",inline"`
	Metadata        createMeta     `json:"metadata"`
	Spec            invocationSpec `json:"spec"`
}

type invocationSpec struct {
	AgentRef       agentRef `json:"agentRef"`
	Message        string   `json:"message,omitempty"`
	ConversationID string   `json:"conversationID,omitempty"`
	ClientToken    string   `json:"clientToken,omitempty"`
}

type agentRef struct {
	Name string `json:"name"`
}

// invocation is what the API returns: an allow-list of what the caller needs, never the object it is
// backed by. A field added to AgentInstance later is not exposed by default.
type invocation struct {
	metav1.TypeMeta `json:",inline"`
	Metadata        objectMeta       `json:"metadata"`
	Spec            invocationSpec   `json:"spec"`
	Status          invocationStatus `json:"status"`
}

type invocationStatus struct {
	Phase           string                `json:"phase,omitempty"`
	Conditions      []invocationCondition `json:"conditions,omitempty"`
	Output          string                `json:"output,omitempty"`
	TokenUsage      *tokenUsage           `json:"tokenUsage,omitempty"`
	ToolCalls       int32                 `json:"toolCalls,omitempty"`
	ToolCallsDetail []toolCallDetail      `json:"toolCallsDetail,omitempty"`
	Validation      *outputValidation     `json:"validation,omitempty"`
}

type outputValidation struct {
	Status        string   `json:"status"`
	Reason        string   `json:"reason"`
	MissingFields []string `json:"missingFields,omitempty"`
	FormatRequest string   `json:"formatRequest,omitempty"`
}

// invocationCondition has no message: controllers fill it with internal names and endpoints.
type invocationCondition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type tokenUsage struct {
	PromptTokens     int64 `json:"promptTokens,omitempty"`
	CompletionTokens int64 `json:"completionTokens,omitempty"`
	TotalTokens      int64 `json:"totalTokens,omitempty"`
}

type toolCallDetail struct {
	Name       string `json:"name"`
	Args       string `json:"args,omitempty"`
	Result     string `json:"result,omitempty"`
	DurationMS int64  `json:"durationMs,omitempty"`
	Error      string `json:"error,omitempty"`
}

func project(instance *k8s.AgentInstance) invocation {
	annotations := instance.Annotations
	out := invocation{
		TypeMeta: metav1.TypeMeta{Kind: kindInvocation, APIVersion: groupVersion},
		Metadata: objectMeta{Name: instance.Name, Namespace: instance.Namespace, CreationTimestamp: metaTime(instance.CreationTimestamp)},
		Spec: invocationSpec{
			AgentRef: agentRef{Name: instance.Spec.AgentRef.Name},
			// The caller's own, as they sent them, and never the derived conversation id.
			ConversationID: annotations[actionrules.ConversationIDAnnotation],
			ClientToken:    annotations[actionrules.ClientTokenAnnotation],
		},
		Status: invocationStatus{
			Phase: instance.Status.Phase, Output: instance.Status.Output, ToolCalls: instance.Status.ToolCalls,
		},
	}
	for _, condition := range instance.Status.Conditions {
		out.Status.Conditions = append(out.Status.Conditions, invocationCondition{Type: condition.Type, Status: string(condition.Status), Reason: condition.Reason})
	}
	if usage := instance.Status.TokenUsage; usage != nil {
		out.Status.TokenUsage = &tokenUsage{PromptTokens: usage.PromptTokens, CompletionTokens: usage.CompletionTokens, TotalTokens: usage.TotalTokens}
	}
	if v := instance.Status.Validation; v != nil {
		out.Status.Validation = &outputValidation{Status: v.Status, Reason: v.Reason, MissingFields: v.MissingFields, FormatRequest: v.FormatRequest}
	}
	for _, detail := range instance.Status.ToolCallsDetail {
		out.Status.ToolCallsDetail = append(out.Status.ToolCallsDetail, toolCallDetail{
			Name: detail.Name, Args: detail.Args, Result: detail.Result, DurationMS: detail.DurationMS, Error: detail.Error,
		})
	}
	return out
}

func invalid(message string) *actionrules.Error {
	return &actionrules.Error{Kind: actionrules.KindInvalid, Message: message}
}

// validRequest checks everything the request says before anything is asked of the cluster.
func (h *resources) validRequest(c *actionCall, request invocationRequest) *actionrules.Error {
	if refusal := c.checkEnvelope(request.TypeMeta, kindInvocation, request.Metadata); refusal != nil {
		return refusal
	}
	spec := request.Spec
	if spec.AgentRef.Name == "" || len(validation.IsDNS1123Subdomain(spec.AgentRef.Name)) > 0 {
		return invalid("spec.agentRef.name must name the Agent to talk to")
	}
	if strings.TrimSpace(spec.Message) == "" || !utf8.ValidString(spec.Message) || strings.ContainsRune(spec.Message, 0) {
		return invalid("spec.message is required and must be text")
	}
	if len(spec.Message) > h.limits.MaxMessageBytes {
		return invalid("spec.message is too large")
	}
	if spec.ConversationID != "" && !actionrules.ValidClientText(spec.ConversationID, actionrules.MaxConversationID) {
		return invalid("spec.conversationID may have at most 128 characters from A-Z, a-z, 0-9, '.', '_' and '-'")
	}
	if spec.ClientToken != "" && !actionrules.ValidClientText(spec.ClientToken, actionrules.MaxClientToken) {
		return invalid("spec.clientToken may have at most 64 characters from A-Z, a-z, 0-9, '.', '_' and '-'")
	}
	return nil
}

// validOwner reports whether the platform could record this caller as an owner: admission refuses an
// instance whose owner is anything else, and an owner nobody could be named by would own nothing.
func validOwner(caller actionrules.Caller) bool {
	return caller.Username != "" && caller.Username == strings.TrimSpace(caller.Username) &&
		caller.Username != "system:anonymous" && caller.Username != "system:unauthenticated" &&
		len(caller.Username) <= 512 && len(caller.UID) <= 256 &&
		actionrules.PrintableText(caller.Username) && actionrules.PrintableText(caller.UID)
}

func (h *resources) createInvocation(c *actionCall) *actionrules.Error {
	var request invocationRequest
	if refusal := c.readObject(&request); refusal != nil {
		return refusal
	}
	if refusal := h.validRequest(c, request); refusal != nil {
		return refusal
	}
	if !validOwner(c.caller) {
		return &actionrules.Error{Kind: actionrules.KindUnauthenticated, Message: "starting a conversation with an Agent requires an authenticated user"}
	}
	spec := request.Spec
	// The same rule the CRD path enforces in admission, asked on every call: a revoked right stops
	// working at once.
	if refusal := actionrules.CheckInvoke(c.r.Context(), h.reviewer, c.caller, c.namespace, spec.AgentRef.Name); refusal != nil {
		return refusal
	}
	owner := actionrules.Owner{Username: c.caller.Username, UID: c.caller.UID}
	effective := actionrules.ConversationID(c.namespace, spec.AgentRef.Name, owner, spec.ConversationID)

	name := ""
	if spec.ClientToken != "" {
		name = actionrules.InvocationName(owner, spec.ClientToken)
		existing, err := h.instances.Get(c.r.Context(), c.namespace, name)
		switch {
		case err == nil:
			return h.repeat(c, existing, spec, effective)
		case !apierrors.IsNotFound(err):
			return &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "the invocation could not be checked", Cause: err}
		}
	} else {
		var err error
		if name, err = randomName(); err != nil {
			return &actionrules.Error{Kind: actionrules.KindInternal, Message: "the invocation could not be named", Cause: err}
		}
	}

	if refusal := h.checkInFlight(c); refusal != nil {
		return refusal
	}
	instance := h.newInstance(c, name, owner, spec, effective)
	if err := h.instances.Create(c.r.Context(), instance); err != nil {
		switch {
		case apierrors.IsAlreadyExists(err) && spec.ClientToken != "":
			// Another replica created it between the read and the create: it is the same request, or a
			// conflict, and the comparison says which.
			existing, getErr := h.instances.Get(c.r.Context(), c.namespace, name)
			if getErr != nil {
				return &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "the invocation could not be checked", Cause: getErr}
			}
			return h.repeat(c, existing, spec, effective)
		case apierrors.IsNotFound(err):
			return &actionrules.Error{Kind: actionrules.KindNotFound, Message: "the requested resource was not found", Cause: err}
		case apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota"):
			return &actionrules.Error{Kind: actionrules.KindRateLimited, Message: "the namespace's quota does not allow another invocation; try again later", RetryAfter: quotaRetryAfter, Cause: err}
		case apierrors.IsInvalid(err), apierrors.IsBadRequest(err), apierrors.IsForbidden(err), apierrors.IsAlreadyExists(err):
			// The server asked for something admission or the schema refused: a defect here or a
			// misconfigured platform, and not something the caller can fix.
			return &actionrules.Error{Kind: actionrules.KindInternal, Message: "the invocation could not be started", Cause: err}
		}
		return &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "the invocation could not be started", Cause: err}
	}
	return c.respond(201, project(instance))
}

// newInstance builds the instance the server creates for the person. What admission lets the server's
// account set is exactly this: the owner and the caller's own ids under the reserved prefix, an input
// and a derived conversation id, and nothing else.
func (h *resources) newInstance(c *actionCall, name string, owner actionrules.Owner, spec invocationSpec, effective string) *k8s.AgentInstance {
	annotations := map[string]string{actionrules.OwnerAnnotation: owner.Username}
	if owner.UID != "" {
		annotations[actionrules.OwnerUIDAnnotation] = owner.UID
	}
	if spec.ConversationID != "" {
		annotations[actionrules.ConversationIDAnnotation] = spec.ConversationID
	}
	if spec.ClientToken != "" {
		annotations[actionrules.ClientTokenAnnotation] = spec.ClientToken
	}
	sessionContext := map[string]string{"input": spec.Message}
	if effective != "" {
		sessionContext["conversation_id"] = effective
	}
	return &k8s.AgentInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: c.namespace, Annotations: annotations,
			Labels: map[string]string{actionrules.OwnerLabel: actionrules.OwnerHash(owner.Username)},
		},
		Spec: k8s.AgentInstanceSpec{AgentRef: k8s.LocalObjectReference{Name: spec.AgentRef.Name}, SessionContext: sessionContext},
	}
}

// repeat answers a create whose derived name already exists. It is the same owner repeating the same
// request, and is answered with the object, only if the object is the one this owner created for this
// token with an equal spec. An object under that name for any other reason, such as one a CRD-path
// creator pre-created, or a repeat that asks for something else, is a conflict and is never returned as
// the caller's own.
func (h *resources) repeat(c *actionCall, existing *k8s.AgentInstance, spec invocationSpec, effective string) *actionrules.Error {
	conflict := &actionrules.Error{Kind: actionrules.KindConflict, Message: "an invocation with this clientToken already exists with a different request"}
	annotations := existing.Annotations
	if !actionrules.OwnsInvocation(annotations, c.caller) || annotations[actionrules.ClientTokenAnnotation] != spec.ClientToken ||
		annotations[actionrules.ConversationIDAnnotation] != spec.ConversationID ||
		existing.Spec.AgentRef.Name != spec.AgentRef.Name ||
		existing.Spec.SessionContext["input"] != spec.Message || existing.Spec.SessionContext["conversation_id"] != effective {
		return conflict
	}
	return c.respond(200, project(existing))
}

// checkInFlight refuses a create when the person already has as many invocations running in the
// namespace as the limit allows. Each one runs a model and costs money. The count comes from the
// cluster, because the server holds nothing and runs more than one replica: it selects by the owner
// label and then compares the owner annotation, which only the server can set, so another account
// that copies the label cannot raise a person's count. An instance that is queued counts, because
// sequential creates must not exceed the limit before the earlier ones start; only Ready and Failed do
// not. The check races between replicas by a small margin, so it is a cost bound and not a quota.
func (h *resources) checkInFlight(c *actionCall) *actionrules.Error {
	hash := actionrules.OwnerHash(c.caller.Username)
	running, token := 0, ""
	// The count goes on to the end of the list: running out of pages is not being over the limit, so a
	// long history of finished invocations (or objects that copy the label) cannot lock a person out.
	// What bounds the scan is the request's deadline, and a scan that does not finish in time is a
	// dependency that is not answering (503), never a limit.
	for {
		if err := c.r.Context().Err(); err != nil {
			return &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "the number of running invocations could not be checked", Cause: err}
		}
		items, next, err := h.instances.ListOwned(c.r.Context(), c.namespace, hash, token, inFlightPage)
		if err != nil {
			return &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "the number of running invocations could not be checked", Cause: err}
		}
		for i := range items {
			item := &items[i]
			if !actionrules.OwnsInvocation(item.Annotations, c.caller) || item.DeletionTimestamp != nil {
				continue
			}
			if phase := item.Status.Phase; phase != phaseReady && phase != phaseFailed {
				running++
			}
		}
		if running >= h.limits.MaxInFlight {
			return &actionrules.Error{Kind: actionrules.KindRateLimited, Message: "too many invocations are running; try again when one has finished", RetryAfter: inFlightRetryAfter}
		}
		if next == "" {
			return nil
		}
		token = next
	}
}

// getInvocation reads the caller's own invocation. A caller who is allowed to read invocations but did
// not create the named one gets the same 404 as for a name that does not exist, so a name does not
// reveal that someone else's exists.
func (h *resources) getInvocation(c *actionCall) *actionrules.Error {
	notFound := &actionrules.Error{Kind: actionrules.KindNotFound, Message: "agentinvocations \"" + c.name + "\" not found"}
	instance, err := h.instances.Get(c.r.Context(), c.namespace, c.name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return notFound
		}
		return &actionrules.Error{Kind: actionrules.KindUnavailable, Message: "the invocation could not be read", Cause: err}
	}
	if !actionrules.OwnsInvocation(instance.Annotations, c.caller) {
		return notFound
	}
	return c.respond(200, project(instance))
}

func randomName() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "inv-" + hex.EncodeToString(raw[:]), nil
}
