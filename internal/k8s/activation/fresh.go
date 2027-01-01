// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package activation

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const FreshApprovalVersion = "kognition.dev/fresh-install/v1"

// FreshBootstrapEvidence identifies a completed first-install journal, not release certification.
type FreshBootstrapEvidence struct {
	Version       string            `json:"version"`
	ClaimName     string            `json:"claimName"`
	ClaimUID      string            `json:"claimUID"`
	PlanSHA256    string            `json:"planSHA256"`
	NamespaceUIDs map[string]string `json:"namespaceUIDs"`
}

// ActivateFresh uses the normal behavioral probes, inventory checks, journal and compensation.
func (candidate Candidate) ActivateFresh(ctx context.Context, admin client.Client, config *rest.Config, options ActivationOptions) (Audit, error) {
	if candidate.manifest.StdioIsolationProfile != "cilium" {
		return Audit{}, errors.New("automatic fresh installation requires the Cilium isolation profile")
	}
	return candidate.activate(ctx, admin, config, options, freshActivation)
}

func ValidateFreshAuthorization(approval Approval, target ActivationTarget, now time.Time) error {
	return validateInstallerAuthorization(approval, target, now, FreshApprovalVersion, "kognition-install/fresh")
}

// validateInstallerAuthorization checks an authorization that kognition-install issues for its own completed
// bootstrap: it names its operation, carries no synthetic release-gate reports and binds the exact target.
func validateInstallerAuthorization(approval Approval, target ActivationTarget, now time.Time, version, approver string) error {
	if approval.Version != version || approval.Approver != approver || len(approval.Gates) != 0 {
		return fmt.Errorf("this operation requires its own %s authorization, without synthetic release-gate reports", approver)
	}
	if approval.IssuedAt.IsZero() || approval.IssuedAt.After(now) || !approval.ExpiresAt.After(now) || !approval.ExpiresAt.After(approval.IssuedAt) || approval.ExpiresAt.Sub(approval.IssuedAt) > ApprovalLifetime {
		return errors.New("installer authorization is expired, future-dated or too long-lived")
	}
	if err := validateTarget(target); err != nil {
		return err
	}
	if !reflect.DeepEqual(approval.Target, target) {
		return errors.New("authorized installation target changed")
	}
	return nil
}

func VerifyFreshBootstrap(ctx context.Context, admin client.Client, record *corev1.ConfigMap, approval Approval) error {
	return verifyInstallerBootstrap(ctx, admin, record, approval, "fresh-bootstrap.json", "fresh", ValidateFreshAuthorization)
}

// verifyInstallerBootstrap binds an installer authorization to the completed bootstrap claim of the same operation.
func verifyInstallerBootstrap(ctx context.Context, admin client.Client, record *corev1.ConfigMap, approval Approval, evidenceKey, mode string, validate approvalValidator) error {
	if record == nil || record.UID == "" || record.Immutable == nil || !*record.Immutable || record.DeletionTimestamp != nil || len(record.OwnerReferences) != 0 ||
		record.Namespace != approval.Target.AuthorityNamespace {
		return errors.New("installer authorization record is required")
	}
	if err := validate(approval, approval.Target, time.Now().UTC()); err != nil {
		return err
	}
	var proof FreshBootstrapEvidence
	if err := decodeStrict([]byte(record.Data[evidenceKey]), &proof); err != nil {
		return err
	}
	if proof.Version != approval.Version || proof.ClaimName == "" || proof.ClaimUID == "" || !validSHA256(proof.PlanSHA256) {
		return errors.New("installer bootstrap evidence is incomplete")
	}
	expected := map[string]string{}
	for _, object := range approval.Target.Objects {
		if object.APIVersion == "v1" && object.Kind == "Namespace" {
			expected[object.Name] = object.UID
		}
	}
	if len(expected) != len(approval.Target.Namespaces)+3 || !reflect.DeepEqual(expected, proof.NamespaceUIDs) || expected["kube-system"] != approval.Target.ClusterUID {
		return errors.New("installer namespace identities differ from the activation target")
	}
	journal := &corev1.ConfigMap{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: record.Namespace, Name: proof.ClaimName}, journal); err != nil {
		return err
	}
	if string(journal.UID) != proof.ClaimUID || journal.ResourceVersion == "" || journal.DeletionTimestamp != nil || len(journal.OwnerReferences) != 0 || len(journal.Finalizers) != 0 ||
		journal.Data["version"] != "1" || journal.Data["mode"] != mode || journal.Data["planSHA256"] != proof.PlanSHA256 ||
		journal.Data["clusterUID"] != approval.Target.ClusterUID || journal.Data["namespaceUID"] != expected[approval.Target.Namespace] || journal.Data["release"] != approval.Target.Release ||
		!strings.HasSuffix(journal.Data["events"], "\nverified-inactive\n") {
		return fmt.Errorf("no matching completed %s bootstrap claim", mode)
	}
	for name, uid := range expected {
		namespace := &corev1.Namespace{}
		if err := admin.Get(ctx, client.ObjectKey{Name: name}, namespace); err != nil {
			return err
		}
		if string(namespace.UID) != uid || namespace.DeletionTimestamp != nil {
			return fmt.Errorf("installation namespace changed: %s", name)
		}
	}
	return nil
}
