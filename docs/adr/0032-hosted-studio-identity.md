# ADR-0032: Hosted Studio identity

- Status: Accepted by workspace user on 2026-12-02, with every open decision decided
  as proposed (see the decisions table).
- Date: 2026-11-30.
- Scope: How a Studio that is hosted for many people (not the local Studio that
  `kognitionctl studio` starts on a laptop) reaches the Kubernetes API, so that
  every request is authorized and audited as the person who made it. It does not
  design the hosted deployment itself (T-0464) or the aggregated action API
  (US-0121).
- Resolves: OD-4 in [ADR-0031](0031-kubernetes-human-access-control.md).
- Requirements: FR-0417 in [PROJECT.md](../../PROJECT.md). Stories and tasks:
  US-0122, T-0463, T-0464 in [BACKLOG.md](../../BACKLOG.md).
- Builds on: [ADR-0031](0031-kubernetes-human-access-control.md) (Kubernetes RBAC
  is the source of truth for what a person may do) and
  [ADR-0003](0003-apiserver-authentication.md) (standalone OIDC, which this ADR
  does not change).

## Context

**What exists.** Studio today is local. `kognitionctl studio` binds to `127.0.0.1`
and rejects remote binding, runs in the caller's process, and uses the caller's own
kubeconfig, context and namespace ([Studio](../studio.md)). Whatever the person can
do with `kubectl`, Studio can do, and nothing more. That is the property to keep.
No hosted Studio exists yet; FR-0417 says one must forward a per-user credential
the cluster accepts and must never run a user's request under a shared privileged
identity.

**Why identity is the whole question.** Every control in ADR-0031 reads the
identity on the request. RBAC decides from it. The admission hooks that stop a
person from starting work they could not start directly (a `WorkflowRun`, an
`AgentJob`, a `Solution` target, a chat `AgentInstance`, a grant) ask the cluster
`SubjectAccessReview` as `req.UserInfo`, the identity the API server put on the
admission request. Kubernetes audit names that same user. A hosted Studio that
writes under its own service account changes the identity on every request: RBAC
then judges the Studio, the hooks authorize the Studio, and the audit trail says
"studio" for everyone. Anything the Studio's account may do, every signed-in
person may do through it. That is a confused deputy.

**How comparable tools handle it.**

- *Headlamp* follows the user's identity. The desktop app reads the user's
  kubeconfig; in a cluster it uses OIDC sign-in and sends the user's token to the
  API server so that "the API server can apply RBAC to the [user's] identity". Its
  documentation says to keep `unsafeUseServiceAccountToken` disabled and never to
  use the shared-identity mode "when you require per-user audit or authorization".
  The Kubernetes project's own guide to moving from Dashboard to Headlamp says the
  same: Dashboard "always relies on service account tokens", Headlamp "is a UI that
  follows your identity". ([guide][k8s-headlamp], [Headlamp Dex guide][headlamp-dex])
- *Argo CD* authorizes users with its own RBAC and acts with its own service
  account by default; "application syncs ... have the same privileges as the Argo
  CD control plane". It added impersonation so that syncs run as a per-project
  service account instead. ([impersonation][argocd-imp]) That model fits a
  deployment tool that has its own policy. It does not fit Kognition, whose
  policy is Kubernetes RBAC and whose hooks need the person.
- *Impersonation in Kubernetes* lets a caller with the `impersonate` verb make the
  API server evaluate a request entirely as another user, group or service
  account; audit records both identities. The caller can become any identity it
  may impersonate, so the Kubernetes project "strongly suggest[s]" that a
  controller not be allowed to impersonate. KEP-5284 (constrained impersonation)
  adds verbs that limit impersonation to certain actions; it reached alpha in
  v1.35 and is beta in v1.36, with stable planned for v1.38, and it is opt-in.
  ([authentication][k8s-authn], [KEP-5284][kep-5284])
- *Authenticating proxy* (`--requestheader-*`) makes the API server trust
  `X-Remote-User` headers from a proxy that presents a certificate from a
  configured CA. It needs API server flags that managed Kubernetes services
  typically do not expose to customers, and whoever holds that certificate can
  claim any identity.
  ([aggregation layer][k8s-agg])
