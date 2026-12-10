// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package traceability

import (
	"encoding/json"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/predicates/rules"
)

// The resource webhook's audit rule matches resources, not their subresources, so a write to
// `runtimeapprovals/status` never reaches /audit. That is the design, not a gap, and this test is
// where it is checked against the API server's own matcher instead of read off the manifest:
//
//   - A person's decision or reconciliation is a status write made by the webhook itself, after the
//     webhook has authenticated and authorized the person. The decision endpoints write the platform
//     audit entry for it before the write (ADR-0035 decision 8), so the subresource is audited where
//     the person is known. The admission audit would only see the webhook's own account.
//   - Widening the rule to subresources would also audit every status write the controllers and
//     gateways make, a high-volume stream of the platform talking to itself, in a ConfigMap-backed
//     log. If this test starts failing, decide that on purpose and keep the endpoint entries.
func TestTheAuditWebhookSeesResourcesAndNotTheirStatusSubresources(test *testing.T) {
	var auditRules []admissionregistrationv1.RuleWithOperations
	for _, document := range renderControllerChart(test) {
		var meta struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(document.Raw, &meta); err != nil {
			test.Fatal(err)
		}
		if meta.Kind != "ValidatingWebhookConfiguration" {
			continue
		}
		var configuration admissionregistrationv1.ValidatingWebhookConfiguration
		if err := json.Unmarshal(document.Raw, &configuration); err != nil {
			test.Fatal(err)
		}
		for _, hook := range configuration.Webhooks {
			if hook.ClientConfig.Service != nil && hook.ClientConfig.Service.Path != nil && *hook.ClientConfig.Service.Path == "/audit" {
				auditRules = append(auditRules, hook.Rules...)
			}
		}
	}
	if len(auditRules) == 0 {
		test.Fatal("the chart renders no /audit webhook rule")
	}

	matches := func(resource, subresource string, operation admission.Operation) bool {
		attributes := admission.NewAttributesRecord(nil, nil, schema.GroupVersionKind{Group: "kognition.dev", Version: "v1alpha1", Kind: "RuntimeApproval"}, "team-a", "approval",
			schema.GroupVersionResource{Group: "kognition.dev", Version: "v1alpha1", Resource: resource}, subresource, operation, nil, false, nil)
		for _, rule := range auditRules {
			if (&rules.Matcher{Rule: rule, Attr: attributes}).Matches() {
				return true
			}
		}
		return false
	}
	for _, resource := range []string{"agentinstances", "runtimeapprovals", "agents"} {
		for _, operation := range []admission.Operation{admission.Create, admission.Update, admission.Delete} {
			if !matches(resource, "", operation) {
				test.Errorf("a %s of %s is not audited", operation, resource)
			}
			if matches(resource, "status", operation) {
				test.Errorf("a %s of %s/status reaches the admission audit: decide on purpose that every status write is audited, and keep the decision endpoints' own entries", operation, resource)
			}
		}
	}
	if matches("runtimeapprovals", "decision", admission.Create) || matches("runtimeapprovals", "reconcile", admission.Create) {
		test.Error("a decision or reconciliation subresource reaches the admission audit")
	}
}
