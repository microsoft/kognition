// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A client CA that is subordinate to the request-header CA (an intermediate under a shared
// root) has a different certificate and a different key, so the identity and key checks miss
// it. A certificate it issues chains to the request-header CA, and its holder can send the
// intermediate (which client-ca-file publishes) along with it. The aggregator's name is then
// one certificate request away, so the platform is refused like any other shared CA.
func TestEvaluateTrustRefusesAClientCASubordinateToTheRequestHeaderCA(t *testing.T) {
	root := newTestCA(t, "root")
	sub := root.subCA(t, "client-sub-ca")
	subsub := sub.subCA(t, "client-subsub-ca")
	other := newTestCA(t, "other")

	for name, tc := range map[string]struct{ requestHeader, client string }{
		"a sub-CA":                        {joinPEM(root), joinPEM(sub)},
		"a sub-CA and its own sub-CA":     {joinPEM(root), joinPEM(subsub, sub)},
		"a sub-CA inside a larger bundle": {joinPEM(other, root), joinPEM(newTestCA(t, "x"), sub)},
		"a request-header intermediate with a client sub-CA of it": {joinPEM(sub), joinPEM(subsub)},
	} {
		for settingsName, settings := range map[string]Settings{"defaults": {}, "pinned": {CommonNames: []string{"front-proxy-client"}}, "any name": {AcceptAnyName: true}} {
			t.Run(name+"/"+settingsName, func(t *testing.T) {
				cm := platformConfigMap(root, other, map[string]string{keyRequestHeaderCA: tc.requestHeader, keyClientCA: tc.client})
				if _, err := EvaluateTrust(cm, settings); err == nil || !strings.Contains(err.Error(), "client CA") {
					t.Fatalf("want a refusal naming the client CA, got %v", err)
				}
			})
		}
	}

	t.Run("the reverse is safe: a client root over a request-header sub-CA", func(t *testing.T) {
		// A certificate from the request-header sub-CA does not chain to the client root's
		// pool in the direction that matters, and the request-header trust is only the sub-CA.
		cm := platformConfigMap(root, other, map[string]string{keyRequestHeaderCA: joinPEM(sub), keyClientCA: joinPEM(other)})
		if _, err := EvaluateTrust(cm, Settings{}); err != nil {
			t.Fatalf("unrelated CAs were refused: %v", err)
		}
	})
}

