// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Package actionapi is the aggregated action API server (ADR-0035): an API server for
// actions.kognition.dev that stores nothing and takes its callers' identity only from the
// kube-apiserver's aggregation layer.
//
// This package holds the authentication boundary. The Kubernetes library verifies the
// aggregator's certificate and reads the forwarded headers; the code here decides whether
// the platform's published trust may be used at all, and refuses when it may not.
package actionapi

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
)

const (
	// AuthenticationConfigMapNamespace and AuthenticationConfigMapName locate the ConfigMap
	// in which the kube-apiserver publishes the aggregation layer's trust.
	AuthenticationConfigMapNamespace = "kube-system"
	AuthenticationConfigMapName      = "extension-apiserver-authentication"

	keyRequestHeaderCA   = "requestheader-client-ca-file"
	keyClientCA          = "client-ca-file"
	keyAllowedNames      = "requestheader-allowed-names"
	keyUsernameHeaders   = "requestheader-username-headers"
	keyUIDHeaders        = "requestheader-uid-headers"
	keyGroupHeaders      = "requestheader-group-headers"
	keyExtraHeaderPrefix = "requestheader-extra-headers-prefix"
)

var headerName = regexp.MustCompile("^[!#$%&'*+\\-.^_`|~0-9A-Za-z]+$")

// Settings are the operator's choices about how far to trust what the platform publishes.
type Settings struct {
	// CommonNames pins the aggregator's certificate name (the chart value
	// actionAPI.aggregatorCommonNames). When the platform also publishes a list, a name must be
	// in both.
	CommonNames []string
	// AcceptAnyName accepts any name signed by the request-header CA when the platform
	// publishes none (actionAPI.acceptAnyAggregatorName). It never applies when a name is pinned
	// or published, and a shared CA is refused whatever it says.
	AcceptAnyName bool
	// UIDHeader names a header that carries the caller's UID on a platform that forwards it
	// but does not publish its name (actionAPI.uidHeader).
	UIDHeader string
}

// Validate checks the settings can be used.
func (s Settings) Validate() error {
	if s.UIDHeader != "" && !headerName.MatchString(strings.TrimSpace(s.UIDHeader)) {
		return fmt.Errorf("the UID header %q is not a valid HTTP header name", s.UIDHeader)
	}
	return nil
}

// Trust is what the aggregation layer's published configuration allows the server to
// believe, after the server's own refusals. It is immutable once built.
type Trust struct {
	// Roots holds the request-header CA certificates that may sign the aggregator's certificate.
	Roots *x509.CertPool
	// CABundle is the PEM of the request-header CA.
	CABundle []byte
	// CAFingerprint identifies the request-header CA, so a rotation can be told apart in logs.
	CAFingerprint string
	// AllowedNames are the certificate names that may be the aggregator's. Empty means any
	// name signed by the CA, and is allowed only when AcceptAnyName is set.
	AllowedNames  []string
	AcceptAnyName bool

	UsernameHeaders     []string
	UIDHeaders          []string
	GroupHeaders        []string
	ExtraHeaderPrefixes []string

	// ClientCAs are the certificates of the platform's client CA. No verified chain may pass
	// through one of them (see RefuseClientCAChain).
	ClientCAs []*x509.Certificate
}

