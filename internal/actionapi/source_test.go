// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// The guard reads the one ConfigMap the platform publishes, through a Kubernetes client, and
// nothing else.
func TestClientConfigMapSourceReadsTheAuthenticationConfigMap(t *testing.T) {
	proxy, client := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca")
	published := platformConfigMap(proxy, client, nil)
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "something-else"}}
	source := NewClientConfigMapSource(fake.NewClientset(published, other))

	guard, err := NewGuard(source, Settings{}, GuardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := guard.Refresh(context.Background()); err != nil {
		t.Fatalf("the published ConfigMap was not read: %v", err)
	}

	missing, err := NewGuard(NewClientConfigMapSource(fake.NewClientset(other)), Settings{}, GuardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	err = missing.Refresh(context.Background())
	if err == nil || !strings.Contains(err.Error(), AuthenticationConfigMapName) {
		t.Fatalf("a missing ConfigMap must be refused and named, got %v", err)
	}
}
