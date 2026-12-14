// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Package installretire retires an installation's RuntimeApproval replay fence at uninstall.
//
// A RuntimeApprovalTombstone is kept for ninety days because it answers a replayed invocation, and it can
// do that only while the binding key that signed it is retained. While the installation lives that fence
// must hold. At uninstall the controller that would release it is gone, so the tombstones, their quota
// tickets, the namespace and the CRDs stay Terminating for ninety days.
//
// The fence has no purpose once the keys are destroyed and nothing that can create a RuntimeApproval is
// running, so the order here is the safety argument: refuse while any workload still uses the keys, record
// the intent, destroy the keys, check that they stay destroyed, and only then release the retention
// finalizers. Releasing is never done first, and a live RuntimeApproval is never touched, because its
// decision evidence may not be delivered yet.
package installretire

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

const (
	// DefaultControlNamespace is where the chart installs the controller, the gateways and the key Secret.
	DefaultControlNamespace = "kognition-system"
	// DefaultKeySecret is the runtime-auth Secret of a release named kognition.
	DefaultKeySecret = "kognition-runtime-auth"

	helmReleaseAnnotation = "meta.helm.sh/release-name"
	managedByLabel        = "app.kubernetes.io/managed-by"
	conflictRetries       = 5
	pageSize              = 500
	eventReason           = "RuntimeApprovalsRetired"
	eventFailedReason     = "RuntimeApprovalsRetirementFailed"
)

var (
	tombstonesResource   = schema.GroupVersionResource{Group: "kognition.dev", Version: "v1alpha1", Resource: "runtimeapprovaltombstones"}
	quotaTicketsResource = schema.GroupVersionResource{Group: "kognition.dev", Version: "v1alpha1", Resource: "runtimeapprovalquotatickets"}
	approvalsResource    = schema.GroupVersionResource{Group: "kognition.dev", Version: "v1alpha1", Resource: "runtimeapprovals"}
)

var (
	// ErrBlocked means a precondition does not hold. Nothing was changed.
	ErrBlocked = errors.New("the installation cannot be retired yet")
	// ErrNotConfirmed means the confirmation does not name the cluster this would run against.
	ErrNotConfirmed = errors.New("retirement not confirmed")
	// ErrKeysReturned means the key Secret or Lease reappeared after it was deleted, for example from an
	// external secret source, so the fence cannot be released.
	ErrKeysReturned = errors.New("the runtime binding keys came back after they were destroyed")
	// ErrKeysInUse means a workload that reads the keys appeared after the check that none did.
	ErrKeysInUse = errors.New("a workload started using the runtime binding keys after they were checked")
)

type Phase string

const (
	PhasePlan      Phase = "plan"
	PhaseIntent    Phase = "intent"
	PhaseCompleted Phase = "completed"
	PhaseFailed    Phase = "failed"
)

type Action string

const (
	ActionAbsent     Action = "absent"
	ActionWillDelete Action = "will-delete"
	ActionDeleted    Action = "deleted"
)

// Options say what to retire and whether to do it.
type Options struct {
	// ControlNamespace holds the key Secret, the key-state Lease and the workloads that read them.
	ControlNamespace string
	// KeySecret is the runtime-auth Secret that holds the key ring.
	KeySecret string
	// Execute changes the cluster. Without it only a plan is made.
	Execute bool
	// Confirm must equal the kube context the command runs against.
	Confirm string
	// Settle is how long to wait before checking that the destroyed keys stay destroyed.
	Settle time.Duration
}

// Cluster identifies where the command runs, for the confirmation and the record.
type Cluster struct {
	Context string `json:"context"`
	Server  string `json:"server,omitempty"`
}

// Object is the key Secret or the key-state Lease.
type Object struct {
	Name   string `json:"name"`
	UID    string `json:"uid,omitempty"`
	Action Action `json:"action"`
}

