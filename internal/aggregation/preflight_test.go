// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package aggregation

import (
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
)

func newCAPEM(t *testing.T, name string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

type fakeCluster struct {
	version     string
	data        map[string]string
	dataErr     error
	dryRunErr   map[string]error
	providerIDs []string
	dryRun      []string
}

func (f *fakeCluster) ServerVersion(context.Context) (string, error) { return f.version, nil }
func (f *fakeCluster) AuthenticationConfigMap(context.Context) (map[string]string, error) {
	return f.data, f.dataErr
}
func (f *fakeCluster) DryRunCreate(_ context.Context, object *unstructured.Unstructured) error {
	f.dryRun = append(f.dryRun, object.GetKind())
	return f.dryRunErr[object.GetKind()]
}
func (f *fakeCluster) NodeProviderIDs(context.Context) ([]string, error) { return f.providerIDs, nil }

func akslike(t *testing.T) *fakeCluster {
	return &fakeCluster{
		version: "v1.35.9", providerIDs: []string{"azure:///subscriptions/x/virtualMachineScaleSets/y/virtualMachines/0"},
		data: map[string]string{
			"requestheader-client-ca-file": newCAPEM(t, "front-proxy"), "client-ca-file": newCAPEM(t, "client"),
			"requestheader-allowed-names": "[]", "requestheader-username-headers": `["X-Remote-User"]`,
			"requestheader-group-headers": `["X-Remote-Group"]`, "requestheader-extra-headers-prefix": `["X-Remote-Extra-"]`,
		},
	}
}

func finding(t *testing.T, report Report, id string) Finding {
	t.Helper()
	for _, item := range report.Findings {
		if item.ID == id {
			return item
		}
	}
	t.Fatalf("no finding %q in %+v", id, report.Findings)
	return Finding{}
}

func TestAKSLikeClusterWorksWithTheAcceptAnyNameSetting(t *testing.T) {
	cluster := akslike(t)
	report := Check(context.Background(), cluster, time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC))

	if report.Overall != WorksWithSetting || report.Blocking() {
		t.Fatalf("overall = %s blocking=%t: %+v", report.Overall, report.Blocking(), report.Findings)
	}
	if got := finding(t, report, "ca-separation").Verdict; got != Pass {
		t.Fatalf("separate CAs = %s", got)
	}
	names := finding(t, report, "allowed-names")
	if names.Verdict != WorksWithSetting || !strings.Contains(names.Setting, "acceptAnyAggregatorName") {
		t.Fatalf("empty published list must name the explicit setting: %+v", names)
	}
	if got := finding(t, report, "uid-header"); got.Verdict != Info || !strings.Contains(got.Detail, "username") {
		t.Fatalf("unpublished UID header must say ownership falls back to the username: %+v", got)
	}
	if report.Platform != "azure" || report.KubernetesVersion != "v1.35.9" || !report.ReadOnly {
		t.Fatalf("identity fields: %+v", report)
	}
	for _, kind := range []string{"APIService", "RoleBinding", "ClusterRoleBinding"} {
		if finding(t, report, "installer-"+strings.ToLower(kind)).Verdict != Pass {
			t.Fatalf("dry-run of %s not reported as passing", kind)
		}
	}
}

func TestPublishedNamesAndUIDHeaderPassWithoutSettings(t *testing.T) {
	cluster := akslike(t)
	cluster.data["requestheader-allowed-names"] = `["front-proxy-client"]`
	cluster.data["requestheader-uid-headers"] = `["X-Remote-Uid"]`
	report := Check(context.Background(), cluster, time.Now())
	if report.Overall != Pass {
		t.Fatalf("overall = %s: %+v", report.Overall, report.Findings)
	}
	if got := finding(t, report, "uid-header").Verdict; got != Pass {
		t.Fatalf("published UID header = %s", got)
	}
}

func TestSharedClientAndRequestHeaderCARefusesEvenWithPublishedNames(t *testing.T) {
	cluster := akslike(t)
	shared := newCAPEM(t, "shared")
	cluster.data["requestheader-client-ca-file"], cluster.data["client-ca-file"] = shared, shared
	cluster.data["requestheader-allowed-names"] = `["front-proxy-client"]`
	report := Check(context.Background(), cluster, time.Now())
	if report.Overall != Refused || !report.Blocking() {
		t.Fatalf("overall = %s", report.Overall)
	}
	if got := finding(t, report, "ca-separation"); got.Verdict != Refused || !strings.Contains(got.Detail, "certificate signing") {
		t.Fatalf("shared CA must be refused with the reason: %+v", got)
	}
}

