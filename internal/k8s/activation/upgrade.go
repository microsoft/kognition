// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package activation

import (
	"context"
	"errors"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// UpgradeApprovalVersion identifies the authorization that kognition-install upgrade issues (ADR-0037).
const UpgradeApprovalVersion = "kognition.dev/upgrade/v1"

const upgradeApprover = "kognition-install/upgrade"

// ForUpgrade returns the manifest with the upgrade drain rule, under which Pods and producers in enrolled
// namespaces may remain. Only an upgrade that met ADR-0037's conditions may use it; every other path keeps the
// strict drain.
func (manifest Manifest) ForUpgrade() Manifest {
	manifest.retainsWorkloads = true
	return manifest
}

// ForUpgrade returns the candidate with Manifest.ForUpgrade applied.
func (candidate Candidate) ForUpgrade() Candidate {
	candidate.manifest = candidate.manifest.ForUpgrade()
	return candidate
}

// ActivateUpgrade grants and starts the controller of an upgraded installation, keeping enrolled workloads. It uses
// the same behavior probes, inventory checks, journal and compensation as the other activations.
func (candidate Candidate) ActivateUpgrade(ctx context.Context, admin client.Client, config *rest.Config, options ActivationOptions) (Audit, error) {
	if candidate.manifest.StdioIsolationProfile != "cilium" {
		return Audit{}, errors.New("automatic upgrade requires the Cilium isolation profile")
	}
	return candidate.activate(ctx, admin, config, options, upgradeActivation)
}

func ValidateUpgradeAuthorization(approval Approval, target ActivationTarget, now time.Time) error {
	return validateInstallerAuthorization(approval, target, now, UpgradeApprovalVersion, upgradeApprover)
}

// VerifyUpgradeBootstrap checks that the authorization follows a completed upgrade bootstrap claim.
func VerifyUpgradeBootstrap(ctx context.Context, admin client.Client, record *corev1.ConfigMap, approval Approval) error {
	return verifyInstallerBootstrap(ctx, admin, record, approval, "upgrade-bootstrap.json", "upgrade", ValidateUpgradeAuthorization)
}

// retiredFromActive marks a journal whose retirement started while the installation was active, so a rerun of an
// interrupted retirement can tell it from a failed activation that was never active.
const retiredFromActive = "upgradeRetirementFromActive"

// RetireForUpgrade removes the recorded controller grants and stops the controller, then archives the journal,
// leaving the installation ready for an upgrade (ADR-0037 step 3, and a rerun after a failed or interrupted
// upgrade). candidate is parsed from the manifest that the journal's activation verified. Unlike Recover it needs
// neither the original approval nor the executable that activated the installation. writersFrozen also confirms
// that no other installer is running against these namespaces.
func (candidate Candidate) RetireForUpgrade(ctx context.Context, admin client.Client, authorityNamespace string, writersFrozen bool) (Audit, error) {
	var audit Audit
	if !writersFrozen || candidate.controller == nil {
		return audit, errors.New("retiring an activation requires frozen writers and a parsed candidate")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cluster := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: "kube-system"}, cluster); err != nil {
		return audit, err
	}
	key := installationKey(authorityNamespace, ActivationTarget{ClusterUID: string(cluster.UID), Namespace: candidate.manifest.Namespace, Controller: candidate.manifest.Controller})
	journal := &corev1.ConfigMap{}
	if err := admin.Get(ctx, key, journal); err != nil {
		return audit, err
	}
	if journal.UID == "" || journal.DeletionTimestamp != nil || len(journal.OwnerReferences) != 0 {
		return audit, errors.New("invalid installation journal")
	}
	if err := decodeStrict([]byte(journal.Data["audit.json"]), &audit); err != nil {
		return audit, err
	}
	target := audit.Approval.Target
	// Any stage of an upgrade's own activation may be retired, so a failed or interrupted upgrade can run again.
	// Otherwise only an active installation, or an interrupted retirement of one, qualifies.
	interrupted := journal.Data[retiredFromActive] == "true" && slices.Contains([]string{"recovering", "recovery-required", "recovered-inactive"}, audit.Stage)
	if audit.ResourceJournalVersion != 1 || audit.Approval.Version != UpgradeApprovalVersion && audit.Stage != "active" && !interrupted {
		return audit, errors.New("only an active installation or an unfinished upgrade can be retired")
	}
	if target.ManifestSHA256 != candidate.sha256 || target.Release != candidate.release || target.ClusterUID != string(cluster.UID) ||
		target.Namespace != candidate.manifest.Namespace || target.Controller != candidate.manifest.Controller || target.Deployment != candidate.manifest.Deployment ||
		!slices.Equal(target.Namespaces, candidate.manifest.Namespaces) {
		return audit, errors.New("the manifest differs from the one this installation was activated from")
	}
	// An interrupted archive is finished without rewriting the journal, which must still match its archive.
	if audit.Stage == "recovered-inactive" {
		if err := VerifyDrained(ctx, admin, candidate.manifest.ForUpgrade()); err != nil {
			return audit, err
		}
		return audit, releaseRecovered(ctx, admin, key)
	}
	if audit.Stage == "active" {
		journal.Data[retiredFromActive] = "true"
	}
	if err := saveStage(ctx, admin, journal, "recovering", nil); err != nil {
		return audit, err
	}
	err := candidate.ForUpgrade().deactivate(ctx, admin, journal, target)
	stage := "recovered-inactive"
	if err != nil {
		stage = "recovery-required"
	}
	if err := errors.Join(err, saveStage(ctx, admin, journal, stage, err)); err != nil {
		return auditFromJournal(journal, err)
	}
	result, err := auditFromJournal(journal, nil)
	return result, errors.Join(err, releaseRecovered(ctx, admin, key))
}