- *Browser applications.* The IETF best current practice for browser-based OAuth
  recommends a backend-for-frontend (BFF) that holds the tokens in a cookie-based
  session "avoiding the direct exposure of any tokens to the browser-based
  application", which removes token theft from the browser as an attack.
  ([draft-ietf-oauth-browser-based-apps][ietf-bff]) When the token a person
  signed in with is not one the cluster accepts, OAuth 2.0 Token Exchange
  ([RFC 8693][rfc8693]) or the provider's on-behalf-of flow obtains one.

**Constraints from this repository.** Identity-provider integration with the
cluster (Entra, IBM ID, Dex and so on) is the operator's job, not Kognition's, and
this ADR keeps to that. The shipped human roles bind users, groups and service
accounts and read no Secrets. The hooks exempt only the controller and, for
`Solution` targets, the intent gateway; no user-facing component is, or should be,
exempt.

## Decision

1. **A hosted Studio never runs a person's request under an identity of its own.**
   Its service account holds only what the Studio server needs to run: no access in
   workload namespaces, and in particular no `impersonate`, `bind` or `escalate`.
   The chart will not create a binding that grants it any of these, and a test will
   assert that (SubjectAccessReview as the Studio account).

2. **The credential is the person's own token, forwarded to the Kubernetes API.**
   The hosted Studio is a backend-for-frontend. The browser holds one opaque
   session cookie (`HttpOnly`, `Secure`, `SameSite`, short-lived, with CSRF
   protection on state-changing requests) and no token. The Studio server signs
   the person in with the authorization code flow with PKCE, keeps the tokens
   server-side, and calls the Kubernetes API with `Authorization: Bearer <the
   person's token>`. The cluster must already accept tokens from that provider;
   configuring that is the operator's, as for `kubectl`. Where the sign-in token's
   audience differs from the one the cluster accepts, the operator configures a
   token exchange (RFC 8693 or the provider's on-behalf-of flow) and the Studio
   server performs it per request or per session. No client certificate is used:
   a browser session cannot present one to the API server.

   **Residual risk: the cookie is a bearer credential.** An opaque session cookie
   authenticates whoever presents it, so a copy taken from a browser or its host
   works from another machine until the session ends. `HttpOnly`, `Secure`,
   `SameSite` and CSRF protection stop script access, cross-site requests and
   network exposure; they do not bind the cookie to the browser it was issued to,
   and this decision does not claim they do. What limits the damage is the short
   lifetime and idle timeout (decision 4), invalidation on logout and when the
   token is rejected, and the fact that a stolen session is bounded by that
   person's own role and visible in the audit under that person's name. Binding
   the session to the browser (for example with device-bound session credentials,
   which are still emerging, or mutual TLS) is not required for the first release;
   it is OD-4e.

3. **Impersonation is not used.** It is excluded from this decision, not forbidden
   forever. A later ADR may accept it for a cluster whose API server cannot accept
   the provider's tokens, and only when all of these hold: constrained
   impersonation is stable on every Kubernetes version the chart supports; the
   impersonator is limited to the documented set of actions the Studio performs;
   it cannot impersonate `system:masters`, nodes or service accounts; and the
   Kubernetes audit policy records both identities. Until then such a cluster can
   use the local Studio.

4. **Session and expiry fail closed.** A session lives no longer than the shorter
   of the token's validity (renewed by refresh only if the provider issues a
   refresh token, held server-side) and a configured maximum (proposed default
   8 hours, idle timeout 30 minutes). When the token is rejected or cannot be
   refreshed, the session ends and the person signs in again. There is no fallback
   to any other credential, and the Studio refuses to start in hosted mode if it
   was given one (a kubeconfig with static credentials, or a service account token
   for user requests). Logout and expiry destroy the tokens.

5. **Tokens are handled as secrets.** They are held in memory, per session, never
   written to disk, logs, traces, error messages or the audit store, and never
   placed in a URL. The Studio server does not send a person's token to any other
   service (the agent runtime, gateways, providers); each service authorizes by its
   own mechanism. This is the audience separation that stops the Studio becoming a
   token relay.

