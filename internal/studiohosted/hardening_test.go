// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package studiohosted

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kognition-ai/kognition/internal/studiohosted/fakeidp"
)

func TestProviderEndpointsMustBeHTTPS(t *testing.T) {
	for _, endpoint := range []string{"authorization", "token", "jwks"} {
		t.Run(endpoint, func(t *testing.T) {
			idp := fakeidp.New(t, "studio", "s3cret")
			idp.HTTPEndpoint = endpoint
			_, err := New(context.Background(), Config{
				IssuerURL: idp.Issuer(), ClientID: "studio", ClientSecret: "s3cret",
				ExternalURL: "https://studio.example.com", HTTPClient: idp.HTTPClient(),
			})
			if err == nil || !strings.Contains(err.Error(), endpoint) {
				t.Fatalf("New = %v, want a refusal naming the %s endpoint: a client secret, code or refresh token must never cross plain http", err, endpoint)
			}
		})
	}
}

func background(b *browser, path string) int {
	resp, _ := b.get(path, append([]string{BackgroundHeader, "1"}, apiHeaders...)...)
	return resp.StatusCode
}

func TestBackgroundRequestsKeepASessionAliveButDoNotExtendIt(t *testing.T) {
	h := newHarness(t, nil)
	b := h.newBrowser()
	b.login("")
	// A page left open polls in the background. That must not keep the session alive.
	for range 5 {
		h.clock.Advance(5 * time.Minute)
		if code := background(b, "/api/thing"); code != http.StatusOK {
			t.Fatalf("a background request inside the idle window = %d, want 200", code)
		}
	}
	h.clock.Advance(6 * time.Minute)
	if code := background(b, "/api/thing"); code != http.StatusUnauthorized {
		t.Fatalf("background polling through 31 minutes with no activity = %d, want the idle timeout to end the session", code)
	}
}

func TestPersonsActivityStillHoldsTheSessionWhileBackgroundPollingContinues(t *testing.T) {
	h := newHarness(t, nil)
	b := h.newBrowser()
	b.login("")
	h.clock.Advance(20 * time.Minute)
	if code, _ := b.whoami(); code != http.StatusOK {
		t.Fatalf("a request by the person = %d", code)
	}
	h.clock.Advance(20 * time.Minute)
	if code := background(b, "/api/thing"); code != http.StatusOK {
		t.Fatalf("activity 20 minutes ago must still hold the session, got %d", code)
	}
}

func TestOnlyReadsCanBeBackgroundRequests(t *testing.T) {
	h := newHarness(t, nil)
	b := h.newBrowser()
	b.login("")
	token := b.csrfToken()
	h.clock.Advance(25 * time.Minute)
	// A change marked as background still counts as the person's activity.
	resp, _ := b.do(http.MethodPost, h.srv.URL+"/api/thing", func(r *http.Request) {
		r.Header.Set(CSRFHeader, token)
		r.Header.Set(BackgroundHeader, "1")
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST = %d", resp.StatusCode)
	}
	h.clock.Advance(25 * time.Minute)
	if code, _ := b.whoami(); code != http.StatusOK {
		t.Fatal("a POST marked background must still extend the session")
	}
}

func TestSigningInAgainEndsThePreviousSession(t *testing.T) {
	h := newHarness(t, nil)
	b := h.newBrowser()
	b.login("")
	previous := b.sessionCookie()
	if previous == "" {
		t.Fatal("no first session")
	}
	b.login("") // the browser still sends the first cookie to the callback
	if b.sessionCookie() == previous {
		t.Fatal("signing in again must rotate the cookie")
	}
	replay := h.newBrowser()
	resp, _ := replay.do(http.MethodGet, h.srv.URL+"/whoami", func(r *http.Request) {
		r.Header.Set("Accept", "application/json")
		r.AddCookie(&http.Cookie{Name: SessionCookie, Value: previous})
	})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the replaced session's cookie = %d, want 401", resp.StatusCode)
	}
	if code, _ := b.whoami(); code != http.StatusOK {
		t.Fatal("the new session must work")
	}
}
