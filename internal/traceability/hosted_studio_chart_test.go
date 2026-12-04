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

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// hostedStudioBase is hosted Studio switched on, with nothing that says how it reaches the
// Kubernetes API.
var hostedStudioBase = []string{
	"--set", "mode=kubernetes",
	"--set", "hostedStudio.enabled=true",
	"--set", "hostedStudio.externalURL=https://studio.example.com",
	"--set", "hostedStudio.oidc.issuer=https://idp.example.com",
	"--set", "hostedStudio.oidc.clientID=studio",
	"--set", "hostedStudio.oidc.clientSecret.secretName=studio-oidc",
}

// hostedStudioValues is the smallest configuration that renders: Studio's egress policy
// also needs reviewed API Service and endpoint addresses.
var hostedStudioValues = append(append([]string{}, hostedStudioBase...), "--set", "networkPolicy.kubernetesApiEgressCIDRs[0]=10.0.0.1/32")

type renderedObject map[string]any

func (o renderedObject) kind() string { return stringAt(map[string]any(o), "kind") }
func (o renderedObject) name() string { return stringAt(map[string]any(o), "metadata", "name") }
func (o renderedObject) component() string {
	return stringAt(map[string]any(o), "metadata", "labels", "app.kubernetes.io/component")
}

func stringAt(value any, path ...string) string {
	for _, key := range path {
		next, ok := value.(map[string]any)
		if !ok {
			return ""
		}
		value = next[key]
	}
	text, _ := value.(string)
	return text
}

func renderObjects(test *testing.T, extra ...string) []renderedObject {
	test.Helper()
	output, err := runHelmTemplate(test, extra...)
	if err != nil {
		test.Fatalf("render chart: %v\n%s", err, output)
	}
	var objects []renderedObject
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
		var object renderedObject
		if err := json.Unmarshal(document.Raw, &object); err != nil {
			test.Fatal(err)
		}
		if object.kind() != "" {
			objects = append(objects, object)
		}
	}
	return objects
}

func studioObjects(objects []renderedObject) map[string]renderedObject {
	found := map[string]renderedObject{}
	for _, object := range objects {
		if object.component() == "hosted-studio" {
			found[object.kind()] = object
		}
	}
	return found
}

func TestHostedStudioIsOffByDefault(test *testing.T) {
	for _, object := range renderObjects(test, "--set", "mode=kubernetes") {
		if object.component() == "hosted-studio" || strings.HasSuffix(object.name(), "-studio") {
			test.Fatalf("hosted Studio must be opt-in, but the default render has %s %s", object.kind(), object.name())
		}
	}
}

func TestHostedStudioRendersAWorkloadThatHoldsNoAuthority(test *testing.T) {
	objects := renderObjects(test, hostedStudioValues...)
	studio := studioObjects(objects)
	for _, kind := range []string{"Deployment", "Service", "ServiceAccount", "NetworkPolicy"} {
		if _, ok := studio[kind]; !ok {
			test.Fatalf("hosted Studio must render a %s", kind)
		}
	}
	if _, ok := studio["Ingress"]; ok {
		test.Fatal("the Ingress is separately opt-in")
	}

	account := studio["ServiceAccount"]
	if account["automountServiceAccountToken"] != false {
		test.Fatal("the Studio ServiceAccount must not mount a token")
	}
	pod := podSpec(test, studio["Deployment"])
	if pod["automountServiceAccountToken"] != false {
		test.Fatal("the Studio pod must not mount a token")
	}
	if pod["serviceAccountName"] != account.name() {
		test.Fatalf("the pod runs as %v, want the dedicated account %s", pod["serviceAccountName"], account.name())
	}
	for _, volume := range pod["volumes"].([]any) {
		if _, projected := volume.(map[string]any)["projected"]; projected {
			test.Fatal("no projected (service account token) volume is allowed")
		}
	}

	// Nothing in the whole release may grant the Studio account anything.
	for _, object := range objects {
		switch object.kind() {
		case "RoleBinding", "ClusterRoleBinding":
			for _, subject := range object["subjects"].([]any) {
				if stringAt(subject, "kind") == "ServiceAccount" && stringAt(subject, "name") == account.name() {
					test.Fatalf("%s %s binds the Studio account; it must hold no authority (ADR-0032)", object.kind(), object.name())
				}
			}
		}
	}
}