6. **Authorization stays on the server that owns it.** The Studio server does not
   re-implement RBAC. It may use `SelfSubjectAccessReview` and
   `SelfSubjectRulesReview` with the person's token to disable controls (T-0458),
   which is advisory; every action still fails with the API server's 403 when
   forged.

7. **Local Studio is unchanged.** It stays loopback-only and keeps using the
   caller's kubeconfig.

**Acceptance (extends TC-0411 and TC-0412).** With a hosted Studio and real
principals of both credential types where the provider allows: a request is
authorized as the person (an allowed and a denied action, and the admission hooks
refuse as that person); the Kubernetes audit entry names the person; an expired
or revoked token ends the session and never succeeds under another identity; the
Studio's own account is denied `impersonate`, `bind` and `escalate`; no token
appears in any log or response; and a request with a forged, expired or
invalidated (for example after logout) session cookie is refused. Replay of a
valid cookie copied to another browser is not a criterion, because decision 2
does not bind the cookie to a browser (see the residual risk there).

## Implementation notes (T-0464)

Implemented as `kognitionctl studio --hosted` in the existing `ctl` image, with the
sign-in and session layer in `internal/studiohosted` and an optional, default-off
`hostedStudio` chart workload. The operator guide is
[Hosted Studio](../operations/hosted-studio.md). These points go beyond the text above
and are recorded for the owners to confirm.

1. **Tool endpoint routes are disabled in a hosted Studio** (`/api/invoke/tool` and
   `/api/tools/{name}/schema` answer 501). They call an address from the Studio pod,
   which would use the pod's network position and not the person's authority, so a
   person could reach any address the pod can. Tools remain testable through an agent.
2. **Renewal must return an ID token naming the same subject.** A provider that omits
   the ID token on refresh cannot keep a session beyond its token's lifetime. The
   session ends rather than continuing on an unverified subject.
3. **The session cookie is SameSite=Lax**, not Strict, because the provider's redirect
   back is a cross-site navigation and Strict would drop the cookie. Cross-site
   state-changing requests are refused by `Origin` and `Sec-Fetch-Site` checks plus a
   session-bound header token that a page on another site cannot read. A login attempt
   is bound to its browser by a second short-lived cookie, so a callback another person
   started cannot be completed.
4. **Token source** defaults to the ID token, which is what a Kubernetes OIDC
   authenticator expects. RFC 8693 exchange offers the access token by default.
5. **OD-4b is enforced twice**: the process refuses limits above 8 hours and 30
   minutes, and the chart schema and templates do the same. The chart refuses any
   `serviceAccount`, `rbac` or binding key under `hostedStudio`, so the Studio account
   cannot be pointed at a privileged one, and renders its pod without the
   `part-of: kognition` label other components admit as a control-plane peer.
6. **A session that ends shows a banner and keeps unsaved work**, instead of navigating
   away, so a person can sign in again in a new tab and retry.
7. **Review of the first implementation changed four things.** (a) Every endpoint a person's
   credential or the client's secret can reach must be https: the discovered
   authorization, token and JWKS URLs and the Kubernetes API server address are verified
   at start, because an https issuer chooses where the rest of the flow goes and client-go
   keeps the scheme it is given. (b) The person's token is resolved at each request to the
   cluster, not once per browser request, so renewal works during a long request and an
   ended session sends nothing. (c) Reads the page makes on a timer are marked background
   and do not count as activity, so an unattended tab cannot defeat the idle timeout; a
   change always counts. (d) Signing in again from a browser ends its earlier session, and
   the page reads the CSRF proof fresh for each change.
8. **Not verified**: Microsoft Entra ID, whose on-behalf-of flow is outside OD-4d, and
   admission webhooks as the person, which rely on the cluster and the existing kind-tier
   principals.

## Command line and standalone mode

This ADR is about the hosted Studio, but the same question applies to every client,
so this section records where the others stand. It changes nothing; it keeps the
Kubernetes-mode answer from being read as covering standalone mode.