// A client CA that sits further down the request-header CA's hierarchy (R, then an intermediate
// I, then the client CA C) cannot be told from the ConfigMap alone: the platform publishes R and C
// and not I. But I is a public certificate, and a holder of a certificate from C can send I along
// with it, so the verifier builds R, I, C, leaf. The request is therefore judged on its verified
// chain: any chain that passes through a client CA is refused, wherever that CA sits.
func TestAClientCAReachedThroughAnUnpublishedIntermediateGivesNoIdentity(t *testing.T) {
	root, other, serverCA := newTestCA(t, "root"), newTestCA(t, "other"), newTestCA(t, "serving-ca")
	intermediate := root.subCA(t, "intermediate")
	clientCA := intermediate.subCA(t, "client-ca")
	cm := platformConfigMap(root, other, map[string]string{keyClientCA: joinPEM(clientCA), keyAllowedNames: `[]`})

	guard, err := NewGuard(&fakeConfigMaps{cm: cm}, Settings{AcceptAnyName: true}, GuardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := guard.Refresh(context.Background()); err != nil {
		t.Fatalf("the ConfigMap alone cannot show this hierarchy, so the platform loads: %v", err)
	}
	server := serveAuthenticated(t, guard, serverCA)

	for name, cn := range map[string]string{"the aggregator's name": "front-proxy-client", "any name": "whoever"} {
		t.Run(name, func(t *testing.T) {
			forged := clientCA.clientCertificate(t, cn)
			forged.Certificate = append(forged.Certificate, clientCA.cert.Raw, intermediate.cert.Raw)
			if code, _ := call(t, server, serverCA, &forged, validIdentity); code != http.StatusUnauthorized {
				t.Fatalf("status = %d: a certificate from a client CA, with the public intermediates, obtained an identity", code)
			}
		})
	}

	t.Run("a genuine aggregator certificate issued through its own intermediate still works", func(t *testing.T) {
		own := root.subCA(t, "aggregator-intermediate")
		genuine := own.clientCertificate(t, "kube-aggregator")
		genuine.Certificate = append(genuine.Certificate, own.cert.Raw)
		if code, _ := call(t, server, serverCA, &genuine, validIdentity); code != http.StatusOK {
			t.Fatalf("status = %d: the check blocks a legitimate chain", code)
		}
	})
	t.Run("a genuine aggregator certificate issued by the root still works", func(t *testing.T) {
		genuine := root.clientCertificate(t, "kube-aggregator")
		if code, _ := call(t, server, serverCA, &genuine, validIdentity); code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
	})
}

// The attack the refusal prevents, end to end: with the subordinate CA's certificate and the
// published intermediate, a caller reaches the aggregator's identity. The guard must not have
// trusted that platform in the first place.
func TestASubordinateClientCAWouldHaveGivenTheAggregatorsIdentity(t *testing.T) {
	root, other, serverCA := newTestCA(t, "root"), newTestCA(t, "other"), newTestCA(t, "serving-ca")
	sub := root.subCA(t, "client-sub-ca")
	cm := platformConfigMap(root, other, map[string]string{keyClientCA: joinPEM(sub)})

	source := &fakeConfigMaps{cm: cm}
	guard, err := NewGuard(source, Settings{}, GuardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := guard.Refresh(context.Background()); err == nil {
		t.Fatal("the platform was trusted")
	}
	server := serveAuthenticated(t, guard, serverCA)

	forged := sub.clientCertificate(t, "front-proxy-client")
	forged.Certificate = append(forged.Certificate, sub.cert.Raw)
	if code, _ := call(t, server, serverCA, &forged, validIdentity); code != http.StatusUnauthorized {
		t.Fatalf("status = %d: a certificate from a client sub-CA obtained an identity", code)
	}
}

// An expired or not-yet-valid request-header CA cannot verify anything, so trusting it would
// leave the server ready and every request refused without a word. The platform is refused with
// the cause, and recovers when a valid CA is published.
func TestEvaluateTrustRefusesARequestHeaderCAWithNoValidCertificate(t *testing.T) {
	key := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	client := newTestCA(t, "client-ca")
	expired := newTestCAValid(t, "expired", key(), time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour))
	future := newTestCAValid(t, "future", key(), time.Now().Add(24*time.Hour), time.Now().Add(48*time.Hour))
	valid := newTestCA(t, "valid")

	for name, bundle := range map[string]string{
		"expired":                   joinPEM(expired),
		"not yet valid":             joinPEM(future),
		"expired and not yet valid": joinPEM(expired, future),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := EvaluateTrust(platformConfigMap(valid, client, map[string]string{keyRequestHeaderCA: bundle}), Settings{})
			if err == nil || !strings.Contains(err.Error(), "valid") {
				t.Fatalf("want a refusal that names the validity, got %v", err)
			}
		})
	}
	t.Run("one valid certificate among expired ones is enough", func(t *testing.T) {
		trust, err := EvaluateTrust(platformConfigMap(valid, client, map[string]string{keyRequestHeaderCA: joinPEM(expired, valid)}), Settings{})
		if err != nil {
			t.Fatal(err)
		}
		// The expired certificate is not a root: it could not verify anything anyway.
		cert := valid.clientCertificate(t, "front-proxy-client")
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: trust.Roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			t.Fatalf("the valid CA does not verify its own certificate: %v", err)
		}
	})
}

// The fingerprint says which CAs are trusted, not how the bundle was written, so re-ordering or
// de-duplicating the same CAs is not logged as a rotation.
func TestEvaluateTrustFingerprintIgnoresOrderAndDuplicates(t *testing.T) {
	a, b, client := newTestCA(t, "a"), newTestCA(t, "b"), newTestCA(t, "client-ca")
	fingerprint := func(bundle string) string {
		trust, err := EvaluateTrust(platformConfigMap(a, client, map[string]string{keyRequestHeaderCA: bundle}), Settings{})
		if err != nil {
			t.Fatal(err)
		}
		return trust.CAFingerprint
	}
	if fingerprint(joinPEM(a, b)) != fingerprint(joinPEM(b, a)) {
		t.Error("re-ordering the bundle changed the fingerprint")
	}
	if fingerprint(joinPEM(a, b)) != fingerprint(joinPEM(a, b, a)) {
		t.Error("a duplicate certificate changed the fingerprint")
	}
	if fingerprint(joinPEM(a)) == fingerprint(joinPEM(a, b)) {
		t.Error("a different set of CAs gave the same fingerprint")
	}
}