func TestHostedStudioPodIsNotAControlPlanePeerAndIsHardened(test *testing.T) {
	pod := podSpec(test, studioObjects(renderObjects(test, hostedStudioValues...))["Deployment"])
	template := studioObjects(renderObjects(test, hostedStudioValues...))["Deployment"]["spec"].(map[string]any)["template"].(map[string]any)
	if labels := template["metadata"].(map[string]any)["labels"].(map[string]any); labels["app.kubernetes.io/part-of"] != nil {
		test.Fatal("other components admit part-of=kognition as a control-plane peer; Studio is not one")
	}
	container := pod["containers"].([]any)[0].(map[string]any)
	security := container["securityContext"].(map[string]any)
	if security["readOnlyRootFilesystem"] != true || security["allowPrivilegeEscalation"] != false || security["runAsNonRoot"] != true {
		test.Fatalf("Studio must run hardened, got %v", security)
	}
}

func TestHostedStudioIsGivenNoCredentialOfItsOwn(test *testing.T) {
	pod := podSpec(test, studioObjects(renderObjects(test, hostedStudioValues...))["Deployment"])
	container := pod["containers"].([]any)[0].(map[string]any)

	env := container["env"].([]any)
	if len(env) != 1 || stringAt(env[0], "name") != "KOGNITION_STUDIO_OIDC_CLIENT_SECRET" {
		test.Fatalf("only the OIDC client secret may be in the environment, got %v", env)
	}
	if stringAt(env[0], "valueFrom", "secretKeyRef", "name") != "studio-oidc" {
		test.Fatal("the client secret must come from a Secret, never from values")
	}
	arguments := argumentsOf(container)
	for _, forbidden := range []string{"--kubeconfig", "--token-file", "--credential-plugin", "--server", "--kube-context"} {
		for _, argument := range arguments {
			if strings.HasPrefix(argument, forbidden) {
				test.Fatalf("Studio must not be given %s; it acts only as the signed-in person", argument)
			}
		}
	}
	for _, want := range []string{"--hosted", "--external-url=https://studio.example.com", "--oidc-issuer=https://idp.example.com", "--oidc-client-id=studio", "--token-source=id_token", "--session-max=8h", "--session-idle=30m"} {
		if !contains(arguments, want) {
			test.Fatalf("missing argument %s in %v", want, arguments)
		}
	}
}

func TestHostedStudioSessionLimitsCanOnlyBeLowered(test *testing.T) {
	arguments := argumentsOf(podSpec(test, studioObjects(renderObjects(test, append(append([]string{}, hostedStudioValues...),
		"--set", "hostedStudio.session.maxHours=4", "--set", "hostedStudio.session.idleMinutes=10")...))["Deployment"])["containers"].([]any)[0].(map[string]any))
	if !contains(arguments, "--session-max=4h") || !contains(arguments, "--session-idle=10m") {
		test.Fatalf("lowered limits were not applied: %v", arguments)
	}
	for name, setting := range map[string]string{
		"session above 8 hours":   "hostedStudio.session.maxHours=9",
		"idle above 30 minutes":   "hostedStudio.session.idleMinutes=31",
		"a session of zero hours": "hostedStudio.session.maxHours=0",
	} {
		if output, err := runHelmTemplate(test, append(append([]string{}, hostedStudioValues...), "--set", setting)...); err == nil {
			test.Fatalf("%s must be refused, but the chart rendered:\n%s", name, output[:min(len(output), 200)])
		}
	}
}

