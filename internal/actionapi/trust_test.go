// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionapi

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// platformConfigMap builds the extension-apiserver-authentication ConfigMap the way a
// kube-apiserver publishes it. Tests override single keys through overrides.
func platformConfigMap(proxyCA, clientCA *testCA, overrides map[string]string) *corev1.ConfigMap {
	data := map[string]string{
		keyRequestHeaderCA:   proxyCA.cert2pem(),
		keyClientCA:          clientCA.cert2pem(),
		keyAllowedNames:      `["front-proxy-client"]`,
		keyUsernameHeaders:   `["X-Remote-User"]`,
		keyGroupHeaders:      `["X-Remote-Group"]`,
		keyExtraHeaderPrefix: `["X-Remote-Extra-"]`,
	}
	for key, value := range overrides {
		if value == "-" {
			delete(data, key)
			continue
		}
		data[key] = value
	}
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: AuthenticationConfigMapNamespace, Name: AuthenticationConfigMapName}, Data: data}
}

func (ca *testCA) cert2pem() string { return string(ca.pem) }

func TestEvaluateTrustAcceptsWhatAPlatformPublishes(t *testing.T) {
	proxy, client := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca")
	trust, err := EvaluateTrust(platformConfigMap(proxy, client, nil), Settings{})
	if err != nil {
		t.Fatalf("a normal platform was refused: %v", err)
	}
	if got := strings.Join(trust.AllowedNames, ","); got != "front-proxy-client" {
		t.Errorf("allowed names = %q", got)
	}
	if trust.AcceptAnyName {
		t.Error("the published list pins the name; any-name must be off")
	}
	if got := strings.Join(trust.UsernameHeaders, ","); got != "X-Remote-User" {
		t.Errorf("username headers = %q", got)
	}
	if got := strings.Join(trust.GroupHeaders, ","); got != "X-Remote-Group" {
		t.Errorf("group headers = %q", got)
	}
	if got := strings.Join(trust.ExtraHeaderPrefixes, ","); got != "X-Remote-Extra-" {
		t.Errorf("extra prefixes = %q", got)
	}
	if len(trust.UIDHeaders) != 0 {
		t.Errorf("no UID header is published or configured, got %v", trust.UIDHeaders)
	}
	if trust.CAFingerprint == "" {
		t.Error("the trust must carry a fingerprint of the request-header CA, so a rotation can be logged")
	}
}

// An API server started without the --requestheader-* flags publishes no request-header CA.
// The aggregation layer is then off, and a server that carried on would have nothing to
// authenticate against.
func TestEvaluateTrustRefusesWhenTheAggregationLayerIsOff(t *testing.T) {
	proxy, client := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca")
	for name, overrides := range map[string]map[string]string{
		"no request-header CA key":      {keyRequestHeaderCA: "-"},
		"an empty request-header CA":    {keyRequestHeaderCA: ""},
		"a CA that is not PEM":          {keyRequestHeaderCA: "not a certificate"},
		"PEM that is not a certificate": {keyRequestHeaderCA: "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"},
		"no username header":            {keyUsernameHeaders: "-"},
		"an empty username header list": {keyUsernameHeaders: `[]`},
		"a blank username header":       {keyUsernameHeaders: `[" "]`},
		"malformed header JSON":         {keyGroupHeaders: `not json`},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := EvaluateTrust(platformConfigMap(proxy, client, overrides), Settings{}); err == nil {
				t.Fatal("expected a refusal")
			}
		})
	}
	if _, err := EvaluateTrust(nil, Settings{}); err == nil {
		t.Fatal("a missing ConfigMap must be refused")
	}
	_, err := EvaluateTrust(platformConfigMap(proxy, client, map[string]string{keyRequestHeaderCA: "-"}), Settings{})
	if err == nil || !strings.Contains(err.Error(), keyRequestHeaderCA) || !strings.Contains(err.Error(), "aggregat") {
		t.Fatalf("the refusal must name the missing key and the aggregation layer, got %v", err)
	}
}

func TestEvaluateTrustAllowedNames(t *testing.T) {
	proxy, client := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca")
	for name, tc := range map[string]struct {
		published string
		settings  Settings
		wantNames string
		wantAny   bool
		wantErr   string
	}{
		"the published list is the default":                 {published: `["a","b"]`, wantNames: "a,b"},
		"an empty published list with nothing configured":   {published: `[]`, wantErr: "aggregatorCommonNames"},
		"an absent published list with nothing configured":  {published: "-", wantErr: "acceptAnyAggregatorName"},
		"configured names with an empty published list":     {published: `[]`, settings: Settings{CommonNames: []string{"kube-aggregator"}}, wantNames: "kube-aggregator"},
		"any name with an empty published list":             {published: `[]`, settings: Settings{AcceptAnyName: true}, wantAny: true},
		"configured names must also be published":           {published: `["a","b"]`, settings: Settings{CommonNames: []string{"b", "z"}}, wantNames: "b"},
		"no configured name is published":                   {published: `["a"]`, settings: Settings{CommonNames: []string{"z"}}, wantErr: "none of the configured"},
		"a pinned name wins over any-name":                  {published: `[]`, settings: Settings{CommonNames: []string{"kube-aggregator"}, AcceptAnyName: true}, wantNames: "kube-aggregator"},
		"any-name does not widen a published list":          {published: `["a"]`, settings: Settings{AcceptAnyName: true}, wantNames: "a"},
		"blank configured names are ignored and do not pin": {published: `[]`, settings: Settings{CommonNames: []string{" ", ""}}, wantErr: "aggregatorCommonNames"},
		"configured names are trimmed and de-duplicated":    {published: `[]`, settings: Settings{CommonNames: []string{" x ", "x"}}, wantNames: "x"},
	} {
		t.Run(name, func(t *testing.T) {
			trust, err := EvaluateTrust(platformConfigMap(proxy, client, map[string]string{keyAllowedNames: tc.published}), tc.settings)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want a refusal mentioning %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(trust.AllowedNames, ","); got != tc.wantNames {
				t.Errorf("allowed names = %q, want %q", got, tc.wantNames)
			}
			if trust.AcceptAnyName != tc.wantAny {
				t.Errorf("AcceptAnyName = %v, want %v", trust.AcceptAnyName, tc.wantAny)
			}
		})
	}
}

