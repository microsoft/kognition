// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package installation

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/kognition-ai/kognition/internal/k8s/activation"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// UpgradeRun is one run of an upgrade (ADR-0037 steps 2 to 10). The caller prepared the release from renders of the
// installed and new charts, and applies it with Helm.
type UpgradeRun struct {
	Admin  client.Client
	Config *rest.Config
	// State is checked before anything changes. Its NextManifest is taken from Release.
	State   UpgradeState
	Release UpgradeRelease
	// ValuesSHA256, ServerVersion and ToolVersion identify the run in its journal and authorization.
	ValuesSHA256, ServerVersion, ToolVersion string
	// PreviousRevision is the deployed Helm revision, and Replicas the controller replicas to start.
	PreviousRevision int
	Replicas         int32
	// Apply upgrades the Helm release to Release.Reviewed.
	Apply func(context.Context) error
}

type upgradePreflight struct {
	current, next activation.Candidate
	currentSpec   activation.Manifest
	// nextSpec carries the upgrade drain rule.
	nextSpec    activation.Manifest
	definitions []*unstructured.Unstructured
	migrations  []ObjectRef
	key         client.ObjectKey
	record      upgradeRecord
}

// Run upgrades the installation. Nothing changes unless every condition holds; a failure after the controller is
// stopped leaves it stopped without bindings, and possibly platform services stopped.
func (run UpgradeRun) Run(ctx context.Context) (activation.Audit, error) {
	var audit activation.Audit
	checked, err := run.preflight(ctx)
	if err != nil {
		return audit, err
	}
	journal, err := claimUpgrade(ctx, run.Admin, checked.key, map[string]string{
		"clusterUID": checked.record.NamespaceUIDs["kube-system"], "namespaceUID": checked.record.NamespaceUIDs[checked.nextSpec.Namespace], "release": run.State.Release,
	}, checked.record)
	if err != nil {
		return audit, err
	}
	operations := &Kubernetes{Admin: run.Admin, Manifest: checked.currentSpec, Plan: Plan{Release: run.State.Release}}
	step := func(name string, action func() error) error {
		if err := journal.note(ctx, name+":pending"); err != nil {
			return err
		}
		if err := action(); err != nil {
			return errors.Join(fmt.Errorf("%s: %w; change nothing else and run the upgrade again to resume", name, err), journal.note(ctx, name+":failed"))
		}
		return journal.note(ctx, name+":complete")
	}
	for _, next := range []struct {
		name string
		run  func() error
	}{
		{"stop-controller", func() error {
			_, err := checked.current.RetireForUpgrade(ctx, run.Admin, run.State.AuthorityNamespace, true)
			return err
		}},
		{"stop-services", func() error { return stopDeployments(ctx, run.Admin, run.Release.Stopped) }},
		{"apply-definitions", func() error { return applyDefinitions(ctx, run.Admin, checked.definitions) }},
		{"remove-migration", func() error {
			if err := operations.remove(ctx, checked.migrations, func(ref ObjectRef, object *unstructured.Unstructured) error {
				return operations.completedMigration(ctx, ref, object, run.State.CurrentManifest, run.Release.Reviewed)
			}); err != nil {
				return err
			}
			return operations.migrationPodsGone(ctx, checked.migrations)
		}},
		{"apply-release", func() error {
			if err := VerifyKeptSecrets(ctx, run.Admin, run.Release.Secrets); err != nil {
				return err
			}
			if err := journal.note(ctx, fmt.Sprintf("helm-revision:%d", run.PreviousRevision+1)); err != nil {
				return err
			}
			return run.Apply(ctx)
		}},
		{"wait-migration", func() error {
			jobs, err := jobDocuments(run.Release.Reviewed)
			if err != nil {
				return err
			}
			return WaitForServices(ctx, run.Admin, jobs)
		}},
		{"start-services", func() error {
			if err := startDeployments(ctx, run.Admin, run.Release.Stopped); err != nil {
				return err
			}
			return WaitForServices(ctx, run.Admin, run.Release.Running)
		}},
		{"verify-admission", func() error {
			return waitForBootstrap(ctx, 2*time.Second, 2*time.Minute, func(ctx context.Context) error {
				return activation.VerifyDrained(ctx, run.Admin, checked.nextSpec)
			}, func(ctx context.Context) error {
				return activation.Verify(ctx, run.Admin, checked.nextSpec)
			})
		}},
	} {
		if err := ctx.Err(); err != nil {
			return audit, err
		}
		if err := step(next.name, next.run); err != nil {
			return audit, err
		}
	}
	// Activation requires a claim that ends verified-inactive.
	if err := journal.note(ctx, "verified-inactive"); err != nil {
		return audit, err
	}
	audit, err = run.activate(ctx, journal, checked)
	if err != nil {
		return audit, errors.Join(fmt.Errorf("activate: %w", err), journal.note(ctx, "activate:failed"))
	}
	return audit, journal.note(ctx, upgradeFinished)
}