// Released counts what was found and what was released.
type Released struct {
	Found           int      `json:"found"`
	Released        []string `json:"released,omitempty"`
	AlreadyReleased int      `json:"alreadyReleased"`
	Failed          []string `json:"failed,omitempty"`
}

// Report is the plan, the record of intent and the outcome.
type Report struct {
	Phase            Phase    `json:"phase"`
	Executed         bool     `json:"executed"`
	StartedAt        string   `json:"startedAt"`
	FinishedAt       string   `json:"finishedAt,omitempty"`
	Actor            string   `json:"actor"`
	Cluster          Cluster  `json:"cluster"`
	ControlNamespace string   `json:"controlNamespace"`
	KeySecret        Object   `json:"keySecret"`
	BindingKeysLease Object   `json:"bindingKeysLease"`
	Tombstones       Released `json:"tombstones"`
	QuotaTickets     Released `json:"quotaTickets"`
	// ApprovalsHeld are live RuntimeApprovals left as they are: their decision evidence may not be delivered.
	ApprovalsHeld int      `json:"approvalsHeld"`
	Blockers      []string `json:"blockers,omitempty"`
	Warnings      []string `json:"warnings,omitempty"`
	Error         string   `json:"error,omitempty"`
}

// Audit stores the intent before anything changes, and the outcome after.
type Audit interface {
	Write(*Report) error
}

// Retirer retires an installation's runtime approval fence.
type Retirer struct {
	Core    kubernetes.Interface
	Dynamic dynamic.Interface
	Cluster Cluster
	Audit   Audit
	Now     func() time.Time
	Sleep   func(time.Duration)
}

type reference struct{ namespace, name string }

func (r reference) String() string { return r.namespace + "/" + r.name }

type inventory struct {
	tombstones []reference
	tickets    []reference
}

func (r *Retirer) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

func (r *Retirer) sleep(duration time.Duration) {
	if r.Sleep != nil {
		r.Sleep(duration)
		return
	}
	time.Sleep(duration)
}

// Run plans or performs the retirement. The report is returned with an error too, so a refusal can say why.
func (r *Retirer) Run(ctx context.Context, options Options) (*Report, error) {
	if options.ControlNamespace == "" || options.KeySecret == "" {
		return nil, errors.New("a control namespace and a key Secret name are required")
	}
	report := &Report{
		Phase: PhasePlan, Executed: options.Execute, StartedAt: r.now().Format(time.RFC3339),
		Cluster: r.Cluster, ControlNamespace: options.ControlNamespace,
		KeySecret:        Object{Name: options.KeySecret, Action: ActionAbsent},
		BindingKeysLease: Object{Name: runtimeapproval.BindingKeysLeaseName, Action: ActionAbsent},
	}
	if options.Execute && (r.Cluster.Context == "" || options.Confirm != r.Cluster.Context) {
		return report, fmt.Errorf("%w: pass --confirm %q to run against this cluster", ErrNotConfirmed, r.Cluster.Context)
	}
	report.Actor = r.actor(ctx)

	found, err := r.inspect(ctx, options, report)
	if err != nil {
		return report, r.fail(ctx, options, report, fmt.Errorf("inspect the installation: %w", err), false)
	}
	if len(report.Blockers) > 0 {
		return report, fmt.Errorf("%w: %s", ErrBlocked, strings.Join(report.Blockers, "; "))
	}
	if !options.Execute {
		return report, nil
	}

	report.Phase = PhaseIntent
	if r.Audit == nil {
		return report, errors.New("an audit record is required before anything is changed")
	}
	if err := r.Audit.Write(report); err != nil {
		return report, fmt.Errorf("record the intent before changing anything: %w", err)
	}
	if err := r.destroyKeys(ctx, options, report); err != nil {
		return report, r.fail(ctx, options, report, err, true)
	}
	failures := r.releaseAll(ctx, report, found)
	if len(failures) > 0 {
		return report, r.fail(ctx, options, report, fmt.Errorf("could not release %d object(s): %s", len(failures), strings.Join(failures, "; ")), true)
	}
	report.Phase = PhaseCompleted
	r.finish(ctx, options, report, eventReason, corev1.EventTypeNormal)
	return report, nil
}

