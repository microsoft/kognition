---
title: Hosted Studio
description: Serve Studio to many people from a cluster, with every request authorized and audited as the person who made it.
---

# Hosted Studio

A hosted Studio is one Studio, run in a cluster, that many people sign in to. It
acts as each person. It does not hold a cluster credential of its own, so the
cluster's RBAC decides what each person may do and the cluster's audit log names
them. The design and its alternatives are in
[ADR-0032](../adr/0032-hosted-studio-identity.md).

It is off by default. The Studio that `kognitionctl studio` starts on a laptop is
unchanged.

## How it works

1. A person opens Studio and is sent to your identity provider (OIDC authorization
   code with PKCE).
2. Studio keeps their tokens in memory and gives the browser one opaque cookie.
3. Each request Studio makes to the Kubernetes API carries that person's own token and
   nothing else: no impersonation, no shared credential, no client certificate.
4. The API server validates the token with the same provider, applies RBAC and
   records the person in its audit log.

Studio's ServiceAccount has no Role, ClusterRole or binding, and no token is mounted.
`kognitionctl studio --hosted` refuses to start if it is given a kubeconfig, a token
file, an exec plugin, `KOGNITION_API_TOKEN` or a mounted service account token.

## Before you install

- **Every address is https.** Studio refuses to start if the issuer's discovery document
  advertises an authorization, token or JWKS endpoint that is not https, or if the
  Kubernetes API server address is not https or carries credentials. A client secret, an
  authorization code, a refresh token or a person's bearer token never crosses plain http.
- **The API server must trust your identity provider.** Configure the Kubernetes API
  server's OIDC authentication (`--oidc-issuer-url`, `--oidc-client-id`,
  `--oidc-username-claim`, `--oidc-groups-claim`, or the structured authentication
  configuration) for the same issuer and client. Studio only forwards what the provider
  issues; it cannot make the cluster trust it. Managed Kubernetes services each have
  their own way to do this.
- **Register an OIDC client** whose redirect URI is `<externalURL>/auth/callback`.
  The provider must return an ID token on refresh (Keycloak, Okta and Auth0 do when the
  `openid` scope is granted). Request `offline_access` if your provider needs it to
  issue refresh tokens; it is in the default scopes.
- **Bind people to the Kognition roles.** The chart creates no bindings. Bind users or
  groups, by the names your API server produces, to `kognition-viewer`,
  `kognition-builder` and the other [human roles](../security.md).
- **Provide TLS** for the external address: an Ingress with a certificate, or
  `--tls-cert-file` and `--tls-key-file`.

## Install

```yaml
hostedStudio:
  enabled: true
  externalURL: https://studio.example.com
  oidc:
    issuer: https://idp.example.com
    clientID: kognition-studio
    clientSecret:
      secretName: studio-oidc        # key: client-secret
  ingress:
    enabled: true
    className: nginx
    tlsSecretName: studio-tls
  networkPolicy:
    ingressFrom:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: ingress-nginx

# The NetworkPolicy must say how Studio reaches the API server and how the kubelet
# probes it. List the reviewed addresses, or use the Cilium entity policies below.
networkPolicy:
  kubeletProbeIngressCIDRs: ["10.0.0.0/16"]      # node CIDRs that run kubelet probes
  kubernetesApiEgressCIDRs: ["10.96.0.1/32", "10.0.0.4/32"]   # the API Service and its endpoints
```

The two settings are required because a port rule cannot know them. The kubelet probes come
from the node, not a pod. The API server's endpoints answer on 6443, so allowing port 443
alone times out on a network that enforces policy after Service translation. On Cilium,
set `networkPolicy.ciliumHostProbeIngress` and `networkPolicy.ciliumApiServerEgress`
instead (with `admissionGuard.stdioIsolationProfile=cilium`); the chart then renders
Studio's own `CiliumNetworkPolicy` objects for both. The chart refuses to render the policy
without one of the two ways of each, so a policy that would cut Studio off never installs.

The chart renders a Deployment, a Service, an optional Ingress and a NetworkPolicy. It
rejects, at render time: an address that is not https, an issuer that is not https, a
missing client ID, session limits above the ceilings below, several replicas without
acknowledged sticky routing, an Ingress without TLS, and any `serviceAccount`, `rbac` or
binding key under `hostedStudio`.

The pod does not carry the `app.kubernetes.io/part-of: kognition` label. Other
components admit that label as a control-plane peer, and Studio is not one.

### Which token the cluster receives

