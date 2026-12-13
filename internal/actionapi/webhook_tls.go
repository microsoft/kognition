// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"
)

// caFollowingTransport verifies the server with the CA certificates in a file and follows the file.
// The resource webhook's certificate is issued by cert-manager as a leaf that signs itself, so each
// renewal is a new trust anchor, and the kubelet rewrites the mounted file in place. A client that read
// the file once would refuse the webhook after the first renewal until the pod restarted.
//
// The file is read for every call, and only a change in what it holds rebuilds the trust. A file that
// cannot be read, or holds no certificate, leaves the last good CA in use: a partial write must not take
// the approvals down, and it must not trust anything new either.
type caFollowingTransport struct {
	path string

	mu      sync.Mutex
	loaded  []byte
	current *http.Transport
}

// newCAFollowingTransport reads the CA once, and refuses a file that holds no certificate.
func newCAFollowingTransport(path string) (*caFollowingTransport, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the webhook's CA: %w", err)
	}
	transport, err := transportTrusting(pem)
	if err != nil {
		return nil, err
	}
	return &caFollowingTransport{path: path, loaded: pem, current: transport}, nil
}

func transportTrusting(pem []byte) (*http.Transport, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("the webhook's CA file holds no certificate")
	}
	return &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, ResponseHeaderTimeout: 30 * time.Second}, nil
}

// RoundTrip sends the request over a connection verified by the CA the file holds now.
func (t *caFollowingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return t.refresh().RoundTrip(request)
}

func (t *caFollowingTransport) refresh() *http.Transport {
	pem, err := os.ReadFile(t.path)
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil || bytes.Equal(pem, t.loaded) {
		return t.current
	}
	next, err := transportTrusting(pem)
	if err != nil {
		return t.current
	}
	previous := t.current
	t.loaded, t.current = pem, next
	// Connections verified by the previous CA are not reused for the new one.
	previous.CloseIdleConnections()
	return next
}
