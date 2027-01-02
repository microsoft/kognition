// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

package traceability

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kognition-ai/kognition/internal/k8s/activation"
	"github.com/kognition-ai/kognition/internal/k8s/installation"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func packagedChart(test *testing.T, version string) []byte {
	test.Helper()
	return packagedChartWith(test, version, nil)
}

// packagedChartWith packages a chart with only a Chart.yaml and the given files.
func packagedChartWith(test *testing.T, version string, files map[string]string) []byte {
	test.Helper()
	var buffer bytes.Buffer
	compressed := gzip.NewWriter(&buffer)
	archive := tar.NewWriter(compressed)
	contents := map[string]string{"kognition/Chart.yaml": "apiVersion: v2\nname: kognition\nversion: " + version + "\n"}
	maps.Copy(contents, files)
	for name, content := range contents {
		if err := archive.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(content))}); err != nil {
			test.Fatal(err)
		}
		if _, err := archive.Write([]byte(content)); err != nil {
			test.Fatal(err)
		}
	}
	if err := errors.Join(archive.Close(), compressed.Close()); err != nil {
		test.Fatal(err)
	}
	return buffer.Bytes()
}

// servingCertificate returns a self-signed certificate for name and its key, as a renewing issuer would.
func servingCertificate(test *testing.T, name string) (certificate, key []byte) {
	test.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		test.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		test.Fatal(err)
	}
	encodedKey, err := x509.MarshalECPrivateKey(private)
	if err != nil {
		test.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: encodedKey})
}

