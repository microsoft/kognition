// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kognition-ai/kognition/internal/actionapi"
)

const (
	defaultSecureAddress = ":8443"
	defaultProbeAddress  = ":8081"
	defaultPollInterval  = 10 * time.Second
	defaultReadyTimeout  = 2 * time.Minute
)

type config struct {
	secureAddress   string
	probeAddress    string
	certificateFile string
	privateKeyFile  string
	settings        actionapi.Settings
	pollInterval    time.Duration
	readyTimeout    time.Duration
	readAllowTTL    time.Duration
	readDenyTTL     time.Duration
	// webhook is how the server reaches the resource webhook for approvals; empty means the approval
	// actions are off and answer 503.
	webhook actionapi.WebhookConfig
	limits  actionapi.Limits
}

// loadConfig reads the server's configuration from the environment and refuses what cannot run.
// The defaults trust nothing beyond what the platform publishes.
func loadConfig(getenv func(string) string) (config, error) {
	value := func(key, fallback string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return fallback
	}
	c := config{
		secureAddress:   value("KOGNITION_ACTION_LISTEN_ADDRESS", defaultSecureAddress),
		probeAddress:    value("KOGNITION_ACTION_PROBE_ADDRESS", defaultProbeAddress),
		certificateFile: value("KOGNITION_ACTION_TLS_CERT_FILE", ""),
		privateKeyFile:  value("KOGNITION_ACTION_TLS_KEY_FILE", ""),
	}
	for _, address := range []struct{ key, value string }{
		{"KOGNITION_ACTION_LISTEN_ADDRESS", c.secureAddress}, {"KOGNITION_ACTION_PROBE_ADDRESS", c.probeAddress},
	} {
		if _, _, err := net.SplitHostPort(address.value); err != nil {
			return config{}, fmt.Errorf("invalid %s %q: %w", address.key, address.value, err)
		}
	}
	if c.secureAddress == c.probeAddress {
		return config{}, errors.New("KOGNITION_ACTION_LISTEN_ADDRESS and KOGNITION_ACTION_PROBE_ADDRESS must be different: the probe listener serves no authentication")
	}
	if c.certificateFile == "" {
		return config{}, errors.New("KOGNITION_ACTION_TLS_CERT_FILE is required")
	}
	if c.privateKeyFile == "" {
		return config{}, errors.New("KOGNITION_ACTION_TLS_KEY_FILE is required")
	}

	for _, name := range strings.Split(getenv("KOGNITION_ACTION_AGGREGATOR_COMMON_NAMES"), ",") {
		if name = strings.TrimSpace(name); name != "" {
			c.settings.CommonNames = append(c.settings.CommonNames, name)
		}
	}
	if raw := strings.TrimSpace(getenv("KOGNITION_ACTION_ACCEPT_ANY_AGGREGATOR_NAME")); raw != "" {
		accept, err := strconv.ParseBool(raw)
		if err != nil {
			return config{}, fmt.Errorf("invalid KOGNITION_ACTION_ACCEPT_ANY_AGGREGATOR_NAME %q: %w", raw, err)
		}
		c.settings.AcceptAnyName = accept
	}
	c.settings.UIDHeader = strings.TrimSpace(getenv("KOGNITION_ACTION_UID_HEADER"))
	if err := c.settings.Validate(); err != nil {
		return config{}, err
	}

	var err error
	if c.pollInterval, err = duration(getenv, "KOGNITION_ACTION_CONFIGMAP_POLL_INTERVAL", defaultPollInterval); err != nil {
		return config{}, err
	}
	if c.readyTimeout, err = duration(getenv, "KOGNITION_ACTION_READY_TIMEOUT", defaultReadyTimeout); err != nil {
		return config{}, err
	}
	// Only reads of an invocation are cached, for these times; everything else is reviewed on every call.
	if c.readAllowTTL, err = duration(getenv, "KOGNITION_ACTION_READ_CACHE_ALLOW_TTL", actionapi.DefaultReadCacheTTL); err != nil {
		return config{}, err
	}
	if c.readDenyTTL, err = duration(getenv, "KOGNITION_ACTION_READ_CACHE_DENY_TTL", actionapi.DefaultReadCacheTTL); err != nil {
		return config{}, err
	}
	if c.webhook, err = webhookConfig(getenv); err != nil {
		return config{}, err
	}
	if c.limits.RequestTimeout, err = duration(getenv, "KOGNITION_ACTION_REQUEST_TIMEOUT", 0); err != nil {
		return config{}, err
	}
	if c.limits.MaxInFlight, err = positiveInt(getenv, "KOGNITION_ACTION_MAX_IN_FLIGHT"); err != nil {
		return config{}, err
	}
	if c.limits.MaxMessageBytes, err = positiveInt(getenv, "KOGNITION_ACTION_MAX_MESSAGE_BYTES"); err != nil {
		return config{}, err
	}
	return c, nil
}

// webhookConfig reads how to reach the resource webhook. It is all or nothing: the server sends its
// projected token there, so it is never given an address without the CA to verify it by and the token
// to present, and never the other two without an address.
func webhookConfig(getenv func(string) string) (actionapi.WebhookConfig, error) {
	cfg := actionapi.WebhookConfig{
		URL:       strings.TrimSpace(getenv("KOGNITION_ACTION_WEBHOOK_URL")),
		CAFile:    strings.TrimSpace(getenv("KOGNITION_ACTION_WEBHOOK_CA_FILE")),
		TokenFile: strings.TrimSpace(getenv("KOGNITION_ACTION_WEBHOOK_TOKEN_FILE")),
	}
	if cfg.URL == "" && cfg.CAFile == "" && cfg.TokenFile == "" {
		return actionapi.WebhookConfig{}, nil
	}
	if cfg.URL == "" || cfg.CAFile == "" || cfg.TokenFile == "" {
		return actionapi.WebhookConfig{}, errors.New("KOGNITION_ACTION_WEBHOOK_URL, KOGNITION_ACTION_WEBHOOK_CA_FILE and KOGNITION_ACTION_WEBHOOK_TOKEN_FILE must be set together")
	}
	parsed, err := url.Parse(cfg.URL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" {
		return actionapi.WebhookConfig{}, fmt.Errorf("invalid KOGNITION_ACTION_WEBHOOK_URL %q: it must be an https URL", cfg.URL)
	}
	return cfg, nil
}

func positiveInt(getenv func(string) string, key string) (int, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return 0, nil
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("invalid %s %q: it must be a positive integer", key, raw)
	}
	return parsed, nil
}

func duration(getenv func(string) string, key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", key, raw, err)
	}
	if parsed <= 0 {
		return 0, fmt.Errorf("invalid %s %q: it must be positive", key, raw)
	}
	return parsed, nil
}
