// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

package traceability

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kognition-ai/kognition/internal/k8s/activation"
	"github.com/kognition-ai/kognition/internal/k8s/installation"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// widgetDefinition renders a CRD of the chart that serves the given versions.
func widgetDefinition(versions ...string) string {
	entries := make([]string, len(versions))
	for index, name := range versions {
		entries[index] = fmt.Sprintf(`{"name":%q,"served":true,"storage":%t,"schema":{"openAPIV3Schema":{"type":"object"}}}`, name, index == 0)
	}
	return `{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":"widgets.upgrade.kognition.dev"},` +
		`"spec":{"group":"upgrade.kognition.dev","scope":"Namespaced","names":{"plural":"widgets","singular":"widget","kind":"Widget","listKind":"WidgetList"},` +
		`"versions":[` + strings.Join(entries, ",") + `]}}`
}

func completeJob(ctx context.Context, admin client.Client, key client.ObjectKey) error {
	job := &batchv1.Job{}
	if err := admin.Get(ctx, key, job); err != nil {
		return err
	}
	now := metav1.Now()
	job.Status = batchv1.JobStatus{StartTime: &now, CompletionTime: &now, Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
	return admin.Status().Update(ctx, job)
}

// helmApply stands in for `helm upgrade`: it applies the replica counts of the manifest and creates its new Jobs,
// which then complete.
func helmApply(admin client.Client, manifest []byte) func(context.Context) error {
	return func(ctx context.Context) error {
		objects, err := installation.Documents(manifest)
		if err != nil {
			return err
		}
		for _, object := range objects {
			switch object.GetKind() {
			case "Deployment":
				live := &appsv1.Deployment{}
				if err := admin.Get(ctx, client.ObjectKeyFromObject(object), live); err != nil {
					return err
				}
				replicas, _, err := unstructured.NestedInt64(object.Object, "spec", "replicas")
				if err != nil {
					return err
				}
				before := live.DeepCopy()
				live.Spec.Replicas = ptr.To(int32(replicas))
				if err := admin.Patch(ctx, live, client.MergeFrom(before)); err != nil {
					return err
				}
			case "Job":
				job := object.DeepCopy()
				helmOwned(job)
				if err := admin.Create(ctx, job); apierrors.IsAlreadyExists(err) {
					continue
				} else if err != nil {
					return err
				}
				if err := completeJob(ctx, admin, client.ObjectKeyFromObject(object)); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

func TestUpgradeRun(test *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		test.Skip("KUBEBUILDER_ASSETS is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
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
	admin := api.admin
	installRelease(test, ctx, admin, api.rendered)
	var jobPropagation []metav1.DeletionPropagation
	cluster := interceptor.NewClient(reportRollouts(admin), interceptor.Funcs{Delete: func(ctx context.Context, delegate client.WithWatch, object client.Object, opts ...client.DeleteOption) error {
		if object.GetObjectKind().GroupVersionKind().Kind == "Job" {
			options := (&client.DeleteOptions{}).ApplyOptions(opts)
			jobPropagation = append(jobPropagation, ptr.Deref(options.PropagationPolicy, ""))
		}
		return delegate.Delete(ctx, object, opts...)
	}})
	statefulSets := &appsv1.StatefulSetList{}
	if err := admin.List(ctx, statefulSets, client.InNamespace("control")); err != nil {
		test.Fatal(err)
	}
	for _, set := range statefulSets.Items {
		set.Status = appsv1.StatefulSetStatus{ObservedGeneration: set.Generation, Replicas: *set.Spec.Replicas, UpdatedReplicas: *set.Spec.Replicas, ReadyReplicas: *set.Spec.Replicas}
		if err := admin.Status().Update(ctx, &set); err != nil {
			test.Fatal(err)
		}
	}
	objects, err := installation.Documents([]byte(api.rendered))
	if err != nil {
		test.Fatal(err)
	}
	index := slices.IndexFunc(objects, func(object *unstructured.Unstructured) bool { return object.GetKind() == "Job" })
	if index < 0 {
		test.Fatal("no migration Job")
	}
	oldJob := client.ObjectKey{Namespace: "control", Name: objects[index].GetName()}
	if err := completeJob(ctx, admin, oldJob); err != nil {
		test.Fatal(err)
	}

	currentChart := packagedChartWith(test, "0.1.0-rc.5", map[string]string{"kognition/crds/widgets.yaml": widgetDefinition("v1")})
	options := activation.ActivationOptions{
		Approval: client.ObjectKey{Namespace: "authority", Name: "fresh-authorized"}, Endpoint: api.config.Host, ServerVersion: "v1.30.3",
		ChartSHA256: fmt.Sprintf("%x", sha256.Sum256(currentChart)), ToolVersion: "test-only", Replicas: 1, WritersFrozen: true,
	}
	target, err := api.candidate.Snapshot(ctx, admin, options.Endpoint, options.ServerVersion, options.ChartSHA256, options.ToolVersion, "authority", 1)
	if err != nil {
		test.Fatal(err)
	}
	authorizeInstaller(test, ctx, admin, target, "fresh-claim", "fresh", activation.FreshApprovalVersion, options.Approval.Name)
	if audit, err := api.candidate.ActivateFresh(ctx, cluster, api.config, options); err != nil || audit.Stage != "active" {
		test.Fatalf("fresh activation: %+v %v", audit, err)
	}
	if err := admin.Create(ctx, mustObject(test, widgetDefinition("v1"))); err != nil {
		test.Fatal(err)
	}
	widgets := mustObject(test, widgetDefinition("v1"))
	workload := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "running-agent"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "example.test/agent"}}}}
	if err := admin.Create(ctx, workload); err != nil {
		test.Fatal(err)
	}

	// The new release replaces the migration Job with one of another name.
	newJob := client.ObjectKey{Namespace: "control", Name: oldJob.Name[:strings.LastIndex(oldJob.Name, "-")] + "-0123456789ab"}
	next := strings.ReplaceAll(api.rendered, oldJob.Name, newJob.Name)
	prepare := func(current []byte, next string) installation.UpgradeRelease {
		test.Helper()
		release, err := installation.PrepareUpgradeRelease(ctx, admin, "security-test", installation.UpgradeRenders{Current: current, New: []byte(next), Again: []byte(next)})
		if err != nil {
			test.Fatal(err)
		}
		return release
	}
	run := func(currentChart, currentManifest, nextChart []byte, release installation.UpgradeRelease) (activation.Audit, error) {
		return installation.UpgradeRun{
			Admin: cluster, Config: api.config,
			State: installation.UpgradeState{
				Release: "security-test", AuthorityNamespace: "authority", RetainWorkloads: true, DeployedStatus: "deployed",
				CurrentChart: currentChart, CurrentManifest: currentManifest, DeployedManifest: currentManifest, NextChart: nextChart,
			},
			Release: release, ValuesSHA256: strings.Repeat("b", 64), ServerVersion: "v1.30.3", ToolVersion: "test-only",
			PreviousRevision: 1, Replicas: 1, Apply: helmApply(cluster, release.Reviewed),
		}.Run(ctx)
	}
	release := prepare([]byte(api.rendered), next)
	if len(release.Stopped) == 0 {
		test.Fatal("no platform Deployment is stopped")
	}
	journals := func(prefix string) []corev1.ConfigMap {
		test.Helper()
		records := &corev1.ConfigMapList{}
		if err := admin.List(ctx, records, client.InNamespace("authority")); err != nil {
			test.Fatal(err)
		}
		return slices.DeleteFunc(records.Items, func(record corev1.ConfigMap) bool { return !strings.HasPrefix(record.Name, prefix) })
	}
	controller := func() int32 {
		test.Helper()
		deployment := &appsv1.Deployment{}
		if err := admin.Get(ctx, client.ObjectKey{Namespace: "control", Name: api.manifest.Deployment}, deployment); err != nil {
			test.Fatal(err)
		}
		return *deployment.Spec.Replicas
	}

	// An evicted service Pod, which stays after it finished, does not hold up the upgrade.
	for key := range release.Stopped {
		deployment := &appsv1.Deployment{}
		if err := admin.Get(ctx, key, deployment); err != nil {
			test.Fatal(err)
		}
		evicted := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: "evicted", Labels: deployment.Spec.Selector.MatchLabels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.test/app"}}}}
		if err := admin.Create(ctx, evicted); err != nil {
			test.Fatal(err)
		}
		evicted.Status.Phase = corev1.PodFailed
		if err := admin.Status().Update(ctx, evicted); err != nil {
			test.Fatal(err)
		}
		break
	}

	// A CRD that stops serving a version is refused before anything changes.
	removing := packagedChartWith(test, "0.1.0", map[string]string{"kognition/crds/widgets.yaml": widgetDefinition("v2")})
	if _, err := run(currentChart, []byte(api.rendered), removing, release); err == nil || !strings.Contains(err.Error(), "stops serving") {
		test.Fatalf("removing a served version: %v", err)
	}
	if controller() != 1 || len(journals("kognition-upgrade-")) != 0 {
		test.Fatal("a refused upgrade changed the installation")
	}

	nextChart := packagedChartWith(test, "0.1.0", map[string]string{"kognition/crds/widgets.yaml": widgetDefinition("v1", "v2")})
	audit, err := run(currentChart, []byte(api.rendered), nextChart, release)
	if err != nil || audit.Stage != "active" || audit.Approval.Version != activation.UpgradeApprovalVersion {
		test.Fatalf("upgrade: %+v %v", audit, err)
	}
	if controller() != 1 {
		test.Errorf("controller replicas = %d", controller())
	}
	for key, replicas := range release.Stopped {
		deployment := &appsv1.Deployment{}
		if err := admin.Get(ctx, key, deployment); err != nil || *deployment.Spec.Replicas != replicas {
			test.Errorf("%s was not started again: %v", key, err)
		}
	}
	if err := admin.Get(ctx, oldJob, &batchv1.Job{}); !apierrors.IsNotFound(err) {
		test.Errorf("old migration Job: %v", err)
	}
	if !slices.Equal(jobPropagation, []metav1.DeletionPropagation{metav1.DeletePropagationBackground}) {
		test.Errorf("migration Job deletes = %v, want its Pods deleted with it", jobPropagation)
	}
	if err := admin.Get(ctx, newJob, &batchv1.Job{}); err != nil {
		test.Errorf("new migration Job: %v", err)
	}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(widgets), widgets); err != nil {
		test.Fatal(err)
	}
	if versions, _, _ := unstructured.NestedSlice(widgets.Object, "spec", "versions"); len(versions) != 2 {
		test.Errorf("widget versions: %v", versions)
	}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(workload), &corev1.Pod{}); err != nil {
		test.Errorf("the enrolled workload was removed: %v", err)
	}
	claims := journals("kognition-upgrade-")
	if len(claims) != 1 || !strings.HasSuffix(claims[0].Data["events"], "\nfinished\n") {
		test.Fatalf("upgrade journal: %v", claims)
	}

	// The next upgrade starts from the upgraded state and archives the finished journal.
	laterChart := packagedChartWith(test, "0.1.1", map[string]string{"kognition/crds/widgets.yaml": widgetDefinition("v1", "v2")})
	second := prepare(release.Reviewed, next)
	if audit, err := run(nextChart, release.Reviewed, laterChart, second); err != nil || audit.Stage != "active" {
		test.Fatalf("second upgrade: %+v %v", audit, err)
	}
	if len(journals("kognition-upgrade-history-")) != 1 {
		test.Error("the finished journal was not archived")
	}

	// A failed Helm upgrade leaves the controller stopped without bindings.
	third := prepare(second.Reviewed, next)
	failing := installation.UpgradeRun{
		Admin: cluster, Config: api.config,
		State: installation.UpgradeState{
			Release: "security-test", AuthorityNamespace: "authority", RetainWorkloads: true, DeployedStatus: "deployed",
			CurrentChart: laterChart, CurrentManifest: second.Reviewed, DeployedManifest: second.Reviewed,
			NextChart: packagedChartWith(test, "0.1.2", map[string]string{"kognition/crds/widgets.yaml": widgetDefinition("v1", "v2")}),
		},
		Release: third, ValuesSHA256: strings.Repeat("b", 64), ServerVersion: "v1.30.3", ToolVersion: "test-only",
		PreviousRevision: 3, Replicas: 1, Apply: func(context.Context) error { return errors.New("helm failed") },
	}
	if _, err := failing.Run(ctx); err == nil || !strings.Contains(err.Error(), "apply-release: helm failed") {
		test.Fatalf("failing Helm upgrade: %v", err)
	}
	if controller() != 0 {
		test.Error("the controller runs after a failed upgrade")
	}
	bindings := &rbacv1.RoleBindingList{}
	if err := admin.List(ctx, bindings, client.InNamespace("tenant")); err != nil {
		test.Fatal(err)
	}
	for _, binding := range bindings.Items {
		for _, subject := range binding.Subjects {
			if subject.Name == api.manifest.Controller {
				test.Errorf("controller binding %s remains", binding.Name)
			}
		}
	}
	if claims := journals("kognition-upgrade-"); !slices.ContainsFunc(claims, func(record corev1.ConfigMap) bool {
		return strings.Contains(record.Data["events"], "helm-revision:4\napply-release:failed\n")
	}) {
		test.Errorf("failed upgrade journal: %v", claims)
	}
}

func mustObject(test *testing.T, content string) *unstructured.Unstructured {
	test.Helper()
	objects, err := installation.Documents([]byte(content))
	if err != nil || len(objects) != 1 {
		test.Fatal(err)
	}
	return objects[0]
}
