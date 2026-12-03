// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	execplugin "k8s.io/client-go/plugin/pkg/client/auth/exec"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/transport"
)

const defaultCredentialPluginAPIVersion = "client.authentication.k8s.io/v1"

var (
	// credentialPlugin names a client-go exec credential plugin (kubelogin, Pinniped,
	// an `oc` OIDC helper) that supplies the bearer token for a standalone API server.
	credentialPlugin               string
	credentialPluginArgs           []string
	credentialPluginAPIVersionFlag = defaultCredentialPluginAPIVersion
)

// credentialPluginRoundTripper sends the plugin's token only to the exact server
// origin and only when the request carries no credentials of its own. It never sends
// a request that the plugin was meant to authenticate without the token.
type credentialPluginRoundTripper struct {
	base      http.RoundTripper
	plugin    http.RoundTripper
	scheme    string
	host      string
	pluginCmd string
}

func (rt *credentialPluginRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Authorization") != "" || req.URL.Scheme != rt.scheme || !strings.EqualFold(req.URL.Host, rt.host) {
		return rt.base.RoundTrip(req)
	}
	// client-go sets the header on the request it is given, so give it a copy.
	response, err := rt.plugin.RoundTrip(req.Clone(req.Context()))
	if err != nil {
		return nil, rt.describe(err)
	}
	return response, nil
}

// describe names the plugin and drops the cause, which can quote what the plugin
// printed. The plugin's own stderr already reaches the terminal, and running it
// directly shows the rest.
func (rt *credentialPluginRoundTripper) describe(err error) error {
	if strings.Contains(err.Error(), "getting credentials") {
		return fmt.Errorf("credential plugin %q failed; run it directly to see why", rt.pluginCmd)
	}
	return err
}

// requireBearer fails a request that reached the transport without a token, which
// is what a plugin that returns only a client certificate would otherwise cause: the
// request would go out unauthenticated.
type requireBearer struct{ base http.RoundTripper }

func (rt requireBearer) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasPrefix(req.Header.Get("Authorization"), "Bearer ") {
		return nil, errors.New("the credential plugin returned no bearer token; standalone authentication needs a token")
	}
	return rt.base.RoundTrip(req)
}

// newCredentialPluginTransport wraps base so requests to target carry the token the
// plugin provides. The plugin protocol, caching and refresh are client-go's.
func newCredentialPluginTransport(base http.RoundTripper, target *url.URL) (http.RoundTripper, error) {
	authenticator, err := execplugin.GetAuthenticator(&clientcmdapi.ExecConfig{
		APIVersion:      credentialPluginAPIVersionFlag,
		Command:         credentialPlugin,
		Args:            append([]string(nil), credentialPluginArgs...),
		InteractiveMode: clientcmdapi.IfAvailableExecInteractiveMode,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("configure --credential-plugin: %w", err)
	}
	config := &transport.Config{}
	if err := authenticator.UpdateTransportConfig(config); err != nil {
		return nil, fmt.Errorf("configure --credential-plugin: %w", err)
	}
	wrapped, err := transport.HTTPWrappersForConfig(config, requireBearer{base: base})
	if err != nil {
		return nil, fmt.Errorf("configure --credential-plugin: %w", err)
	}
	return &credentialPluginRoundTripper{
		base: base, plugin: wrapped, scheme: target.Scheme, host: target.Host,
		pluginCmd: filepath.Base(credentialPlugin),
	}, nil
}
