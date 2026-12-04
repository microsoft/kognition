// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// auditProjectionConfig configures the AuditBatch projector and the platform
// retention (ADR-0033, decisions 6 and 10).
type auditProjectionConfig struct {
	Enabled bool
	Window  time.Duration
	// LagThreshold is how far behind the projection may be before it is reported
	// as lagging.
	LagThreshold time.Duration
	// PlatformRetention keeps evidence no live Workspace governs. Zero keeps it
	// until an operator removes it.
	PlatformRetention time.Duration
}

const (
	minProjectionWindow  = time.Minute
	maxProjectionWindow  = time.Hour
	minPlatformRetention = 24 * time.Hour
)

func auditProjectionFromEnv(getenv func(string) string) (auditProjectionConfig, error) {
	config := auditProjectionConfig{Window: 5 * time.Minute, LagThreshold: 30 * time.Minute}
	if value := strings.TrimSpace(getenv("KOGNITION_AUDIT_PROJECTION_ENABLED")); value != "" {
		enabled, err := strconv.ParseBool(value)
		if err != nil || (value != "true" && value != "false") {
			return config, fmt.Errorf("KOGNITION_AUDIT_PROJECTION_ENABLED must be true or false, got %q", value)
		}
		config.Enabled = enabled
	}
	if value := strings.TrimSpace(getenv("KOGNITION_AUDIT_PROJECTION_WINDOW")); value != "" {
		window, err := time.ParseDuration(value)
		if err != nil || window < minProjectionWindow || window > maxProjectionWindow {
			return config, fmt.Errorf("KOGNITION_AUDIT_PROJECTION_WINDOW must be a duration from %s to %s, got %q", minProjectionWindow, maxProjectionWindow, value)
		}
		config.Window = window
	}
	if value := strings.TrimSpace(getenv("KOGNITION_AUDIT_PROJECTION_LAG_THRESHOLD")); value != "" {
		threshold, err := time.ParseDuration(value)
		if err != nil || threshold <= 0 {
			return config, fmt.Errorf("KOGNITION_AUDIT_PROJECTION_LAG_THRESHOLD must be a positive duration, got %q", value)
		}
		config.LagThreshold = threshold
	}
	if config.LagThreshold < 2*config.Window {
		return config, fmt.Errorf("KOGNITION_AUDIT_PROJECTION_LAG_THRESHOLD (%s) must be at least twice the window (%s), or every pass would look late", config.LagThreshold, config.Window)
	}
	if value := strings.TrimSpace(getenv("KOGNITION_AUDIT_PLATFORM_RETENTION")); value != "" && value != "0" {
		retention, err := time.ParseDuration(value)
		if err != nil || retention < minPlatformRetention {
			return config, fmt.Errorf("KOGNITION_AUDIT_PLATFORM_RETENTION must be 0 or a duration of at least %s, got %q", minPlatformRetention, value)
		}
		config.PlatformRetention = retention
	}
	return config, nil
}
