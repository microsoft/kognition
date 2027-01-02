// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package installation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const definitionKind = "CustomResourceDefinition"

// chartDefinitions returns the CustomResourceDefinitions in the crds directory of a packaged chart.
func chartDefinitions(content []byte) ([]*unstructured.Unstructured, error) {
	var definitions []*unstructured.Unstructured
	err := readChart(content, func(name string, file io.Reader) (bool, error) {
		parts := strings.Split(name, "/")
		if len(parts) < 3 || parts[1] != "crds" || !slices.Contains([]string{".yaml", ".yml", ".json"}, path.Ext(name)) {
			return false, nil
		}
		data, err := io.ReadAll(file)
		if err != nil {
			return false, err
		}
		objects, err := Documents(data)
		if err != nil {
			return false, fmt.Errorf("%s: %w", name, err)
		}
		for _, object := range objects {
			if object.GetAPIVersion() != "apiextensions.k8s.io/v1" || object.GetKind() != definitionKind {
				return false, fmt.Errorf("%s holds %s %s, not a CustomResourceDefinition", name, object.GetKind(), object.GetName())
			}
			definitions = append(definitions, object)
		}
		return false, nil
	})
	return definitions, err
}

func servedVersions(definition *unstructured.Unstructured) (all, served []string, err error) {
	versions, _, err := unstructured.NestedSlice(definition.Object, "spec", "versions")
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range versions {
		version, ok := entry.(map[string]interface{})
		if !ok {
			return nil, nil, fmt.Errorf("invalid version in %s", definition.GetName())
		}
		name, _, _ := unstructured.NestedString(version, "name")
		all = append(all, name)
		if isServed, _, _ := unstructured.NestedBool(version, "served"); isServed {
			served = append(served, name)
		}
	}
	return all, served, nil
}

// checkDefinitions refuses an upgrade whose CRDs would remove a served or stored version (step 5).
func checkDefinitions(ctx context.Context, admin client.Client, definitions []*unstructured.Unstructured) error {
	for _, definition := range definitions {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(definition.GroupVersionKind())
		if err := admin.Get(ctx, client.ObjectKeyFromObject(definition), live); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return err
		}
		all, served, err := servedVersions(definition)
		if err != nil {
			return err
		}
		_, liveServed, err := servedVersions(live)
		if err != nil {
			return err
		}
		stored, _, err := unstructured.NestedStringSlice(live.Object, "status", "storedVersions")
		if err != nil {
			return err
		}
		for _, version := range liveServed {
			if !slices.Contains(served, version) {
				return fmt.Errorf("the new chart stops serving %s version %s", definition.GetName(), version)
			}
		}
		for _, version := range stored {
			if !slices.Contains(all, version) {
				return fmt.Errorf("the new chart removes %s stored version %s", definition.GetName(), version)
			}
		}
	}
	return nil
}

// applyDefinitions applies the new CRDs and waits until the API server serves them.
func applyDefinitions(ctx context.Context, admin client.Client, definitions []*unstructured.Unstructured) error {
	if err := checkDefinitions(ctx, admin, definitions); err != nil {
		return err
	}
	for _, definition := range definitions {
		if err := admin.Apply(ctx, client.ApplyConfigurationFromUnstructured(definition.DeepCopy()), client.FieldOwner("kognition-install"), client.ForceOwnership); err != nil {
			return fmt.Errorf("apply %s: %w", definition.GetName(), err)
		}
	}
	var pending error
	err := wait.PollUntilContextTimeout(ctx, time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		for _, definition := range definitions {
			live := &unstructured.Unstructured{}
			live.SetGroupVersionKind(definition.GroupVersionKind())
			if err := admin.Get(ctx, client.ObjectKeyFromObject(definition), live); err != nil {
				return false, err
			}
			conditions, _, err := unstructured.NestedSlice(live.Object, "status", "conditions")
			if err != nil {
				return false, err
			}
			if !slices.ContainsFunc(conditions, func(entry interface{}) bool {
				condition, ok := entry.(map[string]interface{})
				return ok && condition["type"] == "Established" && condition["status"] == "True"
			}) {
				pending = fmt.Errorf("waiting for %s to be established", definition.GetName())
				return false, nil
			}
		}
		pending = nil
		return true, nil
	})
	return errors.Join(err, pending)
}
