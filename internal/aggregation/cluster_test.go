// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package aggregation

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestKubeClusterOnlyEverCreatesWithServerSideDryRun(t *testing.T) {
	mustTime := func() time.Time { return time.Unix(0, 0) }
	core := kubernetesfake.NewSimpleClientset(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "extension-apiserver-authentication"}, Data: map[string]string{"requestheader-client-ca-file": "x"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Spec: corev1.NodeSpec{ProviderID: "azure:///x"}},
	)
	dynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	var creates []clienttesting.CreateActionImpl
	dynamic.PrependReactor("*", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetVerb() != "create" {
			t.Fatalf("the preflight issued a %s; only dry-run creates are allowed", action.GetVerb())
		}
		creates = append(creates, action.(clienttesting.CreateActionImpl))
		return true, nil, nil
	})
	cluster := newKubeCluster(core, dynamic)

	report := Check(context.Background(), cluster, mustTime())

	if len(creates) != 3 {
		t.Fatalf("expected the three installer probes, got %d creates", len(creates))
	}
	resources := map[string]bool{}
	for _, create := range creates {
		if got := create.GetCreateOptions().DryRun; len(got) != 1 || got[0] != metav1.DryRunAll {
			t.Fatalf("create of %s was not a server-side dry-run: %v", create.GetResource().Resource, got)
		}
		resources[create.GetResource().Resource] = true
	}
	for _, want := range []string{"apiservices", "rolebindings", "clusterrolebindings"} {
		if !resources[want] {
			t.Fatalf("no dry-run create for %s: %v", want, resources)
		}
	}
	for _, action := range core.Actions() {
		if verb := action.GetVerb(); verb != "get" && verb != "list" {
			t.Fatalf("the core client issued a %s", verb)
		}
	}
	if report.Platform != "azure" {
		t.Fatalf("platform = %s", report.Platform)
	}
}

func TestKubeClusterReadsTheAuthenticationConfigMap(t *testing.T) {
	core := kubernetesfake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "extension-apiserver-authentication"}, Data: map[string]string{"requestheader-allowed-names": "[]"}})
	data, err := newKubeCluster(core, dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())).AuthenticationConfigMap(context.Background())
	if err != nil || data["requestheader-allowed-names"] != "[]" {
		t.Fatalf("data=%v err=%v", data, err)
	}
}
