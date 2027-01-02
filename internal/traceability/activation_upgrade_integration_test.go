// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

package traceability

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kognition-ai/kognition/internal/k8s/activation"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

type activationAPI struct {
	config    *rest.Config
	admin     client.WithWatch
	manifest  activation.Manifest
	candidate activation.Candidate
	rendered  string
}

// startActivationAPI installs the rendered bootstrap (without controller grants) on a local API server, with the
// guard, webhooks and admission policies reported ready.
func startActivationAPI(test *testing.T, ctx context.Context, crds []*apiextensionsv1.CustomResourceDefinition, renderArgs ...string) activationAPI {
	test.Helper()
	environment := &envtest.Environment{CRDs: crds}
	environment.ControlPlane.GetAPIServer().Configure().Set("authorization-mode", "RBAC")
	config, err := environment.Start()
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() {
		if err := stopControllerEnvtest(environment); err != nil {
			test.Error(err)
		}
	})
	admin, err := client.NewWithWatch(config, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		test.Fatal(err)
	}
	for _, namespace := range []string{"control", "tenant", "authority"} {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}); err != nil {
			test.Fatal(err)
		}
	}
	var rendered strings.Builder
	var bootstrap []*unstructured.Unstructured
	digest := strings.Repeat("a", 64)
	for _, document := range renderControllerChart(test, append([]string{"--set", "k8sController.managedNamespaces[0]=tenant"}, renderArgs...)...) {
		object := &unstructured.Unstructured{}
		if err := object.UnmarshalJSON(document.Raw); err != nil {
			test.Fatal(err)
		}
		// The admission webhook of Kognition resources does not run here, so the default MemoryClass is left out.
		if object.GetKind() == "MemoryClass" {
			continue
		}
		if object.GetKind() == "Deployment" {
			containers, _, _ := unstructured.NestedSlice(object.Object, "spec", "template", "spec", "containers")
			for _, entry := range containers {
				entry.(map[string]interface{})["image"] = "example.test/fixture@sha256:" + digest
			}
			if err := unstructured.SetNestedSlice(object.Object, containers, "spec", "template", "spec", "containers"); err != nil {
				test.Fatal(err)
			}
		}
		encoded, err := object.MarshalJSON()
		if err != nil {
			test.Fatal(err)
		}
		rendered.WriteString("---\n")
		rendered.Write(encoded)
		rendered.WriteString("\n")
		if object.GetLabels()["app.kubernetes.io/component"] == "k8s-controller" && (object.GetKind() == "Role" || object.GetKind() == "ClusterRole" || object.GetKind() == "ServiceAccount" || object.GetKind() == "Deployment") {
			bootstrap = append(bootstrap, object)
		}
		component := object.GetLabels()["app.kubernetes.io/component"]
		if component == "resource-webhooks" || component == "webhook" {
			switch object.GetKind() {
			case "Deployment", "Service", "ServiceAccount", "Role", "ClusterRole", "RoleBinding", "ClusterRoleBinding", "NetworkPolicy", "ValidatingWebhookConfiguration", "MutatingWebhookConfiguration":
				bootstrap = append(bootstrap, object)
			}
		}
	}
	manifest, err := activation.Parse(strings.NewReader(rendered.String()))
	if err != nil {
		test.Fatal(err)
	}
	candidate, err := activation.ParseCandidate([]byte(rendered.String()), "security-test")
	if err != nil {
		test.Fatal(err)
	}
	certificateServer := httptest.NewTLSServer(nil)
	certificate := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificateServer.Certificate().Raw}))
	certificateServer.Close()
	for _, expected := range append(bootstrap, manifest.Objects...) {
		live := expected.DeepCopy()
		if live.GetKind() == "ValidatingWebhookConfiguration" || live.GetKind() == "MutatingWebhookConfiguration" {
			webhooks, _, _ := unstructured.NestedSlice(live.Object, "webhooks")
			for _, webhook := range webhooks {
				if err := unstructured.SetNestedField(webhook.(map[string]interface{}), certificate, "clientConfig", "caBundle"); err != nil {
					test.Fatal(err)
				}
			}
			if err := unstructured.SetNestedSlice(live.Object, webhooks, "webhooks"); err != nil {
				test.Fatal(err)
			}
		}
		if err := admin.Create(ctx, live); err != nil {
			test.Fatalf("create %s %s: %v", live.GetKind(), live.GetName(), err)
		}
		switch live.GetKind() {
		case "Deployment":
			replicas, _, _ := unstructured.NestedInt64(live.Object, "spec", "replicas")
			live.Object["status"] = map[string]interface{}{"observedGeneration": live.GetGeneration(), "replicas": replicas, "updatedReplicas": replicas, "readyReplicas": replicas, "availableReplicas": replicas}
		case "ValidatingAdmissionPolicy":
			live.Object["status"] = map[string]interface{}{"observedGeneration": live.GetGeneration(), "typeChecking": map[string]interface{}{}}
		default:
			continue
		}
		if err := admin.Status().Update(ctx, live); err != nil {
			test.Fatal(err)
		}
	}
	return activationAPI{config: config, admin: admin, manifest: manifest, candidate: candidate, rendered: rendered.String()}
}

