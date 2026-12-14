// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/zap"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/k8s/knowledge"
)

// The launcher tells the reconciler whether a launch could write to a provider, so that the
// ProviderWorkStarted marker is recorded for work that can start and not for work that cannot (#97).
func TestKBIngesterMayReachProvider(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := batchv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kb := &api.KnowledgeBase{ObjectMeta: api.ObjectMeta{Name: "docs", Namespace: "team-a"}}
	run := &api.KnowledgeBaseIndexRun{ObjectMeta: api.ObjectMeta{Name: "run"}}
	providerClass := &api.KnowledgeBaseClass{Spec: api.KnowledgeBaseClassSpec{BackendRef: &api.KnowledgeBackendReference{Name: "shared"}}}
	vectorClass := &api.KnowledgeBaseClass{Spec: api.KnowledgeBaseClassSpec{VectorStore: &api.KBVectorStore{Type: "pgvector"}}}

	job := func(name string, annotations map[string]string) *batchv1.Job {
		return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-a", Annotations: annotations}}
	}
	providerJob := map[string]string{providerAnnotation: "pgvector"}

	tests := []struct {
		name       string
		image      string
		configured bool
		class      *api.KnowledgeBaseClass
		jobs       func(jobName string) []client.Object
		wantReach  bool
	}{
		{name: "provider ingestion not configured here", image: "ingester:v1", class: providerClass, wantReach: false},
		{name: "provider ingestion configured", image: "ingester:v1", configured: true, class: providerClass, wantReach: true},
		{name: "no ingester image", configured: true, class: providerClass, wantReach: false},
		{name: "class without a backend", image: "ingester:v1", configured: true, class: vectorClass, wantReach: false},
		{name: "class deleted and no Job", image: "ingester:v1", configured: true, wantReach: false},
		{
			name: "class deleted, provider Job, provider no longer configured", image: "ingester:v1",
			jobs:      func(jobName string) []client.Object { return []client.Object{job(jobName, providerJob)} },
			wantReach: true,
		},
		{
			name: "class deleted, vector store Job", image: "ingester:v1", configured: true,
			jobs:      func(jobName string) []client.Object { return []client.Object{job(jobName, nil)} },
			wantReach: false,
		},
		{
			name: "class with a backend but a vector store Job", image: "ingester:v1", configured: true, class: providerClass,
			jobs:      func(jobName string) []client.Object { return []client.Object{job(jobName, nil)} },
			wantReach: false,
		},
	}
	for _, tt := range tests {
		for _, path := range []string{"ingest", "indexrun"} {
			t.Run(tt.name+"/"+path, func(t *testing.T) {
				jobName := ingestJobName(kb.ObjectMeta.Name, 1)
				if path == "indexrun" {
					jobName = indexRunJobName(run.ObjectMeta.Name)
				}
				var objects []client.Object
				if tt.jobs != nil {
					objects = tt.jobs(jobName)
				}
				kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
				launcher := NewKBIngesterLauncher(kube, nil, zap.NewNop(), tt.image, "", "control")
				if tt.configured {
					launcher.WithProvider(KBIngesterProviderOptions{Name: "pgvector"}, &knowledge.BindingResolver{}, kube)
				}

				var got bool
				var err error
				if path == "ingest" {
					got, err = launcher.IngestMayReachProvider(context.Background(), kb, tt.class)
				} else {
					got, err = launcher.IndexRunMayReachProvider(context.Background(), kb, tt.class, run)
				}
				if err != nil || got != tt.wantReach {
					t.Fatalf("MayReachProvider() = %t, %v; want %t", got, err, tt.wantReach)
				}
			})
		}
	}
}

func TestKBIngesterMayReachProviderIsFalseInTheInstallationNamespace(t *testing.T) {
	launcher := NewKBIngesterLauncher(nil, nil, zap.NewNop(), "ingester:v1", "", "control")
	kb := &api.KnowledgeBase{ObjectMeta: api.ObjectMeta{Name: "docs", Namespace: "control"}}
	class := &api.KnowledgeBaseClass{Spec: api.KnowledgeBaseClassSpec{BackendRef: &api.KnowledgeBackendReference{Name: "shared"}}}
	got, err := launcher.IngestMayReachProvider(context.Background(), kb, class)
	if err != nil || got {
		t.Fatalf("IngestMayReachProvider() = %t, %v; want false: Ensure rejects the namespace before any Job", got, err)
	}
}

// A Job that cannot be read leaves the answer unknown; the reconciler then retries instead of guessing.
func TestKBIngesterMayReachProviderReportsAJobLookupFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := batchv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := &faultingKBClient{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), getErrors: []error{errors.New("api unavailable")}}
	launcher := NewKBIngesterLauncher(kube, nil, zap.NewNop(), "ingester:v1", "", "control")
	kb := &api.KnowledgeBase{ObjectMeta: api.ObjectMeta{Name: "docs", Namespace: "team-a"}}
	if _, err := launcher.IngestMayReachProvider(context.Background(), kb, nil); err == nil {
		t.Fatal("IngestMayReachProvider() succeeded although the Job could not be read")
	}
}