**How enterprise Kubernetes command lines do it.** They do not run a login of their
own. The kubeconfig user entry names an exec credential plugin; the plugin gets a
short-lived credential for the person from the identity provider (an authorization
code flow in a browser, or device code), caches it and refreshes it; and the API
server validates it. kubectl with kubelogin, AKS (Azure's kubelogin), EKS (`aws eks
get-token`), Pinniped and OpenShift's external OIDC mode (`oc login
--exec-plugin=oc-oidc`) all work this way. OpenShift's built-in OAuth server instead
puts a token in the kubeconfig (24 hours by default). Whatever the tool, the API
server sees the person, so RBAC and audit name the person. Automation uses separate
non-interactive identities, and impersonation is an administrator's tool, not the
login path. ([client-go credential plugins][k8s-plugins], [kubelogin][kubelogin],
[AKS][aks-kubelogin], [EKS][eks-kubeconfig], [Pinniped][pinniped-tokens],
[OpenShift external OIDC][ocp-oidc], [OpenShift OAuth tokens][ocp-oauth])

**Kubernetes-mode `kognitionctl` and the local Studio already follow this.** They
build their client with the standard client-go kubeconfig loading, which runs exec
plugins itself, and learn who the caller is from `SelfSubjectReview`
(`cmd/kognitionctl/cmd/k8sclient.go`). A kubelogin, AKS, EKS, Pinniped or `oc-oidc`
kubeconfig therefore works with no Kognition code. This was established by reading
the loader and client-go, not by running a plugin. The hosted Studio of this ADR is
the same credential model on a server: the backend-for-frontend does the
authorization code flow, caching and refresh that the plugin does on a laptop, for
many people at once. That concentration of tokens is why decisions 4 and 5 hold them
in memory, short-lived and never forward them.

**Standalone mode does not follow it, and this ADR does not change it.** As ADR-0003
records and the code confirms:

- The API server verifies OIDC bearer tokens and can serve TLS, both opt-in and off by
  default in the chart.
- `kognitionctl` takes a static bearer token from `KOGNITION_API_TOKEN` or
  `--token-file`. It has no login, refresh or cache, so the person must obtain an
  identity-provider token by other means, and such tokens are short-lived.
- Authorization is authentication plus an optional `requiredGroups` gate. Once past it,
  a caller can use the API across namespaces. `ControlPlaneRole` covers RuntimeApproval
  decisions and the `Workflow/use` and `Agent/invoke` execution rules, and its bindings
  name a method, issuer and subject, not groups. The admission hooks that ask whether
  the requester holds `use`, `invoke` or `grant` are assembled only in the Kubernetes
  controller.
- The username defaults to the `email` claim without checking `email_verified`, and
  usernames carry no issuer qualifier, so two trusted issuers can present the same
  username.

**Position.** Until a separate ADR decides otherwise, standalone mode is for a single
team or a trusted group: whoever passes authentication and the optional group gate can
use the whole API. Least-privilege, per-person access across tenants is a
Kubernetes-mode capability (ADR-0031), and enterprises that need it should use that
mode. The hosted Studio's forwarding model would carry over in principle, because the
standalone server accepts OIDC bearer tokens, but this ADR does not specify it.

**Follow-ons, proposed in [ADR-0034](0034-standalone-client-identity-authorization.md)
and none decided here:**

1. A credential for the standalone CLI from an exec plugin, reusing client-go's exec
   authenticator so that kubelogin, Pinniped and `oc-oidc` work as token sources, with
   the static token as a fallback. The plugin's audience must match the server's
   configured audience.
2. Identity hardening: require a verified email or default to a stable claim, and
   qualify usernames by issuer.
3. Refusing to start on a non-loopback address with authentication off. ADR-0003 left
   this default for later.
4. Whether standalone gets role-based authorization, for example group subjects in
   `ControlPlaneRoleBinding` and catalog-driven rules behind the `AccessReviewer`
   interface so the `use`, `invoke` and `grant` hooks work, or stays single-team (OD-4f).

## Open decisions

| ID | Question | Proposed default | Blocks |
| --- | --- | --- | --- |
| OD-4a | Accept excluding impersonation until constrained impersonation is stable on all supported versions? | Yes. | T-0464 |
| OD-4b | Session lifetime and idle timeout. | 8 hours maximum, 30 minutes idle, both configurable and only reducible below a chart ceiling. | T-0464 |
| OD-4c | Where session tokens live with more than one Studio replica. | In memory with sticky routing, so a lost replica signs people out. A shared encrypted store needs its own review. | T-0464 |
| OD-4d | Which token exchange flows the first release supports. | Authorization code with PKCE, and RFC 8693 where the provider offers it; provider-specific on-behalf-of flows by request. | T-0464 |
| OD-4e | Require a browser-bound proof for the session cookie? | No for the first release: accept the residual risk in decision 2 and the short lifetimes. Revisit when a standard mechanism is widely supported by the browsers the Studio targets. | T-0464 |
| OD-4f | Where does standalone mode stand on person-level access? | Single team or trusted group until a separate ADR decides otherwise (see "Command line and standalone mode"). Do not extend the Kubernetes-mode roles to it by implication. | A standalone ADR |

**Owner confirmation, 2026-12-02.** The owners accepted this ADR with every proposed
default above (OD-4a to OD-4f). OD-4f is taken further by
[ADR-0034](0034-standalone-client-identity-authorization.md). References were checked
on the same day: the IETF browser-based-apps document is an Internet-Draft, so it is
cited as current practice and not as a normative requirement, and RFC 8693 is a
published standard that applies only where the provider offers token exchange.

## Consequences

- No new privileged identity exists, so a compromise of the hosted Studio is bounded
  by the tokens of people signed in at that moment and their remaining lifetime. It
  cannot mint access for anyone else.
- Every ADR-0031 control works unchanged, because the identity on the request is the
  person. Audit shows the person.
- The cluster must accept the provider's tokens. Clusters that cannot (no OIDC
  configuration, a provider the API server does not support) cannot host a per-user
  Studio under this decision; the local Studio is their path.
- The Studio cannot act for a person while they are signed out. That is intended:
  work that must continue after a person leaves is started through a resource, and
  the controller runs it after admission has authorized the person.
- A hosted Studio becomes a token-holding service and must be operated like one
  (TLS, network policy, minimal egress, no debug endpoints that dump sessions).
- Chat from the hosted Studio uses the path the Studio already takes in Kubernetes
  mode, which is the `AgentInstance` flow decided in ADR-0031 (OD-1, option C,
  T-0468): the route calls `studioInvokeAgentK8s`, which reads the Agent, creates an
  `AgentInstance` and polls it, all with the caller's credential. Admission requires
  `invoke` on the Agent for that person, and the opt-in `kognition-chat` role holds
  `create` and `get`, so it works with the person's token and needs no Pod, Secret or
  port-forward access. The runtime-direct helpers in `k8sclient.go`
  (`resolveAgentBaseURL`, `resolveAgentRuntimeAuthorization`), which list the agent's
  Pods, read the runtime token Secret and port-forward, are not on any registered
  route and only tests call them. A hosted Studio must not adopt them with any
  identity of its own: a shared account that reads Secrets is the shared privileged
  identity FR-0417 forbids, and the token it read would let a caller reach the agent
  runtime around authorization. With a person's token they fail closed for every role
  that follows ADR-0031, because none reads Pods or Secrets. Namespace-wide visibility
  of other callers' instances remains the accepted limit recorded in ADR-0031 (G1).
- A stolen session cookie is usable from another browser until the session ends
  (decision 2). The exposure is bounded by the person's own role, the lifetimes in
  decision 4 and the audit trail naming that person.

## Alternatives considered

| Option | Why not |
| --- | --- |
| A shared Studio service account with broad rights | Violates FR-0417. Every person gets the account's rights and the audit names the account. |
| A shared account plus Studio-side policy (Argo CD's default model) | Duplicates RBAC with a second policy language that the admission hooks cannot see. Contradicts ADR-0031. |
| Impersonation by the Studio account | The account can become any identity it may impersonate, which is why Kubernetes advises against it for controllers. Constrained impersonation is not yet stable. Revisit by a new ADR (decision 3). |
| Authenticating proxy (`--requestheader-*`) | Needs API server flags that managed services typically do not expose, and the proxy certificate can claim any identity. |
| Browser holds the token (single-page app calling the API directly) | Token theft from the browser, and the API server's CORS and TLS exposure. The BFF pattern is the IETF recommendation. |
| Client certificates per person | A browser session cannot present one to the API server, and issuing short-lived certificates per login adds a CA the Studio would hold. |
| Wait for the aggregated action API (US-0121) | Useful for invoke and approve, but it does not replace identity for authoring and viewing resources. Separate decision. |

## Out of scope

The hosted deployment contract (ingress, TLS, session store, network policy), which
is T-0464 after approval; the design of person-level access for standalone mode,
which keeps ADR-0003 until a separate ADR (see "Command line and standalone mode");
and provider-specific setup, which belongs in the provider's documentation.

## References

- [Kubernetes: Authenticating, including user impersonation and OIDC][k8s-authn]
- [KEP-5284: Constrained impersonation][kep-5284]
- [Kubernetes: Configure the aggregation layer (request-header authentication)][k8s-agg]
- [Kubernetes blog: Kubernetes Dashboard to Headlamp][k8s-headlamp]
- [Headlamp: in-cluster OAuth2-Proxy and Dex guide][headlamp-dex]
- [Argo CD: Application sync using impersonation][argocd-imp]
- [IETF: OAuth 2.0 for Browser-Based Applications][ietf-bff]
- [RFC 8693: OAuth 2.0 Token Exchange][rfc8693]
- [Kubernetes: client-go credential plugins][k8s-plugins]
- [kubelogin (kubectl oidc-login)][kubelogin]
- [AKS: use kubelogin to authenticate][aks-kubelogin]
- [EKS: connect kubectl by creating a kubeconfig file][eks-kubeconfig]
- [Pinniped: tokens and credentials][pinniped-tokens]
- [OpenShift: direct authentication with an external OIDC provider][ocp-oidc]
- [OpenShift: configuring the internal OAuth server][ocp-oauth]
- [ADR-0003: API server authentication](0003-apiserver-authentication.md)
[k8s-authn]: https://kubernetes.io/docs/reference/access-authn-authz/authentication/
[kep-5284]: https://www.kubernetes.dev/resources/keps/5284/
[k8s-agg]: https://kubernetes.io/docs/tasks/extend-kubernetes/configure-aggregation-layer/
[k8s-headlamp]: https://kubernetes.io/blog/2026/07/13/kubernetes-dashboard-to-headlamp/
[headlamp-dex]: https://github.com/kubernetes-sigs/headlamp/blob/main/docs/installation/in-cluster/dex/index.md
[argocd-imp]: https://argo-cd.readthedocs.io/en/stable/operator-manual/app-sync-using-impersonation/
[ietf-bff]: https://www.ietf.org/archive/id/draft-ietf-oauth-browser-based-apps-26.html
[rfc8693]: https://www.rfc-editor.org/rfc/rfc8693.html
[k8s-plugins]: https://kubernetes.io/docs/reference/access-authn-authz/authentication/#client-go-credential-plugins
[kubelogin]: https://github.com/int128/kubelogin
[aks-kubelogin]: https://learn.microsoft.com/en-us/azure/aks/kubelogin-authentication
[eks-kubeconfig]: https://docs.aws.amazon.com/eks/latest/userguide/create-kubeconfig.html
[pinniped-tokens]: https://pinniped.dev/docs/reference/tokens-and-credentials/
[ocp-oidc]: https://docs.redhat.com/en/documentation/openshift_container_platform/4.21/html/authentication_and_authorization/external-auth
[ocp-oauth]: https://access.redhat.com/documentation/en-us/openshift_container_platform/4.15/html/authentication_and_authorization/configuring-internal-oauth
