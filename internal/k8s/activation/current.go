// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package activation

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// VerifyActive checks that the installation is still as its last activation left it: an active journal for this
// candidate's manifest, exactly the recorded controller grants and unchanged recorded objects. A webhook CA bundle
// that cert-manager renewed is accepted when it verifies the current serving certificate, and the guard and resource
// admission Deployments may have been scaled to another non-zero replica count. It changes nothing.
func (candidate Candidate) VerifyActive(ctx context.Context, admin client.Client, authorityNamespace string) (Audit, error) {
	var audit Audit
	if candidate.controller == nil {
		return audit, errors.New("a parsed candidate is required")
	}
	cluster := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: "kube-system"}, cluster); err != nil {
		return audit, err
	}
	journal := &corev1.ConfigMap{}
	key := installationKey(authorityNamespace, ActivationTarget{ClusterUID: string(cluster.UID), Namespace: candidate.manifest.Namespace, Controller: candidate.manifest.Controller})
	if err := admin.Get(ctx, key, journal); err != nil {
		return audit, fmt.Errorf("read the activation journal: %w", err)
	}
	if journal.UID == "" || journal.DeletionTimestamp != nil || len(journal.OwnerReferences) != 0 {
		return audit, errors.New("invalid installation journal")
	}
	if err := decodeStrict([]byte(journal.Data["audit.json"]), &audit); err != nil {
		return audit, err
	}
	if audit.Stage != "active" || audit.ResourceJournalVersion != 1 {
		return audit, fmt.Errorf("the installation is not active (stage %q)", audit.Stage)
	}
	if !candidate.activatedFrom(audit.Approval.Target, string(cluster.UID)) {
		return audit, errors.New("the manifest differs from the one this installation was activated from")
	}
	if err := candidate.verifyBindings(ctx, admin, journal); err != nil {
		return audit, err
	}
	target := audit.Approval.Target
	for _, expected := range target.Objects {
		single := target
		single.Objects = []ObjectEvidence{expected}
		err := compareInventory(ctx, admin, single, true)
		if err == nil {
			continue
		}
		var accept func(context.Context, client.Client, ObjectEvidence) error
		switch {
		case isWebhookConfiguration(expected.Kind):
			accept = candidate.verifyRenewedWebhook
		case expected.Kind == "Deployment" && (expected.Name != target.Deployment || expected.Namespace != target.Namespace):
			accept = candidate.verifyScaledDeployment
		default:
			return audit, err
		}
		if refused := accept(ctx, admin, expected); refused != nil {
			return audit, errors.Join(err, refused)
		}
	}
	return audit, nil
}