func (r *Retirer) actor(ctx context.Context) string {
	review, err := r.Core.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil || review.Status.UserInfo.Username == "" {
		return "unknown"
	}
	return review.Status.UserInfo.Username
}

type permission struct{ verb, group, resource, namespace string }

func (p permission) describe() string {
	where := "in any namespace"
	if p.namespace != "" {
		where = "in namespace " + p.namespace
	}
	return fmt.Sprintf("you may not %s %s %s", p.verb, p.resource, where)
}

func permissions(namespace string) []permission {
	var needed []permission
	for _, verb := range []string{"get", "delete"} {
		needed = append(needed, permission{verb, "", "secrets", namespace}, permission{verb, "coordination.k8s.io", "leases", namespace})
	}
	// Workloads are looked for in every namespace, and so are Leases: a wrong --control-namespace must not
	// look like an installation with nothing to protect.
	needed = append(needed, permission{"list", "", "secrets", namespace}, permission{"list", "coordination.k8s.io", "leases", ""},
		permission{"list", "", "pods", ""},
		permission{"list", "apps", "deployments", ""}, permission{"list", "apps", "statefulsets", ""},
		permission{"list", "apps", "daemonsets", ""}, permission{"list", "batch", "cronjobs", ""})
	for _, resource := range []string{"runtimeapprovaltombstones", "runtimeapprovalquotatickets"} {
		for _, verb := range []string{"list", "get", "update"} {
			needed = append(needed, permission{verb, "kognition.dev", resource, ""})
		}
	}
	return append(needed, permission{"list", "kognition.dev", "runtimeapprovals", ""})
}

// inspect reads everything the plan and the preconditions need, and changes nothing.
func (r *Retirer) inspect(ctx context.Context, options Options, report *Report) (*inventory, error) {
	for _, needed := range permissions(options.ControlNamespace) {
		review, err := r.Core.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: needed.verb, Group: needed.group, Resource: needed.resource, Namespace: needed.namespace},
		}}, metav1.CreateOptions{})
		if err != nil {
			return nil, fmt.Errorf("check whether you may %s %s: %w", needed.verb, needed.resource, err)
		}
		if !review.Status.Allowed {
			report.Blockers = append(report.Blockers, needed.describe())
		}
	}
	if len(report.Blockers) > 0 {
		return nil, nil
	}

	blockers, err := r.consumers(ctx, options)
	if err != nil {
		return nil, err
	}
	report.Blockers = append(report.Blockers, blockers...)

	secret, err := r.Core.CoreV1().Secrets(options.ControlNamespace).Get(ctx, options.KeySecret, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return nil, fmt.Errorf("read Secret %s: %w", options.KeySecret, err)
	default:
		report.KeySecret.UID, report.KeySecret.Action = string(secret.UID), ActionWillDelete
		report.Blockers = append(report.Blockers, checkKeySecret(secret)...)
	}
	lease, err := r.Core.CoordinationV1().Leases(options.ControlNamespace).Get(ctx, runtimeapproval.BindingKeysLeaseName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return nil, fmt.Errorf("read Lease %s: %w", runtimeapproval.BindingKeysLeaseName, err)
	default:
		report.BindingKeysLease.UID, report.BindingKeysLease.Action = string(lease.UID), ActionWillDelete
		if lease.Labels[managedByLabel] != "kognition" {
			report.Blockers = append(report.Blockers, fmt.Sprintf("Lease %s is not owned by Kognition (label %s)", lease.Name, managedByLabel))
		}
	}
	more, err := r.misplaced(ctx, options)
	if err != nil {
		return nil, err
	}
	report.Blockers = append(report.Blockers, more...)

	found := &inventory{}
	if found.tombstones, report.Tombstones, err = r.survey(ctx, tombstonesResource, k8s.RuntimeApprovalRetentionFinalizer); err != nil {
		return nil, err
	}
	if found.tickets, report.QuotaTickets, err = r.survey(ctx, quotaTicketsResource, k8s.RuntimeApprovalQuotaTicketRetirementFinalizer); err != nil {
		return nil, err
	}
	live, err := r.list(ctx, approvalsResource)
	if err != nil {
		return nil, err
	}
	for i := range live {
		if hasFinalizer(&live[i], k8s.RuntimeApprovalCompactionFinalizer) {
			report.ApprovalsHeld++
		}
	}
	return found, nil
}

