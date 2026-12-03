// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"fmt"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/kognition-ai/kognition/internal/auth"
)

func TestIdentityMappingAdviceWarnsAboutWhatCanCollideOrBeForged(t *testing.T) {
	tests := []struct {
		name   string
		config auth.ProviderConfig
		want   []string
		none   bool
	}{
		{name: "email, nothing to guarantee it", config: auth.ProviderConfig{}, want: []string{"email", "not a stable or unique identifier", "KOGNITION_OIDC_REQUIRE_EMAIL_VERIFIED_CLAIM"}},
		{name: "email with strict verification", config: auth.ProviderConfig{UsernameClaim: "email", RequireEmailVerifiedClaim: true}, none: true},
		{name: "sub with an explicit prefix", config: auth.ProviderConfig{UsernameClaim: "sub", UsernamePrefix: auth.UsernamePrefixIssuer}, none: true},
		{name: "sub with a dash is a recorded choice", config: auth.ProviderConfig{UsernameClaim: "sub", UsernamePrefix: "-"}, none: true},
		{name: "sub without a prefix decision", config: auth.ProviderConfig{UsernameClaim: "sub"}, want: []string{"not qualified by the issuer", "KOGNITION_OIDC_USERNAME_PREFIX"}},
		{name: "a mutable claim", config: auth.ProviderConfig{UsernameClaim: "preferred_username", UsernamePrefix: auth.UsernamePrefixIssuer}, want: []string{"preferred_username", "mutable", "sub or oid"}},
		{name: "upn", config: auth.ProviderConfig{UsernameClaim: "upn", UsernamePrefix: "-"}, want: []string{"upn", "mutable"}},
		{name: "oid is immutable", config: auth.ProviderConfig{UsernameClaim: "oid", UsernamePrefix: auth.UsernamePrefixIssuer}, none: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			logIdentityMappingAdvice(zap.New(core), test.config)
			text := ""
			for _, entry := range logs.All() {
				text += entry.Message + " " + fmt.Sprint(entry.ContextMap()) + "\n"
			}
			if test.none {
				if logs.Len() != 0 {
					t.Fatalf("no warning expected, got %s", text)
				}
				return
			}
			if logs.Len() == 0 {
				t.Fatal("a warning was expected")
			}
			for _, want := range test.want {
				if !strings.Contains(strings.ToLower(text), strings.ToLower(want)) {
					t.Errorf("the warning %q does not say %q", text, want)
				}
			}
		})
	}
}