// VerifyReleaseObject checks that a namespaced or cluster object of the release still matches the manifest that
// activation verified: every field and all its labels, annotations, finalizers and owner references. Replica counts
// of Deployments, which an upgrade sets itself, and Secret data, which may have been rotated, are not compared. The
// migration Job is skipped: its template is immutable, and retiring it has its own checks.
func (candidate Candidate) VerifyReleaseObject(ctx context.Context, admin client.Client, expected *unstructured.Unstructured) error {
	identity := expected.GetKind() + " " + expected.GetNamespace() + "/" + expected.GetName()
	if expected.GetAPIVersion() == "batch/v1" && expected.GetKind() == "Job" {
		return nil
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(expected.GroupVersionKind())
	if err := admin.Get(ctx, client.ObjectKeyFromObject(expected), live); err != nil {
		return fmt.Errorf("%s: %w", identity, err)
	}
	wanted := candidate.withPlatformMetadata(expected, live)
	if !maps.Equal(live.GetLabels(), wanted.GetLabels()) || !maps.Equal(live.GetAnnotations(), wanted.GetAnnotations()) ||
		!slices.Equal(live.GetFinalizers(), wanted.GetFinalizers()) {
		return fmt.Errorf("%s changed since activation (labels, annotations or finalizers)", identity)
	}
	ignored := []string{"apiVersion", "kind", "metadata", "status"}
	switch expected.GetAPIVersion() + "/" + expected.GetKind() {
	case "v1/Secret":
		ignored = append(ignored, "data", "stringData")
	case "apps/v1/Deployment":
		replicas, found, err := unstructured.NestedInt64(live.Object, "spec", "replicas")
		if err != nil || !found {
			return fmt.Errorf("%s has no replica count", identity)
		}
		if err := unstructured.SetNestedField(wanted.Object, replicas, "spec", "replicas"); err != nil {
			return err
		}
	case "apiregistration.k8s.io/v1/APIService":
		// cert-manager injects the bundle when the manifest leaves it empty.
		bundle, _, _ := unstructured.NestedString(live.Object, "spec", "caBundle")
		if configured, _, _ := unstructured.NestedString(wanted.Object, "spec", "caBundle"); configured == "" && bundle != "" {
			namespace, _, _ := unstructured.NestedString(live.Object, "spec", "service", "namespace")
			service, _, _ := unstructured.NestedString(live.Object, "spec", "service", "name")
			if err := candidate.verifyServingBundle(ctx, admin, namespace, service, bundle); err != nil {
				return fmt.Errorf("%s: %w", identity, err)
			}
			if err := unstructured.SetNestedField(wanted.Object, bundle, "spec", "caBundle"); err != nil {
				return err
			}
		}
	}
	normalized, live, err := serverNormalized(ctx, admin, wanted)
	if err != nil {
		return fmt.Errorf("%s changed since activation: %w", identity, err)
	}
	fields := slices.Collect(maps.Keys(normalized.Object))
	fields = slices.AppendSeq(fields, maps.Keys(live.Object))
	slices.Sort(fields)
	for _, field := range slices.Compact(fields) {
		if !slices.Contains(ignored, field) && !reflect.DeepEqual(normalized.Object[field], live.Object[field]) {
			return fmt.Errorf("%s changed since activation (%s)", identity, field)
		}
	}
	return verifyPolicyStatus(live)
}

// withPlatformMetadata returns a copy of expected with the labels, annotations and finalizers that Helm, Kubernetes
// and the operator add after rendering, as found on live, so that any other one is a change.
func (candidate Candidate) withPlatformMetadata(expected, live *unstructured.Unstructured) *unstructured.Unstructured {
	wanted := expected.DeepCopy()
	allow := func(added, current map[string]string, key string, accepted ...string) map[string]string {
		value, present := current[key]
		if _, rendered := added[key]; rendered || !present || len(accepted) != 0 && !slices.Contains(accepted, value) {
			return added
		}
		if added == nil {
			added = map[string]string{}
		}
		added[key] = value
		return added
	}
	labels := allow(wanted.GetLabels(), live.GetLabels(), "app.kubernetes.io/managed-by", "Helm")
	annotations := allow(wanted.GetAnnotations(), live.GetAnnotations(), "meta.helm.sh/release-name", candidate.release)
	annotations = allow(annotations, live.GetAnnotations(), "meta.helm.sh/release-namespace", candidate.manifest.Namespace)
	switch expected.GetKind() {
	case "Deployment":
		annotations = allow(annotations, live.GetAnnotations(), "deployment.kubernetes.io/revision")
	case "RoleBinding":
		labels = allow(labels, live.GetLabels(), "kognition.dev/platform-binding", "true")
	case "Service":
		const cleanup = "service.kubernetes.io/load-balancer-cleanup"
		serviceType, _, _ := unstructured.NestedString(expected.Object, "spec", "type")
		if serviceType == string(corev1.ServiceTypeLoadBalancer) && slices.Contains(live.GetFinalizers(), cleanup) {
			wanted.SetFinalizers(append(wanted.GetFinalizers(), cleanup))
		}
	}
	wanted.SetLabels(labels)
	wanted.SetAnnotations(annotations)
	return wanted
}

func isWebhookConfiguration(kind string) bool {
	return kind == "ValidatingWebhookConfiguration" || kind == "MutatingWebhookConfiguration"
}

// reviewedObject returns the manifest's admission object that activation recorded.
func (candidate Candidate) reviewedObject(recorded ObjectEvidence) (*unstructured.Unstructured, error) {
	objects := append(slices.Clone(candidate.manifest.Objects), candidate.resourceAdmission...)
	index := slices.IndexFunc(objects, func(object *unstructured.Unstructured) bool {
		return object.GetKind() == recorded.Kind && object.GetName() == recorded.Name
	})
	if index < 0 {
		return nil, fmt.Errorf("%s %s is not in the manifest", recorded.Kind, recorded.Name)
	}
	return objects[index], nil
}

// verifyScaledDeployment accepts a recorded Deployment whose hash changed only because it was scaled: with the
// manifest's replica count and the recorded generation it hashes as recorded. It must keep at least one replica.
func (candidate Candidate) verifyScaledDeployment(ctx context.Context, admin client.Client, recorded ObjectEvidence) error {
	reviewed, err := candidate.reviewedObject(recorded)
	if err != nil {
		return err
	}
	rendered, found, err := unstructured.NestedInt64(reviewed.Object, "spec", "replicas")
	if err != nil {
		return err
	}
	if !found {
		rendered = 1
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(reviewed.GroupVersionKind())
	if err := admin.Get(ctx, client.ObjectKey{Namespace: recorded.Namespace, Name: recorded.Name}, live); err != nil {
		return err
	}
	replicas, _, err := unstructured.NestedInt64(live.Object, "spec", "replicas")
	if err != nil || replicas < 1 {
		return fmt.Errorf("%s %s has no replicas", recorded.Kind, recorded.Name)
	}
	live.SetGeneration(recorded.Generation)
	if err := unstructured.SetNestedField(live.Object, rendered, "spec", "replicas"); err != nil {
		return err
	}
	actual, err := snapshotObject(live)
	if err != nil {
		return err
	}
	if actual != recorded {
		return fmt.Errorf("%s %s changed beyond its replica count", recorded.Kind, recorded.Name)
	}
	return nil
}

// verifyRenewedWebhook accepts a recorded webhook configuration whose hash changed only because its CA bundle was
// renewed: the same object, matching the manifest apart from the bundle, which is the serving certificate's CA.
func (candidate Candidate) verifyRenewedWebhook(ctx context.Context, admin client.Client, recorded ObjectEvidence) error {
	reviewed, err := candidate.reviewedObject(recorded)
	if err != nil {
		return err
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(reviewed.GroupVersionKind())
	if err := admin.Get(ctx, client.ObjectKeyFromObject(reviewed), live); err != nil {
		return err
	}
	if string(live.GetUID()) != recorded.UID {
		return fmt.Errorf("%s %s was replaced", recorded.Kind, recorded.Name)
	}
	wanted := candidate.withPlatformMetadata(reviewed, live)
	if !maps.Equal(live.GetLabels(), wanted.GetLabels()) || !maps.Equal(live.GetAnnotations(), wanted.GetAnnotations()) || len(live.GetFinalizers()) != 0 {
		return fmt.Errorf("%s %s metadata changed since activation", recorded.Kind, recorded.Name)
	}
	if err := verifyObject(ctx, admin, reviewed); err != nil {
		return err
	}
	webhooks, _, err := unstructured.NestedSlice(live.Object, "webhooks")
	if err != nil {
		return err
	}
	for _, entry := range webhooks {
		webhook, ok := entry.(map[string]interface{})
		if !ok {
			return fmt.Errorf("invalid webhook in %s %s", recorded.Kind, recorded.Name)
		}
		namespace, _, _ := unstructured.NestedString(webhook, "clientConfig", "service", "namespace")
		service, _, _ := unstructured.NestedString(webhook, "clientConfig", "service", "name")
		bundle, _, _ := unstructured.NestedString(webhook, "clientConfig", "caBundle")
		if err := candidate.verifyServingBundle(ctx, admin, namespace, service, bundle); err != nil {
			return err
		}
	}
	return nil
}

// verifyServingBundle checks that the base64 CA bundle is exactly the CA of the service's current serving
// certificate, as issued by the release's cert-manager Certificate, and that every certificate in it verifies that
// certificate. Any other one would be trusted too, even when the Secret's ca.crt holds it.
func (candidate Candidate) verifyServingBundle(ctx context.Context, admin client.Client, namespace, service, bundle string) error {
	name := service + "." + namespace + ".svc"
	decoded, err := base64.StdEncoding.DecodeString(bundle)
	if err != nil {
		return fmt.Errorf("no valid CA bundle for %s", name)
	}
	trusted, err := pemCertificates(decoded)
	if err != nil || len(trusted) == 0 {
		return fmt.Errorf("no valid CA bundle for %s", name)
	}
	for _, certificate := range candidate.certificates {
		dnsNames, _, _ := unstructured.NestedStringSlice(certificate.Object, "spec", "dnsNames")
		secretName, _, _ := unstructured.NestedString(certificate.Object, "spec", "secretName")
		if !slices.Contains(dnsNames, name) || secretName == "" {
			continue
		}
		secret := &corev1.Secret{}
		if err := admin.Get(ctx, client.ObjectKey{Namespace: namespace, Name: secretName}, secret); err != nil {
			return err
		}
		authority, err := pemCertificates(secret.Data["ca.crt"])
		if err != nil || !sameCertificates(trusted, authority) {
			return fmt.Errorf("the CA bundle is not the CA of the serving certificate of %s", name)
		}
		chain, err := pemCertificates(secret.Data[corev1.TLSCertKey])
		if err != nil || len(chain) == 0 {
			return fmt.Errorf("no serving certificate for %s", name)
		}
		intermediates := x509.NewCertPool()
		for _, intermediate := range chain[1:] {
			intermediates.AddCert(intermediate)
		}
		for _, root := range trusted {
			roots := x509.NewCertPool()
			roots.AddCert(root)
			if _, err := chain[0].Verify(x509.VerifyOptions{DNSName: name, Roots: roots, Intermediates: intermediates}); err != nil {
				return fmt.Errorf("the CA bundle has a certificate that does not verify the serving certificate of %s: %w", name, err)
			}
		}
		return nil
	}
	return fmt.Errorf("the release has no Certificate for %s", name)
}

func pemCertificates(content []byte) ([]*x509.Certificate, error) {
	var certificates []*x509.Certificate
	for {
		var block *pem.Block
		block, content = pem.Decode(content)
		if block == nil {
			return certificates, nil
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		certificates = append(certificates, certificate)
	}
}

func sameCertificates(first, second []*x509.Certificate) bool {
	contains := func(set []*x509.Certificate, certificate *x509.Certificate) bool {
		return slices.ContainsFunc(set, certificate.Equal)
	}
	return !slices.ContainsFunc(first, func(certificate *x509.Certificate) bool { return !contains(second, certificate) }) &&
		!slices.ContainsFunc(second, func(certificate *x509.Certificate) bool { return !contains(first, certificate) })
}