func checkKeySecret(secret *corev1.Secret) []string {
	var blockers []string
	if _, ok := secret.Data[runtimeapproval.BindingKeysSecretKey]; !ok {
		blockers = append(blockers, fmt.Sprintf("Secret %s holds no %s, so it is not the key Secret (check --key-secret)", secret.Name, runtimeapproval.BindingKeysSecretKey))
	}
	if release := secret.Annotations[helmReleaseAnnotation]; release != "" {
		blockers = append(blockers, fmt.Sprintf("Secret %s belongs to Helm release %q: uninstall the release first", secret.Name, release))
	}
	for _, owner := range secret.OwnerReferences {
		blockers = append(blockers, fmt.Sprintf("Secret %s is owned by %s %s, which would recreate it: remove that source first", secret.Name, owner.Kind, owner.Name))
	}
	if marker := externalSourceMarker(secret); marker != "" {
		blockers = append(blockers, fmt.Sprintf("Secret %s is managed by an external source (%s) that would recreate it: remove that source first", secret.Name, marker))
	}
	return blockers
}

// externalSourcePrefixes mark a Secret that a GitOps tool or a secret operator reconciles. Such a source can
// recreate the Secret long after the settle check, and the command cannot see one that carries no marker.
var externalSourcePrefixes = []string{
	"kustomize.toolkit.fluxcd.io/", "helm.toolkit.fluxcd.io/", "argocd.argoproj.io/",
	"reconcile.external-secrets.io/", "sealedsecrets.bitnami.com/",
}

func externalSourceMarker(secret *corev1.Secret) string {
	for _, keys := range []map[string]string{secret.Labels, secret.Annotations} {
		for key := range keys {
			for _, prefix := range externalSourcePrefixes {
				if strings.HasPrefix(key, prefix) {
					return key
				}
			}
		}
	}
	return ""
}

// misplaced finds what a wrong --key-secret or --control-namespace would hide: a key ring in a Secret with
// another name, and the key-state Lease in another namespace. Without this an installation that was named
// wrongly looks like one with nothing to protect.
func (r *Retirer) misplaced(ctx context.Context, options Options) ([]string, error) {
	var blockers []string
	secrets, err := r.Core.CoreV1().Secrets(options.ControlNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list Secrets: %w", err)
	}
	for _, secret := range secrets.Items {
		if _, holds := secret.Data[runtimeapproval.BindingKeysSecretKey]; holds && secret.Name != options.KeySecret {
			blockers = append(blockers, fmt.Sprintf("Secret %s also holds %s: it is the key Secret if %s is not (check --key-secret); only the named Secret is destroyed", secret.Name, runtimeapproval.BindingKeysSecretKey, options.KeySecret))
		}
	}
	leases, err := r.Core.CoordinationV1().Leases(metav1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + runtimeapproval.BindingKeysLeaseName})
	if err != nil {
		return nil, fmt.Errorf("list Leases: %w", err)
	}
	for _, lease := range leases.Items {
		if lease.Name == runtimeapproval.BindingKeysLeaseName && lease.Namespace != options.ControlNamespace {
			blockers = append(blockers, fmt.Sprintf("the key-state Lease is in namespace %s, not %s (check --control-namespace)", lease.Namespace, options.ControlNamespace))
		}
	}
	return blockers, nil
}

