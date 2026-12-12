// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"strings"
	"testing"
	"time"
)

func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func required() map[string]string {
	return map[string]string{
		"KOGNITION_ACTION_TLS_CERT_FILE": "/tls/tls.crt",
		"KOGNITION_ACTION_TLS_KEY_FILE":  "/tls/tls.key",
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	config, err := loadConfig(env(required()))
	if err != nil {
		t.Fatal(err)
	}
	if config.secureAddress != ":8443" || config.probeAddress != ":8081" {
		t.Errorf("addresses = %q, %q", config.secureAddress, config.probeAddress)
	}
	if config.certificateFile != "/tls/tls.crt" || config.privateKeyFile != "/tls/tls.key" {
		t.Errorf("TLS files = %q, %q", config.certificateFile, config.privateKeyFile)
	}
	if config.pollInterval != 10*time.Second || config.readyTimeout != 2*time.Minute {
		t.Errorf("intervals = %s, %s", config.pollInterval, config.readyTimeout)
	}
	if config.readAllowTTL != 10*time.Second || config.readDenyTTL != 10*time.Second {
		t.Errorf("read cache TTLs = %s, %s, want the stated ten seconds", config.readAllowTTL, config.readDenyTTL)
	}
	if config.settings.AcceptAnyName || len(config.settings.CommonNames) != 0 || config.settings.UIDHeader != "" {
		t.Errorf("the defaults trust nothing beyond what the platform publishes: %+v", config.settings)
	}
}

func TestLoadConfigReadsEveryChoice(t *testing.T) {
	values := required()
	values["KOGNITION_ACTION_LISTEN_ADDRESS"] = "127.0.0.1:9443"
	values["KOGNITION_ACTION_PROBE_ADDRESS"] = ":9090"
	values["KOGNITION_ACTION_AGGREGATOR_COMMON_NAMES"] = " front-proxy-client , kube-aggregator,, "
	values["KOGNITION_ACTION_ACCEPT_ANY_AGGREGATOR_NAME"] = "true"
	values["KOGNITION_ACTION_UID_HEADER"] = "X-Remote-Uid"
	values["KOGNITION_ACTION_CONFIGMAP_POLL_INTERVAL"] = "3s"
	values["KOGNITION_ACTION_READY_TIMEOUT"] = "45s"
	values["KOGNITION_ACTION_READ_CACHE_ALLOW_TTL"] = "3s"
	values["KOGNITION_ACTION_READ_CACHE_DENY_TTL"] = "1s"
	config, err := loadConfig(env(values))
	if err != nil {
		t.Fatal(err)
	}
	if config.secureAddress != "127.0.0.1:9443" || config.probeAddress != ":9090" {
		t.Errorf("addresses = %q, %q", config.secureAddress, config.probeAddress)
	}
	if got := strings.Join(config.settings.CommonNames, "|"); got != "front-proxy-client|kube-aggregator" {
		t.Errorf("common names = %q", got)
	}
	if !config.settings.AcceptAnyName || config.settings.UIDHeader != "X-Remote-Uid" {
		t.Errorf("settings = %+v", config.settings)
	}
	if config.pollInterval != 3*time.Second || config.readyTimeout != 45*time.Second {
		t.Errorf("intervals = %s, %s", config.pollInterval, config.readyTimeout)
	}
	if config.readAllowTTL != 3*time.Second || config.readDenyTTL != time.Second {
		t.Errorf("read cache TTLs = %s, %s", config.readAllowTTL, config.readDenyTTL)
	}
}

func TestLoadConfigRefusesWhatCannotRun(t *testing.T) {
	for name, tc := range map[string]struct {
		change map[string]string
		drop   string
		want   string
	}{
		"no certificate":         {drop: "KOGNITION_ACTION_TLS_CERT_FILE", want: "KOGNITION_ACTION_TLS_CERT_FILE"},
		"no key":                 {drop: "KOGNITION_ACTION_TLS_KEY_FILE", want: "KOGNITION_ACTION_TLS_KEY_FILE"},
		"a bad listen address":   {change: map[string]string{"KOGNITION_ACTION_LISTEN_ADDRESS": "8443"}, want: "KOGNITION_ACTION_LISTEN_ADDRESS"},
		"a bad probe address":    {change: map[string]string{"KOGNITION_ACTION_PROBE_ADDRESS": "nope"}, want: "KOGNITION_ACTION_PROBE_ADDRESS"},
		"the same two addresses": {change: map[string]string{"KOGNITION_ACTION_LISTEN_ADDRESS": ":8443", "KOGNITION_ACTION_PROBE_ADDRESS": ":8443"}, want: "different"},
		"a bad boolean":          {change: map[string]string{"KOGNITION_ACTION_ACCEPT_ANY_AGGREGATOR_NAME": "maybe"}, want: "KOGNITION_ACTION_ACCEPT_ANY_AGGREGATOR_NAME"},
		"a bad UID header":       {change: map[string]string{"KOGNITION_ACTION_UID_HEADER": "X Remote Uid"}, want: "UID header"},
		"a bad poll interval":    {change: map[string]string{"KOGNITION_ACTION_CONFIGMAP_POLL_INTERVAL": "soon"}, want: "KOGNITION_ACTION_CONFIGMAP_POLL_INTERVAL"},
		"a negative interval":    {change: map[string]string{"KOGNITION_ACTION_CONFIGMAP_POLL_INTERVAL": "-1s"}, want: "KOGNITION_ACTION_CONFIGMAP_POLL_INTERVAL"},
		"a bad ready timeout":    {change: map[string]string{"KOGNITION_ACTION_READY_TIMEOUT": "-5s"}, want: "KOGNITION_ACTION_READY_TIMEOUT"},
		"a bad allow TTL":        {change: map[string]string{"KOGNITION_ACTION_READ_CACHE_ALLOW_TTL": "forever"}, want: "KOGNITION_ACTION_READ_CACHE_ALLOW_TTL"},
		"a negative deny TTL":    {change: map[string]string{"KOGNITION_ACTION_READ_CACHE_DENY_TTL": "-1s"}, want: "KOGNITION_ACTION_READ_CACHE_DENY_TTL"},
	} {
		t.Run(name, func(t *testing.T) {
			values := required()
			for key, value := range tc.change {
				values[key] = value
			}
			if tc.drop != "" {
				delete(values, tc.drop)
			}
			_, err := loadConfig(env(values))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want a refusal mentioning %q, got %v", tc.want, err)
			}
		})
	}
}