func TestAnyCertificateInBothBundlesCountsAsShared(t *testing.T) {
	cluster := akslike(t)
	overlap := newCAPEM(t, "overlap")
	cluster.data["requestheader-client-ca-file"] = newCAPEM(t, "front-proxy") + overlap
	cluster.data["client-ca-file"] = overlap + newCAPEM(t, "client")
	if got := finding(t, Check(context.Background(), cluster, time.Now()), "ca-separation").Verdict; got != Refused {
		t.Fatalf("a single shared certificate must be refused, got %s", got)
	}
}

func TestEmptyPublishedNamesAreNotAcceptedWhenCAsAreNotProvenSeparate(t *testing.T) {
	cluster := akslike(t)
	delete(cluster.data, "client-ca-file")
	report := Check(context.Background(), cluster, time.Now())
	if got := finding(t, report, "ca-separation").Verdict; got != Unknown {
		t.Fatalf("unpublished client CA = %s, want unknown", got)
	}
	if finding(t, report, "allowed-names").Verdict == WorksWithSetting {
		t.Fatal("the accept-any-name setting must not be offered when CA separation is unproven")
	}
	if report.Overall != Unknown || !report.Blocking() {
		t.Fatalf("overall = %s", report.Overall)
	}
}

func TestMissingAggregationLayerIsRefused(t *testing.T) {
	notFound := akslike(t)
	notFound.data, notFound.dataErr = nil, apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, "extension-apiserver-authentication")
	if got := Check(context.Background(), notFound, time.Now()); got.Overall != Refused {
		t.Fatalf("absent ConfigMap = %s", got.Overall)
	}

	noCA := akslike(t)
	delete(noCA.data, "requestheader-client-ca-file")
	report := Check(context.Background(), noCA, time.Now())
	if got := finding(t, report, "request-header-ca"); got.Verdict != Refused || !strings.Contains(got.Detail, "--requestheader") {
		t.Fatalf("API server without the aggregation flags: %+v", got)
	}

	garbage := akslike(t)
	garbage.data["requestheader-client-ca-file"] = "not a certificate"
	if got := finding(t, Check(context.Background(), garbage, time.Now()), "request-header-ca").Verdict; got != Refused {
		t.Fatalf("unparseable CA = %s", got)
	}
}

func TestPreflightIdentityWithoutReadRightIsUnknownNotRefused(t *testing.T) {
	cluster := akslike(t)
	cluster.data, cluster.dataErr = nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "extension-apiserver-authentication", errors.New("no"))
	report := Check(context.Background(), cluster, time.Now())
	if report.Overall != Unknown || !report.Blocking() {
		t.Fatalf("overall = %s", report.Overall)
	}
}

func TestInstallerRightsAreReportedPerObject(t *testing.T) {
	cluster := akslike(t)
	cluster.dryRunErr = map[string]error{
		"ClusterRoleBinding": apierrors.NewForbidden(schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "clusterrolebindings"}, "x", errors.New("escalation")),
		"APIService":         context.DeadlineExceeded,
	}
	report := Check(context.Background(), cluster, time.Now())
	if got := finding(t, report, "installer-clusterrolebinding"); got.Verdict != Refused || !strings.Contains(got.Detail, "forbidden") {
		t.Fatalf("forbidden dry-run: %+v", got)
	}
	if got := finding(t, report, "installer-apiservice").Verdict; got != Unknown {
		t.Fatalf("timed-out dry-run = %s, want unknown", got)
	}
	if finding(t, report, "installer-rolebinding").Verdict != Pass || report.Overall != Refused {
		t.Fatalf("the other object must still be checked: %+v", report)
	}
}

func TestPlatformIsDerivedFromNodeProviderIDs(t *testing.T) {
	for providerID, want := range map[string]string{"aws:///us-east-1a/i-1": "aws", "gce://project/zone/node": "gcp", "kind://docker/x": "unknown", "": "unknown"} {
		cluster := akslike(t)
		cluster.providerIDs = []string{providerID}
		if got := Check(context.Background(), cluster, time.Now()).Platform; got != want {
			t.Fatalf("%q => %q, want %q", providerID, got, want)
		}
	}
}

func TestReportIsMachineReadableForTheSupportMatrix(t *testing.T) {
	report := Check(context.Background(), akslike(t), time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"readOnly":true`, `"kubernetesVersion":"v1.35.9"`, `"platform":"azure"`, `"checkedAt":"2026-12-07T10:00:00Z"`, `"overall":"works-with-setting"`} {
		if !strings.Contains(string(encoded), want) {
			t.Fatalf("report JSON lacks %s: %s", want, encoded)
		}
	}
	if strings.Contains(string(encoded), "BEGIN CERTIFICATE") {
		t.Fatal("the report must not embed certificate bodies")
	}
}