// If the request-header CA is the client CA, or signs with the same key, anyone who can
// obtain a client certificate (for example through a certificate signing request) can ask
// for the aggregator's name. A pinned name is then no protection, so there is no opt-out.
func TestEvaluateTrustRefusesASharedCA(t *testing.T) {
	proxy := newTestCA(t, "front-proxy-ca")
	other := newTestCA(t, "client-ca")
	reissued := newTestCAWithKey(t, "client-ca-reissued", proxy.key)

	for name, tc := range map[string]struct {
		requestHeaderCA, clientCA string
	}{
		"the same certificate":                     {joinPEM(proxy), joinPEM(proxy)},
		"a re-issued CA with the same signing key": {joinPEM(proxy), joinPEM(reissued)},
		"a shared CA inside a larger bundle":       {joinPEM(proxy, other), joinPEM(newTestCA(t, "x"), proxy)},
		"a shared key inside a larger bundle":      {joinPEM(other, proxy), joinPEM(reissued, newTestCA(t, "y"))},
	} {
		for settingsName, settings := range map[string]Settings{
			"defaults":     {},
			"pinned names": {CommonNames: []string{"front-proxy-client"}},
			"any name":     {AcceptAnyName: true},
		} {
			t.Run(name+"/"+settingsName, func(t *testing.T) {
				cm := platformConfigMap(proxy, other, map[string]string{keyRequestHeaderCA: tc.requestHeaderCA, keyClientCA: tc.clientCA})
				_, err := EvaluateTrust(cm, settings)
				if err == nil || !strings.Contains(err.Error(), "client CA") {
					t.Fatalf("want a refusal naming the client CA, got %v", err)
				}
			})
		}
	}

	t.Run("separate CAs are accepted", func(t *testing.T) {
		if _, err := EvaluateTrust(platformConfigMap(proxy, other, nil), Settings{}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a platform that publishes no client CA cannot be shown to use separate ones", func(t *testing.T) {
		_, err := EvaluateTrust(platformConfigMap(proxy, other, map[string]string{keyClientCA: "-"}), Settings{})
		if err == nil || !strings.Contains(err.Error(), keyClientCA) {
			t.Fatalf("want a refusal naming %s, got %v", keyClientCA, err)
		}
	})
}

// The library reads the UID only from the header the ConfigMap publishes. AKS forwards the UID
// in X-Remote-Uid but does not publish the key, so the operator names it explicitly.
func TestEvaluateTrustUIDHeaders(t *testing.T) {
	proxy, client := newTestCA(t, "front-proxy-ca"), newTestCA(t, "client-ca")
	for name, tc := range map[string]struct {
		published string
		settings  Settings
		want      string
		wantErr   bool
	}{
		"nothing published or configured": {published: "-", want: ""},
		"published":                       {published: `["X-Remote-Uid"]`, want: "X-Remote-Uid"},
		"configured only":                 {published: "-", settings: Settings{UIDHeader: "X-Remote-Uid"}, want: "X-Remote-Uid"},
		"published and configured":        {published: `["X-Remote-Uid"]`, settings: Settings{UIDHeader: "X-Other-Uid"}, want: "X-Remote-Uid,X-Other-Uid"},
		"configured equal to published":   {published: `["X-Remote-Uid"]`, settings: Settings{UIDHeader: "x-remote-uid"}, want: "X-Remote-Uid"},
		"an invalid header name":          {published: "-", settings: Settings{UIDHeader: "X Remote Uid"}, wantErr: true},
		"a header name with a colon":      {published: "-", settings: Settings{UIDHeader: "X-Remote-Uid:"}, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			trust, err := EvaluateTrust(platformConfigMap(proxy, client, map[string]string{keyUIDHeaders: tc.published}), tc.settings)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected a refusal")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(trust.UIDHeaders, ","); got != tc.want {
				t.Errorf("UID headers = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEvaluateTrustFingerprintChangesWithTheCA(t *testing.T) {
	client := newTestCA(t, "client-ca")
	first, err := EvaluateTrust(platformConfigMap(newTestCA(t, "front-proxy-ca"), client, nil), Settings{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := EvaluateTrust(platformConfigMap(newTestCA(t, "front-proxy-ca"), client, nil), Settings{})
	if err != nil {
		t.Fatal(err)
	}
	if first.CAFingerprint == second.CAFingerprint {
		t.Fatal("two different CAs produced the same fingerprint")
	}
}
