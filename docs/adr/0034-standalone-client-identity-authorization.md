# ADR-0034: Standalone-mode client credentials, identity and authorization

- Status: Accepted by workspace user on 2026-12-02, with every open decision decided
  as proposed (OD-6a to OD-6d).
- Date: 2026-12-01.
- Scope: How a person authenticates to the standalone API server from the command
  line, how that server turns a token into an identity, whether it may start
  unauthenticated, and what authorization it offers people. Kubernetes mode is
  unchanged. It does not design a hosted Studio for standalone (ADR-0032) or change
  what standalone records.
- Resolves: the standalone follow-ons listed in [ADR-0032](0032-hosted-studio-identity.md)
  (OD-4f) and stage 4 of the [access control plan](../development-plans/features/kubernetes-access-control/plan.md).
- Builds on: [ADR-0003](0003-apiserver-authentication.md) (standalone OIDC and TLS),
  [ADR-0031](0031-kubernetes-human-access-control.md) (Kubernetes RBAC is the source
  of truth in Kubernetes mode) and [ADR-0032](0032-hosted-studio-identity.md) (how
  enterprise command lines obtain credentials).

## Context

**What standalone does today** (read from the source; none of it was run against a
live identity provider for this ADR).

- *Authentication is opt-in and off by default.* `apiserver.auth.enabled` is `false`
  in the chart and the server logs a warning at start. When enabled it verifies OIDC
  bearer tokens (signature, issuer, audience, expiry) from one or more issuers and
  accepts an optional static bootstrap token for service use
  ([ADR-0003](0003-apiserver-authentication.md), `internal/auth`).
- *The CLI has no login.* `kognitionctl` reads a token from `KOGNITION_API_TOKEN` or
  `--token-file`. It sends it only to the exact `--server` origin, never to a request
  that already carries credentials, and refuses plaintext HTTP to a non-loopback
  server. It cannot obtain, refresh or cache a token, so a person must get an
  identity-provider token some other way, and those tokens are short-lived
  (`cmd/kognitionctl/cmd/auth.go`).
- *Identity mapping is simple.* The username is the claim named by
  `usernameClaim` (default `email`), then the email, then the subject. The email is
  not required to be verified, and a username carries no issuer, so two trusted
  issuers can present the same username. Groups come from `groupsClaim` (default
  `groups`) (`internal/auth/oidc.go`).
- *Authorization is coarse.* There is an optional `requiredGroups` gate. Past it a
  caller can use the whole API across namespaces. `ControlPlaneRole` covers only
  `RuntimeApproval` decisions and the `Workflow/use` and `Agent/invoke` execution
  rules; its bindings name a method, an issuer and a subject, not a group; and managing
  that policy is limited to OIDC identities in configured admin groups. The admission
  hooks that ask whether the requester holds `use`, `invoke` or `grant` are assembled
  only in the Kubernetes controller (`cmd/kognition-k8s-controller`), which has a
  `SubjectAccessReview` to ask. The standalone server has no equivalent.

**How comparable systems behave.** [ADR-0032](0032-hosted-studio-identity.md) records
how kubectl, `oc`, AKS, EKS and Pinniped obtain a person's credential: an exec
credential plugin that gets a short-lived credential from the identity provider,
caches and refreshes it, and returns it to the client. Kubernetes' own OIDC support
requires an explicit prefix whenever a username or group is taken from a claim (it may
be empty), so that two issuers, or an issuer and a built-in name, cannot collide
silently ([authentication][k8s-authn]).

**Why it matters.** People will run standalone for a team, a demo or a proof of
concept, and some will put it in front of more people than that. Without a stated
position they may assume the Kubernetes-mode guarantees: per-person least privilege,
checked requests, and an audit trail that names the person. Standalone gives the audit
trail only when authentication is on.

## Decision

These decisions were accepted on 2026-12-02. Implementation is US-0124.

1. **State the position.** Standalone mode is for a single team or a trusted group:
   whoever passes authentication and the optional group gate can use the whole API.
   Least-privilege access across tenants is a Kubernetes-mode capability. The security
   guide and the access-control guide say so, and the server logs it at start when
   authentication is on and no per-resource authorization is configured.