func TestHostedStudioRefusesUnsafeConfigurationAtRender(test *testing.T) {
	for name, setting := range map[string]string{
		"an http external URL":              "hostedStudio.externalURL=http://studio.example.com",
		"an http issuer":                    "hostedStudio.oidc.issuer=http://idp.example.com",
		"no client ID":                      "hostedStudio.oidc.clientID=",
		"exchange without an audience":      "hostedStudio.tokenSource=exchange",
		"an unknown token source":           "hostedStudio.tokenSource=cookie",
		"several replicas without sticky":   "hostedStudio.replicaCount=2",
		"an ingress without TLS":            "hostedStudio.ingress.enabled=true",
		"a service account override":        "hostedStudio.serviceAccount.name=kognition-controller",
		"an RBAC request for Studio":        "hostedStudio.rbac.create=true",
		"a bindings request for the Studio": "hostedStudio.bindings[0]=cluster-admin",
	} {
		if output, err := runHelmTemplate(test, append(append([]string{}, hostedStudioValues...), "--set", setting)...); err == nil {
			test.Fatalf("%s must be refused, but the chart rendered:\n%s", name, output[:min(len(output), 200)])
		}
	}
	if output, err := runHelmTemplate(test, "--set", "mode=standalone", "--set", "hostedStudio.enabled=true",
		"--set", "hostedStudio.externalURL=https://studio.example.com", "--set", "hostedStudio.oidc.issuer=https://idp.example.com", "--set", "hostedStudio.oidc.clientID=studio"); err == nil {
		test.Fatalf("hosted Studio needs the Kubernetes API, but standalone mode rendered:\n%s", output[:min(len(output), 200)])
	}
}

func TestHostedStudioReplicasAndIngress(test *testing.T) {
	scaled := studioObjects(renderObjects(test, append(append([]string{}, hostedStudioValues...),
		"--set", "hostedStudio.replicaCount=2", "--set", "hostedStudio.acknowledgeStickySessions=true")...))
	if stringAt(map[string]any(scaled["Service"]), "spec", "sessionAffinity") != "ClientIP" {
		test.Fatal("more than one replica needs session affinity on the Service")
	}

	exposed := studioObjects(renderObjects(test, append(append([]string{}, hostedStudioValues...),
		"--set", "hostedStudio.ingress.enabled=true", "--set", "hostedStudio.ingress.tlsSecretName=studio-tls")...))["Ingress"]
	if exposed == nil {
		test.Fatal("the Ingress was not rendered")
	}
	spec := exposed["spec"].(map[string]any)
	if stringAt(spec["tls"].([]any)[0], "secretName") != "studio-tls" || stringAt(spec["rules"].([]any)[0], "host") != "studio.example.com" {
		test.Fatalf("the Ingress must terminate TLS for the external host, got %v", spec)
	}
}

func TestHostedStudioNetworkPolicyIsNarrow(test *testing.T) {
	policy := studioObjects(renderObjects(test, hostedStudioValues...))["NetworkPolicy"]
	spec := policy["spec"].(map[string]any)
	if got := spec["policyTypes"].([]any); len(got) != 2 {
		test.Fatalf("the policy must govern both directions, got %v", got)
	}
	for _, egress := range spec["egress"].([]any) {
		for _, port := range egress.(map[string]any)["ports"].([]any) {
			number := port.(map[string]any)["port"]
			if number != float64(53) && number != float64(443) && number != float64(6443) {
				test.Fatalf("Studio may only reach DNS, HTTPS and the API server, got port %v", number)
			}
		}
	}
	for _, rule := range spec["ingress"].([]any) {
		ports := rule.(map[string]any)["ports"].([]any)
		if len(ports) != 1 || ports[0].(map[string]any)["port"] != float64(8080) {
			test.Fatalf("inbound traffic must be limited to the Studio port, got %v", rule)
		}
	}
}

