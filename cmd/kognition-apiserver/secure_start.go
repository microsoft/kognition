// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"fmt"
	"net"
	"strings"

	"go.uber.org/zap"
)

// logStandalonePosition states what authentication does and does not give in
// standalone mode (ADR-0034, decision 1), so the limit is not discovered by accident.
func logStandalonePosition(logger *zap.Logger, authEnabled bool, requiredGroups []string) {
	if !authEnabled {
		return
	}
	if len(requiredGroups) == 0 {
		logger.Info("standalone mode serves a single team or trusted group: any caller who authenticates can use the whole API across namespaces; "+
			"for least privilege per person or team use Kubernetes mode", zap.String("access", "any authenticated caller"))
		return
	}
	logger.Info("standalone mode serves a single team or trusted group: any member of the required groups can use the whole API across namespaces; "+
		"for least privilege per person or team use Kubernetes mode", zap.Strings("requiredGroups", requiredGroups))
}

const allowUnauthenticatedNonLoopbackEnv = "KOGNITION_ALLOW_UNAUTHENTICATED_NON_LOOPBACK"

// isLoopbackListenAddress reports whether every interface the address binds is a
// loopback one. An empty or wildcard host, a hostname other than localhost and an
// address it cannot parse are all treated as reachable from the network.
func isLoopbackListenAddress(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// requireAuthenticationOnNetwork refuses to start an unauthenticated server on an
// address that is reachable from the network (ADR-0034, decision 4). Only the exact
// value "true" of KOGNITION_ALLOW_UNAUTHENTICATED_NON_LOOPBACK opts out, and an
// opt-out is logged at every start so the open state is never silent.
func requireAuthenticationOnNetwork(logger *zap.Logger, addr, grpcAddr string, authEnabled bool, allow string) error {
	if authEnabled {
		return nil
	}
	var exposed []string
	if !isLoopbackListenAddress(addr) {
		exposed = append(exposed, "the API address "+fmt.Sprintf("%q", addr))
	}
	if grpcAddr != "" && !isLoopbackListenAddress(grpcAddr) {
		exposed = append(exposed, "the gRPC address "+fmt.Sprintf("%q", grpcAddr))
	}
	if len(exposed) == 0 {
		return nil
	}
	if allow == "true" {
		logger.Warn("authentication is disabled on a non-loopback address because "+allowUnauthenticatedNonLoopbackEnv+" is true; anyone who can reach the server can use the whole API",
			zap.Strings("exposed", exposed))
		return nil
	}
	return fmt.Errorf("authentication is disabled and %s is reachable from the network; set KOGNITION_AUTH_ENABLED=true with KOGNITION_OIDC_ISSUER, "+
		"listen on a loopback address, or set %s=true to accept the risk", strings.Join(exposed, " and "), allowUnauthenticatedNonLoopbackEnv)
}