// reportRollouts makes a scaled Deployment report the replicas it asks for, as its controller would.
func reportRollouts(admin client.WithWatch) client.WithWatch {
	return interceptor.NewClient(admin, interceptor.Funcs{Patch: func(ctx context.Context, delegate client.WithWatch, object client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if err := delegate.Patch(ctx, object, patch, opts...); err != nil {
			return err
		}
		live := &appsv1.Deployment{}
		if err := delegate.Get(ctx, client.ObjectKeyFromObject(object), live); err != nil {
			return err
		}
		replicas := *live.Spec.Replicas
		live.Status = appsv1.DeploymentStatus{ObservedGeneration: live.Generation, Replicas: replicas, UpdatedReplicas: replicas, ReadyReplicas: replicas, AvailableReplicas: replicas}
		return delegate.Status().Update(ctx, live)
	}})
}

// authorizeInstaller records a completed bootstrap claim and its installer authorization, as kognition-install
// would for the given operation.
func authorizeInstaller(test *testing.T, ctx context.Context, admin client.Client, target activation.ActivationTarget, claimName, mode, version, recordName string) {
	test.Helper()
	digest := strings.Repeat("a", 64)
	namespaces := map[string]string{}
	for _, object := range target.Objects {
		if object.APIVersion == "v1" && object.Kind == "Namespace" {
			namespaces[object.Name] = object.UID
		}
	}
	claim := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "authority", Name: claimName}, Data: map[string]string{
		"version": "1", "mode": mode, "planSHA256": digest, "clusterUID": target.ClusterUID,
		"namespaceUID": namespaces["control"], "release": target.Release, "events": "claimed\nverified-inactive\n",
	}}
	if err := admin.Create(ctx, claim); err != nil {
		test.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Second)
	approval, err := json.Marshal(activation.Approval{Version: version, Approver: "kognition-install/" + mode, IssuedAt: now, ExpiresAt: now.Add(20 * time.Minute), Target: target})
	if err != nil {
		test.Fatal(err)
	}
	proof, err := json.Marshal(activation.FreshBootstrapEvidence{Version: version, ClaimName: claim.Name, ClaimUID: string(claim.UID), PlanSHA256: digest, NamespaceUIDs: namespaces})
	if err != nil {
		test.Fatal(err)
	}
	record := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "authority", Name: recordName}, Immutable: ptr.To(true), Data: map[string]string{"approval.json": string(approval), mode + "-bootstrap.json": string(proof)}}
	if err := admin.Create(ctx, record); err != nil {
		test.Fatal(err)
	}
}

// customResource is a minimal definition for an API whose objects are only stored here.
func customResource(group, plural, kind string, scope apiextensionsv1.ResourceScope) *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: plural + "." + group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: group, Scope: scope,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: plural, Singular: strings.ToLower(kind), Kind: kind, ListKind: kind + "List"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: map[string]string{"cilium.io": "v2", "cert-manager.io": "v1"}[group], Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: ptr.To(true)}},
			}},
		},
	}
}