// activate issues the upgrade authorization and starts the controller (steps 9 and 10).
func (run UpgradeRun) activate(ctx context.Context, journal *upgradeJournal, checked upgradePreflight) (activation.Audit, error) {
	var audit activation.Audit
	target, err := checked.next.SnapshotUpgrade(ctx, run.Admin, run.Config.Host, run.ServerVersion, checked.record.ChartSHA256, run.ToolVersion, run.State.AuthorityNamespace, run.Replicas)
	if err != nil {
		return audit, err
	}
	authorization, err := journal.authorize(ctx, target)
	if err != nil {
		return audit, err
	}
	return checked.next.ActivateUpgrade(ctx, run.Admin, run.Config, activation.ActivationOptions{
		Approval: client.ObjectKeyFromObject(authorization), Endpoint: run.Config.Host, ServerVersion: run.ServerVersion,
		ChartSHA256: target.ChartSHA256, ToolVersion: run.ToolVersion, Replicas: run.Replicas, WritersFrozen: true,
	})
}

// preflight checks everything that can be checked before anything changes.
func (run UpgradeRun) preflight(ctx context.Context) (upgradePreflight, error) {
	var result upgradePreflight
	if run.Admin == nil || run.Config == nil || run.Apply == nil || run.Replicas < 1 || run.Replicas > 100 || run.PreviousRevision < 1 {
		return result, errors.New("an upgrade run requires a client, 1-100 controller replicas, the deployed revision and a way to apply the release")
	}
	state := run.State
	state.NextManifest = run.Release.Reviewed
	eligibility, err := CheckUpgrade(ctx, run.Admin, state)
	if err != nil {
		return result, err
	}
	if result.current, result.currentSpec, err = parseRelease(state.CurrentManifest, state.Release); err != nil {
		return result, err
	}
	var next activation.Manifest
	if result.next, next, err = parseRelease(run.Release.Reviewed, state.Release); err != nil {
		return result, err
	}
	result.nextSpec = next.ForUpgrade()
	if result.definitions, err = chartDefinitions(state.NextChart); err != nil {
		return result, err
	}
	if err := checkDefinitions(ctx, run.Admin, result.definitions); err != nil {
		return result, err
	}
	operations := &Kubernetes{Admin: run.Admin, Manifest: result.currentSpec, Plan: Plan{Release: state.Release}}
	if result.migrations, err = operations.upgradeTransition(ctx, state.CurrentManifest, run.Release.Reviewed, result.definitions); err != nil {
		return result, err
	}
	namespaces := map[string]string{}
	for _, object := range eligibility.Audit.Approval.Target.Objects {
		if object.APIVersion == "v1" && object.Kind == "Namespace" {
			namespaces[object.Name] = object.UID
		}
	}
	result.key = upgradeJournalKey(state.AuthorityNamespace, namespaces["kube-system"], namespaces[result.currentSpec.Namespace], state.Release)
	stopped := map[string]int32{}
	for key, replicas := range run.Release.Stopped {
		stopped[key.String()] = replicas
	}
	digest := func(content []byte) string { return fmt.Sprintf("%x", sha256.Sum256(content)) }
	result.record = upgradeRecord{
		CurrentChartSHA256: digest(state.CurrentChart), CurrentManifestSHA256: digest(state.CurrentManifest),
		ChartSHA256: digest(state.NextChart), ValuesSHA256: run.ValuesSHA256, ManifestSHA256: digest(run.Release.Reviewed),
		PreviousRevision: run.PreviousRevision, NamespaceUIDs: namespaces, Stopped: stopped,
	}
	return result, nil
}

