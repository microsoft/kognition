// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package installation

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/kognition-ai/kognition/internal/k8s/activation"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// upgradeFinished is the journal event of a completed upgrade; only such a journal may be replaced.
const upgradeFinished = "finished"

// upgradeRecord is what an upgrade journal records about the upgrade it runs.
type upgradeRecord struct {
	CurrentChartSHA256    string            `json:"currentChartSHA256"`
	CurrentManifestSHA256 string            `json:"currentManifestSHA256"`
	ChartSHA256           string            `json:"chartSHA256"`
	ValuesSHA256          string            `json:"valuesSHA256"`
	ManifestSHA256        string            `json:"manifestSHA256"`
	PreviousRevision      int               `json:"previousRevision"`
	NamespaceUIDs         map[string]string `json:"namespaceUIDs"`
	// Stopped holds the replica count to start each platform Deployment at, keyed by namespace/name.
	Stopped map[string]int32 `json:"stopped"`
}

// upgradeJournal is the record of an upgrade in the authority namespace (ADR-0037 step 2). Its claim data matches
// what activation requires of a completed installer bootstrap.
type upgradeJournal struct {
	admin  client.Client
	record *corev1.ConfigMap
}

func upgradeJournalKey(authorityNamespace, clusterUID, namespaceUID, release string) client.ObjectKey {
	digest := sha256.Sum256([]byte(clusterUID + "/" + namespaceUID + "/" + release))
	return client.ObjectKey{Namespace: authorityNamespace, Name: fmt.Sprintf("kognition-upgrade-%x", digest[:16])}
}

// claimUpgrade creates the journal of a new upgrade, archiving the journal of a finished one.
func claimUpgrade(ctx context.Context, admin client.Client, key client.ObjectKey, data map[string]string, record upgradeRecord) (*upgradeJournal, error) {
	previous := &corev1.ConfigMap{}
	if err := admin.Get(ctx, key, previous); err == nil {
		if !strings.HasSuffix(previous.Data["events"], "\n"+upgradeFinished+"\n") {
			return nil, fmt.Errorf("upgrade journal %s records an unfinished upgrade", key)
		}
		if err := archiveUpgrade(ctx, admin, previous); err != nil {
			return nil, err
		}
	} else if !apierrors.IsNotFound(err) {
		return nil, err
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	journal := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}, Data: maps.Clone(data)}
	journal.Data["version"], journal.Data["mode"], journal.Data["events"] = "1", "upgrade", "claimed\n"
	journal.Data["plan.json"], journal.Data["planSHA256"] = string(encoded), fmt.Sprintf("%x", sha256.Sum256(encoded))
	if err := admin.Create(ctx, journal); err != nil {
		return nil, fmt.Errorf("upgrade journal was not created: %w", err)
	}
	return &upgradeJournal{admin: admin, record: journal}, nil
}

func archiveUpgrade(ctx context.Context, admin client.Client, journal *corev1.ConfigMap) error {
	digest := sha256.Sum256([]byte(journal.UID))
	archive := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: journal.Namespace, Name: fmt.Sprintf("kognition-upgrade-history-%x", digest[:16])},
		Immutable:  ptr.To(true), Data: maps.Clone(journal.Data),
	}
	if err := admin.Create(ctx, archive); err != nil {
		live := &corev1.ConfigMap{}
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		if err := admin.Get(ctx, client.ObjectKeyFromObject(archive), live); err != nil {
			return err
		}
		if !maps.Equal(live.Data, archive.Data) {
			return errors.New("upgrade archive differs from the finished journal")
		}
	}
	uid, version := journal.UID, journal.ResourceVersion
	return admin.Delete(ctx, journal, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version}})
}

// note appends an event. The update fails if another run changed the journal.
func (journal *upgradeJournal) note(ctx context.Context, event string) error {
	next := journal.record.DeepCopy()
	next.Data["events"] += event + "\n"
	if err := journal.admin.Update(ctx, next); err != nil {
		return fmt.Errorf("upgrade journal persistence uncertain: %w", err)
	}
	journal.record = next
	return nil
}

// authorize records the single-use authorization of the upgrade for the exact target (step 9).
func (journal *upgradeJournal) authorize(ctx context.Context, target activation.ActivationTarget) (*corev1.ConfigMap, error) {
	var record upgradeRecord
	if err := json.Unmarshal([]byte(journal.record.Data["plan.json"]), &record); err != nil {
		return nil, err
	}
	namespaces := map[string]string{}
	for _, object := range target.Objects {
		if object.APIVersion == "v1" && object.Kind == "Namespace" {
			namespaces[object.Name] = object.UID
		}
	}
	if !maps.Equal(namespaces, record.NamespaceUIDs) || target.ManifestSHA256 != record.ManifestSHA256 || target.ChartSHA256 != record.ChartSHA256 {
		return nil, errors.New("upgrade activation target differs from the upgrade journal")
	}
	now := time.Now().UTC()
	approval := activation.Approval{Version: activation.UpgradeApprovalVersion, Approver: "kognition-install/upgrade", IssuedAt: now, ExpiresAt: now.Add(activation.ApprovalLifetime), Target: target}
	if err := activation.ValidateUpgradeAuthorization(approval, target, now); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(approval)
	if err != nil {
		return nil, err
	}
	proof, err := json.Marshal(activation.FreshBootstrapEvidence{
		Version: activation.UpgradeApprovalVersion, ClaimName: journal.record.Name, ClaimUID: string(journal.record.UID),
		PlanSHA256: journal.record.Data["planSHA256"], NamespaceUIDs: namespaces,
	})
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(string(journal.record.UID) + "/" + journal.record.ResourceVersion))
	authorization := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("upgrade-%x", digest[:16]), Namespace: journal.record.Namespace},
		Immutable:  ptr.To(true),
		Data:       map[string]string{"approval.json": string(encoded), "upgrade-bootstrap.json": string(proof)},
	}
	if err := journal.admin.Create(ctx, authorization); err != nil {
		return nil, fmt.Errorf("upgrade authorization was not created: %w", err)
	}
	return authorization, nil
}
