// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// A webhook served by a certificate that signs itself changes its trust anchor with every renewal, and
// the file the server trusts it by is rewritten in place by the kubelet. The client must follow the
// file, or every approval through the action API fails until the pod is restarted.
type renewableWebhook struct {
	server    *httptest.Server
	serving   atomic.Pointer[tls.Certificate]
	caFile    string
	tokenFile string
	approvals Approvals
}

func newRenewableWebhook(t *testing.T, initial *testCA) *renewableWebhook {
	t.Helper()
	w := &renewableWebhook{}
	certificate := initial.serverCertificate(t)
	w.serving.Store(&certificate)
	w.server = httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = rw.Write([]byte(`{"status":{"decisionState":"Approved","executionState":"Pending"}}`))
	}))
	w.server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*w.serving.Load()}}, nil
	}}
	w.server.StartTLS()
	t.Cleanup(w.server.Close)

	dir := t.TempDir()
	w.caFile, w.tokenFile = filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token")
	w.trust(t, string(initial.pem))
	if err := os.WriteFile(w.tokenFile, []byte("token-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	approvals, err := NewWebhookApprovals(WebhookConfig{URL: w.server.URL, CAFile: w.caFile, TokenFile: w.tokenFile})
	if err != nil {
		t.Fatal(err)
	}
	w.approvals = approvals
	return w
}

func (w *renewableWebhook) trust(t *testing.T, pem string) {
	t.Helper()
	if err := os.WriteFile(w.caFile, []byte(pem), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (w *renewableWebhook) renewWith(t *testing.T, ca *testCA) {
	t.Helper()
	certificate := ca.serverCertificate(t)
	w.serving.Store(&certificate)
	// A renewal is seen by a new connection; the one the client holds from before is gone.
	w.server.CloseClientConnections()
}

func (w *renewableWebhook) decide() *testRefusal {
	name, invocation := approvalID()
	_, refusal := w.approvals.Decide(context.Background(), Person{Username: "alice@example.com"}, DecisionCall{Namespace: "team-a", Name: name, InvocationID: invocation, Decision: "approve", ExpectedResourceVersion: 7})
	if refusal == nil {
		return nil
	}
	return &testRefusal{kind: string(refusal.Kind)}
}

type testRefusal struct{ kind string }

func TestWebhookClientFollowsARenewedWebhookCA(t *testing.T) {
	first, second := newTestCA(t, "webhook-1"), newTestCA(t, "webhook-2")
	w := newRenewableWebhook(t, first)
	if refusal := w.decide(); refusal != nil {
		t.Fatalf("the webhook the file names was refused: %+v", refusal)
	}

	// The webhook is renewed under a new CA, and the file still names the old one: closed.
	w.renewWith(t, second)
	if refusal := w.decide(); refusal == nil || refusal.kind != "unavailable" {
		t.Fatalf("a webhook the file does not name must be refused as unavailable, got %+v", refusal)
	}

	// The kubelet rewrites the file; the next call follows it without a restart.
	w.trust(t, string(second.pem))
	if refusal := w.decide(); refusal != nil {
		t.Fatalf("the renewed webhook was refused after the file followed it: %+v", refusal)
	}

	// The file replaces what it trusted; it does not accumulate. The retired CA is no longer a root.
	w.renewWith(t, first)
	if refusal := w.decide(); refusal == nil {
		t.Fatal("the retired CA is still trusted")
	}
}

func TestWebhookClientKeepsTheLastGoodCAWhenTheFileIsUnusable(t *testing.T) {
	ca := newTestCA(t, "webhook-1")
	w := newRenewableWebhook(t, ca)

	// A partial or garbled write must not take the approvals down, nor trust anything new.
	w.trust(t, "not a certificate")
	if refusal := w.decide(); refusal != nil {
		t.Fatalf("a garbled CA file broke a working client: %+v", refusal)
	}
	if err := os.Remove(w.caFile); err != nil {
		t.Fatal(err)
	}
	if refusal := w.decide(); refusal != nil {
		t.Fatalf("a missing CA file broke a working client: %+v", refusal)
	}
	other := newTestCA(t, "webhook-other")
	w.renewWith(t, other)
	if refusal := w.decide(); refusal == nil {
		t.Fatal("a certificate the last good CA did not sign was accepted while the file was unusable")
	}
}
