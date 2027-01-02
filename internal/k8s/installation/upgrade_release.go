// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package installation

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"slices"

	"github.com/kognition-ai/kognition/internal/k8s/activation"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// UpgradeRelease is the manifest an upgrade applies and activates (ADR-0037 steps 1 and 7).
type UpgradeRelease struct {
	// Reviewed keeps the data of existing Secrets and renders the platform Deployments stopped.
	Reviewed []byte
	// Running is Reviewed with the platform Deployments at the replica counts to start after the migration.
	Running []byte
	// Stopped is the replica count to start each stopped platform Deployment at.
	Stopped map[client.ObjectKey]int32
	// Secrets identifies each rendered Secret as it was read, with an empty version when it did not exist.
	Secrets map[client.ObjectKey]SecretVersion
}

// SecretVersion identifies a Secret as read.
type SecretVersion struct {
	UID             types.UID
	ResourceVersion string
}

// UpgradeRenders are `helm template` outputs for one upgrade.
type UpgradeRenders struct {
	// Current is a render of the installed chart with the installed values.
	Current []byte
	// New and Again are two renders of the new chart with the new values.
	New, Again []byte
}

// PrepareUpgradeRelease builds the upgrade manifest. An existing Secret keeps its live data. A key that differs
// between New and Again is generated; one that does not comes from the chart and values. Such a value is refused
// if it differs from the live data and Current did not render it too, because it would silently not take effect.
func PrepareUpgradeRelease(ctx context.Context, admin client.Client, release string, renders UpgradeRenders) (UpgradeRelease, error) {
	var result UpgradeRelease
	first, second := renders.New, renders.Again
	if _, err := FreshRender(first, second, release); err != nil {
		return result, fmt.Errorf("renders differ beyond Secret data: %w", err)
	}
	manifest, err := activation.Parse(bytes.NewReader(first))
	if err != nil {
		return result, err
	}
	candidate, err := activation.ParseCandidate(first, release)
	if err != nil {
		return result, err
	}
	objects, err := Documents(first)
	if err != nil {
		return result, err
	}
	regenerated, err := renderedSecrets(second, manifest.Namespace)
	if err != nil {
		return result, err
	}
	current, err := renderedSecrets(renders.Current, manifest.Namespace)
	if err != nil {
		return result, fmt.Errorf("current render: %w", err)
	}
	keepRunning := append(candidate.AdmissionDeployments(), manifest.Deployment)
	result.Stopped, result.Secrets = map[client.ObjectKey]int32{}, map[client.ObjectKey]SecretVersion{}
	var stopped []*unstructured.Unstructured
	for _, object := range objects {
		namespace := object.GetNamespace()
		if namespace == "" {
			namespace = manifest.Namespace
		}
		key := client.ObjectKey{Namespace: namespace, Name: object.GetName()}
		switch {
		case object.GetAPIVersion() == "v1" && object.GetKind() == "Secret":
			version, err := keepSecret(ctx, admin, key, object, regenerated[key], current[key])
			if err != nil {
				return result, err
			}
			result.Secrets[key] = version
		case object.GetAPIVersion() == "apps/v1" && object.GetKind() == "Deployment" && !slices.Contains(keepRunning, object.GetName()):
			replicas, found, err := unstructured.NestedInt64(object.Object, "spec", "replicas")
			if err != nil {
				return result, err
			}
			if !found {
				replicas = 1
			}
			result.Stopped[key] = int32(replicas)
			stopped = append(stopped, object)
		}
	}
	if result.Running, err = encodeDocuments(objects); err != nil {
		return result, err
	}
	for _, object := range stopped {
		if err := unstructured.SetNestedField(object.Object, int64(0), "spec", "replicas"); err != nil {
			return result, err
		}
	}
	if result.Reviewed, err = encodeDocuments(objects); err != nil {
		return result, err
	}
	_, err = ValidateRender(result.Reviewed, result.Reviewed, release)
	return result, err
}

func renderedSecrets(content []byte, namespace string) (map[client.ObjectKey]map[string][]byte, error) {
	objects, err := Documents(content)
	if err != nil {
		return nil, err
	}
	secrets := map[client.ObjectKey]map[string][]byte{}
	for _, object := range objects {
		if object.GetAPIVersion() != "v1" || object.GetKind() != "Secret" {
			continue
		}
		key := client.ObjectKey{Namespace: object.GetNamespace(), Name: object.GetName()}
		if key.Namespace == "" {
			key.Namespace = namespace
		}
		if secrets[key], err = secretData(object); err != nil {
			return nil, err
		}
	}
	return secrets, nil
}

// keepSecret replaces the data of a rendered Secret with the live data, if the Secret exists. A new key that the
// live Secret lacks is kept.
func keepSecret(ctx context.Context, admin client.Client, key client.ObjectKey, rendered *unstructured.Unstructured, again, current map[string][]byte) (SecretVersion, error) {
	live := &corev1.Secret{}
	if err := admin.Get(ctx, key, live); apierrors.IsNotFound(err) {
		return SecretVersion{}, nil
	} else if err != nil {
		return SecretVersion{}, err
	}
	version := SecretVersion{UID: live.UID, ResourceVersion: live.ResourceVersion}
	if again == nil {
		return version, fmt.Errorf("Secret %s is missing from the second render", key)
	}
	data, err := secretData(rendered)
	if err != nil {
		return version, err
	}
	for name, value := range data {
		actual, found := live.Data[name]
		before, rendered := current[name]
		// A key that the installed chart did not render is a change too.
		changed := !rendered || !bytes.Equal(value, before)
		if found && bytes.Equal(value, again[name]) && changed && !bytes.Equal(value, actual) {
			return version, fmt.Errorf("the new chart or values change Secret %s key %s, which an upgrade cannot do; a database password cannot be changed", key, name)
		}
	}
	maps.Copy(data, live.Data)
	encoded := map[string]interface{}{}
	for name, value := range data {
		encoded[name] = base64.StdEncoding.EncodeToString(value)
	}
	delete(rendered.Object, "stringData")
	return version, unstructured.SetNestedMap(rendered.Object, encoded, "data")
}

// VerifyKeptSecrets checks, right before applying, that no Secret the reviewed manifest keeps was changed, created
// or deleted since it was read.
func VerifyKeptSecrets(ctx context.Context, admin client.Client, secrets map[client.ObjectKey]SecretVersion) error {
	for key, version := range secrets {
		live := &corev1.Secret{}
		if err := admin.Get(ctx, key, live); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if live.UID != version.UID || live.ResourceVersion != version.ResourceVersion {
			return fmt.Errorf("Secret %s changed since the upgrade read it; run the upgrade again", key)
		}
	}
	return nil
}

// secretData returns the data a Secret stores: data overridden by stringData.
func secretData(object *unstructured.Unstructured) (map[string][]byte, error) {
	var secret corev1.Secret
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &secret); err != nil {
		return nil, err
	}
	data := map[string][]byte{}
	maps.Copy(data, secret.Data)
	for name, value := range secret.StringData {
		data[name] = []byte(value)
	}
	return data, nil
}