func TestLoadConfigWebhookIsAllOrNothing(t *testing.T) {
	config, err := loadConfig(env(required()))
	if err != nil || config.webhook.URL != "" {
		t.Fatalf("without a webhook the approval actions are off: %+v, %v", config.webhook, err)
	}
	values := required()
	values["KOGNITION_ACTION_WEBHOOK_URL"] = "https://kognition-webhook.kognition-system.svc:9443"
	values["KOGNITION_ACTION_WEBHOOK_CA_FILE"] = "/webhook/ca.crt"
	values["KOGNITION_ACTION_WEBHOOK_TOKEN_FILE"] = "/var/run/webhook/token"
	config, err = loadConfig(env(values))
	if err != nil || config.webhook.URL != values["KOGNITION_ACTION_WEBHOOK_URL"] || config.webhook.CAFile != "/webhook/ca.crt" || config.webhook.TokenFile != "/var/run/webhook/token" {
		t.Fatalf("webhook = %+v, %v", config.webhook, err)
	}
	for name, drop := range map[string]string{"the CA": "KOGNITION_ACTION_WEBHOOK_CA_FILE", "the token": "KOGNITION_ACTION_WEBHOOK_TOKEN_FILE"} {
		partial := required()
		for key, value := range values {
			partial[key] = value
		}
		delete(partial, drop)
		if _, err := loadConfig(env(partial)); err == nil {
			t.Errorf("a webhook without %s was accepted: a token must never go to a server nobody verified", name)
		}
	}
	for _, url := range []string{"http://webhook:9443", "webhook:9443", "https://"} {
		bad := required()
		bad["KOGNITION_ACTION_WEBHOOK_URL"], bad["KOGNITION_ACTION_WEBHOOK_CA_FILE"], bad["KOGNITION_ACTION_WEBHOOK_TOKEN_FILE"] = url, "/ca", "/token"
		if _, err := loadConfig(env(bad)); err == nil {
			t.Errorf("the address %q was accepted", url)
		}
	}
	only := required()
	only["KOGNITION_ACTION_WEBHOOK_CA_FILE"] = "/ca"
	if _, err := loadConfig(env(only)); err == nil {
		t.Error("a CA file with no address was accepted: half a configuration is a mistake")
	}
}

func TestLoadConfigReadsTheLimits(t *testing.T) {
	config, err := loadConfig(env(required()))
	if err != nil || config.limits.MaxInFlight != 0 || config.limits.MaxMessageBytes != 0 {
		t.Fatalf("defaults are the handlers': %+v, %v", config.limits, err)
	}
	values := required()
	values["KOGNITION_ACTION_MAX_IN_FLIGHT"] = "2"
	values["KOGNITION_ACTION_MAX_MESSAGE_BYTES"] = "4096"
	values["KOGNITION_ACTION_REQUEST_TIMEOUT"] = "20s"
	config, err = loadConfig(env(values))
	if err != nil || config.limits.MaxInFlight != 2 || config.limits.MaxMessageBytes != 4096 || config.limits.RequestTimeout != 20*time.Second {
		t.Fatalf("limits = %+v, %v", config.limits, err)
	}
	for _, bad := range []string{"0", "-1", "many"} {
		values["KOGNITION_ACTION_MAX_IN_FLIGHT"] = bad
		if _, err := loadConfig(env(values)); err == nil {
			t.Errorf("MAX_IN_FLIGHT=%q was accepted", bad)
		}
	}
}
