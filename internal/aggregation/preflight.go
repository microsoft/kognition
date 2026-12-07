// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Package aggregation implements the read-only platform preflight that ADR-0035
// (decision 11) requires before the action API is installed. It inspects what a
// cluster publishes about the Kubernetes aggregation layer and whether the
// installing identity may create the three cluster objects the server needs. It
// never changes the cluster: the only write it issues is a server-side dry-run.
package aggregation

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Verdict is the outcome of one check, using the vocabulary of ADR-0035 decision 11:
// a platform item works, works with a stated setting, or is refused.
type Verdict string

const (
	// Pass means the item is as the design needs it.
	Pass Verdict = "pass"
	// WorksWithSetting means the design supports the item with an explicit chart setting.
	WorksWithSetting Verdict = "works-with-setting"
	// Refused means the design refuses to run (or the installer cannot proceed) on this item.
	Refused Verdict = "refused"
	// Unknown means the preflight could not establish the item, so it must not be assumed safe.
	Unknown Verdict = "unknown"
	// Info is advisory and never affects the overall verdict.
	Info Verdict = "info"
)

// Finding is one checked item.
type Finding struct {
	ID      string  `json:"id"`
	Title   string  `json:"title"`
	Verdict Verdict `json:"verdict"`
	Detail  string  `json:"detail"`
	// Setting names the chart value an operator must set, when the verdict is works-with-setting.
	Setting string `json:"setting,omitempty"`
}

// Report is the preflight result and the record that goes in the support matrix.
type Report struct {
	ReadOnly          bool      `json:"readOnly"`
	CheckedAt         time.Time `json:"checkedAt"`
	KubernetesVersion string    `json:"kubernetesVersion"`
	Platform          string    `json:"platform"`
	Overall           Verdict   `json:"overall"`
	Findings          []Finding `json:"findings"`
}

// Blocking reports whether the action API must not be installed on this cluster as it is.
func (r Report) Blocking() bool { return r.Overall == Refused || r.Overall == Unknown }

// PlatformRefused reports whether the cluster itself, as opposed to the identity running
// the preflight, makes the design refuse to run. A missing right is not a platform fact.
func (r Report) PlatformRefused() bool {
	for _, item := range r.Findings {
		if item.Verdict == Refused && !strings.HasPrefix(item.ID, "installer-") {
			return true
		}
	}
	return false
}

// PlatformUnestablished reports whether a platform check (as opposed to an installer probe)
// could not be established.
func (r Report) PlatformUnestablished() bool {
	for _, item := range r.Findings {
		if item.Verdict == Unknown && !strings.HasPrefix(item.ID, "installer-") {
			return true
		}
	}
	return false
}

// Cluster is the read-only view of a cluster the preflight needs.
type Cluster interface {
	ServerVersion(ctx context.Context) (string, error)
	// AuthenticationConfigMap returns the data of kube-system/extension-apiserver-authentication.
	AuthenticationConfigMap(ctx context.Context) (map[string]string, error)
	// DryRunCreate asks the API server to validate and authorize a create without persisting it.
	DryRunCreate(ctx context.Context, object *unstructured.Unstructured) error
	// NodeProviderIDs returns node provider IDs, used only to name the platform. Best effort.
	NodeProviderIDs(ctx context.Context) ([]string, error)
}

const (
	keyRequestHeaderCA = "requestheader-client-ca-file"
	keyClientCA        = "client-ca-file"
	keyAllowedNames    = "requestheader-allowed-names"
	keyUIDHeaders      = "requestheader-uid-headers"

	settingAcceptAnyName = "actionAPI.acceptAnyAggregatorName=true"
)

// Check runs every preflight item and returns the report. It does not fail as a whole:
// an item it cannot establish is reported as Unknown.
func Check(ctx context.Context, cluster Cluster, now time.Time) Report {
	report := Report{ReadOnly: true, CheckedAt: now.UTC(), Platform: "unknown"}
	if version, err := cluster.ServerVersion(ctx); err == nil {
		report.KubernetesVersion = version
	}
	if ids, err := cluster.NodeProviderIDs(ctx); err == nil {
		report.Platform = platformFromProviderIDs(ids)
	}
	report.Findings = append(report.Findings, authenticationFindings(ctx, cluster)...)
	for _, probe := range installerProbes() {
		report.Findings = append(report.Findings, dryRunFinding(ctx, cluster, probe))
	}
	report.Overall = overall(report.Findings)
	return report
}

func overall(findings []Finding) Verdict {
	result := Pass
	for _, item := range findings {
		switch item.Verdict {
		case Refused:
			return Refused
		case Unknown:
			result = Unknown
		case WorksWithSetting:
			if result == Pass {
				result = WorksWithSetting
			}
		}
	}
	return result
}