| `hostedStudio.tokenSource` | Sends | Use when |
| --- | --- | --- |
| `id_token` (default) | The person's ID token. | The API server's OIDC client ID is Studio's client ID, the usual setup. |
| `access_token` | The person's access token. | The API server accepts access tokens for its audience. |
| `exchange` | A token issued for the cluster by [RFC 8693](https://www.rfc-editor.org/rfc/rfc8693) token exchange. | Your provider offers token exchange and the API server's audience is not Studio's client. Set `exchange.audience`. |

Provider-specific on-behalf-of flows, including Microsoft Entra's, are not supported
in this release (ADR-0032, OD-4d). Hosted Studio has not been run against Microsoft
Entra ID; test your provider before relying on it.

## Sessions

| Setting | Default | Limit |
| --- | --- | --- |
| `session.maxHours` | 8 | Can only be lowered. |
| `session.idleMinutes` | 30 | Can only be lowered. |
| `session.maxSessions` | 1000 | Memory bound against sign-in floods. |

Sessions live in memory. Restarting a pod signs everyone out. With more than one
replica, your ingress must send a person to the same replica every time; set
`acknowledgeStickySessions: true` once it does. The Service uses `ClientIP` affinity as
a fallback.

The session's idle timeout counts only what the person does. A page left open polls the
cluster in the background (a running workflow, for example); those reads mark themselves
as background, the server checks that the session is alive for them but does not count them
as activity, and so an unattended tab reaches the idle limit and signs out. A change is
always activity, even if a client marks it background.

Studio checks the person's token at each request it makes to the cluster, not once when a
browser request begins. A token renewed during a long request, such as a chat that waits
minutes for an agent, is the one the next call carries, and once the session has ended
nothing more is sent. Signing in again from the same browser ends that browser's earlier
session.

A session ends, and nothing is tried in its place, when:

- the person signs out, is idle too long, or reaches the maximum lifetime;
- the provider refuses to renew the token, or renews it for a different subject, or
  returns no ID token;
- the cluster answers 401 to the person's token;
- the token expires and the provider issued no refresh token.

The page shows a banner and keeps unsaved work. Sign in again in a new tab, then retry.

## What is not available in a hosted Studio

- **Tool endpoint tests** (`/api/invoke/tool`, `/api/tools/{name}/schema`) return 501.
  They call an address from the Studio pod, which would use the pod's network position
  and not the person's authority. Run the tool through an agent instead.
- **Practice** (the tutorial) runs a local server and is not offered.
- **Reading ConfigMaps directly**, as some history and trace views do, works only if the
  person's roles allow it. The shipped roles do not, so those views are empty rather
  than served by Studio's own authority.

## Residual risks

- The session cookie is a bearer credential: it is HttpOnly, Secure, `__Host-` prefixed,
  SameSite=Lax, short-lived and not bound to a browser (ADR-0032, OD-4e). Anyone who
  holds it can act as the person until the session ends. SameSite=Lax rather than Strict
  is deliberate: the provider's redirect back is a cross-site navigation. State-changing
  requests are defended separately, by `Origin` and `Sec-Fetch-Site` checks and a
  session-bound header token.
- An ID token's lifetime is set by your provider. Revoking a person at the provider
  takes effect at the next renewal, at most one token lifetime later, unless you
  shorten the session limits.
- Admission webhooks and policies see the person as the requesting user. That relies on
  the cluster's own behavior and is exercised by the existing kind-tier tests, not by the
  hosted Studio suite.

## Endpoints

| Path | Purpose |
| --- | --- |
| `/auth/login` | Starts sign-in. `?return=` accepts a relative path only. |
| `/auth/callback` | The provider's redirect target. |
| `/auth/logout` | `POST` with the CSRF header. Ends the session. |
| `/auth/session` | The signed-in name and the CSRF token. |
| `/auth/healthz` | Kubelet probe. Needs no session and answers for any Host. |

Every other request needs a valid session and the external `Host`.

## Troubleshooting

| Symptom | Cause |
| --- | --- |
| Studio exits with "holds no credential of its own; remove ..." | A kubeconfig, token file, plugin, `KOGNITION_API_TOKEN` or a mounted service account token is present. Remove it; the chart sets `automountServiceAccountToken: false`. |
| Studio exits naming an "https" endpoint | The provider's discovery document advertises an `http://` authorization, token or JWKS URL, or `--kube-api-server` is not https. Fix the provider's configured URLs. |
| Studio exits at start naming the provider | The issuer is unreachable or not https. Studio checks it at start so a misconfigured Studio does not run. Use `--oidc-ca-file` (`oidc.caSecret`) for a private CA. |
| Sign-in ends with "sign-in failed" | Check the redirect URI registered at the provider, the client secret, and that the provider returns an ID token and (for refresh) a refresh token. Studio logs the reason without any token. |
| Everything returns 403 naming the person | The API server accepted the token and RBAC denied it. Bind the person's name, as the API server derives it (including any username prefix), to a Kognition role. |
| Everything returns 401 after sign-in | The API server does not trust this provider, or the token's audience is not the one it expects. Compare `tokenSource` and the API server's `--oidc-client-id`. |
| "421 unknown host" | The request's `Host` is not the external address. |

## Verification

- `internal/studiohosted`: PKCE, state, nonce and login-CSRF defenses; forged, expired
  and logged-out cookies; renewal, revocation and subject change; limits and caps;
  redaction; no token in any log.
- `cmd/kognitionctl/cmd`: every Studio route, discovered from the source, acts as the
  signed-in person against a recording cluster, and none reaches it without a session.
- `go test -tags integration ./cmd/kognitionctl/cmd -run HostedStudio`: a real
  kube-apiserver trusting a fake provider. A person is allowed and denied by RBAC, the
  audit log names them, an expired token ends the session, and the Studio account is
  denied `impersonate`, `bind` and `escalate` with the whole chart's RBAC installed.
- `internal/traceability` and the Helm regression suite: the chart's guards and the
  absence of any authority for Studio's account.
