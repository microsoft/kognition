// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"encoding/json"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

// auditChannelActionAPI is the channel an entry names when the aggregated action server made the
// request on a person's behalf. It is the same value a decision's evidence uses.
const auditChannelActionAPI = runtimeapproval.ChannelActionAPI

// onBehalfOf is the person an action-server request was made for, as the server recorded it.
type onBehalfOf struct {
	username string
	uid      string
}

// actionServerPerson returns the person a request was made for when, and only when, the aggregated
// action server's own account created an AgentInstance and recorded a clean owner (ADR-0035
// decision 8). The server only ever creates AgentInstances, and only the AgentInstance rules guard
// the annotation from every other account, so it is believed for that one kind and operation:
// anywhere else it is writable by whoever can write the object.
//
// The annotation is believed only from that account. Admission refuses it from every other account,
// but the audit webhook runs beside the admission chain, not after it, so it must not depend on that:
// a request that carries the annotation from someone else is recorded as theirs. An owner that is not
// a clean person's name is not used either (a trailing space, a non-printable character, a
// `system:` name, an over-long value), so an entry never carries a name that was not authenticated;
// the request is still audited, under the account that made it.
func actionServerPerson(req admission.Request, actionServer string) (onBehalfOf, bool) {
	if actionServer == "" || req.UserInfo.Username != actionServer ||
		req.Operation != admissionv1.Create || req.Kind.Group != "kognition.dev" || req.Kind.Kind != "AgentInstance" {
		return onBehalfOf{}, false
	}
	var object struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if len(req.Object.Raw) == 0 || json.Unmarshal(req.Object.Raw, &object) != nil {
		return onBehalfOf{}, false
	}
	owner := object.Metadata.Annotations[actionrules.OwnerAnnotation]
	uid := object.Metadata.Annotations[actionrules.OwnerUIDAnnotation]
	if owner == "" || owner != strings.TrimSpace(owner) || len(owner) > maxAttestedUsername || strings.HasPrefix(owner, "system:") || !actionrules.PrintableText(owner) ||
		len(uid) > maxAttestedUID || !actionrules.PrintableText(uid) {
		return onBehalfOf{}, false
	}
	return onBehalfOf{username: owner, uid: uid}, true
}
