// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package activation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

// SnapshotUpgrade is Snapshot under the upgrade drain rule, for the target of an upgrade authorization. A Candidate
// never carries that rule itself: activation and recovery take it from the kind of authorization.
func (candidate Candidate) SnapshotUpgrade(ctx context.Context, admin client.Client, endpoint, serverVersion, chartSHA256, toolVersion, authorityNamespace string, replicas int32) (ActivationTarget, error) {
	candidate.manifest = candidate.manifest.ForUpgrade()
	return candidate.Snapshot(ctx, admin, endpoint, serverVersion, chartSHA256, toolVersion, authorityNamespace, replicas)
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
	if err := admin.Get(ctx, key, journal); apierrors.IsNotFound(err) {
		// The journal is removed last, so a lost response to that delete leaves only its archive.
		archived, found, archiveErr := candidate.retiredArchive(ctx, admin, authorityNamespace, string(cluster.UID))
		if archiveErr != nil || !found {
			return audit, errors.Join(err, archiveErr)
		}
		return archived, VerifyDrained(ctx, admin, candidate.manifest.ForUpgrade())
	} else if err != nil {
		return audit, err
	}
	if journal.UID == "" || journal.DeletionTimestamp != nil || len(journal.OwnerReferences) != 0 {
		return audit, errors.New("invalid installation journal")
	}
	if err := decodeStrict([]byte(journal.Data["audit.json"]), &audit); err != nil {
		return audit, err
	}
	target := audit.Approval.Target
	if !retirable(journal.Data, audit) {
		return audit, errors.New("only an active installation or an unfinished upgrade can be retired")
	}
	if !candidate.activatedFrom(target, string(cluster.UID)) {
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
	err := candidate.deactivateForUpgrade(ctx, admin, journal, target)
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

func (candidate Candidate) deactivateForUpgrade(ctx context.Context, admin client.Client, journal *corev1.ConfigMap, target ActivationTarget) error {
	candidate.manifest = candidate.manifest.ForUpgrade()
	return candidate.deactivate(ctx, admin, journal, target)
}

// retirable reports whether an activation may be retired for an upgrade: any stage of an upgrade's own activation,
// so a failed or interrupted upgrade can run again; otherwise an active installation, or an interrupted retirement
// of one. data is the journal's data, or its archive's.
func retirable(data map[string]string, audit Audit) bool {
	interrupted := data[retiredFromActive] == "true" && slices.Contains([]string{"recovering", "recovery-required", "recovered-inactive"}, audit.Stage)
	return audit.ResourceJournalVersion == 1 && (audit.Approval.Version == UpgradeApprovalVersion || audit.Stage == "active" || interrupted)
}

// activatedFrom reports whether target was activated from this candidate's manifest on this cluster.
func (candidate Candidate) activatedFrom(target ActivationTarget, clusterUID string) bool {
	return target.ManifestSHA256 == candidate.sha256 && target.Release == candidate.release && target.ClusterUID == clusterUID &&
		target.Namespace == candidate.manifest.Namespace && target.Controller == candidate.manifest.Controller &&
		target.Deployment == candidate.manifest.Deployment && slices.Equal(target.Namespaces, candidate.manifest.Namespaces)
}

// retiredArchive returns the archive of this installation's latest archived activation, when that is a completed
// retirement of this candidate's manifest. An older retirement cannot vouch for a later activation.
func (candidate Candidate) retiredArchive(ctx context.Context, admin client.Client, authorityNamespace, clusterUID string) (Audit, bool, error) {
	var records corev1.ConfigMapList
	if err := admin.List(ctx, &records, client.InNamespace(authorityNamespace)); err != nil {
		return Audit{}, false, err
	}
	var latest Audit
	var data map[string]string
	for _, record := range records.Items {
		if !strings.HasPrefix(record.Name, "activation-history-") || record.Immutable == nil || !*record.Immutable || record.DeletionTimestamp != nil || len(record.OwnerReferences) != 0 {
			continue
		}
		var audit Audit
		if err := decodeStrict([]byte(record.Data["audit.json"]), &audit); err != nil {
			return Audit{}, false, fmt.Errorf("activation archive %s: %w", record.Name, err)
		}
		target := audit.Approval.Target
		if target.ClusterUID != clusterUID || target.Namespace != candidate.manifest.Namespace || target.Controller != candidate.manifest.Controller || !audit.Updated.After(latest.Updated) {
			continue
		}
		latest, data = audit, record.Data
	}
	found := data != nil && latest.Stage == "recovered-inactive" && retirable(data, latest) && candidate.activatedFrom(latest.Approval.Target, clusterUID)
	return latest, found, nil
}
