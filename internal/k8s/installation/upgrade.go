// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package installation

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/kognition-ai/kognition/internal/k8s/activation"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// UpgradeState is what an upgrade reads before it changes anything. Current is the chart and manifest of the state
// directory of the installation or of its last upgrade; Deployed describes the Helm release's latest revision.
type UpgradeState struct {
	Release, AuthorityNamespace   string
	CurrentChart, CurrentManifest []byte
	NextChart, NextManifest       []byte
	DeployedStatus                string
	DeployedManifest              []byte
	RetainWorkloads               bool
}

// Workload is a Pod or producer that an upgrade leaves running in an enrolled namespace. Owner is its controller
// owner, if any; Kognition reports whether that owner is a Kognition resource. An owner reference helps the
// operator review the list and is not proof of origin.
type Workload struct {
	Namespace, Kind, Name, Owner string
	Kognition                    bool
}

// UpgradeEligibility is the result of a successful check: the verified current installation and its workloads.
type UpgradeEligibility struct {
	Audit     activation.Audit
	Workloads []Workload
}

// ErrWorkloadsNotConfirmed reports that every other condition holds and the operator has not confirmed the listed
// workloads.
var ErrWorkloadsNotConfirmed = errors.New("review the workloads in the enrolled namespaces and pass --retain-workloads to keep them running")

// CheckUpgrade verifies ADR-0037's conditions for upgrading an installation. It changes nothing; the dry-run
// updates it uses to apply API defaulting persist nothing.
func CheckUpgrade(ctx context.Context, admin client.Client, state UpgradeState) (UpgradeEligibility, error) {
	var result UpgradeEligibility
	if state.DeployedStatus != "deployed" {
		return result, fmt.Errorf("the Helm release's latest revision is %q, not deployed", state.DeployedStatus)
	}
	current, currentManifest, err := parseRelease(state.CurrentManifest, state.Release)
	if err != nil {
		return result, fmt.Errorf("current manifest: %w", err)
	}
	_, next, err := parseRelease(state.NextManifest, state.Release)
	if err != nil {
		return result, fmt.Errorf("new manifest: %w", err)
	}
	if currentManifest.StdioIsolationProfile != "cilium" || next.StdioIsolationProfile != "cilium" {
		return result, errors.New("upgrade requires the Cilium isolation profile")
	}
	if next.Namespace != currentManifest.Namespace || next.Controller != currentManifest.Controller ||
		next.Deployment != currentManifest.Deployment || next.Guard != currentManifest.Guard ||
		!sameNames(next.Namespaces, currentManifest.Namespaces) {
		return result, errors.New("an upgrade cannot change the installation namespace, identities or enrolled namespaces")
	}
	if err := newerChart(state.CurrentChart, state.NextChart); err != nil {
		return result, err
	}
	result.Audit, err = current.VerifyActive(ctx, admin, state.AuthorityNamespace)
	if err != nil {
		return result, err
	}
	if fmt.Sprintf("%x", sha256.Sum256(state.CurrentChart)) != result.Audit.Approval.Target.ChartSHA256 {
		return result, errors.New("the current chart differs from the one activation verified")
	}
	recorded, err := CanonicalManifest(state.CurrentManifest)
	if err != nil {
		return result, err
	}
	deployed, err := CanonicalManifest(state.DeployedManifest)
	if err != nil {
		return result, fmt.Errorf("deployed manifest: %w", err)
	}
	if !bytes.Equal(recorded, deployed) {
		return result, errors.New("the deployed Helm release differs from the manifest activation verified; it was upgraded or rolled back since")
	}
	operations := &Kubernetes{Admin: admin, Manifest: currentManifest}
	objects, err := operations.releaseDocuments(state.CurrentManifest)
	if err != nil {
		return result, err
	}
	for _, object := range objects {
		if err := current.VerifyReleaseObject(ctx, admin, object); err != nil {
			return result, err
		}
	}
	result.Workloads, err = enrolledWorkloads(ctx, admin, currentManifest.Namespaces)
	if err != nil {
		return result, err
	}
	if !state.RetainWorkloads {
		return result, ErrWorkloadsNotConfirmed
	}
	return result, nil
}

func parseRelease(content []byte, release string) (activation.Candidate, activation.Manifest, error) {
	manifest, err := activation.Parse(bytes.NewReader(content))
	if err != nil {
		return activation.Candidate{}, manifest, err
	}
	candidate, err := activation.ParseCandidate(content, release)
	return candidate, manifest, err
}