// helmOwned adds the metadata Helm puts on the objects of a release.
func helmOwned(object *unstructured.Unstructured) {
	labels, annotations := object.GetLabels(), object.GetAnnotations()
	if labels == nil {
		labels = map[string]string{}
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	labels["app.kubernetes.io/managed-by"] = "Helm"
	annotations["meta.helm.sh/release-name"], annotations["meta.helm.sh/release-namespace"] = "security-test", "control"
	object.SetLabels(labels)
	object.SetAnnotations(annotations)
}

// installRelease creates the release objects that the activation setup did not, as a Helm install would.
func installRelease(test *testing.T, ctx context.Context, admin client.Client, rendered string) {
	test.Helper()
	objects, err := installation.Documents([]byte(rendered))
	if err != nil {
		test.Fatal(err)
	}
	for _, object := range objects {
		mapping, err := admin.RESTMapper().RESTMapping(object.GroupVersionKind().GroupKind(), object.GroupVersionKind().Version)
		if err != nil {
			test.Fatal(err)
		}
		if mapping.Scope.Name() == meta.RESTScopeNameNamespace && object.GetNamespace() == "" {
			object.SetNamespace("control")
		}
		helmOwned(object)
		if err := admin.Create(ctx, object); err != nil && !apierrors.IsAlreadyExists(err) {
			test.Fatalf("install %s %s: %v", object.GetKind(), object.GetName(), err)
		}
	}
}

func TestUpgradeEligibility(test *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		test.Skip("KUBEBUILDER_ASSETS is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	definitions := []*apiextensionsv1.CustomResourceDefinition{
		customResource("cilium.io", "ciliumnetworkpolicies", "CiliumNetworkPolicy", apiextensionsv1.NamespaceScoped),
		customResource("cilium.io", "ciliumclusterwidenetworkpolicies", "CiliumClusterwideNetworkPolicy", apiextensionsv1.ClusterScoped),
		customResource("cert-manager.io", "certificates", "Certificate", apiextensionsv1.NamespaceScoped),
		customResource("cert-manager.io", "issuers", "Issuer", apiextensionsv1.NamespaceScoped),
	}
	api := startActivationAPI(test, ctx, definitions,
		"--set", "admissionGuard.stdioIsolationProfile=cilium", "--set", "networkPolicy.enabled=true",
		"--set", "networkPolicy.ciliumHostProbeIngress=true", "--set", "networkPolicy.ciliumApiServerEgress=true",
		"--set", "migrations.retainCompletedJobs=true")
	admin, candidate := api.admin, api.candidate
	installRelease(test, ctx, admin, api.rendered)
	currentChart := packagedChart(test, "0.1.0-rc.5")
	options := activation.ActivationOptions{
		Approval: client.ObjectKey{Namespace: "authority", Name: "fresh-authorized"}, Endpoint: api.config.Host, ServerVersion: "v1.30.3",
		ChartSHA256: fmt.Sprintf("%x", sha256.Sum256(currentChart)), ToolVersion: "test-only", Replicas: 1, WritersFrozen: true,
	}
	target, err := candidate.Snapshot(ctx, admin, options.Endpoint, options.ServerVersion, options.ChartSHA256, options.ToolVersion, "authority", 1)
	if err != nil {
		test.Fatal(err)
	}
	authorizeInstaller(test, ctx, admin, target, "fresh-claim", "fresh", activation.FreshApprovalVersion, options.Approval.Name)
	if audit, err := candidate.ActivateFresh(ctx, reportRollouts(admin), api.config, options); err != nil || audit.Stage != "active" {
		test.Fatalf("fresh activation: %+v %v", audit, err)
	}

	runtime := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "agent-runtime", OwnerReferences: []metav1.OwnerReference{{APIVersion: "kognition.dev/v1alpha1", Kind: "AgentInstance", Name: "agent", UID: "agent-uid", Controller: ptr.To(true)}}},
		Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "agent"}}, Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "agent"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "example.test/agent"}}},
		}},
	}
	if err := admin.Create(ctx, runtime); err != nil {
		test.Fatal(err)
	}
	for name, owners := range map[string][]metav1.OwnerReference{
		"agent-runtime-pod": {{APIVersion: "apps/v1", Kind: "Deployment", Name: runtime.Name, UID: runtime.UID, Controller: ptr.To(true)}},
		"operator-pod":      nil,
	} {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: name, OwnerReferences: owners}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.test/app"}}}}
		if err := admin.Create(ctx, pod); err != nil {
			test.Fatal(err)
		}
	}
	state := installation.UpgradeState{
		Release: "security-test", AuthorityNamespace: "authority", RetainWorkloads: true, DeployedStatus: "deployed",
		CurrentChart: currentChart, CurrentManifest: []byte(api.rendered), DeployedManifest: []byte(api.rendered),
		NextChart: packagedChart(test, "0.1.0"), NextManifest: []byte(api.rendered),
	}
	check := func(name, refusal string, state installation.UpgradeState) {
		test.Helper()
		_, err := installation.CheckUpgrade(ctx, admin, state)
		if refusal == "" && err != nil || refusal != "" && (err == nil || !strings.Contains(err.Error(), refusal)) {
			test.Errorf("%s: error = %v, want refusal %q", name, err, refusal)
		}
	}
	workloads := []installation.Workload{
		{Namespace: "tenant", Kind: "Deployment", Name: "agent-runtime", Owner: "AgentInstance/agent", Kognition: true},
		{Namespace: "tenant", Kind: "Pod", Name: "operator-pod"},
	}
	eligible, err := installation.CheckUpgrade(ctx, admin, state)
	if err != nil {
		test.Fatalf("unchanged installation refused: %v", err)
	}
	if !slices.Equal(eligible.Workloads, workloads) {
		test.Errorf("workloads = %+v", eligible.Workloads)
	}
	unconfirmed := state
	unconfirmed.RetainWorkloads = false
	listed, err := installation.CheckUpgrade(ctx, admin, unconfirmed)
	if !errors.Is(err, installation.ErrWorkloadsNotConfirmed) || !slices.Equal(listed.Workloads, workloads) {
		test.Errorf("unconfirmed workloads: %+v %v", listed.Workloads, err)
	}

	failed := state
	failed.DeployedStatus = "failed"
	check("failed release", "not deployed", failed)
	same := state
	same.NextChart = currentChart
	check("same version", "not newer", same)
	otherChart := state
	otherChart.CurrentChart = packagedChart(test, "0.1.0-rc.4")
	check("another current chart", "current chart differs", otherChart)
	upgraded := state
	upgraded.DeployedManifest = []byte(strings.Replace(api.rendered, `"cpu":"100m"`, `"cpu":"101m"`, 1))
	if bytes.Equal(upgraded.DeployedManifest, state.DeployedManifest) {
		test.Fatal("deployed manifest was not changed")
	}
	check("plain helm upgrade", "upgraded or rolled back", upgraded)

	// Live changes since activation. Each is undone before the next.
	change := func(name, refusal string, object client.Object, mutate func()) {
		test.Helper()
		if err := admin.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
			test.Fatal(err)
		}
		original, ok := object.DeepCopyObject().(client.Object)
		if !ok {
			test.Fatal("invalid copy")
		}
		mutate()
		if err := admin.Update(ctx, object); err != nil {
			test.Fatalf("%s: %v", name, err)
		}
		check(name, refusal, state)
		original.SetResourceVersion(object.GetResourceVersion())
		if err := admin.Update(ctx, original); err != nil {
			test.Fatalf("restore %s: %v", name, err)
		}
	}
	gateway := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "control", Name: "security-test-kognition-tool-gateway"}}
	change("gateway changed", "Deployment control/"+gateway.Name, gateway, func() {
		gateway.Spec.Template.Spec.Containers[0].Args = append(gateway.Spec.Template.Spec.Containers[0].Args, "--changed")
	})
	change("gateway replicas", "", gateway, func() { gateway.Spec.Replicas = ptr.To(int32(3)) })
	migrations := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "control", Name: "security-test-kognition-migrations"}}
	change("config changed", "ConfigMap control/"+migrations.Name, migrations, func() { migrations.Data["999_extra.sql"] = "SELECT 1;" })
	secrets := &corev1.SecretList{}
	if err := admin.List(ctx, secrets, client.InNamespace("control")); err != nil || len(secrets.Items) == 0 {
		test.Fatalf("release Secrets: %d %v", len(secrets.Items), err)
	}
	rotated := &secrets.Items[0]
	change("rotated Secret", "", rotated, func() { rotated.Data = map[string][]byte{"rotated": []byte("value")} })
	// Labels and annotations matter: they can aggregate a role or reconfigure a Service.
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "kognition-data-reader"}}
	change("aggregated role", "ClusterRole /"+role.Name, role, func() {
		role.Labels["rbac.authorization.k8s.io/aggregate-to-view"] = "true"
	})
	gatewayService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "control", Name: gateway.Name}}
	change("annotated Service", "Service control/"+gatewayService.Name, gatewayService, func() {
		gatewayService.Annotations = map[string]string{"service.beta.kubernetes.io/azure-load-balancer-internal": "false"}
	})
	change("finalizer on a ClusterIP Service", "labels, annotations or finalizers", gatewayService, func() {
		gatewayService.Finalizers = []string{"service.kubernetes.io/load-balancer-cleanup"}
	})
	change("Helm ownership", "", gateway, func() {
		gateway.Annotations = map[string]string{"meta.helm.sh/release-name": "security-test", "meta.helm.sh/release-namespace": "control", "deployment.kubernetes.io/revision": "2"}
	})
	change("another release's ownership", "labels, annotations or finalizers", gateway, func() {
		gateway.Annotations = map[string]string{"meta.helm.sh/release-name": "other"}
	})

	// The guard and resource admission may be scaled, but not to zero or changed otherwise.
	scalable := 0
	for _, evidence := range target.Objects {
		if evidence.Kind != "Deployment" || evidence.Name == target.Deployment {
			continue
		}
		scalable++
		scaled := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: evidence.Namespace, Name: evidence.Name}}
		change("scaled "+evidence.Name, "", scaled, func() { scaled.Spec.Replicas = ptr.To(int32(3)) })
		change("stopped "+evidence.Name, "has no replicas", scaled, func() { scaled.Spec.Replicas = ptr.To(int32(0)) })
		change("changed and scaled "+evidence.Name, "changed beyond its replica count", scaled, func() {
			scaled.Spec.Replicas = ptr.To(int32(3))
			scaled.Spec.Template.Spec.Containers[0].Args = append(scaled.Spec.Template.Spec.Containers[0].Args, "--changed")
		})
	}
	if scalable == 0 {
		test.Fatal("no admission Deployment was recorded")
	}
	// Scaling there and back leaves a later generation, which is no change either.
	check("restored admission", "", state)

	extra := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "extra"}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "extra"}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: "control", Name: api.manifest.Controller}}}
	if err := admin.Create(ctx, extra); err != nil {
		test.Fatal(err)
	}
	check("extra controller grant", "unexpected controller RoleBinding", state)
	if err := admin.Delete(ctx, extra); err != nil {
		test.Fatal(err)
	}

	// cert-manager renews the serving certificate and rewrites the webhook CA bundle.
	webhooks := &unstructured.UnstructuredList{}
	webhooks.SetAPIVersion("admissionregistration.k8s.io/v1")
	webhooks.SetKind("MutatingWebhookConfigurationList")
	if err := admin.List(ctx, webhooks); err != nil || len(webhooks.Items) != 1 {
		test.Fatalf("mutating webhooks: %d %v", len(webhooks.Items), err)
	}
	service := "security-test-kognition-webhook.control.svc"
	certificate, key := servingCertificate(test, service)
	foreign, _ := servingCertificate(test, service)
	serving := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "control", Name: "security-test-kognition-webhook-tls"}, Type: corev1.SecretTypeTLS, Data: map[string][]byte{corev1.TLSCertKey: certificate, corev1.TLSPrivateKeyKey: key, "ca.crt": certificate}}
	if err := admin.Create(ctx, serving); err != nil {
		test.Fatal(err)
	}
	setBundle := func(bundle []byte, labels map[string]string) {
		test.Helper()
		configuration := webhooks.Items[0].DeepCopy()
		if err := admin.Get(ctx, client.ObjectKeyFromObject(configuration), configuration); err != nil {
			test.Fatal(err)
		}
		entries, _, err := unstructured.NestedSlice(configuration.Object, "webhooks")
		if err != nil {
			test.Fatal(err)
		}
		for _, entry := range entries {
			if err := unstructured.SetNestedField(entry.(map[string]interface{}), base64.StdEncoding.EncodeToString(bundle), "clientConfig", "caBundle"); err != nil {
				test.Fatal(err)
			}
		}
		if err := unstructured.SetNestedSlice(configuration.Object, entries, "webhooks"); err != nil {
			test.Fatal(err)
		}
		if labels != nil {
			configuration.SetLabels(labels)
		}
		if err := admin.Update(ctx, configuration); err != nil {
			test.Fatal(err)
		}
	}
	setBundle(certificate, nil)
	check("renewed webhook CA", "", state)
	setBundle(foreign, nil)
	check("foreign webhook CA", "not the CA of the serving certificate", state)
	setBundle(append(slices.Clone(certificate), foreign...), nil)
	check("extra webhook CA", "not the CA of the serving certificate", state)
	// The Secret's data is not compared, so holding the extra CA there too must not make it trusted.
	setAuthority := func(authority []byte) {
		test.Helper()
		if err := admin.Get(ctx, client.ObjectKeyFromObject(serving), serving); err != nil {
			test.Fatal(err)
		}
		serving.Data["ca.crt"] = authority
		if err := admin.Update(ctx, serving); err != nil {
			test.Fatal(err)
		}
	}
	setAuthority(append(slices.Clone(certificate), foreign...))
	check("extra CA in the bundle and the Secret", "does not verify the serving certificate", state)
	setAuthority(certificate)
	setBundle(certificate, map[string]string{"changed": "true"})
	check("relabelled webhook", "metadata changed", state)
	setBundle(certificate, webhooks.Items[0].GetLabels())
	check("restored webhook", "", state)

	if _, err := candidate.RetireForUpgrade(ctx, reportRollouts(admin), "authority", true); err != nil {
		test.Fatal(err)
	}
	check("retired installation", "activation journal", state)
}