2. **Get the CLI's credential from an exec credential plugin.** `kognitionctl` in
   standalone mode accepts a credential plugin that speaks the same protocol as
   kubectl (`client.authentication.k8s.io/v1`), so kubelogin, Pinniped and
   `oc-oidc`-style tools work as token sources, with caching and refresh left to the
   plugin. Precedence: `--token-file`, then the plugin, then `KOGNITION_API_TOKEN`; the
   static token stays for automation. The token is still sent only to the configured
   server origin and never over plaintext to a non-loopback host. The plugin's token
   audience must match the server's `KOGNITION_OIDC_AUDIENCE`. Reusing client-go's exec
   authenticator, which already implements the protocol, is the intended way.
   **Prototype result (T-0480):** it can be used for a non-Kubernetes endpoint.
   `execplugin.GetAuthenticator` needs no cluster information, and its
   `UpdateTransportConfig` plus `transport.HTTPWrappersForConfig` give a round tripper
   that sets `Authorization: Bearer` from the plugin, caches the credential until its
   `expirationTimestamp`, and runs the plugin again when it has expired. It sets the
   header on the request it receives and ignores any origin, so the CLI wraps it: the
   token is added only for the exact server origin, never to a request that already
   carries credentials, and a credential that is not a bearer token (a plugin that
   returns only a client certificate) fails the request instead of sending it
   unauthenticated. The CLI does not get a login command of its own: a second token
   store and flow would duplicate what these tools do, for less ecosystem fit.

3. **Harden identity mapping to match Kubernetes practice.**
   - When the username comes from the `email` claim, require `email_verified` to be
     true.
   - Give each provider an optional username prefix and groups prefix, and default a
     claim-derived username other than email to one qualified by its issuer, so two
     issuers cannot present the same name.
   - Existing approvals and quorum counts record the old username. The change is
     opt-in for existing installs through the prefix settings and the default applies
     to new ones, with a note in the upgrade guide.

4. **Refuse to start unauthenticated on a network address.** The server refuses a
   non-loopback listen address with authentication disabled unless it is explicitly
   told to allow it (a setting named for what it does, logged at every start). The chart
   fails to render with authentication off unless the matching value is set. Local
   development on loopback is unchanged. ADR-0003 deferred this default "until auth
   adoption is broad"; the cost of waiting is that the insecure state is silent.

5. **Authorization stays as it is until the owners choose (OD-6a).** The options are
   below. This ADR recommends decision 1 for now and, if per-person authorization is
   wanted, option B, generated from the access catalog.

**Acceptance (if accepted).** The CLI obtains a token from a kubelogin-style plugin and
refreshes it without the user doing anything, against a standalone server and a local
identity provider (for example Dex or Keycloak); a token for the wrong audience is refused by the server; two
issuers cannot present the same username; an unverified email is not accepted as a
username; a non-loopback start with authentication off is refused and the explicit
opt-out is accepted and logged; and the documentation states the position.

## Open decisions

| ID | Question | Proposed default | Blocks |
| --- | --- | --- | --- |
| OD-6a | Does standalone get role-based authorization for people, or stay single team? | Stay single team (decision 1). If per-person authorization is wanted, option B below. | Any authorization work |
| OD-6b | How does the CLI get a credential? | Exec credential plugin, after a prototype; no built-in login. | CLI work |
| OD-6c | Does the username default change for existing installs? | No: opt-in through prefixes; new installs default to issuer-qualified. | Identity hardening |
| OD-6d | Is refusing an unauthenticated non-loopback start acceptable as a default? | Yes, with an explicit opt-out. | Secure default |
| OD-6e | Which claim is the username by default? | **Decided 2026-12-04:** `sub`, always qualified by issuer (`<issuer>#<sub>`), as a major-version change with a migration note and a way to accept the old and new usernames side by side for one release; `oid` is the recommendation for Microsoft Entra ID, whose `sub` is specific to the app registration; `email` is for display only. Until the major version, the default stays `email`, the server warns at every start, and the guide recommends `sub` or `oid`. It does not affect ADR-0035, which uses the cluster's own authentication. | Default identity |