func podSpec(test *testing.T, deployment renderedObject) map[string]any {
	test.Helper()
	if deployment == nil {
		test.Fatal("no hosted Studio Deployment")
	}
	return deployment["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
}

func argumentsOf(container map[string]any) []string {
	var arguments []string
	for _, argument := range container["args"].([]any) {
		arguments = append(arguments, argument.(string))
	}
	return arguments
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestHostedStudioNetworkPolicyNeedsReviewedAPIAddresses(test *testing.T) {
	withoutAddresses := hostedStudioBase
	// Port 443 alone does not reach an API server whose endpoints answer on 6443, so a
	// policy with no reviewed addresses would time out and look like an outage.
	if output, err := runHelmTemplate(test, withoutAddresses...); err == nil || !strings.Contains(string(output), "kubernetesApiEgressCIDRs") {
		test.Fatalf("Studio's NetworkPolicy without reviewed API addresses must be refused with a message naming them, got err=%v\n%s", err, output[:min(len(output), 300)])
	}
	// The other ways to say the same thing are accepted.
	for name, extra := range map[string][]string{
		"the policy switched off":     {"--set", "hostedStudio.networkPolicy.enabled=false"},
		"an entity policy for Cilium": {"--set", "networkPolicy.enabled=true", "--set", "networkPolicy.ciliumApiServerEgress=true", "--set", "admissionGuard.stdioIsolationProfile=cilium"},
	} {
		if output, err := runHelmTemplate(test, append(append([]string{}, withoutAddresses...), extra...)...); err != nil {
			test.Fatalf("%s must render: %v\n%s", name, err, output[:min(len(output), 400)])
		}
	}
}

func TestHostedStudioNetworkPolicyNeedsAProbePath(test *testing.T) {
	noProbe := append(append([]string{}, hostedStudioValues...), "--set", "networkPolicy.kubeletProbeIngressCIDRs=null")
	if output, err := runHelmTemplate(test, noProbe...); err == nil || !strings.Contains(string(output), "probes are blocked") {
		test.Fatalf("a NetworkPolicy that blocks the kubelet's probes must be refused with a message naming the setting, got err=%v\n%s", err, output[:min(len(output), 300)])
	}
	if output, err := runHelmTemplate(test, append(append([]string{}, noProbe...), "--set", "hostedStudio.networkPolicy.enabled=false")...); err != nil {
		test.Fatalf("with the policy off no probe path is needed: %v\n%s", err, output[:min(len(output), 300)])
	}
}

func TestHostedStudioIsSelectedByTheCiliumPolicies(test *testing.T) {
	objects := renderObjects(test, append(append([]string{}, hostedStudioValues...),
		"--set", "networkPolicy.enabled=true", "--set", "networkPolicy.ciliumHostProbeIngress=true",
		"--set", "networkPolicy.ciliumApiServerEgress=true", "--set", "admissionGuard.stdioIsolationProfile=cilium")...)
	var probes, api renderedObject
	for _, object := range objects {
		if object.kind() != "CiliumNetworkPolicy" || !strings.HasSuffix(object.name(), "-studio-probes") && !strings.HasSuffix(object.name(), "-studio-kubernetes-api") {
			continue
		}
		if strings.HasSuffix(object.name(), "-studio-probes") {
			probes = object
		} else {
			api = object
		}
	}
	if probes == nil || api == nil {
		test.Fatalf("hosted Studio must have its own Cilium probe and API policies; probes=%v api=%v", probes != nil, api != nil)
	}
	for name, policy := range map[string]renderedObject{"probe": probes, "API": api} {
		selector := policy["spec"].(map[string]any)["endpointSelector"].(map[string]any)["matchLabels"].(map[string]any)
		if selector["k8s:app.kubernetes.io/component"] != "hosted-studio" {
			test.Fatalf("the %s policy must select the hosted Studio pod, got %v", name, selector)
		}
	}
	egress := api["spec"].(map[string]any)["egress"].([]any)[0].(map[string]any)
	if entities := egress["toEntities"].([]any); len(entities) != 2 {
		test.Fatalf("the API policy must reach the host and the kube-apiserver entities, got %v", entities)
	}
	if ports := egress["toPorts"].([]any)[0].(map[string]any)["ports"].([]any); len(ports) != 2 {
		test.Fatalf("the API policy must allow 443 and 6443, got %v", ports)
	}
}
