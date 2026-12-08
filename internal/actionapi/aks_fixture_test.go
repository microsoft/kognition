// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// loadPlatformFixture reads a ConfigMap recorded from a real cluster. It holds public CA
// certificates and header names only.
func loadPlatformFixture(t *testing.T, name string) *corev1.ConfigMap {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var cm corev1.ConfigMap
	if err := json.Unmarshal(raw, &cm); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return &cm
}

// The ConfigMap is the one AKS 1.35.9 published on 2026-12-08 (ADR-0035 decision 11): separate
// request-header and client CAs, an empty allowed-name list and no UID header key. The ADR's
// rules must give the answers the ADR states for it, on the real data and not a copy of its
// shape.
func TestEvaluateTrustOnTheRecordedAKSConfigMap(t *testing.T) {
	const fixture = "aks-1.35-extension-apiserver-authentication.json"
	cm := loadPlatformFixture(t, fixture)

	t.Run("it is the shape the ADR records", func(t *testing.T) {
		if got := strings.TrimSpace(cm.Data[keyAllowedNames]); got != "[]" {
			t.Errorf("allowed names = %q: the fixture no longer shows the empty default the ADR describes", got)
		}
		if _, published := cm.Data[keyUIDHeaders]; published {
			t.Error("the fixture publishes a UID header; the ADR records that AKS does not")
		}
	})

	t.Run("the defaults refuse, because nothing names the aggregator", func(t *testing.T) {
		_, err := EvaluateTrust(cm, Settings{})
		if err == nil || !strings.Contains(err.Error(), "acceptAnyAggregatorName") {
			t.Fatalf("want the allowed-name refusal, got %v", err)
		}
	})

	t.Run("accepting any name works, because the two CAs differ", func(t *testing.T) {
		trust, err := EvaluateTrust(cm, Settings{AcceptAnyName: true})
		if err != nil {
			t.Fatalf("AKS was refused: %v", err)
		}
		if !trust.AcceptAnyName || len(trust.AllowedNames) != 0 {
			t.Errorf("trust = %+v", trust)
		}
		if len(trust.UIDHeaders) != 0 {
			t.Errorf("UID headers = %v, want none: the platform does not publish one", trust.UIDHeaders)
		}
		if got := strings.Join(trust.UsernameHeaders, ","); got != "X-Remote-User" {
			t.Errorf("username headers = %q", got)
		}
	})

	t.Run("a pinned name and the UID header work", func(t *testing.T) {
		trust, err := EvaluateTrust(cm, Settings{CommonNames: []string{"kube-aggregator"}, UIDHeader: "X-Remote-Uid"})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(trust.AllowedNames, ",") != "kube-aggregator" || strings.Join(trust.UIDHeaders, ",") != "X-Remote-Uid" {
			t.Errorf("trust = %+v", trust)
		}
	})

	t.Run("a platform that used one CA for both would be refused", func(t *testing.T) {
		shared := cm.DeepCopy()
		shared.Data[keyClientCA] = shared.Data[keyRequestHeaderCA]
		if _, err := EvaluateTrust(shared, Settings{AcceptAnyName: true}); err == nil || !strings.Contains(err.Error(), "client CA") {
			t.Fatalf("want the shared-CA refusal, got %v", err)
		}
	})
}