**Owner confirmation, 2026-12-02.** The owners accepted every proposed default above:
standalone stays single team (OD-6a); the credential comes from an exec plugin, after a
prototype (OD-6b); the username default changes only for new installs (OD-6c); and an
unauthenticated non-loopback start is refused by default (OD-6d).

## Implementation notes (2026-12-02)

Four points where the implementation refines or goes beyond the wording above. The
owners are asked to confirm them on the pull request; the first three do not change a
decision, and the fourth was a new open decision (OD-6e, decided 2026-12-04, below).

1. **Email verification follows Kubernetes, not the literal wording.** Decision 3 says
   to require `email_verified` to be true. Kubernetes refuses an email whose
   `email_verified` claim is present and false, and accepts a missing claim, because
   some providers (Microsoft Entra ID among them) do not send it; requiring the claim
   outright would lock those users out. The default does the same, applies the check
   whenever the email ends up as the username (including the fallback for a missing
   username claim), and treats any non-boolean value as not verified.
   `requireEmailVerifiedClaim` makes a missing claim a refusal too, for providers that
   always send it.
2. **"New installs default to issuer-qualified" is replaced by an explicit choice.**
   Neither the server nor the chart can tell a first install from an upgrade (a GitOps
   tool renders the chart with no release state, and nothing persists the choice), so
   any default would either change usernames on upgrade, which breaks approvals and
   quorum counts, or leave two issuers able to present the same name. Kubernetes' own
   structured authentication configuration faces the same problem and makes
   `username.prefix` required whenever a claim is set ("explicitly set it to "" if no
   prefix is desired"). The chart does the same: with an OIDC issuer and a
   `usernameClaim` other than `email`, `usernamePrefix` must be set, and the render
   fails naming the setting and the two answers (`issuer`, or `-` to keep every
   username as it is). Outside the chart the server does not fail; it warns at every
   start. The email claim needs no prefix. Flipping a default is a later, major-version
   decision for the owners (OD-6e).
3. **The start-up log is keyed on authentication, not on "no per-resource
   authorization".** Whether policies exist lives in the database, which the server
   does not read at start. The position is logged at every start when authentication is
   on, with the required groups when a gate is set, and is not logged when
   authentication is off (the open-server warning already says so).
4. **The username claim is itself a risk, and the default is `email`.** Microsoft's
   guidance for Entra ID is never to use `email`, `preferred_username` or `unique_name`
   to decide who has access, because they are not unique and administrators (sometimes
   users) can change them; it recommends the immutable `tid` plus `oid`, or `sub`.
   Kubernetes defaults to `sub` and requires a verified email. Kognition records the
   username on approvals, quorum counts, control-plane bindings and audit, and its
   default is `email` with a missing `email_verified` accepted, which Entra never sends.
   Within one tenant's issuer this is not the cross-tenant takeover that affects
   multi-tenant applications, but it is weaker than the guidance. This ADR does not
   change the default silently. It makes the risk visible (a warning at every start for
   an email or mutable-claim mapping), documents `sub` and `oid` as the recommended
   claims with a table of which claims are safe, and asked the owners to decide the
   default (OD-6e). **The owners decided on 2026-12-04:** the default becomes `sub`,
   qualified by issuer, in a later major version. The reasons: OpenID Connect Core
   identifies a user by `iss` plus `sub`, which is never reassigned within an issuer, and
   forbids using `email` or `preferred_username` as a unique identifier; Kubernetes
   defaults to `sub`. One caveat is specific to Microsoft Entra ID: its `sub` is a
   pairwise value for the user and the application, so it differs per app registration
   and changes if the registration is deleted and recreated, which is why `oid` (with the
   issuer, which carries the tenant, in single-tenant use) is the Entra recommendation and
   the earlier wording "Microsoft's advice: `sub`" is refined. Email stays available as a
   display field in audit and approvals. Because usernames are recorded on approvals,
   quorum counts, control-plane bindings and audit, the change ships with a migration note
   and a way to accept both the old and the new username for one release; the exact
   mechanism is chosen when it is built.

The unauthenticated-start refusal covers the API and the gRPC address. The chart fails
to render, naming the fix, when authentication is off and
`apiserver.auth.allowUnauthenticated` is not true.

## Authorization options

| Option | Pros | Cons |
| --- | --- | --- |
| A. Single team or trusted group (decision 1) | No code. Honest about what standalone is. Enterprises that need more are directed to Kubernetes mode. | No least privilege in standalone; the group gate is the only control. |
| B. Extend `ControlPlaneRole` with group subjects and catalog-driven rules, enforced by a server-side `AccessReviewer` | The `use`, `invoke` and `grant` hooks work unchanged (the interface exists); rules come from the generated catalog, so they track new kinds; one set of role names across modes. | A second policy engine beside Kubernetes RBAC, with its own storage, semantics (allow and deny, not additive) and drift risk; contradicts ADR-0031's "reuse the cluster" except that standalone has no cluster; needs its own security review. |
| C. An external policy decision point (the repository already embeds OPA for `CognitiveAdmissionPolicy`) | Enterprises can bring their policy; no Kognition role model to maintain. | More to operate; no shipped roles; every operator writes policy; harder to document and test. |
| D. Enforce at a gateway (oauth2-proxy or Envoy `ext_authz`), already supported as an overlay | Central SSO and coarse path-level rules with no new server code. | It sees paths and methods, not Kognition's actions (`use`, `invoke`, `approve`), and cannot tell a gate vote from another write. |

## Consequences

- People can tell what standalone gives them. The Kubernetes-mode roles are not implied
  for it.
- The CLI works with the identity-provider tooling enterprises already use, and tokens
  stop being copied by hand.
- Identity and the audit trail are comparable across issuers, at the cost of a
  compatibility note for existing installs.
- An unauthenticated standalone server is no longer a silent default on a network.
- If option B is chosen later, it is a new component with its own ADR and review; this
  ADR only keeps the door open by naming the interface that would carry it.

## Alternatives considered

| Option | Why not |
| --- | --- |
| A login command in `kognitionctl` with its own token store | Duplicates kubelogin and Pinniped, adds a credential store to secure, and fits no existing enterprise tooling. |
| Make authentication mandatory everywhere | Breaks zero-configuration local development (ADR-0003). The loopback exception keeps it. |
| Map identity-provider groups to a shared service account in the server | Replaces the caller's identity with a shared one and loses per-person audit. Rejected in ADR-0031 for the same reason. |
| Treat standalone as out of scope forever | Leaves the false impression that the Kubernetes-mode guarantees apply. Decision 1 is the minimum honest answer. |

## Follow-on work

Tracked as US-0124 in [BACKLOG.md](../../BACKLOG.md):

1. T-0479: document the single-team position and the startup log line (decision 1).
2. T-0480: prototype, then implement, the exec credential plugin (decision 2).
3. T-0481: identity hardening: verified email, prefixes and the issuer-qualified
   default for new installs (decision 3).
4. T-0482: the unauthenticated-start refusal and the chart check (decision 4).
5. Per-person authorization (option B) is not scheduled: OD-6a chose the single-team
   position, so it needs a separate ADR if it is ever wanted.
6. The default-claim change decided in OD-6e (`sub` qualified by issuer, `oid` for
   Entra, email for display, a migration path accepting old and new usernames for one
   release) is not scheduled: it ships in a major version, and needs its own task when
   the owners pick the release.

## References

- [Kubernetes: Authenticating, including OIDC and client-go credential plugins][k8s-authn]
- [ADR-0003: API server authentication](0003-apiserver-authentication.md)
- [ADR-0032: Hosted Studio identity](0032-hosted-studio-identity.md)
- [ADR-0031: Kubernetes human access control](0031-kubernetes-human-access-control.md)

[k8s-authn]: https://kubernetes.io/docs/reference/access-authn-authz/authentication/
