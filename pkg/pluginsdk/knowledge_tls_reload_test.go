// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package pluginsdk_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kognition-ai/kognition/pkg/pluginsdk"
	protocol "github.com/kognition-ai/kognition/proto/gen/kognition/v1alpha1"
)

// pemWorld is one CA with a provider (server) and a core (client) identity, as PEM.
type pemWorld struct {
	ca, providerCert, providerKey, coreCert, coreKey []byte
	roots                                            *x509.CertPool
	core, provider                                   tls.Certificate
	providerSerial                                   int64
}

func newPEMWorld(t *testing.T, providerSerial int64) pemWorld {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "reload test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	issue := func(serial int64, identity string) ([]byte, []byte, tls.Certificate) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		uri, err := url.Parse(identity)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, DNSNames: []string{"knowledge.test"},
			URIs: []*url.URL{uri}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
		encoded, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: encoded}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
			tls.Certificate{Certificate: [][]byte{encoded}, PrivateKey: key}
	}
	world := pemWorld{ca: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), roots: roots, providerSerial: providerSerial}
	world.providerCert, world.providerKey, world.provider = issue(providerSerial, providerIdentity)
	world.coreCert, world.coreKey, world.core = issue(providerSerial+1000, coreIdentity)
	return world
}

// mountedFiles imitates a Secret volume: three files whose modification time changes when they are rewritten.
type mountedFiles struct {
	dir  string
	tick time.Time
	mu   sync.Mutex
}

func newMountedFiles(t *testing.T) *mountedFiles {
	t.Helper()
	return &mountedFiles{dir: t.TempDir(), tick: time.Now().Add(-time.Minute)}
}

func (m *mountedFiles) path(name string) string { return filepath.Join(m.dir, name) }

func (m *mountedFiles) write(t *testing.T, cert, key, ca []byte) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tick = m.tick.Add(10 * time.Second)
	for name, content := range map[string][]byte{"tls.crt": cert, "tls.key": key, "ca.crt": ca} {
		if err := os.WriteFile(m.path(name), content, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(m.path(name), m.tick, m.tick); err != nil {
			t.Fatal(err)
		}
	}
}

func (m *mountedFiles) writeProvider(t *testing.T, world pemWorld) {
	m.write(t, world.providerCert, world.providerKey, world.ca)
}

func (m *mountedFiles) writeCore(t *testing.T, world pemWorld) {
	m.write(t, world.coreCert, world.coreKey, world.ca)
}

