// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/kognition-ai/kognition/internal/aggregation"
)

func caPEM(t *testing.T, name string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

type fakeCluster struct {
	data      map[string]string
	dryRunErr error
}

func (f fakeCluster) ServerVersion(context.Context) (string, error) { return "v1.35.9", nil }
func (f fakeCluster) AuthenticationConfigMap(context.Context) (map[string]string, error) {
	return f.data, nil
}
func (f fakeCluster) DryRunCreate(context.Context, *unstructured.Unstructured) error {
	return f.dryRunErr
}
func (f fakeCluster) NodeProviderIDs(context.Context) ([]string, error) {
	return []string{"azure:///x"}, nil
}

func connectTo(data map[string]string) connector {
	return func(kubeconfig, kubeContext string) (aggregation.Cluster, error) { return fakeCluster{data: data}, nil }
}

func akslikeData(t *testing.T) map[string]string {
	return map[string]string{"requestheader-client-ca-file": caPEM(t, "front-proxy"), "client-ca-file": caPEM(t, "client"), "requestheader-allowed-names": "[]"}
}

func TestUsageErrorsExitTwoBeforeTouchingAnyCluster(t *testing.T) {
	touched := false
	connect := func(string, string) (aggregation.Cluster, error) {
		touched = true
		return nil, errors.New("must not connect")
	}
	for _, arguments := range [][]string{nil, {"--output", "xml", "--kubeconfig", "k"}, {"--kubeconfig", "k", "extra"}} {
		var stdout, stderr bytes.Buffer
		if code := run(arguments, &stdout, &stderr, connect); code != 2 {
			t.Fatalf("%v exited %d: %s", arguments, code, stderr.String())
		}
	}
	if touched {
		t.Fatal("a usage error reached the cluster")
	}
}

func TestAKSLikeClusterPrintsTheRequiredSettingAndExitsZero(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"--kubeconfig", "k", "--context", "aks"}, &stdout, &stderr, connectTo(akslikeData(t)))
	out := stdout.String()
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, stderr.String())
	}
	for _, want := range []string{"read-only", "WORKS-WITH-SETTING", "actionAPI.acceptAnyAggregatorName=true", "v1.35.9", "azure", "changes nothing"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestSharedCAExitsOneAndSaysWhy(t *testing.T) {
	data := akslikeData(t)
	shared := caPEM(t, "shared")
	data["requestheader-client-ca-file"], data["client-ca-file"] = shared, shared
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--kubeconfig", "k"}, &stdout, &stderr, connectTo(data)); code != 1 {
		t.Fatalf("exit %d: %s", code, stdout.String())
	}
	if !strings.Contains(stdout.String(), "REFUSED") || !strings.Contains(stdout.String(), "must not be installed") {
		t.Fatalf("a refusal must be explained:\n%s", stdout.String())
	}
}

func TestJSONOutputIsTheSupportMatrixRecord(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--kubeconfig", "k", "--output", "json"}, &stdout, &stderr, connectTo(akslikeData(t))); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	var report aggregation.Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, stdout.String())
	}
	if !report.ReadOnly || report.Overall != aggregation.WorksWithSetting || report.KubernetesVersion != "v1.35.9" {
		t.Fatalf("report = %+v", report)
	}
}

func TestRefusalCausedOnlyByTheIdentityIsNotReportedAsAPlatformRefusal(t *testing.T) {
	data := akslikeData(t)
	var stdout, stderr bytes.Buffer
	connect := func(string, string) (aggregation.Cluster, error) {
		return fakeCluster{data: data, dryRunErr: apierrors.NewForbidden(schema.GroupResource{Resource: "apiservices"}, "x", errors.New("no"))}, nil
	}
	if code := run([]string{"--kubeconfig", "k"}, &stdout, &stderr, connect); code != 1 {
		t.Fatalf("exit %d", code)
	}
	out := stdout.String()
	if strings.Contains(out, "must not be installed on this cluster") {
		t.Fatalf("a missing right is not a platform refusal:\n%s", out)
	}
	if !strings.Contains(out, "installing identity") {
		t.Fatalf("the output must tell the operator to rerun as the installing identity:\n%s", out)
	}
	if strings.Contains(out, "The platform is not the problem") || !strings.Contains(out, "admission polic") {
		t.Fatalf("the conclusion must stay conditional and mention admission policy:\n%s", out)
	}
	if !strings.Contains(out, "platform authentication checks passed") {
		t.Fatalf("the output may only say the platform checks passed when they did:\n%s", out)
	}
}

func TestInstallerRefusalDoesNotVouchForAPlatformItCouldNotRead(t *testing.T) {
	data := akslikeData(t)
	delete(data, "client-ca-file")
	var stdout, stderr bytes.Buffer
	connect := func(string, string) (aggregation.Cluster, error) {
		return fakeCluster{data: data, dryRunErr: apierrors.NewForbidden(schema.GroupResource{Resource: "apiservices"}, "x", errors.New("no"))}, nil
	}
	if code := run([]string{"--kubeconfig", "k"}, &stdout, &stderr, connect); code != 1 {
		t.Fatalf("exit %d", code)
	}
	out := stdout.String()
	if strings.Contains(out, "platform authentication checks passed") || !strings.Contains(out, "could not be established") {
		t.Fatalf("an unestablished platform check must not be reported as passed:\n%s", out)
	}
}

func TestConnectionFailureExitsOneWithoutAReport(t *testing.T) {
	var stdout, stderr bytes.Buffer
	connect := func(string, string) (aggregation.Cluster, error) { return nil, errors.New("no such context") }
	if code := run([]string{"--kubeconfig", "k"}, &stdout, &stderr, connect); code != 1 || !strings.Contains(stderr.String(), "no such context") {
		t.Fatalf("exit %d, stderr = %s", code, stderr.String())
	}
}