// consumers names the workloads, in any namespace, that can still read the runtime binding keys: a workload
// that sets the key-ring environment variable whatever Secret it names, or that references the key Secret in
// the control namespace. The keys are read at start, so a running workload keeps them in memory after the
// Secret is gone. Looking in every namespace and by the variable is what makes a wrong --key-secret or
// --control-namespace a refusal and not a silent success.
func (r *Retirer) consumers(ctx context.Context, options Options) ([]string, error) {
	var blockers []string
	reads := func(spec corev1.PodSpec, namespace string) bool {
		return readsKeyRing(spec) || (namespace == options.ControlNamespace && usesSecret(spec, options.KeySecret))
	}
	use := func(kind, namespace, name string) {
		blockers = append(blockers, fmt.Sprintf("%s %s/%s still reads the runtime binding keys (Secret %s): stop it first, for example with helm uninstall", kind, namespace, name, options.KeySecret))
	}

	pods, err := r.Core.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed && reads(pod.Spec, pod.Namespace) {
			use("pod", pod.Namespace, pod.Name)
		}
	}
	deployments, err := r.Core.AppsV1().Deployments(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list deployments: %w", err)
	}
	for _, workload := range deployments.Items {
		if (workload.Spec.Replicas == nil || *workload.Spec.Replicas > 0) && reads(workload.Spec.Template.Spec, workload.Namespace) {
			use("deployment", workload.Namespace, workload.Name)
		}
	}
	statefulSets, err := r.Core.AppsV1().StatefulSets(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list statefulsets: %w", err)
	}
	for _, workload := range statefulSets.Items {
		if (workload.Spec.Replicas == nil || *workload.Spec.Replicas > 0) && reads(workload.Spec.Template.Spec, workload.Namespace) {
			use("statefulset", workload.Namespace, workload.Name)
		}
	}
	daemonSets, err := r.Core.AppsV1().DaemonSets(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list daemonsets: %w", err)
	}
	for _, workload := range daemonSets.Items {
		if reads(workload.Spec.Template.Spec, workload.Namespace) {
			use("daemonset", workload.Namespace, workload.Name)
		}
	}
	cronJobs, err := r.Core.BatchV1().CronJobs(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list cronjobs: %w", err)
	}
	for _, workload := range cronJobs.Items {
		if (workload.Spec.Suspend == nil || !*workload.Spec.Suspend) && reads(workload.Spec.JobTemplate.Spec.Template.Spec, workload.Namespace) {
			use("cronjob", workload.Namespace, workload.Name)
		}
	}
	return blockers, nil
}

func containersOf(spec corev1.PodSpec) []corev1.Container {
	containers := append(append([]corev1.Container{}, spec.Containers...), spec.InitContainers...)
	for _, ephemeral := range spec.EphemeralContainers {
		containers = append(containers, corev1.Container{Env: ephemeral.Env, EnvFrom: ephemeral.EnvFrom})
	}
	return containers
}

// readsKeyRing is whether a container sets the variable every Kognition component reads its key ring from.
func readsKeyRing(spec corev1.PodSpec) bool {
	for _, container := range containersOf(spec) {
		for _, env := range container.Env {
			if env.Name == runtimeapproval.BindingKeysEnvironmentVariable {
				return true
			}
		}
	}
	return false
}

func usesSecret(spec corev1.PodSpec, name string) bool {
	for _, container := range containersOf(spec) {
		for _, env := range container.Env {
			if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil && env.ValueFrom.SecretKeyRef.Name == name {
				return true
			}
		}
		for _, from := range container.EnvFrom {
			if from.SecretRef != nil && from.SecretRef.Name == name {
				return true
			}
		}
	}
	for _, volume := range spec.Volumes {
		if volume.Secret != nil && volume.Secret.SecretName == name {
			return true
		}
		if volume.Projected != nil {
			for _, source := range volume.Projected.Sources {
				if source.Secret != nil && source.Secret.Name == name {
					return true
				}
			}
		}
	}
	return false
}