func leafSerial(t *testing.T, material *pluginsdk.KnowledgeTLSMaterial) int64 {
	t.Helper()
	leaf, err := x509.ParseCertificate(material.Certificate.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return leaf.SerialNumber.Int64()
}

func TestFileKnowledgeTLSSourceReloadsRotatedFiles(t *testing.T) {
	first, second := newPEMWorld(t, 10), newPEMWorld(t, 20)
	files := newMountedFiles(t)
	files.writeProvider(t, first)
	source, err := pluginsdk.NewFileKnowledgeTLSSource(files.path("tls.crt"), files.path("tls.key"), files.path("ca.crt"), nil)
	if err != nil {
		t.Fatal(err)
	}
	material, err := source()
	if err != nil || leafSerial(t, material) != 10 {
		t.Fatalf("initial material: %v, %v", material, err)
	}
	if again, _ := source(); again != material {
		t.Fatal("unchanged files must not be parsed again")
	}

	files.writeProvider(t, second)
	rotated, err := source()
	if err != nil || leafSerial(t, rotated) != 20 {
		t.Fatalf("rotated certificate was not adopted: %v, %v", rotated, err)
	}
	if _, verifyErr := mustParse(t, second.providerCert).Verify(x509.VerifyOptions{Roots: rotated.Roots, DNSName: "knowledge.test", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); verifyErr != nil {
		t.Fatalf("rotated trust roots were not adopted: %v", verifyErr)
	}
	if _, verifyErr := mustParse(t, first.providerCert).Verify(x509.VerifyOptions{Roots: rotated.Roots, DNSName: "knowledge.test", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); verifyErr == nil {
		t.Fatal("the old CA must no longer be trusted after rotation")
	}
}

func mustParse(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return certificate
}

func TestFileKnowledgeTLSSourceKeepsLastGoodMaterialAndReportsTheError(t *testing.T) {
	first, second := newPEMWorld(t, 10), newPEMWorld(t, 20)
	files := newMountedFiles(t)
	files.writeProvider(t, first)
	var mu sync.Mutex
	var reported []error
	source, err := pluginsdk.NewFileKnowledgeTLSSource(files.path("tls.crt"), files.path("tls.key"), files.path("ca.crt"), func(err error) {
		mu.Lock()
		defer mu.Unlock()
		reported = append(reported, err)
	})
	if err != nil {
		t.Fatal(err)
	}

	// A half-written rotation: the new certificate with the old key.
	files.write(t, second.providerCert, first.providerKey, second.ca)
	material, err := source()
	if err != nil || leafSerial(t, material) != 10 {
		t.Fatalf("a bad rotation must keep serving the last good material: %v, %v", material, err)
	}
	mu.Lock()
	count := len(reported)
	mu.Unlock()
	if count == 0 {
		t.Fatal("a failed reload must be reported")
	}

	files.writeProvider(t, second)
	material, err = source()
	if err != nil || leafSerial(t, material) != 20 {
		t.Fatalf("the next valid rotation must be adopted: %v, %v", material, err)
	}
}

func TestFileKnowledgeTLSSourceNeedsUsableFilesAtStart(t *testing.T) {
	files := newMountedFiles(t)
	files.write(t, []byte("not a certificate"), []byte("not a key"), []byte("not a bundle"))
	if _, err := pluginsdk.NewFileKnowledgeTLSSource(files.path("tls.crt"), files.path("tls.key"), files.path("ca.crt"), nil); err == nil {
		t.Fatal("unusable material at startup must fail startup, not be served")
	}
	if _, err := pluginsdk.NewFileKnowledgeTLSSource(files.path("missing.crt"), files.path("missing.key"), files.path("missing.ca"), nil); err == nil {
		t.Fatal("missing files must fail startup")
	}
}

func queryOnce(t *testing.T, address string, world pemWorld) error {
	t.Helper()
	client, err := pluginsdk.NewKnowledgeClient(pluginsdk.KnowledgeClientConfig{Name: "pgvector", Address: address,
		TLS: pluginsdk.KnowledgeTLSConfig{Certificate: world.core, Roots: world.roots, PeerURI: providerIdentity, ServerName: "knowledge.test"}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = client.Query(ctx, validKnowledgeQuery())
	return err
}

func TestKnowledgeServerAdoptsRotatedCertificateAndTrustWithoutRestart(t *testing.T) {
	first, second := newPEMWorld(t, 10), newPEMWorld(t, 20)
	files := newMountedFiles(t)
	files.writeProvider(t, first)
	source, err := pluginsdk.NewFileKnowledgeTLSSource(files.path("tls.crt"), files.path("tls.key"), files.path("ca.crt"), nil)
	if err != nil {
		t.Fatal(err)
	}
	certificates := newKnowledgeCertificates(t)
	config := knowledgeServerConfig(certificates, func(_ context.Context, request *protocol.KnowledgeQueryRequest) (*protocol.KnowledgeQueryResponse, error) {
		return knowledgeResult(request), nil
	})
	config.TLS = pluginsdk.KnowledgeTLSConfig{Source: source, PeerURI: coreIdentity}
	address, _ := serveKnowledge(t, config)

	if err := queryOnce(t, address, first); err != nil {
		t.Fatalf("the current identity must be served: %v", err)
	}
	if err := queryOnce(t, address, second); err == nil {
		t.Fatal("an identity from an unknown CA must be refused before rotation")
	}

	files.writeProvider(t, second)
	if err := queryOnce(t, address, second); err != nil {
		t.Fatalf("a new connection must use the rotated certificate and trust bundle without a restart: %v", err)
	}
	if err := queryOnce(t, address, first); err == nil {
		t.Fatal("the retired CA must be refused after rotation")
	}
}

func TestKnowledgeClientAdoptsRotatedCertificateAndTrustWithoutRestart(t *testing.T) {
	first, second := newPEMWorld(t, 10), newPEMWorld(t, 20)
	files := newMountedFiles(t)
	files.writeCore(t, first)
	source, err := pluginsdk.NewFileKnowledgeTLSSource(files.path("tls.crt"), files.path("tls.key"), files.path("ca.crt"), nil)
	if err != nil {
		t.Fatal(err)
	}
	// The provider already runs on the second CA; the client still has the first.
	certificates := newKnowledgeCertificates(t)
	config := knowledgeServerConfig(certificates, func(_ context.Context, request *protocol.KnowledgeQueryRequest) (*protocol.KnowledgeQueryResponse, error) {
		return knowledgeResult(request), nil
	})
	config.TLS = pluginsdk.KnowledgeTLSConfig{Certificate: second.provider, Roots: second.roots, PeerURI: coreIdentity}
	address, _ := serveKnowledge(t, config)

	client, err := pluginsdk.NewKnowledgeClient(pluginsdk.KnowledgeClientConfig{Name: "pgvector", Address: address,
		TLS: pluginsdk.KnowledgeTLSConfig{Source: source, PeerURI: providerIdentity, ServerName: "knowledge.test"}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	query := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err := client.Query(ctx, validKnowledgeQuery())
		return err
	}
	if err := query(); err == nil {
		t.Fatal("a client that trusts another CA must be refused before rotation")
	}

	files.writeCore(t, second)
	deadline := time.Now().Add(20 * time.Second)
	for {
		err := query()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the same client must adopt the rotated certificate and trust bundle without a restart: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestFileCertificateGetterServesTheRotatedCertificate(t *testing.T) {
	first, second := newPEMWorld(t, 10), newPEMWorld(t, 20)
	files := newMountedFiles(t)
	files.writeProvider(t, first)
	var reported error
	getter, err := pluginsdk.NewFileCertificateGetter(files.path("tls.crt"), files.path("tls.key"), func(err error) { reported = err })
	if err != nil {
		t.Fatal(err)
	}
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{GetCertificate: getter})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { defer connection.Close(); _ = connection.(*tls.Conn).Handshake() }()
		}
	}()
	serial := func(world pemWorld) (int64, error) {
		connection, err := tls.Dial("tcp", listener.Addr().String(), &tls.Config{RootCAs: world.roots, ServerName: "knowledge.test"})
		if err != nil {
			return 0, err
		}
		defer connection.Close()
		return connection.ConnectionState().PeerCertificates[0].SerialNumber.Int64(), nil
	}
	if got, err := serial(first); err != nil || got != 10 {
		t.Fatalf("serial = %d, %v", got, err)
	}
	files.writeProvider(t, second)
	if got, err := serial(second); err != nil || got != 20 {
		t.Fatalf("a new connection must see the rotated certificate: serial = %d, %v", got, err)
	}
	files.write(t, []byte("garbage"), []byte("garbage"), nil)
	if got, err := serial(second); err != nil || got != 20 || reported == nil {
		t.Fatalf("a bad rotation must keep the last good certificate and report: serial = %d, %v, reported = %v", got, err, reported)
	}
}
