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

func TestAuditProjectionFromEnvDefaultsToOffWithNoPlatformRetention(t *testing.T) {
	config, err := auditProjectionFromEnv(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if config.Enabled || config.PlatformRetention != 0 {
		t.Fatalf("the projection and platform retention must be explicit opt-ins: %+v", config)
	}
	if config.Window != 5*time.Minute || config.LagThreshold != 30*time.Minute {
		t.Fatalf("defaults = %+v", config)
	}
}

func TestAuditProjectionFromEnvReadsEveryValue(t *testing.T) {
	config, err := auditProjectionFromEnv(env(map[string]string{
		"KOGNITION_AUDIT_PROJECTION_ENABLED":       "true",
		"KOGNITION_AUDIT_PROJECTION_WINDOW":        "10m",
		"KOGNITION_AUDIT_PROJECTION_LAG_THRESHOLD": "1h",
		"KOGNITION_AUDIT_PLATFORM_RETENTION":       "8760h",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !config.Enabled || config.Window != 10*time.Minute || config.LagThreshold != time.Hour || config.PlatformRetention != 8760*time.Hour {
		t.Fatalf("config = %+v", config)
	}
}

func TestAuditProjectionFromEnvRefusesUnsafeValues(t *testing.T) {
	tests := map[string]map[string]string{
		"enabled is not a boolean":       {"KOGNITION_AUDIT_PROJECTION_ENABLED": "yes"},
		"window below a minute":          {"KOGNITION_AUDIT_PROJECTION_WINDOW": "10s"},
		"window above an hour":           {"KOGNITION_AUDIT_PROJECTION_WINDOW": "2h"},
		"window is not a duration":       {"KOGNITION_AUDIT_PROJECTION_WINDOW": "five"},
		"lag threshold inside a window":  {"KOGNITION_AUDIT_PROJECTION_WINDOW": "10m", "KOGNITION_AUDIT_PROJECTION_LAG_THRESHOLD": "15m"},
		"retention under a day":          {"KOGNITION_AUDIT_PLATFORM_RETENTION": "1h"},
		"retention is not a duration":    {"KOGNITION_AUDIT_PLATFORM_RETENTION": "forever"},
		"negative retention":             {"KOGNITION_AUDIT_PLATFORM_RETENTION": "-24h"},
		"retention disabled spelled out": {"KOGNITION_AUDIT_PLATFORM_RETENTION": "off"},
	}
	for name, values := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := auditProjectionFromEnv(env(values)); err == nil {
				t.Fatalf("%v was accepted", values)
			}
		})
	}
}

func TestAuditProjectionFromEnvAcceptsZeroToDisablePlatformRetention(t *testing.T) {
	config, err := auditProjectionFromEnv(env(map[string]string{"KOGNITION_AUDIT_PLATFORM_RETENTION": "0"}))
	if err != nil || config.PlatformRetention != 0 {
		t.Fatalf("config = %+v, err = %v", config, err)
	}
	if _, err := auditProjectionFromEnv(env(map[string]string{"KOGNITION_AUDIT_PLATFORM_RETENTION": strings.Repeat("9", 3) + "h"})); err != nil {
		t.Fatalf("a long retention must be accepted: %v", err)
	}
}
