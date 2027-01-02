// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package installation

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPrepareUpgradeRelease(test *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		test.Skip("Helm is required for chart-backed render verification")
	}
	chart := filepath.Join("..", "..", "..", "deploy", "helm", "kognition")
	render := func(extra ...string) []byte {
		test.Helper()
		arguments := []string{"template", "upgrade-test", chart, "--namespace", "control", "--kube-version", "1.35.0", "--no-hooks",
			"--set", "mode=kubernetes", "--set", "k8sController.managedNamespaces[0]=tenant",
			"--set", "k8sController.image.digest=sha256:" + strings.Repeat("a", 64),
			"--set", "admissionGuard.stdioIsolationProfile=cilium", "--set", "networkPolicy.enabled=true",
			"--set", "networkPolicy.ciliumHostProbeIngress=true", "--set", "networkPolicy.ciliumApiServerEgress=true",
			"--set", "networkPolicy.kubeletProbeIngressCIDRs[0]=10.0.0.0/24", "--set", "postgres.auth.password=original", "--set", "runtimeAuth.create=true",
			"--set", "memoryService.enabled=true", "--set", "memoryService.backendType=pgvector", "--set", "toolGateway.replicaCount=2"}
		output, err := exec.Command(helm, append(arguments, extra...)...).CombinedOutput()
		if err != nil {
			test.Fatalf("chart rendering failed: %v\n%s", err, output)
		}
		return output
	}
	current, first, second := render(), render(), render()
	renders := UpgradeRenders{Current: current, New: first, Again: second}
	secret := func(name string, data map[string]string) *corev1.Secret {
		object := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "control", Name: name}, Data: map[string][]byte{}}
		for key, value := range data {
			object.Data[key] = []byte(value)
		}
		return object
	}
	// The runtime binding keys are absent from the live Secret, as for a key a newer chart adds. The tool gateway
	// key was rotated, so its ID differs from the constant the chart renders.
	runtimeAuth := secret("upgrade-test-kognition-runtime-auth", map[string]string{"runtime-control-token": "live-token", "added-by-operator": "kept"})
	toolKeys := secret("upgrade-test-kognition-tool-gateway", map[string]string{"capability-hmac-key": "rotated-key", "capability-hmac-key-id": "2027-01-rotation", "capability-hmac-previous-key": "old-key", "capability-hmac-previous-key-id": "active"})
	database := secret("upgrade-test-kognition-postgres", map[string]string{"password": "original"})
	ctx := context.Background()
	cluster := func(objects ...client.Object) client.Client {
		copies := make([]client.Object, len(objects))
		for index, object := range objects {
			copies[index] = object.DeepCopyObject().(client.Object)
		}
		return fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(copies...).Build()
	}
	admin := cluster(runtimeAuth, toolKeys, database)
	upgrade, err := PrepareUpgradeRelease(ctx, admin, "upgrade-test", renders)
	if err != nil {
		test.Fatal(err)
	}

	secrets := func(content []byte, name string) map[string][]byte {
		test.Helper()
		data, err := secretData(document(test, content, "Secret", name))
		if err != nil {
			test.Fatal(err)
		}
		return data
	}
	rendered := secrets(first, runtimeAuth.Name)
	kept := secrets(upgrade.Reviewed, runtimeAuth.Name)
	if string(kept["runtime-control-token"]) != "live-token" || string(kept["added-by-operator"]) != "kept" ||
		!bytes.Equal(kept["runtime-approval-binding-keys.json"], rendered["runtime-approval-binding-keys.json"]) {
		test.Errorf("runtime auth Secret = %q", kept)
	}
	if kept := secrets(upgrade.Reviewed, toolKeys.Name); string(kept["capability-hmac-key-id"]) != "2027-01-rotation" || string(kept["capability-hmac-previous-key"]) != "old-key" {
		test.Errorf("rotated tool gateway Secret = %q", kept)
	}

	replicas := func(content []byte, name string) int32 {
		test.Helper()
		var deployment appsv1.Deployment
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(document(test, content, "Deployment", name).Object, &deployment); err != nil {
			test.Fatal(err)
		}
		return *deployment.Spec.Replicas
	}
	gateway := "upgrade-test-kognition-tool-gateway"
	if replicas(upgrade.Reviewed, gateway) != 0 || replicas(upgrade.Running, gateway) != 2 ||
		upgrade.Stopped[client.ObjectKey{Namespace: "control", Name: gateway}] != 2 {
		test.Errorf("tool gateway replicas: reviewed %d, running %d, stopped %v", replicas(upgrade.Reviewed, gateway), replicas(upgrade.Running, gateway), upgrade.Stopped)
	}
	for _, name := range []string{"upgrade-test-kognition-admission-guard", "upgrade-test-kognition-webhook"} {
		if _, found := upgrade.Stopped[client.ObjectKey{Namespace: "control", Name: name}]; found || replicas(upgrade.Reviewed, name) == 0 {
			test.Errorf("%s was stopped", name)
		}
	}
	if _, found := upgrade.Stopped[client.ObjectKey{Namespace: "control", Name: "upgrade-test-kognition-k8s-controller"}]; found {
		test.Error("the controller was recorded as a stopped Deployment; activation starts it")
	}

	// A setting that would change an existing Secret is refused, while a live change without one is kept.
	changed := renders
	changed.New, changed.Again = render("--set", "postgres.auth.password=another"), render("--set", "postgres.auth.password=another")
	if _, err := PrepareUpgradeRelease(ctx, cluster(database), "upgrade-test", changed); err == nil || !strings.Contains(err.Error(), "database password") {
		test.Errorf("changed database password: %v", err)
	}
	rotatedDatabase := database.DeepCopy()
	rotatedDatabase.Data["password"] = []byte("rotated-out-of-band")
	if kept, err := PrepareUpgradeRelease(ctx, cluster(rotatedDatabase), "upgrade-test", renders); err != nil ||
		string(secrets(kept.Reviewed, database.Name)["password"]) != "rotated-out-of-band" {
		test.Errorf("a database password changed outside the values: %v", err)
	}
	differing := renders
	differing.Again = render("--set", "toolGateway.replicaCount=3")
	if _, err := PrepareUpgradeRelease(ctx, cluster(), "upgrade-test", differing); err == nil {
		test.Error("renders that differ beyond Secrets were accepted")
	}
	// A key the installed chart did not render counts as changed: it must not be dropped for the live value.
	without := func(kind, name, key string) []byte {
		test.Helper()
		objects, err := Documents(current)
		if err != nil {
			test.Fatal(err)
		}
		for _, object := range objects {
			if object.GetKind() == kind && object.GetName() == name {
				unstructured.RemoveNestedField(object.Object, "data", key)
				unstructured.RemoveNestedField(object.Object, "stringData", key)
			}
		}
		content, err := encodeDocuments(objects)
		if err != nil {
			test.Fatal(err)
		}
		return content
	}
	introduced := renders
	introduced.Current = without("Secret", toolKeys.Name, "capability-hmac-key-id")
	if _, err := PrepareUpgradeRelease(ctx, cluster(toolKeys), "upgrade-test", introduced); err == nil || !strings.Contains(err.Error(), "capability-hmac-key-id") {
		test.Errorf("new key differing from the live one: %v", err)
	}
	introduced.Current = without("Secret", database.Name, "password")
	if _, err := PrepareUpgradeRelease(ctx, cluster(database), "upgrade-test", introduced); err != nil {
		test.Errorf("new key matching the live one: %v", err)
	}

	// Helm's own render is pinned to the reviewed manifest: its new random values and replica counts are replaced.
	applied, err := UpgradeRender(upgrade.Reviewed, render(), "upgrade-test")
	if err != nil {
		test.Fatal(err)
	}
	left, err := CanonicalManifest(applied)
	if err != nil {
		test.Fatal(err)
	}
	right, err := CanonicalManifest(upgrade.Reviewed)
	if err != nil || !bytes.Equal(left, right) {
		test.Errorf("applied manifest differs from the reviewed one: %v", err)
	}
	if _, err := UpgradeRender(upgrade.Reviewed, render("--set", "toolGateway.image.tag=other"), "upgrade-test"); err == nil {
		test.Error("a changed image was accepted")
	}

	if err := VerifyKeptSecrets(ctx, admin, upgrade.Secrets); err != nil {
		test.Error(err)
	}
	// Any change since the read is refused: a removed key would be put back, a new Secret overwritten.
	live := &corev1.Secret{}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(toolKeys), live); err != nil {
		test.Fatal(err)
	}
	delete(live.Data, "capability-hmac-previous-key")
	if err := admin.Update(ctx, live); err != nil {
		test.Fatal(err)
	}
	if err := VerifyKeptSecrets(ctx, admin, upgrade.Secrets); err == nil {
		test.Error("a removed key was accepted")
	}
	if err := VerifyKeptSecrets(ctx, cluster(), upgrade.Secrets); err == nil {
		test.Error("a deleted Secret was accepted")
	}
	absent, err := PrepareUpgradeRelease(ctx, cluster(), "upgrade-test", renders)
	if err != nil {
		test.Fatal(err)
	}
	if err := VerifyKeptSecrets(ctx, cluster(database), absent.Secrets); err == nil {
		test.Error("a Secret created since the read was accepted")
	}
}

func document(test *testing.T, content []byte, kind, name string) *unstructured.Unstructured {
	test.Helper()
	objects, err := Documents(content)
	if err != nil {
		test.Fatal(err)
	}
	for _, object := range objects {
		if object.GetKind() == kind && object.GetName() == name {
			return object
		}
	}
	test.Fatalf("no %s %s in the manifest", kind, name)
	return nil
}
