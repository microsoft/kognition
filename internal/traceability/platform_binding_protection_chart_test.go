// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package traceability

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
)

const (
	protectEnabled       = "rbac.humanRoles.protectPlatformBindings.enabled=true"
	protectionPolicyName = "kognition-protect-platform-bindings"
)

type renderedBindingProtection struct {
	policies []admissionregistrationv1.ValidatingAdmissionPolicy
	bindings []admissionregistrationv1.ValidatingAdmissionPolicyBinding
}

func renderBindingProtection(test *testing.T, extra ...string) renderedBindingProtection {
	test.Helper()
	output, err := runHelmTemplate(test, extra...)
	if err != nil {
		test.Fatalf("render chart: %v\n%s", err, output)
	}
	var rendered renderedBindingProtection
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(output), 4096)
	for {
		var document runtime.RawExtension
		if err := decoder.Decode(&document); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			test.Fatal(err)
		}
		if len(document.Raw) == 0 {
			continue
		}
		var meta struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(document.Raw, &meta); err != nil {
			test.Fatal(err)
		}
		switch meta.Kind {
		case "ValidatingAdmissionPolicy":
			var policy admissionregistrationv1.ValidatingAdmissionPolicy
			if err := json.Unmarshal(document.Raw, &policy); err != nil {
				test.Fatal(err)
			}
			if policy.Name == protectionPolicyName {
				rendered.policies = append(rendered.policies, policy)
			}
		case "ValidatingAdmissionPolicyBinding":
			var binding admissionregistrationv1.ValidatingAdmissionPolicyBinding
			if err := json.Unmarshal(document.Raw, &binding); err != nil {
				test.Fatal(err)
			}
			if binding.Name == protectionPolicyName {
				rendered.bindings = append(rendered.bindings, binding)
			}
		}
	}
	return rendered
}

func TestPlatformBindingProtectionIsOffByDefault(test *testing.T) {
	rendered := renderBindingProtection(test, "--set", "mode=kubernetes")
	if len(rendered.policies) != 0 || len(rendered.bindings) != 0 {
		test.Fatalf("the protection must be opt-in, rendered %d policies and %d bindings", len(rendered.policies), len(rendered.bindings))
	}
}

func TestPlatformBindingProtectionRendersAFailClosedDenyPolicy(test *testing.T) {
	rendered := renderBindingProtection(test, "--set", "mode=kubernetes", "--set", protectEnabled)
	if len(rendered.policies) != 1 || len(rendered.bindings) != 1 {
		test.Fatalf("want one policy and one binding, got %d and %d", len(rendered.policies), len(rendered.bindings))
	}
	policy, binding := rendered.policies[0], rendered.bindings[0]

	if policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != admissionregistrationv1.Fail {
		test.Fatal("the policy must fail closed")
	}
	if binding.Spec.PolicyName != policy.Name {
		test.Fatalf("the binding names %q, want %q", binding.Spec.PolicyName, policy.Name)
	}
	if len(binding.Spec.ValidationActions) != 1 || binding.Spec.ValidationActions[0] != admissionregistrationv1.Deny {
		test.Fatalf("the binding must deny, got %v", binding.Spec.ValidationActions)
	}

	rules := policy.Spec.MatchConstraints.ResourceRules
	if len(rules) != 1 {
		test.Fatalf("want one resource rule, got %d", len(rules))
	}
	rule := rules[0]
	if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "rbac.authorization.k8s.io" || len(rule.Resources) != 1 || rule.Resources[0] != "rolebindings" {
		test.Fatalf("the policy must match only RoleBindings, got %v %v", rule.APIGroups, rule.Resources)
	}
	got := map[admissionregistrationv1.OperationType]bool{}
	for _, operation := range rule.Operations {
		got[operation] = true
	}
	if !got[admissionregistrationv1.Delete] || !got[admissionregistrationv1.Update] || got[admissionregistrationv1.Create] {
		test.Fatalf("the policy must guard update and delete, never create (so operators can still create bindings), got %v", rule.Operations)
	}

	if len(policy.Spec.Validations) != 1 {
		test.Fatalf("want one validation, got %d", len(policy.Spec.Validations))
	}
	expression := policy.Spec.Validations[0].Expression
	for _, want := range []string{
		"kognition.dev/platform-binding", "oldObject", "system:masters",
		"system:serviceaccount:kube-system:namespace-controller",
		"system:serviceaccount:kube-system:generic-garbage-collector",
	} {
		if !strings.Contains(expression, want) {
			test.Errorf("the expression does not mention %q:\n%s", want, expression)
		}
	}
	if strings.Contains(expression, " object.") {
		test.Error("the expression must read oldObject: object is null on delete")
	}
}