func hasFinalizer(object *unstructured.Unstructured, finalizer string) bool {
	for _, existing := range object.GetFinalizers() {
		if existing == finalizer {
			return true
		}
	}
	return false
}

// list reads every object of a kind in every namespace. A kind the cluster does not serve has none.
func (r *Retirer) list(ctx context.Context, resource schema.GroupVersionResource) ([]unstructured.Unstructured, error) {
	var items []unstructured.Unstructured
	token := ""
	for {
		page, err := r.Dynamic.Resource(resource).List(ctx, metav1.ListOptions{Limit: pageSize, Continue: token})
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", resource.Resource, err)
		}
		items = append(items, page.Items...)
		if token = page.GetContinue(); token == "" {
			return items, nil
		}
	}
}

func (r *Retirer) survey(ctx context.Context, resource schema.GroupVersionResource, finalizer string) ([]reference, Released, error) {
	items, err := r.list(ctx, resource)
	if err != nil {
		return nil, Released{}, err
	}
	summary := Released{Found: len(items)}
	references := make([]reference, 0, len(items))
	for i := range items {
		references = append(references, reference{items[i].GetNamespace(), items[i].GetName()})
		if !hasFinalizer(&items[i], finalizer) {
			summary.AlreadyReleased++
		}
	}
	return references, summary, nil
}

// destroyKeys deletes the key Secret and the key-state Lease, each only if it is still the object that was
// inspected, and then checks that neither comes back.
func (r *Retirer) destroyKeys(ctx context.Context, options Options, report *Report) error {
	namespace := options.ControlNamespace
	if report.KeySecret.UID != "" {
		uid := types.UID(report.KeySecret.UID)
		err := r.Core.CoreV1().Secrets(namespace).Delete(ctx, options.KeySecret, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete Secret %s: %w", options.KeySecret, err)
		}
		report.KeySecret.Action = ActionDeleted
	}
	if report.BindingKeysLease.UID != "" {
		uid := types.UID(report.BindingKeysLease.UID)
		err := r.Core.CoordinationV1().Leases(namespace).Delete(ctx, runtimeapproval.BindingKeysLeaseName, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete Lease %s: %w", runtimeapproval.BindingKeysLeaseName, err)
		}
		report.BindingKeysLease.Action = ActionDeleted
	}
	if options.Settle > 0 {
		r.sleep(options.Settle)
	}
	if _, err := r.Core.CoreV1().Secrets(namespace).Get(ctx, options.KeySecret, metav1.GetOptions{}); err == nil {
		return fmt.Errorf("%w: Secret %s exists again; remove whatever recreates it, then run this again", ErrKeysReturned, options.KeySecret)
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("check that Secret %s stays deleted: %w", options.KeySecret, err)
	}
	if _, err := r.Core.CoordinationV1().Leases(namespace).Get(ctx, runtimeapproval.BindingKeysLeaseName, metav1.GetOptions{}); err == nil {
		return fmt.Errorf("%w: Lease %s exists again", ErrKeysReturned, runtimeapproval.BindingKeysLeaseName)
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("check that Lease %s stays deleted: %w", runtimeapproval.BindingKeysLeaseName, err)
	}
	// A workload started after the first scan (a rollout, a scale-up, a CronJob) has already read the keys.
	started, err := r.consumers(ctx, options)
	if err != nil {
		return fmt.Errorf("check that no workload started using the keys: %w", err)
	}
	if len(started) > 0 {
		return fmt.Errorf("%w: %s", ErrKeysInUse, strings.Join(started, "; "))
	}
	return nil
}

func (r *Retirer) releaseAll(ctx context.Context, report *Report, found *inventory) []string {
	var failures []string
	report.Tombstones.AlreadyReleased, report.QuotaTickets.AlreadyReleased = 0, 0
	failures = append(failures, r.release(ctx, tombstonesResource, found.tombstones, k8s.RuntimeApprovalRetentionFinalizer, &report.Tombstones)...)
	failures = append(failures, r.release(ctx, quotaTicketsResource, found.tickets, k8s.RuntimeApprovalQuotaTicketRetirementFinalizer, &report.QuotaTickets)...)
	return failures
}

