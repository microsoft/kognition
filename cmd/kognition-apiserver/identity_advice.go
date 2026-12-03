// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"go.uber.org/zap"

	"github.com/kognition-ai/kognition/internal/auth"
)

// mutableUsernameClaims are claims that identity providers let administrators or users
// change, and that are not guaranteed unique. Microsoft's guidance for Entra ID is never
// to use them to decide who may do what; the same holds wherever a username is used
// for approvals, quorum counts and audit.
var mutableUsernameClaims = map[string]bool{
	"preferred_username": true, "unique_name": true, "upn": true, "name": true, "nickname": true, "given_name": true,
}

// logIdentityMappingAdvice warns, once at start, about username mappings that can
// collide across issuers or be asserted by the user, so an unsafe choice is a visible one
// (ADR-0034). It never changes behavior: the server keeps the configured mapping.
func logIdentityMappingAdvice(logger *zap.Logger, cfg auth.ProviderConfig) {
	claim := cfg.UsernameClaim
	if claim == "" {
		claim = "email"
	}
	switch {
	case claim == "email" && !cfg.RequireEmailVerifiedClaim:
		logger.Warn("the username is the email claim, which is not a stable or unique identifier: an address can be reassigned, and a provider that does not send email_verified lets a user present an address that is not theirs; "+
			"prefer the sub claim (or oid on Microsoft Entra ID) with KOGNITION_OIDC_USERNAME_PREFIX=issuer, or set KOGNITION_OIDC_REQUIRE_EMAIL_VERIFIED_CLAIM=true if your provider always sends email_verified",
			zap.String("usernameClaim", claim))
	case claim != "email" && mutableUsernameClaims[claim]:
		logger.Warn("the username claim is mutable and not guaranteed unique, so the username used for approvals and audit can be changed or taken over; use sub or oid instead",
			zap.String("usernameClaim", claim))
	}
	if claim != "email" && (cfg.UsernamePrefix == "") {
		logger.Warn("usernames are not qualified by the issuer, so two issuers could present the same name; set KOGNITION_OIDC_USERNAME_PREFIX=issuer (it changes the usernames earlier approvals recorded) or - to record the current behavior as a choice",
			zap.String("usernameClaim", claim))
	}
}