// upgradeTransition checks that the new release removes nothing but the completed migration Job, which it returns
// for removal, and adds no object that already exists.
func (operations *Kubernetes) upgradeTransition(ctx context.Context, previous, next []byte, definitions []*unstructured.Unstructured) ([]ObjectRef, error) {
	installed, err := operations.transitionDocuments(previous, definitions)
	if err != nil {
		return nil, err
	}
	wanted, err := operations.transitionDocuments(next, definitions)
	if err != nil {
		return nil, err
	}
	identity := func(object *unstructured.Unstructured) string {
		return releaseIdentity(object.GetAPIVersion(), object.GetKind(), object.GetNamespace(), object.GetName())
	}
	existing, kept := map[string]bool{}, map[string]bool{}
	for _, object := range installed {
		existing[identity(object)] = true
	}
	for _, object := range wanted {
		kept[identity(object)] = true
		if existing[identity(object)] {
			continue
		}
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(object.GroupVersionKind())
		err := operations.Admin.Get(ctx, client.ObjectKeyFromObject(object), live)
		if err == nil {
			return nil, fmt.Errorf("the new release adds %s %s, which already exists", object.GetKind(), client.ObjectKeyFromObject(object))
		}
		if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return nil, err
		}
	}
	var migrations []ObjectRef
	for _, object := range installed {
		if kept[identity(object)] {
			continue
		}
		if object.GetAPIVersion() != "batch/v1" || object.GetKind() != "Job" || object.GetLabels()["app.kubernetes.io/component"] != "migrations" {
			return nil, fmt.Errorf("the new release removes %s %s, which an upgrade does not cover", object.GetKind(), client.ObjectKeyFromObject(object))
		}
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(object.GroupVersionKind())
		if err := operations.Admin.Get(ctx, client.ObjectKeyFromObject(object), live); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return nil, err
		}
		digest, err := ObjectDigest(live)
		if err != nil {
			return nil, err
		}
		ref := ObjectRef{APIVersion: "batch/v1", Kind: "Job", Namespace: live.GetNamespace(), Name: live.GetName(), UID: string(live.GetUID()), SHA256: digest}
		if err := operations.completedMigration(ctx, ref, live, previous, next); err != nil {
			return nil, err
		}
		migrations = append(migrations, ref)
	}
	return migrations, nil
}

// transitionDocuments is releaseDocuments for a release that may use kinds its own CRDs add.
func (operations *Kubernetes) transitionDocuments(content []byte, definitions []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	objects, err := Documents(content)
	if err != nil {
		return nil, err
	}
	namespaced := map[string]bool{}
	for _, definition := range definitions {
		group, _, _ := unstructured.NestedString(definition.Object, "spec", "group")
		kind, _, _ := unstructured.NestedString(definition.Object, "spec", "names", "kind")
		scope, _, _ := unstructured.NestedString(definition.Object, "spec", "scope")
		namespaced[group+"/"+kind] = scope == "Namespaced"
	}
	for _, object := range objects {
		kind := object.GroupVersionKind()
		isNamespaced, found := namespaced[kind.Group+"/"+kind.Kind]
		if !found {
			mapping, err := operations.Admin.RESTMapper().RESTMapping(kind.GroupKind(), kind.Version)
			if err != nil {
				return nil, err
			}
			isNamespaced = mapping.Scope.Name() == meta.RESTScopeNameNamespace
		}
		if isNamespaced && object.GetNamespace() == "" {
			object.SetNamespace(operations.Manifest.Namespace)
		}
	}
	return objects, nil
}

func jobDocuments(content []byte) ([]byte, error) {
	objects, err := Documents(content)
	if err != nil {
		return nil, err
	}
	return encodeDocuments(slices.DeleteFunc(objects, func(object *unstructured.Unstructured) bool {
		return object.GetAPIVersion() != "batch/v1" || object.GetKind() != "Job"
	}))
}

// stopDeployments scales the platform Deployments to zero and waits until their Pods are gone, so that no service
// writes during the migration (step 4). A Deployment that the new release adds does not exist yet.
func stopDeployments(ctx context.Context, admin client.Client, stopped map[client.ObjectKey]int32) error {
	for key := range stopped {
		if err := scaleDeployment(ctx, admin, key, 0); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	var pending error
	err := wait.PollUntilContextTimeout(ctx, time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		for key := range stopped {
			deployment := &appsv1.Deployment{}
			if err := admin.Get(ctx, key, deployment); apierrors.IsNotFound(err) {
				continue
			} else if err != nil {
				return false, err
			}
			selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
			if err != nil {
				return false, err
			}
			pods := &corev1.PodList{}
			if err := admin.List(ctx, pods, client.InNamespace(key.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
				return false, err
			}
			running := slices.ContainsFunc(pods.Items, func(pod corev1.Pod) bool {
				// An evicted Pod stays, finished, and writes nothing.
				return pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed
			})
			if deployment.Status.ObservedGeneration < deployment.Generation || deployment.Status.Replicas != 0 || running {
				pending = fmt.Errorf("waiting for %s to stop", key)
				return false, nil
			}
		}
		pending = nil
		return true, nil
	})
	return errors.Join(err, pending)
}

func startDeployments(ctx context.Context, admin client.Client, stopped map[client.ObjectKey]int32) error {
	for key, replicas := range stopped {
		if err := scaleDeployment(ctx, admin, key, replicas); err != nil {
			return err
		}
	}
	return nil
}

func scaleDeployment(ctx context.Context, admin client.Client, key client.ObjectKey, replicas int32) error {
	deployment := &appsv1.Deployment{}
	if err := admin.Get(ctx, key, deployment); err != nil {
		return err
	}
	if deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == replicas {
		return nil
	}
	before := deployment.DeepCopy()
	deployment.Spec.Replicas = ptr.To(replicas)
	if err := admin.Patch(ctx, deployment, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("scale %s: %w", key, err)
	}
	return nil
}