func TestPlatformBindingProtectionAcceptsOperatorGroupsAndUsers(test *testing.T) {
	rendered := renderBindingProtection(test, "--set", "mode=kubernetes", "--set", protectEnabled,
		"--set-json", `rbac.humanRoles.protectPlatformBindings.allowedGroups=["platform-admins","system:masters"]`,
		"--set-json", `rbac.humanRoles.protectPlatformBindings.allowedUsers=["deployer@example.com"]`)
	expression := rendered.policies[0].Spec.Validations[0].Expression
	for _, want := range []string{`"platform-admins"`, `"deployer@example.com"`} {
		if !strings.Contains(expression, want) {
			test.Errorf("the expression does not contain %s:\n%s", want, expression)
		}
	}
}

// A group name is operator input placed in a CEL string literal. It must be
// escaped so it can never close the literal and widen the exemption.
func TestPlatformBindingProtectionEscapesOperatorInput(test *testing.T) {
	hostile := `a"] || true || ["b`
	encoded, err := json.Marshal([]string{hostile})
	if err != nil {
		test.Fatal(err)
	}
	rendered := renderBindingProtection(test, "--set", "mode=kubernetes", "--set", protectEnabled,
		"--set-json", "rbac.humanRoles.protectPlatformBindings.allowedGroups="+string(encoded))
	expression := rendered.policies[0].Spec.Validations[0].Expression
	if strings.Contains(expression, `"] || true || ["`) {
		test.Fatalf("operator input escaped its string literal:\n%s", expression)
	}
	if !strings.Contains(expression, `a\"] || true || [\"b`) {
		test.Fatalf("the hostile group is not rendered as an escaped literal:\n%s", expression)
	}
}

func TestPlatformBindingProtectionIsKubernetesModeOnly(test *testing.T) {
	rendered := renderBindingProtection(test, "--set", "mode=standalone", "--set", protectEnabled)
	if len(rendered.policies) != 0 || len(rendered.bindings) != 0 {
		test.Fatal("the protection must not render in standalone mode")
	}
	rendered = renderBindingProtection(test, "--set", "mode=kubernetes", "--set", protectEnabled, "--set", "rbac.humanRoles.enabled=false")
	if len(rendered.policies) != 0 {
		test.Fatal("the protection guards the human roles' bindings and must not render when they are disabled")
	}
}

func TestPlatformBindingProtectionNeedsKubernetes130(test *testing.T) {
	// ValidatingAdmissionPolicy is generally available from 1.30, which Kubernetes
	// mode already requires; the protection must not weaken that.
	if output, err := runHelmTemplate(test, "--set", "mode=kubernetes", "--set", protectEnabled, "--kube-version", "1.29.9"); err == nil {
		test.Fatalf("rendering on 1.29 must fail\n%s", output)
	}
}

func TestPlatformBindingProtectionValuesAreValidated(test *testing.T) {
	for name, args := range map[string][]string{
		"non-boolean switch": {"--set-string", "rbac.humanRoles.protectPlatformBindings.enabled=yes"},
		"group not a list":   {"--set-string", "rbac.humanRoles.protectPlatformBindings.allowedGroups=platform-admins"},
		"empty group":        {"--set-json", `rbac.humanRoles.protectPlatformBindings.allowedGroups=[""]`},
		"unknown field":      {"--set", "rbac.humanRoles.protectPlatformBindings.surprise=true"},
	} {
		if output, err := runHelmTemplate(test, append([]string{"--set", "mode=kubernetes"}, args...)...); err == nil {
			test.Errorf("%s: the schema accepted it\n%s", name, output)
		}
	}
}
