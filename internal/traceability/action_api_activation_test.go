// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package traceability

import (
	"strings"
	"testing"

	"github.com/kognition-ai/kognition/internal/k8s/activation"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The installer verifies the whole bootstrap manifest and accepts only the Cilium policies it can
// name. With the action API enabled on Cilium the chart renders three more policies for the server
// (ADR-0035, decision 13); activation must accept exactly those, or an installation that enables the
// API cannot be activated.
func actionAPICiliumTarget(test *testing.T, additional ...string) []*unstructured.Unstructured {
	test.Helper()
	arguments := []string{
		"--set", "actionAPI.enabled=true",
		"--set", "networkPolicy.ciliumHostProbeIngress=true",
		"--set", "actionAPI.networkPolicy.ciliumApiServerIngress=true",
	}
	return ciliumAPITarget(test, append(arguments, additional...)...)
}

func findPolicy(objects []*unstructured.Unstructured, name string) *unstructured.Unstructured {
	for _, object := range objects {
		if object.GetKind() == "CiliumNetworkPolicy" && object.GetNamespace() == "control" && object.GetName() == name {
			return object
		}
	}
	return nil
}

func TestActivationAcceptsTheActionAPIOnCilium(test *testing.T) {
	objects := actionAPICiliumTarget(test)
	for _, name := range []string{"security-test-kognition-action-server-apiserver", "security-test-kognition-action-server-probes", "security-test-kognition-kubernetes-api"} {
		if findPolicy(objects, name) == nil {
			test.Fatalf("the render has no %s policy; this test would prove nothing", name)
		}
	}
	// The server reaches the Kubernetes API through the installation's one scoped policy, not one of its own.
	if findPolicy(objects, "security-test-kognition-action-server-kubernetes-api") != nil {
		test.Error("the action server has its own Kubernetes API policy, which activation does not recognise")
	}
	components, _, _ := unstructured.NestedSlice(findPolicy(objects, "security-test-kognition-kubernetes-api").Object, "spec", "endpointSelector", "matchExpressions")
	selected := false
	for _, expression := range components {
		values, _, _ := unstructured.NestedStringSlice(expression.(map[string]interface{}), "values")
		for _, value := range values {
			selected = selected || value == "action-server"
		}
	}
	if !selected {
		test.Error("the installation's Kubernetes API egress policy does not select the action server")
	}
	if _, err := activation.ParseCandidate(encodeCiliumAPITarget(test, objects), "security-test"); err != nil {
		test.Fatalf("activation rejected the action API on Cilium: %v", err)
	}
}

func TestActivationRejectsABroadenedOrMisplacedActionAPIIngress(test *testing.T) {
	base := actionAPICiliumTarget(test)
	for _, scenario := range []string{
		"all-entities", "world", "additional-cidr", "additional-port", "udp", "no-port-restriction",
		"all-endpoints", "foreign-component", "foreign-instance", "foreign-namespace", "foreign-name",
		"foreign-release", "egress", "multiple-specs", "no-action-server", "non-cilium-profile",
	} {
		test.Run(scenario, func(test *testing.T) {
			objects := make([]*unstructured.Unstructured, len(base))
			for index, object := range base {
				objects[index] = object.DeepCopy()
			}
			policy := findPolicy(objects, "security-test-kognition-action-server-apiserver")
			spec := policy.Object["spec"].(map[string]interface{})
			rule := spec["ingress"].([]interface{})[0].(map[string]interface{})
			portRule := rule["toPorts"].([]interface{})[0].(map[string]interface{})
			selector := spec["endpointSelector"].(map[string]interface{})
			switch scenario {
			case "all-entities":
				rule["fromEntities"] = []interface{}{"all"}
			case "world":
				rule["fromEntities"] = append(rule["fromEntities"].([]interface{}), "world")
			case "additional-cidr":
				rule["fromCIDR"] = []interface{}{"0.0.0.0/0"}
			case "additional-port":
				portRule["ports"] = append(portRule["ports"].([]interface{}), map[string]interface{}{"port": "80", "protocol": "TCP"})
			case "udp":
				portRule["ports"].([]interface{})[0].(map[string]interface{})["protocol"] = "UDP"
			case "no-port-restriction":
				delete(rule, "toPorts")
			case "all-endpoints":
				spec["endpointSelector"] = map[string]interface{}{}
			case "foreign-component":
				selector["matchLabels"].(map[string]interface{})["k8s:app.kubernetes.io/component"] = "memory-service"
			case "foreign-instance":
				selector["matchLabels"].(map[string]interface{})["k8s:app.kubernetes.io/instance"] = "other"
			case "foreign-namespace":
				policy.SetNamespace("tenant")
			case "foreign-name":
				policy.SetName("unreviewed-ingress-policy")
			case "foreign-release":
				annotations := policy.GetAnnotations()
				annotations["meta.helm.sh/release-name"] = "other"
				policy.SetAnnotations(annotations)
			case "egress":
				spec["egress"] = []interface{}{map[string]interface{}{"toEntities": []interface{}{"all"}}}
			case "multiple-specs":
				policy.Object["specs"] = []interface{}{spec}
			case "no-action-server":
				// Without the server, the egress policy no longer names it either, so only the ingress
				// policy itself can be what is refused.
				var retained []*unstructured.Unstructured
				for _, object := range objects {
					if object.GetKind() != "Deployment" || !strings.HasSuffix(object.GetName(), "-action-server") {
						retained = append(retained, object)
					}
				}
				objects = retained
				egress := findPolicy(objects, "security-test-kognition-kubernetes-api")
				expressions, _, _ := unstructured.NestedSlice(egress.Object, "spec", "endpointSelector", "matchExpressions")
				expression := expressions[0].(map[string]interface{})
				var values []interface{}
				for _, value := range expression["values"].([]interface{}) {
					if value != "action-server" {
						values = append(values, value)
					}
				}
				expression["values"] = values
				if err := unstructured.SetNestedSlice(egress.Object, expressions, "spec", "endpointSelector", "matchExpressions"); err != nil {
					test.Fatal(err)
				}
			case "non-cilium-profile":
				for _, object := range objects {
					if object.GetKind() == "Deployment" && object.GetName() == "security-test-kognition-admission-guard" {
						unstructured.RemoveNestedField(object.Object, "spec", "template", "metadata", "annotations", "kognition.dev/stdio-isolation-profile")
					}
				}
			}
			if _, err := activation.ParseCandidate(encodeCiliumAPITarget(test, objects), "security-test"); err == nil {
				test.Fatal("activation accepted an unreviewed action API ingress policy")
			}
		})
	}
}