func sameNames(first, second []string) bool {
	first, second = slices.Clone(first), slices.Clone(second)
	slices.Sort(first)
	slices.Sort(second)
	return slices.Equal(first, second)
}

func newerChart(current, next []byte) error {
	from, err := chartVersion(current)
	if err != nil {
		return fmt.Errorf("current chart: %w", err)
	}
	to, err := chartVersion(next)
	if err != nil {
		return fmt.Errorf("new chart: %w", err)
	}
	if !from.LessThan(to) {
		return fmt.Errorf("the new chart %s is not newer than the installed %s; downgrade is not supported", to, from)
	}
	return nil
}

// chartVersion reads the version of a packaged chart from its top-level Chart.yaml.
func chartVersion(content []byte) (*version.Version, error) {
	var found *version.Version
	err := readChart(content, func(name string, file io.Reader) (bool, error) {
		if path.Base(name) != "Chart.yaml" || strings.Count(name, "/") != 1 {
			return false, nil
		}
		var chart struct {
			Version string `json:"version"`
		}
		if err := yaml.NewYAMLOrJSONDecoder(file, 4096).Decode(&chart); err != nil {
			return false, fmt.Errorf("read Chart.yaml: %w", err)
		}
		var err error
		found, err = version.ParseSemantic(chart.Version)
		return true, err
	})
	if err == nil && found == nil {
		err = errors.New("packaged chart has no Chart.yaml")
	}
	return found, err
}

// readChart calls visit for each file of a packaged chart until it returns true.
func readChart(content []byte, visit func(name string, file io.Reader) (bool, error)) error {
	compressed, err := gzip.NewReader(bytes.NewReader(content))
	if err != nil {
		return fmt.Errorf("read packaged chart: %w", err)
	}
	archive := tar.NewReader(io.LimitReader(compressed, 64*1024*1024))
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read packaged chart: %w", err)
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		if done, err := visit(path.Clean(header.Name), archive); done || err != nil {
			return err
		}
	}
}

var workloadKinds = []schema.GroupVersionKind{
	{Group: "apps", Version: "v1", Kind: "Deployment"}, {Group: "apps", Version: "v1", Kind: "StatefulSet"},
	{Group: "apps", Version: "v1", Kind: "DaemonSet"}, {Group: "apps", Version: "v1", Kind: "ReplicaSet"},
	{Group: "batch", Version: "v1", Kind: "CronJob"}, {Group: "batch", Version: "v1", Kind: "Job"},
	{Version: "v1", Kind: "ReplicationController"}, {Version: "v1", Kind: "Pod"},
}

// enrolledWorkloads lists the top-level Pods and producers of the enrolled namespaces: an object controlled by
// another listed one is covered by it.
func enrolledWorkloads(ctx context.Context, admin client.Client, namespaces []string) ([]Workload, error) {
	var result []Workload
	for _, namespace := range namespaces {
		listed := map[types.UID]bool{}
		var objects []unstructured.Unstructured
		for _, kind := range workloadKinds {
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(kind.GroupVersion().WithKind(kind.Kind + "List"))
			if err := admin.List(ctx, list, client.InNamespace(namespace)); err != nil {
				return nil, err
			}
			for _, object := range list.Items {
				object.SetGroupVersionKind(kind)
				listed[object.GetUID()] = true
				objects = append(objects, object)
			}
		}
		for _, object := range objects {
			workload := Workload{Namespace: namespace, Kind: object.GetKind(), Name: object.GetName()}
			covered := false
			for _, owner := range object.GetOwnerReferences() {
				if owner.Controller == nil || !*owner.Controller {
					continue
				}
				if listed[owner.UID] {
					covered = true
					break
				}
				group, err := schema.ParseGroupVersion(owner.APIVersion)
				workload.Owner = owner.Kind + "/" + owner.Name
				workload.Kognition = err == nil && (group.Group == "kognition.dev" || strings.HasSuffix(group.Group, ".kognition.dev"))
			}
			if !covered {
				result = append(result, workload)
			}
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Namespace+"/"+result[i].Kind+"/"+result[i].Name < result[j].Namespace+"/"+result[j].Kind+"/"+result[j].Name
	})
	return result, nil
}
