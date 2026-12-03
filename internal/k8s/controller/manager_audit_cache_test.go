// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
)

// The projector needs only the sources and the chain links of a segment from the
// cache. Caching every entry of every segment would hold the whole evidence in
// controller memory.
func TestConfigureConfigMapCache_StripsAuditBatchEntriesAndKeepsTheChainFields(t *testing.T) {
	options := &ctrl.Options{}
	configureConfigMapCache(options)

	found := false
	for object, byObject := range options.Cache.ByObject {
		if _, ok := object.(*k8s.AuditBatch); !ok {
			continue
		}
		found = true
		if byObject.Transform == nil {
			t.Fatal("AuditBatch informer does not strip cached entries")
		}
		original := &k8s.AuditBatch{
			ObjectMeta: metav1.ObjectMeta{Name: "kognition-audit-segment-000000000002", Namespace: "team-a"},
			Spec: k8s.AuditBatchSpec{
				Sequence: 2, PreviousDigest: "sha256:aa", Digest: "sha256:bb",
				Sources: []k8s.AuditBatchSource{{Name: "kognition-audit-0123", Entries: 1}},
				Entries: []k8s.AuditBatchEntry{{ID: "e1", Details: "large payload"}},
			},
		}
		cached, err := byObject.Transform(original)
		if err != nil {
			t.Fatal(err)
		}
		segment, ok := cached.(*k8s.AuditBatch)
		if !ok {
			t.Fatalf("transformed object = %T", cached)
		}
		if segment.Spec.Entries != nil || segment.Spec.Sequence != 2 || segment.Spec.Digest != "sha256:bb" ||
			segment.Spec.PreviousDigest != "sha256:aa" || len(segment.Spec.Sources) != 1 {
			t.Fatalf("cached segment = %+v", segment.Spec)
		}
		if len(original.Spec.Entries) != 1 {
			t.Fatal("the transform changed the object it was given")
		}
	}
	if !found {
		t.Fatal("AuditBatch cache transform is not configured")
	}
}