func authenticationFindings(ctx context.Context, cluster Cluster) []Finding {
	data, err := cluster.AuthenticationConfigMap(ctx)
	switch {
	case apierrors.IsNotFound(err):
		return []Finding{{ID: "configmap", Title: "extension-apiserver-authentication ConfigMap", Verdict: Refused,
			Detail: "kube-system/extension-apiserver-authentication does not exist. The API server was started without the aggregation layer, so there is nothing to authenticate the action server against."}}
	case err != nil:
		return []Finding{{ID: "configmap", Title: "extension-apiserver-authentication ConfigMap", Verdict: Unknown,
			Detail: "the ConfigMap could not be read (" + err.Error() + "). The identity running the preflight needs get on configmaps in kube-system."}}
	}
	findings := []Finding{{ID: "configmap", Title: "extension-apiserver-authentication ConfigMap", Verdict: Pass, Detail: "readable"}}

	requestHeaderCAs, parseErr := parseCAs(data[keyRequestHeaderCA])
	switch {
	case data[keyRequestHeaderCA] == "":
		findings = append(findings, Finding{ID: "request-header-ca", Title: "Request-header CA", Verdict: Refused,
			Detail: "the ConfigMap has no " + keyRequestHeaderCA + ". The API server was started without the --requestheader-* flags, so aggregation is off."})
		return findings
	case parseErr != nil || requestHeaderCAs.empty():
		findings = append(findings, Finding{ID: "request-header-ca", Title: "Request-header CA", Verdict: Refused,
			Detail: keyRequestHeaderCA + " does not contain a parseable certificate."})
		return findings
	}
	findings = append(findings, Finding{ID: "request-header-ca", Title: "Request-header CA", Verdict: Pass,
		Detail: fmt.Sprintf("%d certificate(s) published", len(requestHeaderCAs.certificates))})

	separation := separationFinding(data, requestHeaderCAs)
	findings = append(findings, separation, namesFinding(data, separation.Verdict), uidFinding(data))
	return findings
}

func separationFinding(data map[string]string, requestHeaderCAs caSet) Finding {
	finding := Finding{ID: "ca-separation", Title: "Request-header CA is separate from the client CA"}
	clientCAs, err := parseCAs(data[keyClientCA])
	if data[keyClientCA] == "" || err != nil || clientCAs.empty() {
		finding.Verdict = Unknown
		finding.Detail = "the client CA is not published as " + keyClientCA + ", so separation cannot be proven and the design does not assume it."
		return finding
	}
	for digest := range requestHeaderCAs.certificates {
		if clientCAs.certificates[digest] {
			finding.Verdict = Refused
			finding.Detail = "a certificate is in both the request-header CA and the client CA. Anyone who can obtain a client certificate (for example through certificate signing) could present the aggregator's name, so a name check is not a control. The action API is not installed on such a platform."
			return finding
		}
	}
	// Different certificates can share one signing key (for example a re-issued CA), and a
	// client certificate signed by that key validates against both.
	for digest := range requestHeaderCAs.keys {
		if clientCAs.keys[digest] {
			finding.Verdict = Refused
			finding.Detail = "the request-header CA and the client CA use the same signing key, in different certificates. A client certificate signed by that key is trusted by both, so a name check is not a control. The action API is not installed on such a platform."
			return finding
		}
	}
	finding.Verdict = Pass
	finding.Detail = "no certificate and no signing key appears in both bundles"
	return finding
}

// parseNames reads a published JSON list of strings. Malformed data is an error: a partly
// decoded list must not be mistaken for a valid one.
func parseNames(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return nil, err
	}
	return names, nil
}

func namesFinding(data map[string]string, separation Verdict) Finding {
	finding := Finding{ID: "allowed-names", Title: "Allowed aggregator common names"}
	names, err := parseNames(data[keyAllowedNames])
	if err != nil {
		finding.Verdict = Unknown
		finding.Detail = keyAllowedNames + " is not a JSON list of names."
		return finding
	}
	if len(names) > 0 {
		finding.Verdict = Pass
		finding.Detail = "restricted to: " + strings.Join(names, ", ")
		return finding
	}
	switch separation {
	case Pass:
		finding.Verdict = WorksWithSetting
		finding.Setting = settingAcceptAnyName
		finding.Detail = "the platform publishes an empty list, which accepts any name signed by the request-header CA. That is acceptable only because the CAs are separate. Set " + settingAcceptAnyName + ", read the verified name the server logs on its first aggregator connection, pin it in actionAPI.aggregatorCommonNames, then turn the setting off."
	case Refused:
		finding.Verdict = Refused
		finding.Detail = "the list is empty and the CAs are not separate, so any client certificate could pass the name check."
	default:
		finding.Verdict = Unknown
		finding.Detail = "the list is empty and CA separation is unproven, so the accept-any-name setting is not offered."
	}
	return finding
}

