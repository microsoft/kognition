// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package activation

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestPlatformFinalizerOnlyOnLoadBalancerServices(test *testing.T) {
	const cleanup = "service.kubernetes.io/load-balancer-cleanup"
	for serviceType, allowed := range map[string]bool{"LoadBalancer": true, "ClusterIP": false} {
		expected := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "Service", "spec": map[string]interface{}{"type": serviceType}}}
		live := expected.DeepCopy()
		live.SetFinalizers([]string{cleanup})
		if finalizers := (Candidate{}).withPlatformMetadata(expected, live).GetFinalizers(); slices.Contains(finalizers, cleanup) != allowed {
			test.Errorf("%s finalizers = %v", serviceType, finalizers)
		}
	}
}