func (r *Retirer) release(ctx context.Context, resource schema.GroupVersionResource, items []reference, finalizer string, summary *Released) []string {
	var failures []string
	for _, item := range items {
		changed, err := r.removeFinalizer(ctx, resource, item, finalizer)
		switch {
		case err != nil:
			summary.Failed = append(summary.Failed, item.String())
			failures = append(failures, fmt.Sprintf("%s %s: %v", resource.Resource, item, err))
		case changed:
			summary.Released = append(summary.Released, item.String())
		default:
			summary.AlreadyReleased++
		}
	}
	return failures
}

// removeFinalizer removes one finalizer and no other, retrying when the object changed underneath.
func (r *Retirer) removeFinalizer(ctx context.Context, resource schema.GroupVersionResource, item reference, finalizer string) (bool, error) {
	client := r.Dynamic.Resource(resource).Namespace(item.namespace)
	var lastErr error
	for attempt := 0; attempt < conflictRetries; attempt++ {
		object, err := client.Get(ctx, item.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		kept := make([]string, 0, len(object.GetFinalizers()))
		for _, existing := range object.GetFinalizers() {
			if existing != finalizer {
				kept = append(kept, existing)
			}
		}
		if len(kept) == len(object.GetFinalizers()) {
			return false, nil
		}
		object.SetFinalizers(kept)
		if _, err := client.Update(ctx, object, metav1.UpdateOptions{}); err != nil {
			if apierrors.IsConflict(err) {
				lastErr = err
				continue
			}
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}
	return false, fmt.Errorf("still conflicting after %d attempts: %w", conflictRetries, lastErr)
}

// fail records a failed outcome. After keys were destroyed it is part of the audit trail; before, it is only
// the error.
func (r *Retirer) fail(ctx context.Context, options Options, report *Report, err error, changed bool) error {
	if !changed {
		report.Error = err.Error()
		return err
	}
	report.Phase, report.Error = PhaseFailed, err.Error()
	r.finish(ctx, options, report, eventFailedReason, corev1.EventTypeWarning)
	return err
}

// finish writes the outcome record and publishes an Event. Neither can undo what was done, so a failure of
// either is a warning on the report.
func (r *Retirer) finish(ctx context.Context, options Options, report *Report, reason, eventType string) {
	report.FinishedAt = r.now().Format(time.RFC3339)
	r.publishEvent(ctx, options, report, reason, eventType)
	if r.Audit != nil {
		if err := r.Audit.Write(report); err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("could not write the outcome record: %v", err))
		}
	}
}

func (r *Retirer) publishEvent(ctx context.Context, options Options, report *Report, reason, eventType string) {
	now := metav1.NewTime(r.now())
	message := fmt.Sprintf("runtime approval retention retired by %s: keys destroyed, %d tombstone(s) and %d quota ticket(s) released, %d live approval(s) left in place",
		report.Actor, len(report.Tombstones.Released), len(report.QuotaTickets.Released), report.ApprovalsHeld)
	if report.Error != "" {
		message += "; " + report.Error
	}
	event := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: fmt.Sprintf("kognition-runtime-approvals-retirement.%x", r.now().UnixNano()), Namespace: metav1.NamespaceDefault},
		InvolvedObject: corev1.ObjectReference{Kind: "Namespace", APIVersion: "v1", Name: options.ControlNamespace},
		Reason:         reason, Message: message, Type: eventType, Source: corev1.EventSource{Component: "kognitionctl"},
		FirstTimestamp: now, LastTimestamp: now, Count: 1,
	}
	if _, err := r.Core.CoreV1().Events(metav1.NamespaceDefault).Create(ctx, event, metav1.CreateOptions{}); err != nil {
		report.Warnings = append(report.Warnings, fmt.Sprintf("could not publish the Event: %v", err))
	}
}