func TestUpgradeActivationKeepsEnrolledWorkloads(test *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		test.Skip("KUBEBUILDER_ASSETS is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// Only the object is needed; Cilium itself is not part of this check.
	cilium := customResource("cilium.io", "ciliumnetworkpolicies", "CiliumNetworkPolicy", apiextensionsv1.NamespaceScoped)
	api := startActivationAPI(test, ctx, []*apiextensionsv1.CustomResourceDefinition{cilium}, "--set", "admissionGuard.stdioIsolationProfile=cilium")
	admin, candidate := api.admin, api.candidate
	cluster := reportRollouts(admin)
	digest := strings.Repeat("a", 64)
	workload := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "running-agent"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "example.test/agent@sha256:" + digest}}}}
	if err := admin.Create(ctx, workload); err != nil {
		test.Fatal(err)
	}
	options := activation.ActivationOptions{Approval: client.ObjectKey{Namespace: "authority", Name: "upgrade-authorized"}, Endpoint: api.config.Host, ServerVersion: "v1.30.3", ChartSHA256: digest, ToolVersion: "test-only", Replicas: 1, WritersFrozen: true}
	if _, err := candidate.Snapshot(ctx, admin, options.Endpoint, options.ServerVersion, options.ChartSHA256, options.ToolVersion, "authority", 1); err == nil {
		test.Fatal("strict activation accepted an enrolled workload")
	}
	target, err := candidate.SnapshotUpgrade(ctx, admin, options.Endpoint, options.ServerVersion, options.ChartSHA256, options.ToolVersion, "authority", 1)
	if err != nil {
		test.Fatal(err)
	}
	authorize := func(claimName, mode, version, recordName string) {
		test.Helper()
		authorizeInstaller(test, ctx, admin, target, claimName, mode, version, recordName)
	}
	// An enrolled workload keeps fresh activation out.
	strict := activation.ActivationOptions{Approval: client.ObjectKey{Namespace: "authority", Name: "fresh-authorized"}, Endpoint: api.config.Host, ServerVersion: "v1.30.3", ChartSHA256: digest, ToolVersion: "test-only", Replicas: 1, WritersFrozen: true}
	authorize("fresh-claim", "fresh", activation.FreshApprovalVersion, strict.Approval.Name)
	if _, err := candidate.ActivateFresh(ctx, cluster, api.config, strict); err == nil || !strings.Contains(err.Error(), "drain workload Pod") {
		test.Fatalf("fresh activation accepted an enrolled workload: %v", err)
	}

	authorize("upgrade-claim", "upgrade", activation.UpgradeApprovalVersion, options.Approval.Name)
	audit, err := candidate.ActivateUpgrade(ctx, cluster, api.config, options)
	if err != nil || audit.Stage != "active" {
		test.Fatalf("upgrade activation: %+v %v", audit, err)
	}
	retired, err := candidate.RetireForUpgrade(ctx, cluster, "authority", true)
	if err != nil || retired.Stage != "recovered-inactive" {
		test.Fatalf("retire for upgrade: %+v %v", retired, err)
	}
	// Manual recovery of an upgrade activation keeps the workloads too. The controller was scaled since the first
	// authorization, so the next one needs a new target.
	target, err = candidate.SnapshotUpgrade(ctx, admin, options.Endpoint, options.ServerVersion, options.ChartSHA256, options.ToolVersion, "authority", 1)
	if err != nil {
		test.Fatal(err)
	}
	options.Approval.Name = "second-upgrade-authorized"
	authorize("second-upgrade-claim", "upgrade", activation.UpgradeApprovalVersion, options.Approval.Name)
	if audit, err := candidate.ActivateUpgrade(ctx, cluster, api.config, options); err != nil || audit.Stage != "active" {
		test.Fatalf("second upgrade activation: %+v %v", audit, err)
	}
	recovered, err := candidate.Recover(ctx, cluster, options, true)
	if err != nil || recovered.Stage != "recovered-inactive" {
		test.Fatalf("recover upgrade activation: %+v %v", recovered, err)
	}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(workload), &corev1.Pod{}); err != nil {
		test.Fatalf("enrolled workload was removed: %v", err)
	}
}