// RefuseClientCAChain refuses a client certificate whose chain to the request-header CA passes
// through a certificate of the client CA, by identity or by key. The ConfigMap alone cannot show
// every such hierarchy: with the request-header CA R, an intermediate I that is not published,
// and the client CA C below it, publishing R and C looks separate. But I is a public certificate,
// the verifier accepts intermediates the client sends, and a holder of a certificate from C
// can send I, so the chain R, I, C, leaf verifies and the aggregator's name is one certificate
// request away. Judging the verified chain closes every shape of that, whatever the depth.
// peer is the certificate chain the client presented, leaf first. A chain that does not verify
// is left to the library, which refuses it.
func (t *Trust) RefuseClientCAChain(peer []*x509.Certificate) error {
	if len(peer) == 0 {
		return nil
	}
	intermediates := x509.NewCertPool()
	for _, cert := range peer[1:] {
		intermediates.AddCert(cert)
	}
	chains, err := peer[0].Verify(x509.VerifyOptions{Roots: t.Roots, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	if err != nil {
		return nil
	}
	for _, chain := range chains {
		for _, cert := range chain {
			for _, client := range t.ClientCAs {
				if bytes.Equal(cert.Raw, client.Raw) || bytes.Equal(cert.RawSubjectPublicKeyInfo, client.RawSubjectPublicKeyInfo) {
					return errors.New("the client certificate chains to the request-header CA through a client CA")
				}
			}
		}
	}
	return nil
}

// EvaluateTrust turns the platform's ConfigMap into a Trust, or refuses and says why. It
// refuses when:
//   - the ConfigMap publishes no request-header CA: the kube-apiserver was started without
//     the --requestheader-* flags, so the aggregation layer is off and there is nothing to
//     authenticate against;
//   - no header names the caller;
//   - the request-header CA is the client CA, or signs with the same key, in any certificate
//     of either bundle. Anyone who can obtain a client certificate from that CA could then ask
//     for the aggregator's name, so a pinned name protects nothing. There is no opt-out;
//   - the platform publishes no client CA, so that the two cannot be shown to differ;
//   - no certificate name is allowed: nothing is published, nothing is pinned and any name is
//     not accepted explicitly, or none of the pinned names is published.
func EvaluateTrust(cm *corev1.ConfigMap, settings Settings) (*Trust, error) {
	if cm == nil {
		return nil, errors.New("the authentication ConfigMap is missing")
	}
	if err := settings.Validate(); err != nil {
		return nil, err
	}

	requestHeaderPEM := cm.Data[keyRequestHeaderCA]
	if strings.TrimSpace(requestHeaderPEM) == "" {
		return nil, fmt.Errorf("the ConfigMap has no %s: the kube-apiserver was started without the --requestheader-* flags, so the aggregation layer is off", keyRequestHeaderCA)
	}
	requestHeaderCAs, err := parseCertificates(requestHeaderPEM)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", keyRequestHeaderCA, err)
	}

	clientPEM := cm.Data[keyClientCA]
	if strings.TrimSpace(clientPEM) == "" {
		return nil, fmt.Errorf("the ConfigMap has no %s, so the request-header CA cannot be shown to differ from the client CA", keyClientCA)
	}
	clientCAs, err := parseCertificates(clientPEM)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", keyClientCA, err)
	}
	if err := refuseSharedCA(requestHeaderCAs, clientCAs); err != nil {
		return nil, err
	}

	usernameHeaders, err := headerList(cm, keyUsernameHeaders)
	if err != nil {
		return nil, err
	}
	if len(usernameHeaders) == 0 {
		return nil, fmt.Errorf("the ConfigMap publishes no %s, so there is no header to read the caller from", keyUsernameHeaders)
	}
	uidHeaders, err := headerList(cm, keyUIDHeaders)
	if err != nil {
		return nil, err
	}
	if configured := strings.TrimSpace(settings.UIDHeader); configured != "" && !containsFold(uidHeaders, configured) {
		uidHeaders = append(uidHeaders, configured)
	}
	groupHeaders, err := headerList(cm, keyGroupHeaders)
	if err != nil {
		return nil, err
	}
	extraPrefixes, err := headerList(cm, keyExtraHeaderPrefix)
	if err != nil {
		return nil, err
	}

	published, err := headerList(cm, keyAllowedNames)
	if err != nil {
		return nil, err
	}
	names, acceptAny, err := allowedNames(published, settings)
	if err != nil {
		return nil, err
	}

	roots := x509.NewCertPool()
	var bundle []byte
	var raws []string
	now := time.Now()
	valid := false
	for _, cert := range requestHeaderCAs {
		valid = valid || (!now.Before(cert.NotBefore) && !now.After(cert.NotAfter))
		raws = append(raws, string(cert.Raw))
	}
	if !valid {
		return nil, fmt.Errorf("none of the %d certificates in %s is valid now (the latest expires %s, the earliest starts %s): no aggregator certificate can verify against it", len(requestHeaderCAs), keyRequestHeaderCA, latestExpiry(requestHeaderCAs).Format(time.RFC3339), earliestStart(requestHeaderCAs).Format(time.RFC3339))
	}
	// The fingerprint names the set of CAs, not how the bundle was written, so a re-ordered or
	// de-duplicated bundle is not logged as a rotation.
	sort.Strings(raws)
	raws = slices.Compact(raws)
	hash := sha256.New()
	for _, raw := range raws {
		hash.Write([]byte(raw))
	}
	for _, cert := range requestHeaderCAs {
		roots.AddCert(cert)
		bundle = append(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
	}
	return &Trust{
		Roots: roots, CABundle: bundle, CAFingerprint: hex.EncodeToString(hash.Sum(nil)),
		AllowedNames: names, AcceptAnyName: acceptAny,
		UsernameHeaders: usernameHeaders, UIDHeaders: uidHeaders, GroupHeaders: groupHeaders, ExtraHeaderPrefixes: extraPrefixes,
		ClientCAs: clientCAs,
	}, nil
}

// allowedNames applies the rule exactly: the certificate's name must be among the configured
// names when any are configured, and must also be among the published names when the platform
// publishes any. An empty published list restricts nothing, which is the library's own rule, so
// it is accepted only when the operator pinned a name or said any name is acceptable.
func allowedNames(published []string, settings Settings) (names []string, acceptAny bool, err error) {
	var configured []string
	for _, name := range settings.CommonNames {
		if name = strings.TrimSpace(name); name != "" && !contains(configured, name) {
			configured = append(configured, name)
		}
	}
	switch {
	case len(configured) > 0 && len(published) > 0:
		for _, name := range configured {
			if contains(published, name) {
				names = append(names, name)
			}
		}
		if len(names) == 0 {
			return nil, false, fmt.Errorf("none of the configured aggregatorCommonNames %v is in the names the platform publishes %v", configured, published)
		}
		return names, false, nil
	case len(configured) > 0:
		return configured, false, nil
	case len(published) > 0:
		return published, false, nil
	case settings.AcceptAnyName:
		return nil, true, nil
	}
	return nil, false, errors.New("the platform publishes no allowed aggregator names and none is configured: set aggregatorCommonNames to pin the name, or acceptAnyAggregatorName to accept any name signed by the request-header CA")
}

func refuseSharedCA(requestHeader, client []*x509.Certificate) error {
	for _, a := range requestHeader {
		for _, b := range client {
			switch {
			case bytes.Equal(a.Raw, b.Raw):
				return errors.New("the request-header CA is the same certificate as the client CA: anyone who can obtain a client certificate could present the aggregator's name, so the action API is not installed on this platform")
			case bytes.Equal(a.RawSubjectPublicKeyInfo, b.RawSubjectPublicKeyInfo):
				return errors.New("the request-header CA signs with the same key as the client CA: anyone who can obtain a client certificate could present the aggregator's name, so the action API is not installed on this platform")
			case b.CheckSignatureFrom(a) == nil:
				// A client CA issued by the request-header CA: a certificate it signs chains to the
				// request-header CA, and its holder can send this published intermediate with it.
				// (A CA further down needs the one above it, which is itself published and refused here.)
				return errors.New("a client CA is issued by the request-header CA: a certificate it signs chains to the request-header CA, so anyone who can obtain a client certificate could present the aggregator's name, and the action API is not installed on this platform")
			}
		}
	}
	return nil
}

func latestExpiry(certs []*x509.Certificate) time.Time {
	var latest time.Time
	for _, cert := range certs {
		if cert.NotAfter.After(latest) {
			latest = cert.NotAfter
		}
	}
	return latest
}

func earliestStart(certs []*x509.Certificate) time.Time {
	earliest := certs[0].NotBefore
	for _, cert := range certs {
		if cert.NotBefore.Before(earliest) {
			earliest = cert.NotBefore
		}
	}
	return earliest
}

func parseCertificates(data string) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	rest := []byte(data)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("a certificate in the bundle cannot be parsed: %w", err)
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		return nil, errors.New("the bundle holds no certificate")
	}
	return certs, nil
}

// headerList reads a JSON array of header names or prefixes the way the library does: a missing
// or empty value is an empty list, and a blank entry is an error.
func headerList(cm *corev1.ConfigMap, key string) ([]string, error) {
	raw := cm.Data[key]
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, fmt.Errorf("%s is not a JSON list of strings: %w", key, err)
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, fmt.Errorf("%s holds a blank entry", key)
		}
		out = append(out, value)
	}
	return out, nil
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func containsFold(values []string, want string) bool {
	for _, value := range values {
		if strings.EqualFold(value, want) {
			return true
		}
	}
	return false
}
