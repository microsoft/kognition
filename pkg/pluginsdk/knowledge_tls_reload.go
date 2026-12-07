// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package pluginsdk

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"google.golang.org/grpc/credentials"
)

// KnowledgeTLSMaterial is the certificate and the trust roots a connection is built from.
type KnowledgeTLSMaterial struct {
	Certificate tls.Certificate
	Roots       *x509.CertPool
}

// KnowledgeTLSSource supplies the current material. It is called for every new connection, so a
// renewed certificate or trust bundle is used without restarting the process. It must return the
// same pointer while the material is unchanged, so the transport can reuse what it built from it.
type KnowledgeTLSSource func() (*KnowledgeTLSMaterial, error)

type fileStamp struct {
	modTime time.Time
	size    int64
}

type fileTLSMaterial struct {
	certFile, keyFile, trustFile string
	onError                      func(error)

	mu      sync.Mutex
	current *KnowledgeTLSMaterial
	stamps  [3]fileStamp
	failed  *[3]fileStamp
}

// NewFileKnowledgeTLSSource reads the certificate, key and trust bundle from files, such as a
// mounted Kubernetes Secret, and reloads them when the files change. The files must be usable at
// startup. After that, a change that cannot be loaded (for example a rotation seen half-written)
// keeps the last good material and is reported to onError once, and the next change is tried.
// An empty trustBundleFile gives no trust roots, for a server that does not verify clients.
func NewFileKnowledgeTLSSource(certFile, keyFile, trustBundleFile string, onError func(error)) (KnowledgeTLSSource, error) {
	if certFile == "" || keyFile == "" {
		return nil, errors.New("knowledge TLS source requires a certificate file and a key file")
	}
	if onError == nil {
		onError = func(error) {}
	}
	source := &fileTLSMaterial{certFile: certFile, keyFile: keyFile, trustFile: trustBundleFile, onError: onError}
	// Load first, so an unusable file is reported as what it is; a stat failure alone is reported after.
	stamps, statErr := source.stat()
	material, err := source.load()
	if err != nil {
		return nil, err
	}
	if statErr != nil {
		return nil, statErr
	}
	source.current, source.stamps = material, stamps
	return source.get, nil
}

// NewFileCertificateGetter is the certificate-only form, for tls.Config.GetCertificate.
func NewFileCertificateGetter(certFile, keyFile string, onError func(error)) (func(*tls.ClientHelloInfo) (*tls.Certificate, error), error) {
	source, err := NewFileKnowledgeTLSSource(certFile, keyFile, "", onError)
	if err != nil {
		return nil, err
	}
	return func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		material, err := source()
		if err != nil {
			return nil, err
		}
		return &material.Certificate, nil
	}, nil
}

func (source *fileTLSMaterial) stat() ([3]fileStamp, error) {
	var stamps [3]fileStamp
	for index, path := range []string{source.certFile, source.keyFile, source.trustFile} {
		if path == "" {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			return stamps, fmt.Errorf("stat knowledge TLS file: %w", err)
		}
		stamps[index] = fileStamp{modTime: info.ModTime(), size: info.Size()}
	}
	return stamps, nil
}

func (source *fileTLSMaterial) load() (*KnowledgeTLSMaterial, error) {
	certificate, err := tls.LoadX509KeyPair(source.certFile, source.keyFile)
	if err != nil {
		return nil, fmt.Errorf("load knowledge certificate: %w", err)
	}
	material := &KnowledgeTLSMaterial{Certificate: certificate}
	if source.trustFile != "" {
		bundle, err := os.ReadFile(source.trustFile)
		if err != nil {
			return nil, fmt.Errorf("load knowledge trust bundle: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(bundle) {
			return nil, errors.New("knowledge trust bundle contains no usable certificates")
		}
		material.Roots = roots
	}
	return material, nil
}

func (source *fileTLSMaterial) get() (*KnowledgeTLSMaterial, error) {
	source.mu.Lock()
	defer source.mu.Unlock()
	stamps, err := source.stat()
	if err != nil {
		// Mid-swap or briefly unreadable: keep serving what works.
		source.report(&stamps, err)
		return source.current, nil
	}
	if stamps == source.stamps || (source.failed != nil && stamps == *source.failed) {
		return source.current, nil
	}
	material, err := source.load()
	if err != nil {
		source.report(&stamps, err)
		return source.current, nil
	}
	source.current, source.stamps, source.failed = material, stamps, nil
	return material, nil
}

// report tells onError about a change that could not be loaded, once per distinct change.
func (source *fileTLSMaterial) report(stamps *[3]fileStamp, err error) {
	if source.failed != nil && *source.failed == *stamps {
		return
	}
	failed := *stamps
	source.failed = &failed
	source.onError(err)
}

// knowledgeCredentials builds the transport credentials. A static configuration is built once; a
// configuration with a Source is rebuilt whenever the Source returns new material.
func knowledgeCredentials(config KnowledgeTLSConfig, server bool) (credentials.TransportCredentials, error) {
	if config.Source == nil {
		transport, err := knowledgeTLS(config, server)
		if err != nil {
			return nil, err
		}
		return credentials.NewTLS(transport), nil
	}
	if len(config.Certificate.Certificate) != 0 || config.Roots != nil {
		return nil, errors.New("knowledge transport takes either a Source or a Certificate and Roots, not both")
	}
	reloading := &reloadingCredentials{config: config, server: server}
	if _, err := reloading.current(); err != nil {
		return nil, err
	}
	return reloading, nil
}

type reloadingCredentials struct {
	config KnowledgeTLSConfig
	server bool

	mu       sync.Mutex
	material *KnowledgeTLSMaterial
	built    *tls.Config
}

func (creds *reloadingCredentials) current() (*tls.Config, error) {
	material, err := creds.config.Source()
	if err != nil {
		return nil, fmt.Errorf("knowledge TLS material: %w", err)
	}
	if material == nil {
		return nil, errors.New("knowledge TLS source returned no material")
	}
	creds.mu.Lock()
	defer creds.mu.Unlock()
	if creds.built != nil && creds.material == material {
		return creds.built, nil
	}
	static := creds.config
	static.Source, static.Certificate, static.Roots = nil, material.Certificate, material.Roots
	built, err := knowledgeTLS(static, creds.server)
	if err != nil {
		return nil, err
	}
	creds.material, creds.built = material, built
	return built, nil
}

func (creds *reloadingCredentials) ClientHandshake(ctx context.Context, authority string, connection net.Conn) (net.Conn, credentials.AuthInfo, error) {
	transport, err := creds.current()
	if err != nil {
		return nil, nil, err
	}
	return credentials.NewTLS(transport).ClientHandshake(ctx, authority, connection)
}

func (creds *reloadingCredentials) ServerHandshake(connection net.Conn) (net.Conn, credentials.AuthInfo, error) {
	transport, err := creds.current()
	if err != nil {
		return nil, nil, err
	}
	return credentials.NewTLS(transport).ServerHandshake(connection)
}

func (creds *reloadingCredentials) Info() credentials.ProtocolInfo {
	return credentials.NewTLS(&tls.Config{ServerName: creds.config.ServerName}).Info()
}

func (creds *reloadingCredentials) Clone() credentials.TransportCredentials {
	return &reloadingCredentials{config: creds.config, server: creds.server}
}

func (creds *reloadingCredentials) OverrideServerName(name string) error {
	creds.mu.Lock()
	defer creds.mu.Unlock()
	creds.config.ServerName = name
	creds.built = nil
	return nil
}