func uidFinding(data map[string]string) Finding {
	finding := Finding{ID: "uid-header", Title: "UID header published"}
	headers, err := parseNames(data[keyUIDHeaders])
	if err != nil {
		finding.Verdict = Unknown
		finding.Detail = keyUIDHeaders + " is not a JSON list of header names, so what the platform forwards cannot be established."
		return finding
	}
	if len(headers) > 0 {
		finding.Verdict = Pass
		finding.Detail = "published as " + strings.Join(headers, ", ")
		return finding
	}
	finding.Verdict = Info
	finding.Detail = "not published, so the server never sees a UID and ownership falls back to the username. Some platforms forward a UID without publishing it (AKS 1.35.9 forwards X-Remote-Uid). Set actionAPI.uidHeader only after the end-to-end test shows the platform both forwards the UID and strips a client-supplied one."
	return finding
}

// caSet is what a PEM bundle trusts: each certificate and each signing key.
type caSet struct {
	certificates map[[32]byte]bool
	keys         map[[32]byte]bool
}

func (set caSet) empty() bool { return len(set.certificates) == 0 }

// parseCAs returns the SHA-256 of every certificate and of every certificate's public key.
func parseCAs(bundle string) (caSet, error) {
	set := caSet{certificates: map[[32]byte]bool{}, keys: map[[32]byte]bool{}}
	rest := []byte(bundle)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return caSet{}, err
		}
		set.certificates[sha256.Sum256(block.Bytes)] = true
		set.keys[sha256.Sum256(certificate.RawSubjectPublicKeyInfo)] = true
	}
	return set, nil
}

func platformFromProviderIDs(ids []string) string {
	counts := map[string]int{}
	for _, id := range ids {
		switch {
		case strings.HasPrefix(id, "azure://"):
			counts["azure"]++
		case strings.HasPrefix(id, "aws://"):
			counts["aws"]++
		case strings.HasPrefix(id, "gce://"):
			counts["gcp"]++
		}
	}
	best, bestCount := "unknown", 0
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if counts[name] > bestCount {
			best, bestCount = name, counts[name]
		}
	}
	return best
}

type installerProbe struct {
	id, title string
	object    *unstructured.Unstructured
}

// installerProbes are the three cluster objects ADR-0035 decision 13 needs. The names are
// throwaway: nothing is persisted, so a clash with a real object cannot occur.
func installerProbes() []installerProbe {
	subject := []any{map[string]any{"kind": "ServiceAccount", "name": "kognition-preflight", "namespace": "kognition-system"}}
	rbac := func(kind, name, namespace, roleKind, role string) *unstructured.Unstructured {
		object := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "rbac.authorization.k8s.io/v1", "kind": kind,
			"metadata": map[string]any{"name": name},
			"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": roleKind, "name": role},
			"subjects": subject,
		}}
		if namespace != "" {
			object.SetNamespace(namespace)
		}
		return object
	}
	apiService := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiregistration.k8s.io/v1", "kind": "APIService",
		"metadata": map[string]any{"name": "v1alpha1.preflight.kognition.dev"},
		"spec": map[string]any{
			"group": "preflight.kognition.dev", "version": "v1alpha1", "groupPriorityMinimum": int64(1000), "versionPriority": int64(15),
			"service": map[string]any{"name": "kognition-preflight", "namespace": "kognition-system", "port": int64(443)},
		},
	}}
	return []installerProbe{
		{"installer-apiservice", "Installer may create the APIService", apiService},
		{"installer-rolebinding", "Installer may bind extension-apiserver-authentication-reader", rbac("RoleBinding", "kognition-preflight-auth-reader", "kube-system", "Role", "extension-apiserver-authentication-reader")},
		{"installer-clusterrolebinding", "Installer may bind system:auth-delegator", rbac("ClusterRoleBinding", "kognition-preflight-auth-delegator", "", "ClusterRole", "system:auth-delegator")},
	}
}

func dryRunFinding(ctx context.Context, cluster Cluster, probe installerProbe) Finding {
	finding := Finding{ID: probe.id, Title: probe.title}
	err := cluster.DryRunCreate(ctx, probe.object.DeepCopy())
	switch {
	case err == nil:
		finding.Verdict, finding.Detail = Pass, "server-side dry-run admitted; nothing was created"
	case apierrors.IsForbidden(err):
		finding.Verdict, finding.Detail = Refused, "forbidden: "+err.Error()
	case apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || apierrors.IsNotFound(err) || apierrors.IsMethodNotSupported(err):
		// A definitive answer about this object. Timeouts, throttling and server errors are
		// not: they say nothing about whether the object would be admitted.
		finding.Verdict, finding.Detail = Refused, "rejected: "+err.Error()
	default:
		finding.Verdict, finding.Detail = Unknown, "could not be checked: "+err.Error()
	}
	return finding
}
