# ADR-0035: An aggregated action API for end-user invocation and approval

- Status: Accepted by the workspace user on 2026-12-04. The owners decided OD-7a
  (2026-12-03) and confirmed OD-7b to OD-7n (2026-12-04). A security review (2026-12-04)
  found no critical issue and its findings are folded into this text, and OD-7o, which it
  added, was decided the same day. The platform gate (decision 11) is a support matrix: a
  viability spike on AKS 1.35.9 (2026-12-04) showed the design works there, and EKS and
  GKE are listed as unverified until a probe is run on them. The per-platform end-to-end
  tests block T-0462 being done, not this acceptance.
- Date: 2026-12-02. Revised 2026-12-03 and 2026-12-04 (see "Owner decisions and review
  history").
- Scope: How a person with a least-privilege role invokes an Agent and decides a runtime
  approval in Kubernetes mode without being able to read other people's results, and with
  the same outcome whether they authenticate with a bearer token or a client certificate.
  It covers the actions `invoke`, `approve`, `reject` and `reconcile`. It does not change
  what an Agent does, the approval rules themselves, standalone mode or hosted Studio
  sign-in. Cancelling an invocation is deferred (OD-7j).
- Resolves: the long-term answer to OD-1 in [ADR-0031](0031-kubernetes-human-access-control.md)
  (option D) and task T-0461 of US-0121.
- Requirements: FR-0416 and FR-0414 in [PROJECT.md](../../PROJECT.md). Story and tasks:
  US-0121, T-0461, T-0462 in [BACKLOG.md](../../BACKLOG.md).
- Builds on: [ADR-0031](0031-kubernetes-human-access-control.md) (Kubernetes RBAC is
  the source of truth; chat ships as option C with namespace-wide visibility accepted),
  [ADR-0032](0032-hosted-studio-identity.md) (a hosted Studio would call this API with
  the person's own token) and [ADR-0033](0033-auditor-access-to-evidence.md) (whose
  fallback, an aggregated evidence API, would share this server).

## Summary

Kognition adds one aggregated API server, `actions.kognition.dev`, behind an `APIService`.
A person creates an `AgentInvocation` to chat with an Agent, reads only their own result,
and creates a decision or reconciliation resource to act on a runtime approval. The
kube-apiserver authenticates the person (token or certificate alike) and proxies the
request; the server authorizes it with a `SubjectAccessReview` for that person and applies
the same rules admission applies to the CRD path.

| # | Decision | One line |
| --- | --- | --- |
| 1 | The API | A separate group; `create` and `get` only; no `list`, `watch` or `delete`. |
| 2 | Authentication | Only the aggregator's verified certificate; fail closed; the Kubernetes library does it. |
| 3 | Authorization | A `SubjectAccessReview` for the caller; one shared rules package; catalog-generated roles. |
| 4 | Ownership | Results belong to the exact username; conversation ids are scoped to the owner. |
| 5 | What the server does and does not hold | Creates instances itself; approvals are delegated to the webhook that already holds the keys. |
| 6 | Failure | Closed, visible, no fallback. |
| 7 | Roles and rollout | `kognition-chat` is rebuilt; clients move with it; an opt-in role covers automation. |
| 8 | Audit | The existing webhook writes the platform entry; the cluster records its own. |
| 9 | Limits and retention | Per-caller limits; completed results expire. |
| 10 | Shares nothing it does not need | No evidence API in this ADR. |
| 11 | Cluster-wide availability | An `APIService` outage degrades the whole cluster; mitigated, measured, gated. |
| 12 | The API contract | Names, idempotency, projection, errors, versioning. |
| 13 | Deployment | Certificates, bindings, network, least-privilege RBAC, hardening. |
| 14 | Observability | Metrics, alerts and logs that never carry content. |

## Context

**Where chat and approval stand.** Option C of ADR-0031 shipped: a person chats by
creating an `AgentInstance`, admission requires `invoke` on the named Agent, and the
opt-in `kognition-chat` role holds `create` and `get` on `agentinstances`. The accepted
cost is that every holder of `kognition-chat`, `kognition-run-viewer` and
`kognition-auditor` in a namespace can read every instance there: prompts, outputs and
tool-call detail. Isolation between people is the namespace. Two different mechanisms
decide approvals. A vote on a *workflow approval gate* is a `create` of an
`ApprovalDecision`, authorized at admission with the approver bound to the caller; it
goes through the kube-apiserver, so it already works for certificates and tokens alike.
A *runtime approval* is decided, and later reconciled, through two HTTP endpoints on the
webhook server (`/runtimeapprovals/decision` and `/runtimeapprovals/reconcile`) that
identify the caller with `TokenReview` and then ask for a `SubjectAccessReview`.

**What is still missing.**

1. *Per-caller result isolation.* RBAC names resources, namespaces and object names. It
   cannot say "the objects I created", so a role that can `get` instances reads all of
   them (ADR-0031, option C).
2. *Certificate parity on the runtime-approval endpoints.* `TokenReview` authenticates
   a bearer token and cannot authenticate a client certificate, so a person who signs in
   with a certificate, which the kind tier proves matters, is refused by the decision and
   reconciliation endpoints. A path that lets the kube-apiserver authenticate the caller
   and then asks for a `SubjectAccessReview` treats both credentials alike.
3. *Conversation memory is keyed by a caller-chosen id.* The agent runtime keeps
   conversation history in a process-wide table keyed only by the `conversation_id` the
   caller supplies, and prepends it to the model's context. A caller who names another
   person's conversation id receives that person's earlier messages in the model's
   context and can ask the model to repeat them. Hiding the result object is not
   isolation while this holds.

**How Kubernetes lets an extension serve its own resources.** An extension API server
registered through an `APIService` receives requests that the kube-apiserver has
already authenticated. The documented flow ([aggregation layer][k8s-agg]) is:

1. The kube-apiserver authenticates the user and authorizes the request URL.
2. The aggregator opens a TLS connection to the extension server with a **single
   client certificate it uses for every extension server**
   (`--proxy-client-cert-file`), and passes the user's name, groups and extra
   attributes in headers (`--requestheader-username-headers` and the others).
3. The extension server must verify the certificate against the request-header CA and
   the allowed common names, both published in the `extension-apiserver-authentication`
   ConfigMap in `kube-system`, and only then read the headers. An empty
   `--requestheader-allowed-names` means any common name is acceptable.
4. The extension server authorizes the request itself, by a `SubjectAccessReview`
   to the kube-apiserver; the `system:auth-delegator` ClusterRole grants the right to
   ask.
5. For mutating requests it runs its own admission. The kube-apiserver's admission
   plugins and webhooks do not run for it.

KubeVirt is the closest precedent: its console and VNC streams are served by an
aggregated API in a separate group, `subresources.kubevirt.io`, and are governed by
ordinary RBAC on `virtualmachines/console` and `virtualmachines/vnc`, including
`resourceNames` ([KubeVirt access control][kubevirt]). metrics-server is the precedent
for a server that stores nothing.

## Decision

1. **Add an aggregated API server for actions, in its own API group,
   `actions.kognition.dev`.** A separate group avoids any overlap with the CRDs in
   `kognition.dev`, as KubeVirt does. Each resource is namespaced and stores nothing of
   its own, so RBAC, `resourceNames` and `SubjectAccessReview` apply unchanged:

   | Resource | Verbs served | Use | Also required of the caller |
   | --- | --- | --- | --- |
   | `agentinvocations` | `create`, `get` | Invoke an Agent; read your own result | `create`: `invoke` on the named Agent in `kognition.dev`. `get`: ownership (decision 4) |
   | `runtimeapprovaldecisions` | `create` | Approve or reject a runtime approval | `approve` or `reject` on `runtimeapprovals/decision` for the named approval, and the existing independence rules |
   | `runtimeapprovalreconciliations` | `create` | Reconcile a runtime approval | `reconcile` on `runtimeapprovals/reconcile` |

   No resource serves `list`, `watch`, `update`, `patch`, `delete` or `deletecollection`.
   A decision or reconciliation is a command: its outcome is read on the
   `RuntimeApproval` by the roles that already read it. Workflow-gate votes stay
   `ApprovalDecision` creates: they already work for both credential types and need no
   new path. Cancelling an invocation is not in v1 (OD-7j): an `AgentInstance` has no
   cancellation contract today, and a verb with no behavior behind it would promise
   something the controller does not do. It returns when the controller defines one (for
   example, a status the controller acts on, as Tekton does for a `PipelineRun`). The
   catalog gains an access class `action` for these kinds, and the roles are rebuilt on
   them (decision 7).

2. **Authenticate only what the kube-apiserver proxied, and fail closed.** The server
   verifies the client certificate against the request-header CA from
   `extension-apiserver-authentication` and checks the common name against the
   published allowed names before it reads any `X-Remote-*` header. It uses the
   Kubernetes library for this (`k8s.io/apiserver` delegated authentication, already a
   dependency of the module) and does not reimplement request-header authentication;
   the code this ADR adds is only the refusals below. The library is configured for
   request-header authentication alone: client-certificate authentication
   (`client-ca-file`), bearer-token authentication and anonymous requests are disabled,
   so a holder of any other valid credential cannot reach the server directly. It
   refuses to start, and reports not-ready, in each of these cases, and says which:
   - the ConfigMap has no `requestheader-client-ca-file`. This is the state of an API
     server started without the `--requestheader-*` flags, which was verified on a
     default API server: the aggregation layer is off, and a server that carried on
     would have nothing to authenticate against;
   - the allowed-name list is empty and neither of the two settings below applies;
   - the request-header CA holds no certificate that is valid now (all expired or not yet valid),
     which would leave the server ready while every request is refused without a word;
   - the request-header CA is the same certificate as the cluster's client CA, uses the
     same signing key in a different certificate (a re-issued CA), or has issued a client CA
     (an intermediate in `client-ca-file` signed by it: a certificate that intermediate signs
     chains to the request-header CA, and its holder can send the published intermediate
     along). This case
     has no opt-out, and a configured common name does not lift it: the name check would
     be the only control, and anyone who can obtain a client certificate from that CA (for
     example through a certificate signing request) can ask for the aggregator's name, so
     a pinned name is no more protection than the published list. The server also cannot
     verify an operator's statement about the CA's signing policy. On such a platform the
     action API is not installed and clients stay on the CRD path (ADR-0031). `kubeadm`
     by default and AKS 1.35.9 (verified, decision 11) use separate CAs;
   - the ConfigMap does not publish `client-ca-file`, so the request-header CA cannot be shown
     to differ from the client CA. The read-only preflight (decision 11) reports the same
     finding ("separation cannot be proven"), and the design does not assume it.
   The ConfigMap alone cannot show every hierarchy: with the request-header root R, an
   intermediate I that is not published, and the client CA C below it, publishing R and C looks
   separate. I is a public certificate, the verifier accepts the intermediates a client sends,
   and a holder of a certificate from C can send I, so the chain R, I, C, leaf verifies. The
   server therefore also judges each request on its verified chain and refuses a client
   certificate whose chain passes through a client CA certificate, by identity or by key,
   whatever the depth (a regression test builds exactly that handshake).
   It ignores identity headers on any connection that did not present a verified
   certificate. The operator may configure the expected common names (the chart value
   `actionAPI.aggregatorCommonNames`, for example `front-proxy-client`). The rule is
   exact: the certificate's name must be in `aggregatorCommonNames` when that is set, and
   must also be in the published list when the published list is not empty. An empty
   published list restricts nothing, which is the library's own rule (any name signed by
   the request-header CA), so on AKS `aggregatorCommonNames` is the only name check once
   the name is pinned. **An empty list is the
   real default on AKS** (verified on AKS 1.35.9, decision 11), and an operator cannot
   read the managed proxy certificate to learn its name. So there is a second, explicit
   setting, `actionAPI.acceptAnyAggregatorName`, which is allowed only when the
   request-header CA differs from the client CA (the AKS case): the CA then signs only
   the control plane's proxy certificate, and the name check is defence in depth, not
   the control. When it is used, the server logs the common name of the first verified
   aggregator connection (the name of a certificate, not an identity header), so the
   operator can pin it in `aggregatorCommonNames` and turn the setting off; the guide
   says to do that. **The server also keeps checking, not only at start.** The library's
   dynamic request-header authenticator keeps the old CA and allowed names in memory if the
   ConfigMap is deleted ([kubernetes/kubernetes#140130](https://github.com/kubernetes/kubernetes/issues/140130)).
   This was **verified on `k8s.io/apiserver` v0.36.0**: after the ConfigMap was deleted
   the authenticator still accepted a request signed by the old CA, with the old names.
   Its controllers also ignore errors at start (`RunOnce` discards them and the informer
   only starts in `Run`), so the library fails closed with an empty CA but never refuses
   to start; the refusals above are the server's own and are not redundant. So the server
   waits for the CA to load, polls the ConfigMap itself, reports not-ready and refuses
   requests if it disappears, loses its request-header CA or cannot be read within a deadline
   (a stalled connection must not leave the last trust in place), and a test deletes it.
   Verified on AKS by revoking the server's read access: within seconds the pod went
   not-ready, requests were refused with `503`, and the `APIService` reported
   `MissingEndpoints`; restoring the access recovered in about five seconds. What each
   target platform publishes is recorded with its version and date (decision 11), not
   assumed. It never accepts a bearer token, a client certificate or a header from
   a client in place of this, so there is exactly one way in. The caller's identity is
   the whole of what the aggregator forwards: username, UID, groups and extra, and all
   four are passed to every `SubjectAccessReview`, because RBAC and webhook authorizers
   may decide on any of them. **The UID needs care.** The standard library reads the UID
   only from the header name the ConfigMap publishes (`requestheader-uid-headers`). **AKS
   1.35.9 forwards the UID in `X-Remote-Uid` (verified: a service account's real UID
   arrived) but does not publish the key**, so a server that relies on the library alone
   never sees it. The chart therefore has an explicit setting, `actionAPI.uidHeader`
   (default empty), that names `X-Remote-Uid` for a platform whose end-to-end test has
   shown both that it forwards the UID and that it removes a client-supplied
   `X-Remote-Uid` (on AKS a forged `X-Remote-Uid` or `X-Remote-Extra-*` never reached the
   server, and a forged `X-Remote-Group` was refused with `401` at the front door). The
   server never requires a UID, and ownership falls back to the username when there is
   none; decision 4 states what that means.

   **Probes and metrics use a separate listener.** With bearer, client-certificate and
   anonymous authentication all off, a kubelet probe or a metrics scrape cannot
   authenticate to the main listener. The server therefore serves `/readyz`, `/livez`
   and `/metrics` on a second, plain-HTTP, cluster-internal port that serves nothing else
   and that the NetworkPolicy opens to the kubelet and to the monitoring namespace only,
   the pattern the hosted Studio chart uses. The authenticator is built from the
   library's delegating-authentication configuration directly, not from the options
   wrapper that re-enables the other methods. **Verified**: `DelegatingAuthenticatorConfig`
   with no token-review client, no client-certificate CA and no anonymous setting is a
   request-header-only authenticator (with nothing configured it returns an error, not an
   open server), and a prototype built that way reached `Available` on AKS 1.35.9. The
   aggregator's own availability, discovery and OpenAPI requests do carry a user there
   (`system:kube-aggregator`, `system:aggregator`), so they authenticate and pass the
   review. The delegated authorizer needs an explicit retry backoff: v0.36.0 refuses to
   build without one.

3. **Authorize every action by a `SubjectAccessReview` for the caller, with the same
   rules the CRD path enforces.** The server asks the kube-apiserver whether the caller
   may do what the table lists, through the library's delegated authorizer. Caching has a
   cost: a revoked right keeps working until the entry expires, while admission and the
   webhook endpoint review without a cache. So the cache applies only to reads (`get`
   on `agentinvocations`), where polling would otherwise become a review per poll, with a
   short, stated time to live for allow and for deny (the chart value, default 10
   seconds); `invoke`, `approve`, `reject` and `reconcile` are reviewed on every call
   with no cache, so the two paths give the same answer for the actions that matter. A
   review the kube-apiserver answers with `status.evaluationError` is not an answer, with
   or without `allowed`: it is an error (503), never an allow and never a cached denial,
   as in the webhook endpoint. The library drops that field, so the check is on the
   transport, before the library reads the response. The
   rules that live
   in admission today (`invoke` on the Agent, the approver bound to the caller,
   independent approval, expiry) are moved into a package that both the webhook and this
   server call, because the kube-apiserver's admission does not run for an aggregated
   request (step 5 above). A test runs the same cases through both paths and requires
   the same answer. The access catalog today knows one group, `kognition.dev`, and
   rejects CRDs from any other; T-0462 extends it to a second, non-CRD group with an
   `action` class, and the roles stay generated from it and checked for drift, never
   hand-written.

4. **A result belongs to the person who asked for it.** The server records the caller's
   exact authenticated username on the invocation and returns the result only to that
   username, after the `SubjectAccessReview`. The server has no storage of its own:
   `agentinvocations` is a virtual resource backed by the `AgentInstance` it creates.
   The owner is an annotation on that instance, and a read of `agentinvocations/{name}`
   reads the instance with the server's account, compares the annotation with the
   caller, and returns a projection of the result (decision 12). Admission refuses the
   owner annotation from anyone but the action server's account, as it already does for
   the execution-routing annotation, so no other holder can set or change it. The label
   `kognition.dev/created-by` is set by the client and is never used for ownership.
   Group membership does not confer ownership. A holder of `kognition-run-viewer` or
   `kognition-auditor` keeps reading instances as before, which is their purpose;
   `kognition-chat` no longer holds `get` on `agentinstances` where the action API is
   enabled (OD-7f, as refined in decision 7).

   **Conversation ids are scoped to the owner (OD-7m).** The id the caller supplies never
   reaches the runtime. The server derives the effective id as a SHA-256 over a fixed
   label, the namespace, the Agent, the owner's username, the owner's UID (an empty string
   when the aggregator supplied none) and the caller's id, each encoded
   with a length prefix (the repository's `writeLengthDelimited` in
   `internal/runtimeapproval/binding.go` is the precedent). Without that framing, a
   concatenation is ambiguous: the owner `...:ab` with id `c` and the owner `...:a` with id
   `bc` would collide, and a person who can choose a username could read another owner's
   history. The caller's id is limited to `[A-Za-z0-9._-]`, at most 128 characters. The
   hash is not secret, so any account that can create an instance through the CRD path
   could set a computed digest as its `conversation_id`; the derived ids therefore carry a
   reserved prefix (`own1:`), and admission refuses a client-set `conversation_id` with
   that prefix from every account except the action server's. Two owners who send the
   same id get different conversations, and no caller can produce another owner's
   effective id. The response echoes the caller's own id. **An omitted or empty id means
    no history.** The runtime keeps no history for an empty `conversation_id`
    (`runtime/agent/main.py` returns an empty history and stores nothing), so the server
    sends an empty effective id and does not derive one: hashing an empty id would give
    every such call by the same owner on the same Agent one shared key and replay their
    earlier prompts into each new call. The UID is part of the derivation for the same
    reason ownership compares it (above): a deleted and recreated service account that
    reuses a name has a new UID and so derives a different id, and cannot recover its
    predecessor's conversation through the model. Where no UID is available the derivation
    is only as strong as ownership is, and the limit stated below applies to both. This closes gap 3 of the context for invocations
   made through the action API. It does not change what Agent memory (`MemoryClaim`)
   shares by design, and an instance created directly through the CRD path keeps the
   caller-chosen id, which is part of the visibility ADR-0031 accepted for that path.

   Because ownership is a string, the cluster's usernames must be unique across issuers
   and must not be reassigned to another person. Where the server has no UID to compare
   (the platform does not forward one, or `actionAPI.uidHeader` is not set, which is the
   default on AKS 1.35.9), a deleted and recreated service account that reuses a name also
   reads its predecessor's results until retention removes them (decision 9) and derives
   its predecessor's conversation ids while the runtime still holds them, and the
   guide says to retire a service account's name rather than reuse it. The server cannot see the
   kube-apiserver's authentication configuration and so cannot check this;
   identity-provider integration is the operator's responsibility (ADR-0031), and the
   guide states two requirements: set a username prefix, as Kubernetes' own OIDC
   configuration expects, and take the username from a claim that is not reused: `sub`,
   or `oid` on Microsoft Entra ID (whose `sub` is specific to the app registration), and
   not one a provider may reassign, such as `email`. These requirements are on the
   operator's cluster authentication configuration, which decides the username the
   kube-apiserver forwards. They do not depend on the default claim of Kognition's own
   standalone server (OD-6e in
   [ADR-0034](0034-standalone-client-identity-authorization.md)), which this ADR does not
   use: in Kubernetes mode the person's own token goes to the cluster.

5. **The server acts for the caller and never more.** It never forwards the caller's
   credential or widens what the caller may do, it holds no `impersonate`, `bind` or
   `escalate`, no access to Secrets, no ConfigMap write and no key material, and the
   chart asserts that. How it acts differs by action:

   **Invocation: the server creates the instance.** After decisions 2 and 3 passed, it
   creates the `AgentInstance` as its own service account. Admission requires `invoke` on
   the Agent for whoever creates an instance, so that account would be refused, and the
   only existing way past the check, `exemptUsernames`, skips every rule, including the
   routing-annotation rule. **The account is not added to the controller's exemption
   list.** Instead, admission gets one rule for it, which constrains the whole spec and
   not only the annotation. The server's account may create an instance only when:
   - the owner annotation is set to a non-empty username other than `system:anonymous` and
     `system:unauthenticated`;
   - `sessionContext` holds only `input` and `conversation_id`, no revision is pinned and
     the routing annotation is absent (the controller overwrites identity-related
     `sessionContext` keys only for an Agent that has an identity, so a free map would
     let a caller inject them otherwise);
   - the annotations under the protected prefix (below) are the only ones it adds.
   The rule is in `internal/admission/agentinstance_action_server.go`, and it also refuses
   an owner reference (the controller counts the instances an Agent owns as its replicas
   and drains the stale ones), any change to an instance after creation (the server
   creates and never updates), and a `conversation_id` that is not empty or in the
   derived form of decision 4. It is judged before the exemption list, so the account
   listed there by mistake would still be held to it. The account is named by the
   resource webhook's `KOGNITION_ACTION_SERVER_SERVICE_ACCOUNT` (in the control
   namespace, set by the chart); where
   it is unset, no account may set an owner.
   No other account may set or change any annotation under that prefix, which is
   `actions.kognition.dev/` (`owner`, `owner-uid`, `conversation-id` and `client-token`;
   the server may set no other), distinct from the existing `kognition.dev/owner-agent*`
   routing annotations. The same hook refuses, from every other account, a
   `conversation_id` that is new or changed and carries the reserved `own1:` prefix; an
   update that leaves it as it was is not refused. The same prefix is refused on an
   `AgentJob` from every account but the controller, because the controller copies a job's
   annotations onto the instance it creates (as an exempt account, so the instance rule
   never sees them), and the controller leaves the prefix out of that copy as well. The
   standalone API server has no action server and stamps nothing under the prefix, so it
   registers a guard (`ReservedAnnotationGuard`) that refuses it, and a derived
   conversation id, on an instance or a job from everyone. The controller keeps its existing
   exemption, which skips every rule by design. The server records
   the echoed `conversationID` and `clientToken`, and the caller's UID when the
   aggregator supplied one, under the same prefix. Ownership compares the username and,
   when a UID was recorded, the UID too, so a deleted and recreated service account that
   reuses a name does not inherit its predecessor's results. The server's own
   integrity is still the boundary, because it chooses the owner it records: an attacker
   who controls it can start any Agent in a managed namespace as any owner.

   **Approval and reconciliation: the server delegates, and holds no keys (OD-7k).**
   Recording a human decision validates the retained RuntimeApproval binding key, which
   lives in a Secret, and admission accepts human decisions from exactly one designated
   account, the resource webhook (`docs/security.md`, "RuntimeApproval Writer
   Authority"). That design was security reviewed. This ADR does not add a second key
   holder or a second writer. The action server instead calls a new internal endpoint on
   the resource webhook's server, over the webhook's existing TLS. How the two trust each
   other is part of the design, not a detail:
   - **The server gets the webhook's CA, never its key.** The webhook's certificate is a
     cert-manager self-signed leaf, and its Secret holds the private key. The chart
     publishes the CA alone, in a ConfigMap (or a CA issuer), and the server mounts only
     that. The server verifies the webhook with it and sets no `insecureSkipVerify`.
   - **The server authenticates with a projected service-account token that has its own
     audience.** The endpoint accepts a call only when `TokenReview`, asked for that
     audience, attests the action server's service account (and the pod binding the token
     carries), matched to one configured identity. A default-audience token for the same
     account, which anyone who can mint tokens in that namespace could obtain, is refused.
     The control namespace is part of the trust boundary and the guide says so, because
     the existing controller policy leaves the webhook's port open to every source and the
     token is the only gate.
   - **The call carries the attested identity** (username, UID, groups and extra) and
     the target (approval name, invocation id, decision, expected resource version). The
     webhook re-runs the `SubjectAccessReview` for that identity exactly as its existing
     endpoint does, applies the forbidden-subject list (which gains the action server's
     service account, so the server can never be the decider), the independence rule and
     the expected-version check, and writes the decision with its own authority.
   - **The issuer does not change; the channel is a separate field.** The independence
     rule compares the pair (issuer, subject) of the decider with the initiator recorded
     on the approval, and initiators are recorded with the issuer
     `kubernetes.io/tokenreview`. If this channel recorded a distinct issuer, that pair
     would never match and an initiator who holds `approve` could approve their own run
     through the action API. The decision therefore keeps `kubernetes.io/tokenreview` and
     the person's username, and a new `channel` value in the decision's evidence says how
     it arrived. A test refuses self-approval through both channels.
   Both endpoints call one decision function. The existing bearer-token endpoint is
   unchanged.

   **Implemented (T-0462 slice 6b).** `POST /runtimeapprovals/delegated/decision` and
   `POST /runtimeapprovals/delegated/reconcile` on the resource webhook
   (`internal/k8s/webhook/delegated_approval.go`). They exist only when the webhook is given
   both `KOGNITION_ACTION_SERVER_SERVICE_ACCOUNT` (in the control namespace) and
   `KOGNITION_ACTION_SERVER_TOKEN_AUDIENCE`; with either missing or malformed they are not
   registered. The body is the bearer endpoint's plus `identity` (`username`, `uid`, `groups`,
   `extra`); it is decoded strictly with a 64 KiB limit, and a `dryRun` query parameter is
   refused with `400`. The identity is bounded (at most 256 groups and 64 extra keys) and must
   be an identity that avoids the ones a compromised server would reach for first, as a limited
   mitigation and not a guarantee (the limits are below): a username that starts with `system:` (service accounts, kube components,
   the platform's own accounts), the `system:masters` and `system:unauthenticated` groups, and
   any name with a character that is not printable (control, zero-width, bidirectional
   formatting, non-ASCII spaces) or that renders as nothing (a combining grapheme joiner, a
   variation selector, a Hangul filler, the braille blank, invalid UTF-8) are refused, by one
   validator the webhook and the shared rules both use. That is a list of **invisible and
   formatting characters, not a defence against look-alikes**: a Cyrillic "а" for a Latin "a"
   cannot be detected by any such rule, and what holds against a look-alike is the exact
   comparison and the cluster's authorization of the exact name. It is also not what stops a
   compromised server from attesting an administrator: a name or a group that is not on a list
   (`kubeadm:cluster-admins`, `kubernetes-admin`, the identity provider's admin group) passes
   it. **That is the cluster-wide wildcard check (T-0462, slice 6 review fix, OD-7v):** after
   the cheaper refusals (a forbidden subject, a malformed caller), and before the real
   question, the webhook asks the cluster whether the attested person could do any verb on any
   resource in any API group with no namespace, which only a cluster-wide wildcard grant
   (`cluster-admin`, or a group an identity provider maps onto it) allows; if so the call is
   refused with `403`, for decisions and reconciliations alike. It costs one more
   `SubjectAccessReview` per relayed call, and a review that cannot be answered is `503`. A
   role that is wildcarded in only some dimensions, or scoped to a namespace or a name, does not
   match. This closes one path only, and the refusals above are limited mitigations, not a
   guarantee against every route to administrative privileges: an otherwise eligible approver who
   may `impersonate` an administrator, or `escalate` or `bind` a role, still passes, because the
   check asks for a grant on everything, not for the right to become an administrator (OD-7v).
   A cluster-admin, or anyone the cluster would let do anything, decides through the
   bearer-token endpoint, where the API server authenticated them, and so does a service
   account. The audience is kept apart from the API server's by asking, not by
   naming: after the audience-specific `TokenReview` passes, the webhook reviews the same token
   again with no audience, which the API server judges against its own configured audiences,
   and refuses the token if it authenticates there too, because it would then be the account's
   ordinary API credential. A name check cannot do this, since the API audiences are whatever
   the cluster configured and can be an ordinary name (the repository's envtest uses
   `kognition.dev/envtest-api`); a cluster whose API audiences include the server's refuses every
   call, visibly. A URL-shaped audience is also refused at configuration. A query string that
   does not parse is refused, so a malformed `dryRun` cannot slip past the dry-run refusal. A
   malformed request
   is refused before the credential is looked at. The
   caller is authenticated by `TokenReview` asked for the configured audience, and accepted
   only if the audience is reported back, the username is exactly the configured account, and
   the token is bound to a pod (`authentication.kubernetes.io/pod-name` and `pod-uid`), which a
   token minted without a bound object, or bound to a Secret, is not. All of that is shown
   against a real kube-apiserver in an envtest test. The decision and the reconciliation then
   run through `actionrules.ApprovalDecider` and the new `actionrules.ApprovalReconciler`, with
   the attested person as the caller and the action server's account added to the forbidden
   subjects of all four endpoints (as soon as the account is named, even if the delegated
   endpoints cannot be enabled), so the server's own token cannot decide through the
   bearer-token path either. The reconciliation handler of the bearer-token endpoint moved onto
   the same function, with unchanged messages. A test runs the independence rule through both
   channels. **The audit work (decision 8) is slice 6c-3 and is delivered** (below). The
   endpoints are enabled on a real deployment only by the chart, and only with
   `actionAPI.enabled` (decision 13, delivered in slice 9); the findings of the security review of
   slice 6 as a whole were fixed in #119, #120 and #121. They are not even
   registered without an audit log, so a deployment cannot relay a decision the platform could
   not record.

   **Implemented (T-0462 slice 6c-1): decision evidence.** The decision's evidence
   (`Status.DecisionAudit.Payload`, written atomically with the decision and frozen by the
   admission validator and a CRD rule) gains two fields. `channel` is `bearer-token`,
   `action-api` or `standalone-api`, set by the endpoint that took the request, never by the
   caller; a value outside that set is refused by the store and by the CRD schema. `selfApproved`
   is true when the decider is the owner the action API recorded on the exact `AgentInstance`
   the approval references: the username must be identical and, when a UID was recorded, the UID
   too (the rule for reading a result, decision 4), and an instance that is gone, recreated
   under the same name (UID differs) or has no owner annotation has no owner. An absent
   `selfApproved` means false, so evidence written before this change reads as "not the owner".
   The lookup runs only after the caller has been authorized, so an unauthorized caller learns
   nothing from it; a lookup that cannot be answered refuses the decision with `503` and writes
   nothing, because the answer is evidence; an approval that does not exist has no owner here and
   the decision itself answers for it. The lookup reads the `RuntimeApproval` and the
   `AgentInstance` directly and never through the store's lookup, which can write (it recovers
   the initial status of an approval that has none) and would change the version the caller is
   about to decide against. It needs `get` on `runtimeapprovals` and `agentinstances` (and, from
   6c-2, `autonomyclasses`), which the webhook's Role and ClusterRole already hold, so the chart
   does not change. A webhook built without a reader records `selfApproved` as false. This is
   distinct from the workflow-executor initiator rule (`IsSelfDecision`), which still refuses
   unconditionally.

   **An approval raised by an agent has no initiator to compare with** (`IsSelfDecision`
   records none for approvals raised by an agent runtime), so a person who holds both
   `kognition-chat` and `kognition-approver` can invoke an Agent and approve the action it
   raises. The headline flow of this ADR makes that reachable, and it is the
   human-in-the-loop case that agent frameworks (LangGraph, the OpenAI Agents SDK, Claude
   Code) treat as normal: the person who runs the agent is the one who approves its
   actions. So the default is to allow it (OD-7o). Four-eyes control is an opt-in
   per policy, as in GitHub's "Prevent self-review" and Azure Pipelines' setting for
   approvers approving their own runs:
   - **Implemented (T-0462 slice 6c-2).** The policy's home is the approval's `AutonomyClass`:
     `spec.approvalPolicy.requireIndependentApprover` (default false, an optional boolean next
     to the per-action policies). The approval already pins that class by name and UID, the
     class is what decides whether an approval is raised at all, and it is cluster-scoped, so
     only a cluster administrator can set or clear the flag on it, or edit the class. Which class
     an Agent's approvals are raised under is the `TrustProfile`'s to say (`spec.initialClass`, then
     the controller's `status.currentClass` once it promotes or demotes), and writing a
     `TrustProfile` is the `kognition-policy-admin` role's remit:
     a namespace administrator with that role chooses among the classes the cluster
     administrator installed, and can therefore pick one that does not set the flag. For a rule
     that no namespace can opt out of, use a `CognitiveAdmissionPolicy`. The webhook reads the
     class when the decision is made. For every
     approval that can still run that is the policy it was raised under: the class's
     `resourceVersion` is part of the signed action binding (an instance's version is tolerated,
     a class's is not), so **any edit of the class, this flag included, stops an action pending
     under the old version from resuming**; the call is re-issued and bound to the new version
     (the existing ADR-0014 behaviour, now pinned by a test). A decision on such a stranded
     approval is moot, so judging it by the live flag changes nothing that could run. When the
     flag is set
     and the decider is the owner of the invocation (the same match as for `selfApproved`: the
     username alone, so a UID that differs or is missing never makes the owner someone else; the
     owner is the person the action API recorded, or else the person who created the instance
     directly, which admission records in `kognition.dev/created-by`, OD-7u), an
     **approval** is refused with `403` and the reason, and nothing is written; **rejecting is
     still allowed**, because it is the safe direction and the owner may want to cancel their
     own request. A person repeating a decision the approval already holds for them (a lost
     response) is answered from the record, and the policy is not applied to it, so turning the
     flag on, or deleting the class, afterwards cannot turn a recorded success into a `403` or a
     `503`; a decision that would be new is judged. The decision is the same function for the
     bearer-token and the delegated
     endpoints. The class is read only when it can matter, that is when the owner is the one
     approving, and only from the incarnation the approval pinned: a class that is gone, or has
     been replaced by another incarnation, refuses that approval with `503` instead of the rule
     silently falling away (the approval is bound to that class and could not run under the
     replacement anyway). A rejection, and an approval by anyone else, never depend on the class,
     so a missing class cannot stop a pending approval from being cancelled. The synthetic `supervised` class the resolver falls back to when none
     is installed is not an object and sets no policy, so a cluster that wants the rule installs
     a real class. The standalone API server has no owner concept and no action server, so the
     rule does not apply to it. Workflow-executor approvals keep their unconditional initiator
     check. A refused attempt by an authorized person is recorded in the audit log (6c-3b).
   - **Where nobody can be named as the owner, the approval is refused (OD-7u).** An instance
     created before the creator was recorded, one that is gone, one that is another incarnation
     than the approval pinned, and one the action server created without naming an owner have no
     owner the platform can name, and a rule that treated that as "independent" would let a
     person create an instance directly (or delete and recreate it) and approve their own
     action. So an approval whose class sets the flag is refused with `403` and the reason, the
     refusal is recorded with `ownerUnknown`, and rejecting stays allowed. An instance the
     controller started for an `AgentJob` carries the person who created the job (admission
     records that on the job, and the controller copies it onto the instance), so the rule holds
     for it too. An instance the controller started for anything else has no person to separate
     from the approver (an Agent's replicas, a job created before the creator was recorded, a job
     the controller itself created for a Solution or a Workflow), so it is not "unknown" and the
     rule does not apply to it; that is a stated limit, not a guarantee.
   - Every decision records whether the decider was the instance's owner (`selfApproved`)
     in its evidence, so an auditor can find them whatever the policy said.
   - The guide says plainly that the flag is not separation of duties by itself: the
     owner can ask a colleague, and real four-eyes also needs the two roles not to be bound
     to the same person.

   The residual is stated in the threat model: whoever controls the action server can
   present any identity to the webhook, and so can decide an approval as any person who
   holds the `approve` right for that approval and is not its submitter. The webhook's
   own `SubjectAccessReview` bounds that to people who could already decide it.

6. **Failure is closed and visible.** If the server is down, an action fails with the
   aggregator's `503`; there is no fallback to the unscoped CRD path. The CRD path
   keeps working for people who hold its roles. The server runs with at least two
   replicas, a disruption budget, readiness tied to its ability to reach the
   kube-apiserver and the ConfigMap, and the chart reports the `APIService`
   `Available` condition. `insecureSkipTLSVerify` is not used; the chart sets the
   `caBundle` (decision 13).

7. **Roles and rollout.** Where the action API is enabled, `kognition-chat` is rebuilt to hold
   `create` on `agentinvocations` and `get` on its own results, `invoke` on Agents, and nothing
   on `agentinstances`; where it is not, chat keeps its direct instance rights (the refinement
   of OD-7f below).
   `kognition-approver` gains `create` on `runtimeapprovaldecisions` beside its existing
   `approve` and `reject` verbs, and `kognition-operator` gains `create` on
   `runtimeapprovalreconciliations` beside `reconcile`. The existing endpoints stay, so
   approvals that work today keep working. Chat does change: today the CLI and Studio
   chat create an `AgentInstance` and poll it with `get agentinstances`, which
   `kognition-chat` is about to lose. So:
   - The CLI and Studio move to the action API in the same change that removes the rights.
     A client chooses its path from root discovery, `GET /apis`, which every authenticated
     user may call, so the client needs no right on `apiservices` (which the namespaced chat
     permission does not include): when the group is not listed it uses the CRD path, with
     the namespace-wide visibility ADR-0031 accepted; when the group is listed but a request
     to its version returns `503` it fails, and never falls back (decision 6). The two cases
     are told apart by the group's presence in discovery, not by whether a call succeeded.
     **Verified on AKS 1.35.9 (2026-12-05)** with a throwaway `APIService` whose Service did
     not exist, called as a service account with no rights: `get apiservice` was `403`, but
     `/apis` still listed the group, `/apis/{group}` returned it, `/apis/{group}/v1alpha1`
     returned `503`, and a group that was never registered returned `404`. They always send
     a `clientToken` (decision 12).
   - **Automation.** Before this ADR, `kognition-chat` was the only shipped role that could
     create an instance, and the ADR said the CRD path stayed the route for automation.
     Both cannot hold once chat loses `create`. The chart therefore ships an opt-in role
     for automation (`kognition-invoker`) that holds `create` on `agentinstances` and
     `get` on `agentinstances` in the namespaces it is bound in, with admission still
     requiring `invoke` on the Agent. It is a distinct role so that granting a person chat
     never grants them read of everyone's results; it reads everyone's results in its
     namespace, as `kognition-run-viewer` does, and is for trusted automation. Its name
     and scope go through the catalog like any other role.
   - The release notes say that `kognition-chat` holders lose direct read and creation of
     instances and gain the action resources.
   Retiring the `TokenReview` endpoints is OD-7g. The usage counter that criterion needs exists
   (`kognition_runtime_approval_requests_total`, slice 11); the endpoints themselves are not retired.

   **Implemented (T-0462 slice 10).** The CLI and Studio choose from `GET /apis`, as above. When
   the group is listed, chat creates an `AgentInvocation` and polls it by the name the server
   returns. It sends a fresh `clientToken` with every turn, a conversation id only when the
   caller gave one, and reads nothing else, so a person needs neither `get agents` nor any right
   on instances. A `503` on the create is an error that says the action API is what did not
   answer, and nothing falls back. A discovery that fails is an error and never reads as an
   absent group. A failed turn is reported by its condition reason, because the action API
   leaves messages out. When the group is not listed the direct path is unchanged.

   **`kognition-chat` is conditional (OD-7f, refined 2026-12-13).** The action API ships off by
   default (slice 9), so removing `agentinstances` from chat unconditionally would leave chat
   with no way to chat on a default install. The owners chose: the chat role holds
   `agentinstances` `create` and `get` only while `actionAPI.enabled` is false, and holds only
   `agentinvocations` once it is true. In the catalog that is a grant marked
   `OnlyWithoutActionAPI`: the catalog's own view of a role is the one the action API runs
   against and leaves it out, and the chart renders it behind `actionAPI.enabled=false`.
   `kognition-invoker` is unchanged. Two consequences are documented in the operations guide:
   enabling the action API removes chat's direct rights at the same `helm upgrade`, so the CLI and
   Studio must be upgraded first; and deleting only the `APIService` sends clients back to the
   direct path, which chat no longer holds, so the way back is `actionAPI.enabled=false`.

8. **Every action is audited twice, by the platform and by the cluster (OD-7l).** The
   kube-apiserver records the request as received in its own audit log where one exists.
   The platform's entry is written by the resource webhook, which already creates the audit
   batches under the native state policy (`docs/security.md`, "Resource Webhook Audit
   Creation"), so the action server needs no write on audit ConfigMaps and the policy
   that admits audit batches only from the webhook's account does not change. **What the
   webhook records today is not enough, and closing that is new work in T-0462, not a
   property to assume.** The webhook's audit path (`recordResourceAudit`) records the
   authenticated requester as the actor and never reads the owner annotation, so for an
   instance the action server created it would name the server's service account, with
   only an `attempt` outcome. And the decision and reconciliation handlers write no audit
   entry of their own: a decision's evidence comes from the status outbox
   (`DecisionAudit`), and reconciliation records only who reconciled it in status, with no
   outbox. T-0462 therefore:
   - extends the webhook's audit path so that an instance created by the action server
     records the owner from the annotation as the person, with the creating account as
     the actor. **Implemented (T-0462 slice 6c-3a).** When the webhook is given the
     server's account (`KOGNITION_ACTION_SERVER_SERVICE_ACCOUNT`, the variable that already
     names it as a forbidden decider), an `admission_attempt` entry for an `AgentInstance`
     that account creates has the owner as its identity, and its details carry `actor` (the
     account), `channel` (`action-api`) and `ownerUID` when one was recorded. Only that kind
     and operation are attributed, because the server only creates instances and only the
     instance rules guard the annotation from every other account: on any other kind, or for
     an update or delete, the entry names the account. The
     annotation is believed only from that exact account, because the audit webhook runs
     beside the admission chain and not after it: a request with the annotation from anyone
     else is recorded as theirs, with no attribution, and an owner that is not a clean
     person's name (a trailing space, a non-printable character or one that renders as nothing, a `system:`
     name, an over-long value) is not used, the request being audited under the account
     instead. It is attempt evidence like every entry of this path (written before the
     change persists, whatever another webhook decides). The real-cluster check, with a real
     server creating an instance, is slice 12;
   - gives a delegated decision the same outbox evidence as the existing endpoint, naming
     the attested person and the channel. **Implemented (6c-1)**, see decision 5;
   - gives reconciliation an equivalent record, because it has none today. **Implemented
     (T-0462 slice 6c-3b), for decisions as well as reconciliations.** Each authorized
     decision, each reconciliation, and each refusal of an owner's approval under
     `requireIndependentApprover` writes one entry to the platform's audit log **before** the
     change, through the same write-ahead log as the admission audit, on every endpoint
     (event types `approval_decision` and `approval_reconciliation`; verbs `attempt_approve`,
     `attempt_reject`, `attempt_reconcile` and `refuse_approve`). The entry's identity is the
     person; its details are identifiers and references only (the channel, the issuer, the
     invocation, the version the person saw, `selfApproved`, and for a reconciliation the
     disposition and the evidence reference) and, when the action server relayed the request,
     `actor` is the server's account. If the entry cannot be written the request answers `503`
     and nothing changes, the refusal of an owner's approval included. Nothing is recorded for a
     person who is not authorized: these endpoints are not API-server requests, so a stream of
     refused calls would otherwise fill the log, and an unauthorized caller has done nothing the
     evidence needs (the webhook's own log has one line for every call instead, whoever made it,
     without the person: see below). **Only a call that can still change the
     approval is recorded**, for the same reason: an approval that does not exist is a `404`; an
     approval that is already decided is answered from its record (a terminal state never
     reverts, so the read cannot go stale); and a reconciliation of an execution that is not
     `Uncertain` is a conflict answered before the store, so a state that changes between the
     read and the write cannot land a reconciliation with no record. A call that names a version
     other than the approval's current one is a conflict answered the same way (the store still
     enforces the version), so repeating it with a stale number makes no entries; it applies to an
     approval that is pending or still waiting for its initial status (the store compares the
     version before it recovers that status) and to an uncertain execution, and not to a decided
     one, because the retry of a decided approval legitimately carries the version from before
     the decision. The initiator of a workflow run,
     whom the store refuses, is refused before the call is recorded as an attempt. What can still be
     repeated at the current version and changes nothing, the refusal of an owner under the policy
     and of that initiator, is recorded **once per approval, version, person, channel and reason
     per ten minutes**, however often it is repeated: a rate limit in the webhook's memory, bounded
     in size, so it is per replica and not durable (a restart or another replica records it once
     more). That bounds the log by approvals, people and time instead of by calls, and a durable
     record would mean searching the ledger on every refused call. Only refusals are deduplicated: an
     attempt is recorded before it is known whether it changes anything, so that limiter never
     skips it. The refusal key names the person by username and never by UID, which the server
     forwards and a compromised one could vary to make every refusal look new.
     **What a person may have recorded is bounded too (OD-7w).** A fault inside the store (its clock
     not ready, a retired binding key, a cache that lags) that an authorized person could repeat for
     as long as it lasts would otherwise add one record per retry. A call is therefore counted just
     before it would be recorded, against two budgets: the person's on that approval, per kind of
     call (5 per ten minutes), and the approval's own across everyone (30 per ten minutes). Over
     either the answer is `429` with `Retry-After` (what is left of the window that blocked the
     call), nothing is recorded or written, and it fails closed without tracking whether the
     earlier calls succeeded. What is bounded is what is recorded, so a call that was counted but
     then certainly wrote nothing gives its place back: a refusal the sink deduplicates is not a
     record (the sink reports it as skipped), an entry refused before any write is attempted
     wrote nothing, and a store that answers outright that it did not take the request
     (unauthorized, forbidden, malformed, invalid, too large, `429`, `503`, or a refused
     connection) wrote nothing, so a store that is plainly down does not lock approvers out for
     the window once it recovers. A write that failed any other way (a cancelled context, a
     timeout, a reset connection, a `500`) may have been committed all the same, an immutable
     ConfigMap that exists being a record that exists, so it keeps its place: refunding it would
     let a caller whose writes succeed but are cut off repeat them without bound. A refund belongs
     to the place it gives back: a call admitted just before its window ends can finish after the
     counters were started again (or evicted and started again), and it must not take a place from
     that count, so the limiter hands each allowed call a refund bound to the counters it counted
     against, usable once. The keys are the platform's names
     (the approval, the username) and never the UID, the version or the channel, which the caller
     picks, and the bound is shared by the bearer-token and the delegated endpoints. The approval's
     budget is what bounds a server that can name any person: without it each invented name would
     be a new person budget. A call that is not recorded (a conflict, a decided approval, a refusal
     before authorization) spends none, so a stale client is not locked out. Like the refusal
     limiter it is per replica and in memory, so a restart or another replica starts the count
     again. Its own memory is bounded, dropping what has expired and then the oldest, with the
     counters for people and for approvals kept apart: a flood of people can evict other people's
     counters, which only gives them attempts the approval's budget still limits, and never an
     approval's, which resetting takes more distinct approvals than its capacity (4096), each of
     which has to exist. What an entry holds is
     bounded before it is recorded: an invocation id or a namespace the platform could not have
     issued (over 128 or 253 bytes, or not printable) is an invalid target, a caller whose name
     or UID could not have been recorded (over 512 or 256 bytes, or not printable) is
     unauthenticated, and the sink refuses to append an entry the evidence class would refuse,
     which the projector would otherwise leave in the ledger unseen by auditors. The entry is
     attempt evidence, as for the admission audit: the approval holds what landed, and its
     decision evidence is frozen. The entry outlives the approval, which is compacted after its
     retention. These are the **webhook's** endpoints (the bearer-token and the delegated ones);
     the standalone API server has no platform audit entry of this kind, and its decisions are
     in the approval's frozen evidence. **The webhook's own log (OD-7w)** has one line for every
     call to these four endpoints, whoever made it and however it ended (a `401` or a `403` included,
     which the audit entry deliberately does not record): the endpoint, the channel, the status, the
     kind of refusal and, for one made before the shared rules ran, why; the approval's namespace
     and name, only once the shared rules have accepted them, so a malformed request cannot put its
     text in the log; the caller's address; a request id; and for a failure its cause, which the
     response never carries (the shared rules keep it on the refusal for that). A `401`, `403` or
     `429` is a warning and a `5xx` an error. It never carries the person, the token, the groups
     or anything the request body said (decision 14), and a test asserts that for every endpoint.
     The delegated endpoints are registered only when the
     webhook has an audit log and can read the cluster (the facts reader);
   - checks that the audit webhook's `resources: ["*"]` rule, which does not match
     subresources such as `runtimeapprovals/status`, does not leave a path unaudited.
     **Verified (6c-3b)** with the API server's own rule matcher against the rendered chart: a
     create, update or delete of a resource is audited and of its `status` is not. That is the
     design: a person's decision and reconciliation are status writes the webhook makes itself,
     audited where the person is known (previous bullet), while widening the rule to
     subresources would audit every status write the controllers and gateways make. The test
     fails if the rule ever starts matching them, so that is decided on purpose.
   OD-7l holds only with these changes. If any of them proves impossible within the
   webhook's scope, the fallback is to widen the webhook's scope, never the server's
   permissions. T-0462 also confirms on a real cluster that the kube-apiserver's record
   names the caller.

9. **Limits and retention.** The server enforces a request size, a per-caller rate, a
   per-caller limit on invocations in flight (each one runs a model and costs money), and
   a timeout, and v1 is request and response with polling: no streaming. The in-flight
   limit needs a count the server does not hold, since it has `create` and `get` only
   and runs more than one replica. It is enforced from the cluster: the server labels
   each instance it creates with a hash of the owner (a username is not a valid label
   value), counts a caller's non-terminal instances with `list` on `agentinstances` selected by
   that label (an instance whose phase is unset or `Pending` counts, because it is queued
   and waiting for its identity or model access, and `Running` counts; only `Ready` and
   `Failed` do not, so sequential creates cannot exceed the limit before earlier ones start),
   and admits a create only below the limit. That adds `list`, and nothing
   else, to its namespaced Role (decision 13). The check races between replicas by a
   small margin, so the limit is a cost bound and not an exact quota; the namespace
   quota is the hard cap. A result is
   retained for a window the chart configures and deleted after it. `AgentInstance`
   has no retention today (completed instances are never removed), so this is new work
   in T-0462: the controller deletes a completed instance that carries the owner
   annotation once the window has passed. Instances created through the CRD path are
   not affected.

   **Implemented (T-0462, retention).** `AgentInstanceRetentionReconciler`
   (`internal/k8s/controller/agent_instance_retention_reconciler.go`) deletes an instance that carries
   the owner annotation and is `Ready` or `Failed` once `agentInvocationRetention` has passed (chart
   value, `KOGNITION_AGENT_INVOCATION_RETENTION`; default `24h`, at least `5m`, and a value that would
   switch retention off is refused). Only the owner annotation selects, and admission lets nobody but
   the action server set it, so a replica, an AgentJob's instance and one created directly through the
   CRD path are never removed. An instance has no completion time, so the window starts when the
   controller first sees it finished and records that in `actions.kognition.dev/completed-at`. That
   annotation is under the reserved prefix: admission refuses it from every account but the
   controller's, so nobody can move or clear the window, and a value in the future or one that does
   not parse is replaced by the current time. The stamp survives a controller restart. The write is
   optimistic and the delete carries the instance's UID, so a stale decision cannot remove an
   instance that was replaced under the same name. Deleting a finished instance finishes its terminal
   accounting first (quota settlement and the trust outcome, which the lifecycle reconciler records
   after it persists the phase and may still be retrying when retention expires): the finalizer waits
   for it, for up to ten minutes after the deletion began, and is then released with a warning so a
   ledger that is gone cannot hold a namespace's removal. This covers a person's delete as well. A client that reads after the window gets the `404`
   of a name that does not exist. The `RuntimeApproval` an invocation raised outlives the instance; its
   owner can then no longer be named, which only matters to the independence rule for a decision that
   would still be new (OD-7u), and a decided or expired approval needs no owner.

10. **Shares nothing it does not need.** The server may later host ADR-0033's evidence
    API as a second group in the same binary if that fallback is ever taken; this ADR
    does not require it and adds no code for it.

11. **An unavailable `APIService` affects the whole cluster, so availability is a
    requirement and not an optimization.** The namespace controller lists every
    namespaced API before it finishes deleting a namespace. **Measured on AKS 1.35.9**
    with the prototype stopped: a namespace being deleted stayed `Terminating` with
    `NamespaceDeletionDiscoveryFailure=True (DiscoveryFailed)` for as long as the server
    was down, although its content was already gone, and finished 35 seconds after the
    server returned. The group stayed listed in `/apis` while a direct request to it
    returned `503`, so clients that read per-group discovery see an error; but
    `kubectl api-resources` (kubectl 1.35.0, which uses aggregated discovery) printed no
    error and listing namespaces and pods was unaffected. So the effect is narrower than
    "every user sees errors": it is namespace deletion cluster-wide plus any client that
    needs that group's discovery. The
    mitigations are these.
    - The group exposes `create` and `get` only (decision 1), and it stores nothing
      (decision 4), so the server never has content to remove. This does not avoid the
      discovery failure while the server is down; it keeps the server out of every
      delete.
    - At least two replicas spread across nodes or zones, a disruption budget, a
      priority class, and a rollout strategy that never drops below one ready replica.
    - Readiness fails on loss of the kube-apiserver or the ConfigMap, so the aggregator
      stops routing to a replica that cannot answer, and a rolling update never leaves
      the group without one.
    - A serving certificate that expires, or a `caBundle` that no longer matches it, makes
      the `APIService` unavailable with the same cluster-wide effect, so certificate
      renewal and CA injection are automated (decision 13), not manual.
    - `helm uninstall` removes the `APIService` with the server, and the install guide
      says to remove the `APIService` first if the server is being retired separately.
    - The operations guide carries the symptom, the one-line diagnosis
      (`kubectl get apiservice` and the namespace conditions) and the recovery.
    - A test stops the server on a real cluster and records what discovery and a
      namespace deletion do, so the consequence is measured and documented, not assumed.

    **Platform gate: a support matrix, a preflight and a real-cluster test.** Whether a
    platform works is not one question to answer once; each item below has a defined
    outcome in this design (works, works with a stated setting, or refuses), so the gate
    records evidence per platform with its Kubernetes version and date, and the product
    checks it on every install.
    - *Evidence so far.* Two runs on AKS 1.35.9 (Free tier, Azure CNI with Cilium),
      2026-12-04, with cluster-admin credentials. The first was read-only, using
      server-side dry-run; the second deployed a throwaway prototype (not part of the
      repository, since removed) built on `k8s.io/apiserver` v0.36.0 with request-header
      authentication only, and everything it created was deleted afterwards:

      | Item | AKS 1.35.9 |
      | --- | --- |
      | Customer `APIService` | **Works.** The prototype's `APIService` reached `Available` (`Passed`); `metrics-server` is also an `APIService` there |
      | Proxy certificate common name | **`kube-aggregator`** (observed by the prototype) |
      | `requestheader-allowed-names` | Empty (`[]`): any name signed by the request-header CA is accepted |
      | Request-header CA vs client CA | Different certificates |
      | `extension-apiserver-authentication-reader` and `system:auth-delegator` | `metrics-server` holds both; the prototype ran with both bindings created, and dry-runs of the `kube-system` RoleBinding and the ClusterRoleBinding were admitted |
      | UID | **Forwarded in `X-Remote-Uid`** (a service account's real UID, and an impersonated one) **but `requestheader-uid-headers` is not published**, so the library ignores it |
      | Identity forwarding | Username, groups and extra (including `authentication.kubernetes.io/credential-id`) arrived; the kube-apiserver also applied RBAC to the aggregated resource first |
      | Forged headers | A client-supplied `X-Remote-Uid` or `X-Remote-Extra-*` never reached the server; a forged `X-Remote-Group` was refused with `401` at the kube-apiserver |
      | Direct access to the server | `401` for: no certificate with forged `X-Remote-User`/`X-Remote-Group`; the pod's own service-account bearer token; a client certificate from another CA with forged headers |
      | Start-up refusal and opt-out | Refused with an empty published list; started with `acceptAnyAggregatorName`; pinning `kube-aggregator` worked; pinning a wrong name made the `APIService` `False/FailedDiscoveryCheck` (`401`) and requests `503` |
      | Fail closed on ConfigMap loss | Revoking read access: not-ready, `503` and `MissingEndpoints` within seconds, recovered in about five seconds |
      | Outage | Namespace deletion stalled (decision 11 above); other calls unaffected |
      | AKS Deployment Safeguards (warn mode on this cluster) | Warned about missing resource limits, an image outside `*.azurecr.io`, and a `ServiceAccount` in the `default` namespace; the chart sets limits and its own namespace |
      | Not verified | AKS Automatic; enforce-mode policy; an installer limited by ordinary RBAC; the server on a node pool other than the one used; two replicas |

      EKS and GKE are **unverified**: no probe has been run on either, and neither platform
      documents the values. `metrics-server` is served as an `APIService` on all three, and
      KEDA and KubeVirt install the same bindings on managed clusters, which makes support
      likely but is not evidence. They are listed as "expected to work, unverified" until
      someone with an account runs the preflight and the test below and the output is added
      with its version and date.
    - *Blocks acceptance.* A viability spike on a platform with the `--requestheader-*`
      flags, to show that the library design works before anything is built. **It is done
      on AKS 1.35.9 (the evidence above), so nothing in this part still blocks
      acceptance.** The earlier wording required "the end-to-end test of the server", which
      could not exist before acceptance, because the server is T-0462. It does not wait for
      EKS or GKE, because the design refuses rather than runs unsafe where a platform
      differs (decision 2), and the support matrix says which platforms are verified.
    - *A preflight, read-only.* A command in `kognitionctl`, or a chart pre-install check
      (T-0462 chooses), reports the ConfigMap and request-header CA presence, the allowed
      names, whether the request-header CA equals the client CA (by comparing the
      certificates), whether a UID header is published, and the installer's ability to
      create the three cluster objects by server-side dry-run. It changes nothing, and its
      output is what goes in the matrix. **Delivered 2026-12-07** as
      `go run ./tools/check-aggregation` over the `internal/aggregation` library, so a
      chart pre-install check can reuse the same code. It treats any certificate present
      in both bundles as a shared CA, and offers the accept-any-name setting only when the
      CAs are proven separate. Its AKS 1.35.9 result matches the evidence above and is the
      first row of the [support matrix](../operations/aggregation-platform-check.md).
    - *Blocks T-0462 done, per platform.* The end-to-end test on each platform the guide
      lists as verified, including whether the platform's own audit log records requests
      proxied to an extension server; what the platform needs so that its control plane
      can reach the server's port (security-group, firewall or routing rules; for example,
      EKS lists aggregated API server requests among the control-plane traffic that leaves
      through the cluster's network interfaces and is subject to its security groups);
      and whether the cert-manager CA injector is available and supports `APIService`
      objects. A private GKE cluster's firewall and the managed-platform modes with extra
      policy (AKS Automatic, GKE Autopilot) are part of that evidence, not assumed.

12. **The API contract.** The group is `actions.kognition.dev`, version `v1alpha1`, with
    kinds `AgentInvocation`, `RuntimeApprovalDecision` and
    `RuntimeApprovalReconciliation`. The version is alpha: it may change incompatibly
    while the server and the chart ship together, and the server reports not-ready when
    a CRD version it needs is missing.
    - **Strict requests.** A body is decoded strictly: an unknown field, a duplicate key
      or a body over the size limit is refused with `400`, as the existing decision
      endpoint does. The client never chooses an object name: `metadata.name` and
      `generateName` must be empty.
    - **`AgentInvocation`.** `spec.agentRef.name`, `spec.message` (size-limited), an
      optional `spec.conversationID` (at most 128 characters) and an optional
      `spec.clientToken` (at most 64 characters from `[A-Za-z0-9._-]`).
    - **Names are unguessable and idempotency is owner-scoped (OD-7n).** Without a
      `clientToken`, the server names the invocation with 128 random bits. With one, the
      name is derived from the owner and the token, so the same owner repeating a create
      after a timeout gets the existing invocation back, a repeat whose spec differs is
      refused with `409 Conflict`, and two owners using the same token never collide or
      learn of each other. This is the purpose of the IETF Idempotency-Key header
      ([draft][idem]); a body field is used because the Kubernetes API does not pass
      arbitrary headers through to the object. Without it a retry would start a second
      invocation and pay for a second model run, so the CLI and Studio always send one.
    - **A non-owner's read looks like a missing object (OD-7n).** A caller who is
      allowed to `get` invocations but did not create the named one receives the same
      `404 Not Found` as for a name that does not exist, so a name does not reveal that
      someone else's invocation exists. A caller who lacks the `get` right receives
      `403`, as RBAC says. An idempotent repeat create (same owner and token) first checks
      that the existing object carries the same owner annotation and an equal spec; an
      object that exists under the derived name for any other reason, such as one a
      CRD-path creator pre-created, is `409` and is never returned as the caller's own.
    - **`dryRun` is rejected.** A request with `dryRun` set is refused with `400` on all
      three kinds. A handler that ignored it would make `kubectl create --dry-run=server`
      commit a decision or a reconciliation.
    - **A projection, not the object.** A read returns an allow-list of fields: phase,
      conditions (the `type`, `status` and `reason` only, never the free-text `message`,
      which controllers fill with internal names and endpoints), output, token usage,
      tool-call counts and detail, and the caller's own
      `conversationID` and `clientToken`. It never returns annotations, routing or
      capability values, the derived conversation id, or any field the allow-list does
      not name, so a field added to `AgentInstance` later is not exposed by default.
    - **Decisions and reconciliations** carry what the existing endpoint requires: the
      approval's canonical name and invocation id, the decision (`approve` or `reject`)
      for a decision, and a required, positive `expectedResourceVersion`, so a person
      decides the exact version they reviewed. A stale version is `409`. So is an approval
      that is **already decided**, unless the repeat is the same person's retry. The store
      returns a non-pending approval without an error and before it checks
      `expectedResourceVersion`, so today a second person is told, with `200`, that their
      decision succeeded, and a stale version is not refused once the approval is decided.
      A handler cannot repair that by comparing the result with the request afterwards: it
      cannot tell a stale repeat from the original decider's from a new decision, and a
      check outside the write is not atomic. The shared decision function therefore
      enforces the preconditions itself, in the one write: it requires the approval to be
      pending and the version to match, and it returns whether this call applied the
      decision. Applied is `200`. Not applied is `200` only when the recorded decider and
      outcome equal the request's (an idempotent retry of a lost response); every other
      case is `409` with a neutral body. The webhook's existing decision endpoint uses the
      same function, so both channels give the same answer (T-0462 changes the store's
      signature and its tests). This part is implemented: `DecideRuntimeApproval` returns
      whether it applied the decision, the answer is `actionrules.DecisionOutcome`, and the
      webhook's endpoint and the standalone server's use it.
    - **Errors.** `400` invalid, `403` the review denied it, `404` absent or not yours,
      `409` conflict (stale version, replay with a different spec, already decided), `429`
      with `Retry-After` over a limit, `503` a dependency is unavailable. Authentication
      failures never reach a handler: a request without the aggregator's certificate is
      refused at the connection (decision 2).
    - **Discovery and OpenAPI.** The server serves discovery and OpenAPI v3 for the group,
      so `kubectl` can find, validate and explain the resources. T-0462 tests
      `kubectl create -f` of an invocation. **Implemented (slice 13):** the server publishes one
      OpenAPI v3 document through the library's OpenAPI service (`k8s.io/kube-openapi` `handler3`), so
      the root, the hash and its redirect, the cache headers and the protobuf form are the ones every
      API server has. The aggregator fetches `GET /openapi/v3` from an APIService as
      `system:aggregator` and, when that is a `404`, falls back to the lossy v2 route, so the root
      must exist. Only `/openapi/v3` and `/openapi/v3/apis/actions.kognition.dev/v1alpha1` are
      served, behind the same authentication and the same `SubjectAccessReview` as discovery (a
      non-resource `get`, which the platform's `system:discovery` role allows every authenticated
      person); any other path under `/openapi` is a `404` that does not ask the cluster, because the
      library answers an unknown document with an empty `200` and keeps every distinct review. The
      document is a pure function of the catalog and constants, so every replica publishes the same
      hash. Its schemas are written by hand and checked against the Go types the handlers decode and
      answer with (properties, required fields) and against the validators (enums, lengths,
      patterns, minimums); an action the catalog gains without a schema stops the server at start.
      One schema serves for a request and for the answer, as in the platform's own APIs, so what only
      the answer has (`status`, `creationTimestamp`) is `readOnly`, and the prompt, which is never
      answered back, is not marked required: the document has no way to say "required in a request
      only" (OpenAPI 3.0's `writeOnly` is not in the library's schema type), so its description says
      it is required on a create. A review found both gaps; the tests now check the schema against
      the request types, against the answer the real projection produces, and against the status
      codes the rules' error kinds map to (every create documents 404, which an invocation returns
      for a namespace that does not exist).
      `kubectl explain` reads the kind from an operation as one object and finds the schema whose
      list holds it, so the two `x-kubernetes-group-version-kind` extensions differ in shape; a
      first version that emitted a list on both passed every unit test and failed `kubectl explain`
      on kind, which is why the suite runs the real client.

    **Implemented (T-0462 slices 7 and 8): the three actions** (`internal/actionapi`,
    wired in `cmd/kognition-action-server`). They run after the request has been authenticated
    and the caller's right to `create` or `get` the resource has been confirmed by the
    delegated authorizer, and they never reach for the caller's credential.
    - **`agentinvocations` create.** The body is `{apiVersion, kind, spec: {agentRef: {name},
      message, conversationID?, clientToken?}}`, decoded strictly, at most 256 KiB, with a
      message limit (default 128 KiB), and refused with `400` if it names an object (`metadata.name`,
      `generateName`, another namespace), is of another kind or version, or asks for a dry run
      (a query string that does not parse is refused too, because Go drops a malformed pair
      without a word and the request would be committed). The caller must be a person the
      platform could record as an owner (a clean, printable username that is not anonymous),
      or the answer is `401`. Then the shared rule `actionrules.CheckInvoke` asks the cluster,
      uncached, whether the caller may `invoke` the named Agent, with the whole forwarded
      identity. It creates the `AgentInstance` as the server's account, with exactly what its
      admission rule admits: the owner, the owner's UID when one was forwarded, the caller's own
      conversation id and client token under `actions.kognition.dev/`, a hash of the owner as a
      label, `sessionContext` of `input` and the derived conversation id (absent when the caller
      sent none, which keeps history off), and no revision, owner reference or other annotation. A test
      feeds what the handler creates to the real admission rule, so the two cannot drift.
      The derived id and the object name use `actionrules.ConversationID` and `InvocationName`,
      length-framed SHA-256 over the namespace, Agent, owner name and UID. Answers: `201` with
      the projection for a new invocation and `200` for an idempotent repeat.
    - **Idempotency.** With a `clientToken` the name is derived from the owner and the token. A
      repeat is answered with the existing object only if it carries the same owner (name and, when
      recorded, UID), token, conversation id, Agent, input and derived id; any other object under
      that name is `409` and is never returned. A repeat is not an invocation, so the limit does
      not apply to it. Two owners with one token never collide.
    - **In flight.** Before it creates, the server lists the namespace's instances that carry the
      owner label, in pages of 200 to the end of the list, and counts those whose owner annotation is the caller
      (the label only selects: any account that can create an instance can set it, and only the
      server can set the annotation) and whose phase is not `Ready` or `Failed`. Running out of pages is
      not being over the limit, so a long history of finished invocations cannot lock a person out; what
      bounds the scan is the request's deadline, and a scan that does not finish in time is `503`, never
      `429` (retention of finished instances, decision 9, is what keeps the list short). At the limit
      (default 5, `KOGNITION_ACTION_MAX_IN_FLIGHT`) the answer is `429` with `Retry-After` (15 seconds);
      a list that fails is `503`, and a create is never made without the count. It is a cost bound
      and not a quota, as the ADR says. A namespace quota refusal from the API server is `429` as well.
      The only label the server sets is the owner hash, because an Agent's name can be longer than a label value.
    - **`agentinvocations` get.** Only the owner reads. Everyone else, including the same
      username with another UID or none, gets the `404` of a name that does not exist. The answer
      is the allow-list projection: phase, conditions (type, status and reason only), output, token
      usage, tool calls with their detail, the caller's own ids and the name, never the derived id,
      annotations, labels, session id, routing or a condition's message.
    - **`runtimeapprovaldecisions` and `runtimeapprovalreconciliations` create.** The body carries
      `spec.approvalName`, `invocationID`, `decision` or `disposition` and `evidenceRef`, and
      `expectedResourceVersion`. The shared rules validate it (`ApprovalRequest.Validate`,
      `ReconcileRequest.Validate`), then the server posts it with the forwarded identity to the
      webhook's delegated endpoint (`internal/actionapi/approvals.go`) and answers `201` with where
      the approval stands (decision state, execution state, disposition). The webhook does everything
      else (decision 5), including the independence rule, the version and `409`/`200` semantics.
      The client verifies the webhook with its CA only, reads the projected token from its file on
      every call (the kubelet rotates it), does not follow a redirect, and sends nothing if it has
      no token. A `400`, `403`, `404`, `409` and `429` (with its `Retry-After`) from the webhook
      keep their kind (a `404` only when it is the decider's own "RuntimeApproval not found"; a webhook
      that does not serve the delegated routes also answers `404` and is `503` here, not a wrong name); a `401` (the webhook did not accept the server's own token), a `5xx` and a
      failure to reach it are `503` or `500` with a neutral message, the cause going only to the
      log. The webhook's `403` cannot be told apart from a person that is refused and the server's
      own account being refused, so both read as `403` to the caller and the log has the webhook's
      answer. Without a configured webhook the approval actions answer `503`. A test runs the real
      delegated endpoint behind the real client, so a field the endpoint does not know (it decodes
      strictly) fails here and not on a cluster.
    - **Configuration.** `KOGNITION_ACTION_WEBHOOK_URL` (https), `..._CA_FILE` and `..._TOKEN_FILE`
      are all or nothing; `KOGNITION_ACTION_MAX_IN_FLIGHT`, `..._MAX_MESSAGE_BYTES` and
      `..._REQUEST_TIMEOUT` are optional. The chart sets them (decision 13, slice 9).
    - **Metrics and logs.** `kognition_action_api_actions_total{resource,verb,result}`. A refusal
      that is a failure is logged with the resource, verb, namespace, kind and cause, and never
      the prompt, the result, the caller or the conversation id (a test asserts it).
    - **OpenAPI v3: done in slice 13** (decision 12). (The chart is decision 13;
      retention of finished instances is implemented: decision 9.)

13. **Deployment.**
    - **Serving certificate and `caBundle` are automated, under a stable CA.** The chart
      uses the same cert-manager integration the webhooks use: a `Certificate` for the
      Service's DNS names (`<service>.<namespace>.svc`), with `duration` and `renewBefore`.
      It differs from the webhook's pattern in one way that matters: the webhook's
      certificate is a self-signed leaf that is its own CA, so every renewal changes the
      trust anchor, and the server could present a new certificate before the
      CA injector (which is eventually consistent) updates the `APIService`'s `caBundle`.
      That window is a cluster-wide discovery error (decision 11). The server's
      certificate is therefore issued by a long-lived CA issuer, so the leaf rotates under
      a `caBundle` that does not change, and the injector copies that CA into the
      `APIService`. The wording is "a renewal does not change the trust anchor", not "the
      two can never differ": a CA rotation still needs a staged overlap, which the guide
      documents. The server reloads its certificate without a restart. An operator without
      cert-manager supplies a Secret and a `caBundle`. `insecureSkipTLSVerify` is never set.
    - **Bindings the library needs, and no others.** A `RoleBinding` in `kube-system` to
      `extension-apiserver-authentication-reader` (to read the ConfigMap) and a
      `ClusterRoleBinding` to `system:auth-delegator` (to ask for reviews), as the
      Kubernetes extension-server guide describes. The second grants the server a
      cluster-wide `create` on `tokenreviews` and `subjectaccessreviews`, which the
      threat model lists as a side effect.
    - **Least-privilege RBAC for the server's own account.** `Role`s in the namespaces the
      chart already declares for the controller, never a `ClusterRole`: `create` and `get`
      on `agentinstances`, and `list` for the in-flight count (decision 9). No `watch`,
      `update`, `patch` or `delete` (retention
      deletes through the controller), nothing on Secrets or ConfigMaps, nothing on
      `RuntimeApproval`. The chart asserts the absence of `impersonate`, `bind`,
      `escalate` and the rest, as the hosted Studio chart does.
    - **Supply chain.** `k8s.io/apiserver` is only an indirect dependency today and no
      code under `cmd/`, `internal/` or `pkg/` imports it. The packages this server needs
      (delegated authentication and authorization, secure serving, the generic API
      server) bring a much larger import surface and more transitive modules. T-0462
      reviews the new modules and their licenses before the dependency is promoted to a
      direct one, and the distribution notices are regenerated.
    - **`APIService` priority is set explicitly.** `groupPriorityMinimum` and
      `versionPriority` get documented values in the range Kubernetes recommends for
      platform groups; there is no name collision with another group, but an implicit
      priority is a surprise for the next group added.
    - **Network.** When `networkPolicy.enabled` is set, the server's policy must admit the
      kube-apiserver on the serving port. The kube-apiserver's address is not stable and,
      on managed clusters, is not a pod, so the chart refuses to render the policy unless
      it is given reviewed ingress CIDRs or, on Cilium, selects the `kube-apiserver` and
      `host` entities. This is the failure the hosted Studio review found, where a policy
      that blocked the caller read as an outage. Egress is limited to DNS, the
      kube-apiserver and the resource webhook. The probe and metrics port (decision 2) is
      open to the kubelet and the monitoring namespace only. The existing controller policy
      leaves the webhook's port open to every source, so the delegated endpoint's gate is
      its token check (decision 5), and the chart does not rely on the network for it. The
      serving port is configurable, defaults
      to a non-privileged one (the chart's containers drop all capabilities), and whatever
      the platform needs for its control plane to reach it is part of the platform gate
      (decision 11).
    - **Hardening.** The same profile as the other control-plane workloads: non-root,
      read-only root filesystem, all capabilities dropped, `RuntimeDefault` seccomp, a
      digest-pinned image built from the same pipeline, and its own service account.

    **Implemented (T-0462 slice 9).** `actionAPI` in the chart, off by default, needs
    `mode=kubernetes` and the admission webhook, and renders nothing otherwise. The image is
    `kognition-action-server`, an optional entry in `deploy/images.json` and the release matrix.
    - **Availability (decision 11).** Two replicas at least (a lower value is refused by the values
      schema), spread by soft topology constraints across zones and nodes, `maxUnavailable: 0`, a
      `PodDisruptionBudget` of one, a `PriorityClass` (created, or one you name), readiness on
      `/readyz` and liveness on `/livez` of the probe listener.
    - **Certificates.** An `Issuer` that signs itself bootstraps a CA `Certificate` (ten years,
      renewed a year before expiry, key never rotated, so a re-issued CA still verifies what it
      signed); a CA `Issuer` signs the serving `Certificate` (90 days, renewed 30 days before, key
      rotated), covering `<service>.<namespace>.svc` and `.svc.cluster.local`. The `APIService`
      carries `cert-manager.io/inject-ca-from` for the serving certificate, whose Secret's `ca.crt`
      is the CA, so a leaf renewal never changes the `caBundle`. Without cert-manager the operator
      sets `actionAPI.tls.existingSecret` and `actionAPI.tls.caBundle`; the chart refuses either
      without the other, and refuses a `caBundle` next to cert-manager. `insecureSkipTLSVerify` is
      never rendered.
    - **`APIService`.** `v1alpha1.actions.kognition.dev`, `groupPriorityMinimum: 2000` (the
      APIService type's own guidance puts platforms in the 2000s) and `versionPriority: 15`, both
      validated to Kubernetes' ranges.
    - **Bindings and RBAC.** A `RoleBinding` in `kube-system` to
      `extension-apiserver-authentication-reader` and a `ClusterRoleBinding` to
      `system:auth-delegator`, nothing else cluster-wide, and no `ClusterRole` of its own. A `Role`
      and `RoleBinding` in each namespace `kognition.controllerNamespaces` names: `create`, `get`
      and `list` on `agentinstances`. The chart's tests assert the absence of `watch`, `update`,
      `patch`, `delete`, `impersonate`, `bind`, `escalate`, `approve`, Secrets, ConfigMaps,
      `runtimeapprovals` and wildcards.
    - **The webhook.** The resource webhook and the controller, which both run the admission hooks,
      get `KOGNITION_ACTION_SERVER_SERVICE_ACCOUNT` and `KOGNITION_ACTION_SERVER_TOKEN_AUDIENCE`
      only when the API is enabled. The server gets the webhook's **certificate** as `ca.crt`
      (a self-signed leaf is its own CA; only that key of the webhook's Secret is mounted, never
      `tls.key`; or a ConfigMap built from `webhook.caBundle` when the operator provisions the
      webhook's TLS) and a projected token of the audience `actionAPI.webhook.tokenAudience`
      (default `kognition-action-server`, refused if it is a URL), rotated at 600 seconds.
    - **A defect this found, fixed in the same change.** The relay client read the webhook's CA
      once at start. The webhook certificate is a self-signed leaf, so each renewal is a new trust
      anchor and the kubelet rewrites the mounted file in place; every approval through the action
      API would have failed after the first renewal until a restart. The client now reads the file
      for every call and rebuilds its trust when the content changes, keeping the last good CA when
      the file is unreadable or holds no certificate (`internal/actionapi/webhook_tls.go`). During
      the short window in which the file and the webhook disagree, approvals fail with `503`.
    - **Network.** With `networkPolicy.enabled` the chart renders the policy only if
      `actionAPI.networkPolicy.apiServerIngressCIDRs`, `apiServerIngressFrom` (peers; the
      konnectivity agents on AKS) or `ciliumApiServerIngress` is given, along with the kubelet
      probe addresses and the Kubernetes API egress addresses are given, and, when a ServiceMonitor
      is enabled, the monitoring namespace; each is a failure the hosted Studio review showed reads
      as an outage. Ingress is the serving port from the kube-apiserver only and the probe port
      from the kubelet and the monitoring namespace; egress is DNS, the Kubernetes API and the
      resource webhook. The pods do not carry `app.kubernetes.io/part-of`, so no other component's
      policy admits them as a control-plane peer.
    - **Monitoring.** A metrics `Service` (publishing unready addresses, so a replica that does not
      trust the platform is still scraped), `ServiceMonitor`, `PrometheusRule` and dashboard, each
      opt-in. Alerts: the `APIService` unavailable (the API server's `aggregator_unavailable_apiservice`),
      no replica that trusts the platform, a replica that does not, a 5xx ratio and an expiring serving
      certificate; the three that read the server's series render only with the ServiceMonitor.
      Three server metrics exist today (`kognition_action_api_actions_total`,
      `kognition_action_api_requests_refused_total` and the gauge `kognition_action_api_platform_trusted`, which
      exists because an unready replica receives no requests, so no counter shows its distrust), so the authorization latency, cache hit and
      delegation metrics this decision lists are not built; delegation failures are counted as
      `unavailable` results.
    - **Activation.** The installer's verifier accepts only the Cilium policies it can name in the
      control namespace (review of the chart found the server's were not among them). It now
      detects the server's Deployment as it does the Knowledge Gateway, adds the server to the
      installation's scoped Kubernetes API egress policy (so the server has none of its own),
      recognises its probe policy and gives its ingress policy a strict validator tied to a server
      in the same release. A test renders the chart with the API on Cilium and parses it as an
      activation candidate, and refuses sixteen broadened or misplaced variants.
    - **Fail-closed admission and the account.** The chart refuses `webhook.failurePolicy` other
      than `Fail` even with `webhook.allowFailOpen` (a CRD writer could forge the owner annotations
      during an outage), and refuses a server account equal to the controller's or the platform's
      (admission applies the server's rule to whoever holds the name). The token audience is
      always a string.
    - **Tests.** 154 chart assertions (rendering, every refusal, every forbidden verb, the absence
      of the webhook's key, the CA chain, the priority and the policy), mutation-checked, and
      `internal/actionapi/webhook_tls_test.go` for the renewal.
    - **Slice 12 (kind), delivered:** `e2e/kubernetes-action-api-e2e.ps1` and the
      `Action API end-to-end (kind)` workflow install the full chart on kind v1.31.1 and run three
      phases. The matrix and the isolation checks use a certificate and a token principal and the
      rest one credential. They check the authorization matrix against the catalog
      (8 allowed and 604 refused requests agreed), isolation, ownership and idempotency, the
      server's account and the owner annotation in admission, what the account holds, that the shipped
      `kognition-chat` role holds nothing on `agentinstances` (an access review for both credential
      types), direct calls
      (`401`, with forged headers too), logs free of prompts, bearer tokens and (on the server)
      usernames for every principal the run issued, a certificate renewal
      (every replica served the new certificate, the `APIService` `Available` throughout, the
      `caBundle` unchanged), and the outage with both recoveries. The outage on kind matches AKS:
      an action `503`, group discovery `503`, root discovery still listing the group, the CRD path
      unaffected, and a deleted namespace left `Terminating` with `NamespaceDeletionDiscoveryFailure`.
      The namespace must be deleted after aggregated discovery reports the failure, which follows the
      `APIService` turning unavailable by a moment: before that it finishes. The recovery figures are
      measured from the scale-up, with the `APIService`, discovery, the namespace and a real invocation
      polled together. Three mutations were run against the suite: removing the ownership check failed the isolation test; a `kognition-chat` role that kept
      `agentinstances` `create` and `get` failed the chat-role check; and making
      the server's authorizer allow everything did **not** fail the matrix, because the
      kube-apiserver authorizes before it proxies, so that check is held by the server's unit
      tests and is not visible at this tier.
    - **Not yet done** (open in the backlog): EKS and GKE (no cluster was available); the CA key
      rotation procedure; a reconciliation by a person (a decision is covered, below); the
      `uidHeader` path (kind forwards no UID); the kube-apiserver
      audit records for the group; the aggregator's reach through an enforced `NetworkPolicy`
      (kindnet does not enforce one); and retention of finished invocations on a cluster.
      **Slice 13 closed the OpenAPI v3 gap:** the suite's `OpenAPI` test shows the aggregator
      publishing the document, a person with only `kognition-viewer` reading it with either
      credential type, and real `kubectl` explaining the kinds and creating an invocation from a
      file.
    - **Slice 14 (kind): a decision recorded by a person, end to end.** The approvals are made as
      the controller's identity through the deployed admission rules, because nothing on kind raises
      one (no model, no tool gateway); the owner is a real invocation started through the action API,
      and the autonomy class is a real object, so the facts the decider reads are the cluster's own.
      Verified, with a client-certificate person: the decision is recorded under the person's own name
      and the `kubernetes.io/tokenreview` issuer, never the server's account; its evidence says the
      `action-api` channel and that the person is not the owner; the platform's audit ledger holds
      an `attempt_approve` entry that names the person and the server's account as the actor that
      relayed it. Where the class requires an independent approver, the owner's approval is a `403`
      with a `refuse_approve` ledger entry (`independent-approver-required`, `selfApproved`), the
      owner's rejection is accepted and recorded as theirs, and under a class that does not require it
      the owner's approval is accepted and recorded `selfApproved`. A decision at a version the
      approval is not at is `409`; the same person repeating theirs is answered and changes nothing
      (the same resource version and status); another person's approval or rejection of a decided
      approval is `409`; and two people deciding at once, five rounds, apply exactly one and the
      approval names the one that won. A person who may use the action but holds no right to decide
      is `403`, and so is a cluster administrator. **Parity:** the same decision through the
      bearer-token endpoint and through the action API is recorded identically except for the
      channel, the decider's own name and the values about each approval (the ledger entries agree
      too, and only the relayed one has an actor). **A ServiceAccount is refused by the action API
      with `400`, by design** (the relayed identity cannot be verified, so the webhook refuses the
      `system:` names, which a compromised server would reach for first, as a limited mitigation, OD-7q): it decides
      through the bearer-token endpoint, where the owner rule applies to it as well. On kind no
      principal has both channels, because a person needs an identity provider to hold a bearer
      token; the parity comparison therefore uses two principals. Mutations run against the deployed
      webhook, each failing the test named: removing the independence refusal (the owner test), a
      decision outcome that answers success to everyone (the once-only and the race tests), the
      cluster-administrator guard (the administrator test), and evidence that records the wrong
      channel and a false `selfApproved` (the decision, owner and parity tests). Not covered: a
      reconciliation, an approval that expires, and anything that needs a real tool call to raise the
      approval.

    **Verified on AKS 1.35.9 (2026-12-13), Azure CNI with Cilium, cert-manager 1.21.3.** The
    `APIService` reached `Available` with the chart's certificate chain, but **only after the
    kube-apiserver's path was admitted**: with the Cilium `kube-apiserver` entity alone it stayed
    `FailedDiscoveryCheck` (a timeout), because on AKS its traffic arrives from the
    `konnectivity-agent` pods in `kube-system`. That is a defect the chart tests could not see; the
    chart gained `actionAPI.networkPolicy.apiServerIngressFrom` (NetworkPolicy peers) and the
    operations guide gives the AKS value. Then: discovery lists the three resources; an invocation
    ran the Agent through the real aggregation layer and returned its output and token usage;
    repeating the `clientToken` returned the same name; deleting the serving Secret made cert-manager
    re-issue the leaf with the `caBundle` unchanged and no unavailable poll or discovery failure in 45
    checks; cert-manager fills `ca.crt` in the webhook certificate's Secret (identical to `tls.crt`);
    a decision posted through the API reached the webhook over its CA and audience-bound token and was
    refused by the webhook as designed (`400 invalid identity` for a `system:masters` caller); and the
    controller stamped `actions.kognition.dev/completed-at`. Also learned: a `helm upgrade` leaves
    the controller at the chart's zero replicas, since the installer's activation scales it up.
    The operations guide is [Action API operations](../operations/action-api.md).

14. **Observability and logging.** The server exports metrics for requests by resource,
    verb and result; authorization latency and cache hits; ownership refusals;
    aggregator-certificate refusals; rate-limit refusals; delegation failures to the
    webhook; and readiness. The chart ships the monitoring objects its other components
    ship (a `ServiceMonitor`, a `PrometheusRule` and a dashboard), with alerts for the
    `APIService` not `Available`, a rising `5xx` ratio and delegation failures; the first
    matters most because of decision 11. Logs carry the resource, verb, result and a
    request id. They never carry a prompt, a result, a credential, an identity header or
    the derived conversation id: the caller appears only in the audit entry, as in the
    hosted Studio, where a test asserts that no token reaches a log. The runtime is a
    second source: it logs the effective conversation id and uses it as a span attribute
    (`runtime/agent/main.py`), so T-0462 stops it emitting the id, or emits only a hash,
    for owner-scoped ids. The kube-apiserver's own audit policy at the `Request` or
    `RequestResponse` level stores prompts and results for these kinds; the guide says to
    audit `actions.kognition.dev` at `Metadata`. Traces use the chart's existing
    OpenTelemetry settings.

**Acceptance (extends TC-0409 and TC-0410).** On a real cluster, for a client-certificate
principal and a ServiceAccount-token principal alike:

*Authorization and parity*
- an action is allowed or refused exactly as the table says, including with
  `resourceNames` scoping, and the two credential types never differ;
- a person invokes an Agent they hold `invoke` on and reads their own result; another
  holder of `kognition-chat` in the same namespace cannot read it, by name or by list, and
  gets the same `404` as for a name that does not exist; a wrong Agent or a wrong
  namespace is refused;
- the same cases give the same answer through the webhook and through the server, and a
  runtime approval decided through the old endpoint and through the action API is
  recorded identically except for the channel value in its evidence (the issuer stays
  `kubernetes.io/tokenreview` in both);
- an approval cannot be made by its submitter where independence is required, through
  either channel; where the approval was raised by an agent for an invocation and its
  policy sets `requireIndependentApprover`, it cannot be made by that invocation's owner
  (OD-7o), and every decision records `selfApproved`; a
  decision with a stale `expectedResourceVersion` is refused with `409`, including one sent
  after the approval was decided; a second person deciding an already-decided approval,
  with the same or a different outcome, gets `409`, not `200`; the same person repeating
  their own decision after a lost response gets `200` and the original result, with the
  decision applied once; and two concurrent decisions apply exactly one;
- a request with `dryRun` set is refused on every kind and commits nothing;
- a reconciliation and a delegated decision each leave an audit record naming the person;
  today reconciliation has none;

*Authentication*
- a request that reaches the server directly, without the aggregator's certificate, with
  a certificate from another CA, with a valid client certificate or bearer token of the
  cluster, or with a common name that is not allowed, is refused even when it carries
  valid-looking identity headers;
- the server refuses to start with an empty allowed-name list unless a common name is
  configured or `acceptAnyAggregatorName` is set; refuses to start when the request-header
  CA equals the client CA, with or without a configured common name and with or without
  `acceptAnyAggregatorName`; with a configured name and a non-empty published list it
  accepts only a name in both, and with an empty published list only the configured name;
  logs the verified common name once when it is used; and
  reports not-ready and refuses to serve when the request-header CA is absent from the
  ConfigMap, or when the ConfigMap is deleted while running, tested on an API server
  started without the `--requestheader-*` flags and again with them;
- the preflight reports the ConfigMap, allowed names, CA equality, UID header and the
  installer's rights, changes nothing, and its output for each verified platform is in
  the guide with the version and date;
- with every other authenticator disabled, the `APIService` reaches `Available`, discovery
  works, and the probe and metrics port answers the kubelet and nothing else (shown by
  the AKS prototype for the first part);
- with `actionAPI.uidHeader` set on a platform that forwards a UID, the UID is recorded
  and compared, and a client-supplied `X-Remote-Uid` never reaches the server; with it
  unset, ownership falls back to the username;

*Ownership and isolation*
- no holder other than the server's account can set or change the owner annotation on an
  instance, and a read of an invocation whose annotation was removed or changed by
  anyone else is refused;
- two owners who send the same `conversationID` do not see each other's history, and an
  owner who sends another owner's effective id still gets their own; owners whose
  username and id strings concatenate to the same text still get different effective ids;
  a service account deleted and recreated with the same name and a different UID cannot
  recover its predecessor's history; a call with no `conversationID` carries an empty
  effective id and sees no earlier prompts, including the same owner's;
  and an account that sets a client-side `conversation_id` with the reserved prefix is
  refused by admission;
- a repeated create with the same `clientToken` returns the same invocation, a repeat with
  a different spec is `409`, two owners with the same token do not collide, and an object
  pre-created by another account under the derived name is `409` and not returned;
- the server's account cannot create an instance whose `sessionContext` holds a key other
  than `input` and `conversation_id`, that pins a revision or that carries the routing
  annotation, or whose owner is anonymous; and a recreated service account with a reused
  name does not read its predecessor's results when a UID was recorded;

*What the server holds*
- the server's service account holds no `impersonate`, `bind`, `escalate`, Secrets,
  ConfigMap write, key material or `RuntimeApproval` write, and holds only the namespaced
  permissions decision 13 lists;
- the server's account can create an instance only with the owner annotation and cannot
  set the routing annotation;
- the delegated webhook endpoint refuses any caller but the action server's account, with
  a token of its own audience only (a default-audience token for the same account is
  refused), and re-runs the review: an attested identity without the `approve` right is
  refused; the action server's account is in the forbidden-subject list; and the server
  holds the webhook's CA and not its key;
- admission of an instance with the owner annotation, and a delegated decision, each
  produce a platform audit entry naming the person (with the creating account as actor
  for an instance), and the kube-apiserver audit record is checked;

*Availability and operations*
- with the server stopped, actions fail closed and the CRD path is unaffected; the effect
  on API discovery and on namespace deletion is recorded, and the recovery in the guide
  restores both;
- a certificate renewal leaves the `APIService` `Available` and does not change the
  `caBundle`; a CA rotation follows the documented overlap without an outage;
- the group's OpenAPI v3 document is published by the aggregator and readable by any authenticated
  person with either credential type; `kubectl explain` describes each kind and `kubectl create -f`
  creates an invocation; and the document's fields, required lists, enums and limits agree with the
  types and validators the handlers use;
- a client with the `APIService` installed and unavailable fails and does not fall back to
  the CRD path, and a client with no `APIService` uses the CRD path;
- with `networkPolicy.enabled`, the chart refuses to render the server's policy without a
  way for the kube-apiserver to reach it, and the aggregator reaches the server when it
  is given one;
- a completed instance is deleted once the retention window has passed, and an instance
  created through the CRD path is not;
- no prompt, result, credential or identity header appears in any log or metric label
  during a run that exercises every action, including refusals;
- `kognition-chat` holds nothing on `agentinstances` where the action API is enabled (and
  `create` and `get` where it is not), and `kognition-invoker` holds what
  decision 7 says, both generated from the catalog with the drift check passing; and the
  usage counter for the `TokenReview` endpoints exists and is labelled by credential
  type.

## Threat model

Assets: the content of invocations and results; the decision on an approval; the
authority that an invocation runs with.

Actors: a legitimate holder of `kognition-chat`; another such holder trying to read
someone else's result; a user with no role; a workload in the cluster that can reach
the server's Service; an operator or tool that holds the kube-apiserver's proxy client
certificate and key; a compromised extension API server in the same cluster; a
compromised action server.

| Threat | Mitigation | Residual |
| --- | --- | --- |
| A client forges `X-Remote-User` to act as someone else (spoofing) | The server reads identity headers only from a connection with a verified aggregator certificate, and every other authentication method is disabled (decision 2) | None for a client without the aggregator's key |
| A workload in the cluster calls the Service directly | Same: no verified certificate, no identity. A NetworkPolicy narrows who can connect, but the kube-apiserver's address is not stable on managed clusters, so the certificate is the control (decision 13) | Reachability alone gives nothing |
| The empty allowed-name setting accepts any common name, the CA is absent, or the request-header CA is also the client CA | The server refuses to start with an absent CA, with an empty list unless a name is configured or the explicit setting is used, and with equal CAs always (a pinned name does not help, decision 2); it re-checks the ConfigMap while running (decision 2) | An operator who accepts any name on a platform whose request-header CA is separate (AKS) relies on that CA signing only the control plane's proxy certificate; the guide says to pin the logged name |
| **The aggregator uses one client certificate for every extension server** (a holder of its key can present any identity to us and to every other extension server) | Authorization is still a `SubjectAccessReview` for the claimed user, so a forged caller can do only what that user could already do; the key is the kube-apiserver's own and has the same standing as the kube-apiserver. Other extension servers receive forwarded headers, not the key | Accepted and stated: an attacker with that key can act as any user toward every extension server. This is a property of the Kubernetes aggregation layer, not of this design. If a platform's request-header CA is also its client CA, the risk widens (decision 11) |
| One holder reads another's result (information disclosure) | Ownership by exact username (and UID when recorded), checked on every read (decision 4); where the action API is enabled, `kognition-chat` has no `get` on instances | Platform roles that read instances by design (`run-viewer`, `auditor`, `kognition-operator`, administrators, `kognition-invoker`) and the platform gateways' own accounts still can. **Where the action API is not enabled, which is the default, `kognition-chat` still holds `get` on instances and every holder can read every chat result in the namespace** (ADR-0031 option C); the isolation this ADR gives exists only once `actionAPI.enabled` is true |
| One holder reads another's conversation through the model's memory | The caller's conversation id never reaches the runtime; the effective id is derived from the owner (username and UID) with length-prefixed framing and a reserved prefix admission protects, and an empty id stays empty so history stays off (decision 4) | An instance created through the CRD path keeps the caller-chosen id; Agent memory (`MemoryClaim`) is shared by the Agent's design |
| Names reveal that someone else's invocation exists (enumeration) | Names are unguessable or owner-derived, and a non-owner's read is the same `404` as a missing name (decision 12) | None identified |
| A retry after a timeout starts a second, paid invocation | An owner-scoped `clientToken` makes create idempotent; the clients always send one (decision 12) | A caller who omits the token can duplicate their own invocation |
| Two issuers present the same username and share results | The guide requires a username prefix and a non-reused claim; the server cannot see the cluster's authentication configuration, so it cannot check | If the operator does not set them, those two people are the same person to us. This is the operator's integration responsibility |
| An action bypasses the checks that admission applies to the CRD path (elevation) | The rules are one shared package, and a parity test runs both paths (decision 3) | A new rule added to only one path is caught by the parity test, not by the compiler |
| The server is used as a confused deputy to run something the caller may not | The `invoke` check by `SubjectAccessReview` happens before the instance is created; the server never forwards the caller's credential or widens it (decision 5) | None identified |
| **The action server is compromised: invocations** | It holds only `create`, `get` and `list` on `agentinstances` in declared namespaces, no `impersonate`, `bind`, `escalate`, Secrets or key material (decisions 5 and 13). Admission lets its account create an instance only with an owner annotation and never with the routing annotation, and lets no one else set the owner | **Not merely "creating instances":** whoever controls the server can start any Agent in a managed namespace as any owner, because the server chooses the owner it records and the `invoke` check is made by the server, not by admission. The server's integrity is the boundary; its account, image and deployment are in scope of the security review |
| **The action server is compromised: approvals** | It holds no binding key and no `RuntimeApproval` write. The webhook accepts the delegated call only from its account, re-runs the `SubjectAccessReview` for the attested identity, and applies the independence and version rules (decision 5) | Whoever controls the server can decide an approval as **any username at all**, one that need not exist or match the groups it carries, as long as it also supplies a group the cluster binds to the `approve` right and the name is not the approval's submitter or owner (the webhook never checks the name against anyone, so the independence and four-eyes rules, which compare names, are only as strong as the server's honesty); the one thing it cannot attest is a person the cluster would let do anything at all, which the webhook refuses (OD-7v). The decision's channel value names the path, so reviewers can see it; the person is not authenticated a second time. In scope of the security review |
| A person approves the action their own invocation raised | The default allows it (the human-in-the-loop case); an `AutonomyClass` that sets `requireIndependentApprover` has the webhook refuse the invocation's owner as an approver (rejecting stays allowed), resolved from the action server's owner annotation or, for an instance a person created directly, from the creator admission recorded (`kognition.dev/created-by`), and refused too where nobody can be named as the owner (OD-7u); every decision records `selfApproved` (decision 5, OD-7o, OD-7s) | Where the flag is not set, a person holding both `kognition-chat` and `kognition-approver` can approve what their own invocation raised. Where it is set, the owner can still ask a colleague, so real four-eyes also needs the two roles on different people. Only a cluster administrator can edit the class, but a `kognition-policy-admin` can write the `TrustProfile` that picks which class an Agent's approvals use, so a rule no namespace may opt out of belongs in a `CognitiveAdmissionPolicy`. An instance the controller started for anything else (an Agent's replicas, a job that predates the record) has no person to separate. A refused attempt by an authorized person is recorded in the audit log (6c-3b) |
| `kubectl create --dry-run=server` commits a decision | `dryRun` is refused on every kind (decision 12) | None identified |
| `system:auth-delegator` widens the server's account | It is the Kubernetes-documented binding for an extension server. It grants cluster-wide `create` on `tokenreviews` and `subjectaccessreviews`, and nothing else | A compromised server can ask the kube-apiserver whether any token is valid and what any identity may do. It learns validity and permissions, not content |
| Prompts and results land in the kube-apiserver's audit log | The guide says to audit `actions.kognition.dev` at `Metadata`; the server logs no content (decision 14) | An operator who audits at `Request` or `RequestResponse` stores the content in a log the operator owns |
| The server is unavailable (denial of service) | Closed failure, replicas and a disruption budget, `APIService` condition reported and alerted (decisions 6, 11 and 14); the CRD path is unaffected | Actions through this path are down for the duration. **Namespace deletion and API discovery degrade cluster-wide until it is back** (decision 11); mitigated by availability requirements, measured by a test and documented, not removed |
| The serving certificate expires or the `caBundle` goes stale | A long-lived CA issuer so a leaf renewal does not change the trust anchor, automated injection, an alert, and a test of a renewal (decisions 11 and 13) | An operator who supplies their own certificate owns its renewal; a CA rotation needs the documented overlap |
| A NetworkPolicy blocks the kube-apiserver and the group goes unavailable | The chart refuses to render the policy without a way for the kube-apiserver to reach the server (decision 13) | A platform whose control plane cannot reach the port needs its own rule; the platform gate records it |
| A caller floods the server | Size, rate, in-flight and time limits per caller (decision 9). On the webhook's approval endpoints, what one person may have recorded against one approval is bounded, and so is what anyone may (OD-7w): `429` and nothing recorded or written over the bound | The in-flight count is read from the cluster and races between replicas by a small margin; the namespace quota is the hard cap. The approval bound is per webhook replica and in memory, so it is multiplied by the replicas and starts again on a restart |
| A forged or replayed approval | Approval needs `approve` or `reject`, the independence rule, a current `expectedResourceVersion` and expiry, all by the shared package; the action is a single create the API server has already authenticated and authorized; the delegated call uses a token of its own audience, so a default-audience token for the server's account is refused (decision 5) | A bearer token stolen from its owner is the owner. Anyone who can mint tokens for the action server's account in the control namespace could present a token of that audience, so the control namespace is part of the trust boundary |
| An action leaves no trace | The webhook writes the platform entry before the change persists, and the kube-apiserver records its own (decision 8). The webhook's attribution (done, 6c-3a) and the reconciliation and decision records (done, 6c-3b) were new work, each verified by a test; the webhook's own log has one line for every call to its approval endpoints, including the ones the audit entry leaves out and the cause of a failure (OD-7w); the real-cluster check is slice 12 | Where a managed platform does not export reads or the audit policy omits the request, only the platform's entry exists; the guide says so. The webhook's log line names no person, and a deployment that does not collect the webhook's logs has only the audit entries |
| Content leaks through logs or metrics | Logs and labels never carry a prompt, result, credential or identity header (decision 14), and a test asserts it | A future change that logs a field is caught by the test, not by the compiler |
| The aggregated API conflicts with a CRD | Separate group (decision 1) | None |
| Version skew between the server, the CRDs and the chart | The server and the chart ship together; the server checks the CRD version it needs at start and reports not-ready (decision 12) | A mixed rollout can briefly refuse actions |

## Open decisions

| ID | Question | Status | Blocks |
| --- | --- | --- | --- |
| OD-7a | Build the aggregated API, or grant each caller access to their own instance with a per-instance Role and RoleBinding (alternative E)? | **Decided 2026-12-03:** build the aggregated API. | T-0462 |
| OD-7b | The API group name. | **Confirmed 2026-12-04:** `actions.kognition.dev`. | T-0462 |
| OD-7c | Refuse to start with an empty allowed-name list? | **Confirmed 2026-12-04:** yes, with an explicit opt-out; extended to an absent request-header CA (decision 2). **Refined 2026-12-04 after the AKS probe** (the list is empty there): the opt-out is allowed only when the request-header CA differs from the client CA, with the verified name logged for pinning; equal CAs always need a configured name; the ConfigMap is re-checked while running. | T-0462 |
| OD-7d | Owner semantics: exact username only, or username or any group the owner shares? | **Confirmed 2026-12-04:** exact username only; a team result is a shared namespace. The guide requires a username prefix and a non-reused claim (`sub`, or `oid` on Entra) in the operator's cluster authentication configuration; ADR-0034's OD-6e, which concerns Kognition's own standalone server, does not affect this ADR. | T-0462 |
| OD-7e | Streaming in v1? | **Confirmed 2026-12-04:** no: request, response and polling, with cached authorization and limits (decisions 3 and 9). | T-0462 |
| OD-7f | Remove `get agentinstances` from `kognition-chat` when this ships? | **Confirmed 2026-12-04:** yes, and `create` with it, in the same change that moves the CLI and Studio to the action API, chosen by discovery of the `APIService` (decision 7). **Refined 2026-12-13 (owners' choice), implemented in slice 10:** the action API ships off by default, so the rights are removed only where it is enabled: chat holds `agentinstances` `create` and `get` while `actionAPI.enabled` is false, and holds only `agentinvocations` when it is true (decision 7). | T-0462 |
| OD-7g | Retire the `TokenReview` runtime-approval endpoints once the action API ships? | **Confirmed 2026-12-04, as amended:** retire by criteria, not by release count: the certificate-parity test passes on a real cluster, the CLI and Studio use the action API, and a usage counter by credential type (added in T-0462; nothing in the repository calls the endpoints today and they have no metrics) has stayed at zero for a period the owners set. **Status 2026-12-13 (slice 11):** the counter exists, `kognition_runtime_approval_requests_total{endpoint,channel,credential,code}`, with a last-call timestamp, `kognition_runtime_approval_last_request_timestamp_seconds`, which is what "nobody used it for the period" is judged by (a counter cannot say whether anyone called in a period), and the CLI and Studio use the action API where it is enabled; the certificate-parity test on a real cluster is slice 12; the period is not set. **The endpoints are not retired, and cannot be by these criteria alone:** OD-7q and OD-7v send a cluster administrator and a service account through the bearer-token endpoint on purpose, because the action API refuses a wildcard grant and a `system:` name. Retiring it would remove the only path those callers have, so the owners decided what happens to it: **Confirmed 2026-12-14 (OD-7q has the reasoning and the research):** it stays for them, permanently, and the criteria above apply to people. | T-0462 |
| OD-7h | How does automation create instances once `kognition-chat` loses `create`? | **Confirmed 2026-12-04:** an opt-in `kognition-invoker` role, distinct from chat (decision 7). | T-0462 |
| OD-7i | How does admission treat the action server's account? | **Confirmed 2026-12-04:** a narrow rule, not the controller's exemption (decision 5). | T-0462 |
| OD-7j | Is cancelling an invocation in v1? | **Confirmed 2026-12-04:** no. `AgentInstance` has no cancellation contract; add the verb and resource when the controller defines one (decision 1). | T-0462 |
| OD-7k | Does the action server write approval decisions itself, or delegate to the webhook? | **Confirmed 2026-12-04:** delegate. The webhook stays the only writer and the only holder of the binding keys; the server holds neither (decision 5). | T-0462 |
| OD-7l | Who writes the platform audit entry? | **Confirmed 2026-12-04:** the existing webhook admission path, so the server needs no ConfigMap write and the audit-batch policy does not change (decision 8). | T-0462 |
| OD-7m | Are conversation ids scoped to the owner? | **Confirmed 2026-12-04:** yes, derived from owner and id, for invocations made through the action API (decision 4). | T-0462 |
| OD-7n | Idempotency and existence disclosure. | **Confirmed 2026-12-04:** an owner-scoped `clientToken` makes create idempotent, and a non-owner's read is `404` (decision 12). | T-0462 |
| OD-7o | Can a person approve an action raised by their own invocation? | **Decided 2026-12-04:** yes by default, as in agent frameworks and GitHub; an opt-in `requireIndependentApprover` policy flag makes the webhook refuse the invocation's owner (GitHub's "Prevent self-review", Azure Pipelines' setting); every decision records `selfApproved` (decision 5). | T-0462 |
| OD-7p | The protected prefix and the rule's details, which the 2026-12-04 text left open ("the protected prefix (below)") or did not state. | **Proposed 2026-12-09, implemented in T-0462 slice 5 (#112), awaiting the owners' confirmation:** the prefix is `actions.kognition.dev/` with four keys (`owner`, `owner-uid`, `conversation-id`, `client-token`); the server's account is also refused an owner reference, any update, and a `conversation_id` that is not empty or derived; the `AgentJob` hook refuses the prefix and the controller leaves it out of the job-to-instance copy; the standalone API server refuses the prefix from everyone (`ReservedAnnotationGuard`), since it has no action server (decision 5). Cheap to change before the chart and the server's create path ship. | T-0462 |
| OD-7q | What may the action server attest to the webhook, and when may the endpoint be enabled? | **Confirmed 2026-12-14 (proposed 2026-12-09, implemented in T-0462 slice 6b):** the attested identity must not be a `system:` username (which is every ServiceAccount: see the rationale at the end of this entry), not in `system:masters` or `system:unauthenticated`, with only printable characters that show (see OD-7v); the audience of the server's token must not also authenticate against the API server (the webhook asks, with an audience-less `TokenReview`; a URL-shaped audience is also refused); the account is a forbidden subject on every approval endpoint as soon as it is named; and the two variables that enable the endpoint are not set on a real deployment before the audit work (6c-3, delivered), the chart (slice 9, delivered: it sets them only with `actionAPI.enabled`) and the security review of slice 6 as a whole (its findings were fixed in #119, #120 and #121). A cluster-admin or a service account decides through the bearer-token endpoint. **Rationale, confirmed 2026-12-14:** the exclusion is about trust in the relayed identity, not about whether the caller is a person. The webhook cannot verify what the server attests: the aggregator's headers end at the server, and the webhook is a second hop, so the front-proxy certificate cannot be replayed to it. This channel therefore refuses the identities a compromised server would reach for first (`system:` names, the reserved groups, and anyone with a cluster-wide wildcard grant). That is a limited mitigation, not a guarantee against every route to administrative privileges: the wildcard check does not see an approver who may `impersonate` an administrator, or `escalate` or `bind` a role (OD-7v). A ServiceAccount can legitimately hold the right to approve, through RBAC; it authenticates with its own token on the bearer-token endpoint, where the webhook verifies the credential itself with a `TokenReview`. That endpoint therefore stays for service accounts and administrators (OD-7g's retirement criteria concern people), and allowing a ServiceAccount through the relayed channel would only widen what a compromised server can forge. A humans-only rule is **not** adopted. Research on 2026-12-14 (see References) found that comparable systems authorize approvals by RBAC or role and let automation approve when it is granted the right: Kubernetes' own CertificateSigningRequest approval is done by the controller manager and by cert-manager, Argo CD project roles, Spinnaker manual-judgment roles and Kargo promotions work the same way, and GitHub environments are the one that limits reviewers to people and teams, with apps handled by admin-enabled protection rules, which is in effect an allowlist. None refuses machine identities by type; what does differ in practice is whether the identity is verified (Argo Workflows validates the caller's own token in `client` mode and warns about trusting proxy headers in `header` mode). What was not verified: Argo Workflows and Rollouts approval RBAC, Flux and Backstage, any SIG-auth guidance on downstream components restricting forwarded identities (none was found), and the Kargo and HCP Terraform permissions, which were read from search snippets. If the webhook ever gains proof of the caller's identity from an authority the action server cannot forge (the caller's own credential reaching the webhook, or the aggregator authenticating the call to the webhook directly), an allowlist of service accounts on this channel, and one channel, become possible. The server holding `impersonate`, or the server signing its own assertion, would not be such proof: a compromised server could choose any identity within that grant, or sign any claim (OD-7v). | T-0462 |
| OD-7r | What does the decision evidence say, and what if the owner cannot be determined? | **Proposed 2026-12-10, implemented in T-0462 slice 6c-1, awaiting the owners' confirmation:** `channel` (`bearer-token`, `action-api`, `standalone-api`) is set by the endpoint, never the caller; `selfApproved` is true only when the decider matches the owner recorded on the exact instance the approval references (same username; same UID when one was recorded); absent means false; a lookup that cannot be answered refuses the decision (`503`) instead of recording a guess; a webhook without an instance reader records false. Recorded in the frozen decision evidence, so no new object. | T-0462 |
| OD-7s | Where does `requireIndependentApprover` live, and what exactly does it refuse? | **Proposed 2026-12-10, implemented in T-0462 slice 6c-2, awaiting the owners' confirmation:** on the approval's `AutonomyClass` (`spec.approvalPolicy.requireIndependentApprover`, default false): the approval already pins the class, the class already carries the approval policy, and being cluster-scoped it can be set only by a cluster administrator. It is judged when the decision is made, against the class incarnation the approval pinned. Because the class's `resourceVersion` is part of the signed action binding, any edit of the class (this flag included) stops an action pending under the old version from resuming, as for every class change since ADR-0014, so the live flag and the flag the approval was raised under agree for everything that can still run. A gone or replaced class refuses the owner's approval with `503` rather than dropping the rule; it is read only when the owner approves a decision that would be new, so it never blocks a rejection, someone else's approval, or the repeat of a recorded decision. It refuses only **approving** by the invocation's owner; rejecting stays allowed. The alternative, a snapshot of the flag in the approval's spec, would put a new field in the HMAC-bound action and change all three gateways; it can be added later if pinned-at-creation semantics are wanted. | T-0462 |
| OD-7t | What does the platform audit log hold for a decision or reconciliation, and for whom? | **Proposed 2026-12-10, implemented in T-0462 slice 6c-3b, awaiting the owners' confirmation:** one write-ahead entry per authorized decision, reconciliation, or refusal of an owner's approval, on every webhook endpoint, only for a call that can still change the approval (a missing approval is `404`, a decided one is answered from its record, a reconciliation of anything but an `Uncertain` execution is a conflict, and so is a call that names a version the approval has moved past), with the person as identity and the action server's account as `actor` when it relayed the request; a refusal that stays repeatable at the current version (an owner under the policy, a workflow's initiator) is recorded once per approval, version, person, channel and reason per ten minutes by a bounded per-replica in-memory limiter, an attempt never being skipped; identifiers and references only, bounded before they are recorded, no `schemaVersion`; `503` and no change when it cannot be written; **nothing for a caller who is not authorized**, because these are not API-server requests and a stream of refused calls would fill the log (the webhook's own log has it). The alternative, also recording refused authorizations, needs a limit that holds across replicas first. The admission audit's `resources: ["*"]` rule is left as it is: it does not match `status`, by design (see decision 8). | T-0462 |
| OD-7u | Who is "the owner" for the four-eyes rule, and what happens when nobody can be named? | **Proposed 2026-12-11, implemented in T-0462 (slice 6 review fix), awaiting the owners' confirmation:** the owner is the person the action API recorded on the exact instance the approval pinned (`actions.kognition.dev/owner`) or, where there is none, the person who created the instance, which admission records for every `AgentInstance` and `AgentJob` in `kognition.dev/created-by` from the authenticated requester (the existing `SubmitterStamper` and `SubmitterGuard`, now covering `agentinstances` and `agentjobs`; the chart's mutating webhook gains `agentjobs`, and already routed `agentinstances`). The key is new on purpose: nothing guarded `kognition.dev/submitted-by` on an instance before, so a value there may be whatever its creator chose, and reading a new key means no such value is ever taken for a platform stamp (an instance that carries only the old key resolves as owner-unknown). The action server's own create is stamped with its account like any other, so its admission rule admits that one annotation, and only with that value. The creator cannot be set, rewritten or removed by anyone, **except that the controller supplies it for an instance it starts for an `AgentJob`, copying the creator the job's own stamp vouches for; an instance it starts for anything else records the controller** (it does not carry a person), and an instance created before the annotation existed can never be given one. The match is the **username alone**: a UID that differs, or is missing, does not make the owner someone else, because the rule exists to keep a person from approving their own invocation and a doubt about the account must refuse. Where nobody can be named (no creator recorded, the instance gone or another incarnation, or the action server created it without an owner), an approval whose class sets the flag is **refused** (`403`, reason `owner-unknown`) and the audit entry carries `ownerUnknown`; rejecting stays allowed and the class's flag being off changes nothing. An instance the controller started for anything else (an Agent's replicas, a job created before this change, a job the controller made for a Solution or a Workflow) has no person and is exempt, a stated limit. The alternative, treating "unknown" as "independent", lets a person create an instance directly, or delete and recreate theirs, and approve their own action. The cost is that an in-flight approval on an instance created before this change cannot be approved while the flag is on. The delegated endpoints are registered only when the webhook can also read the cluster (the facts reader), because without it they could not apply the rule at all. | T-0462 |
| OD-7v | How is an attested identity kept from being an administrator or a look-alike? | **Proposed 2026-12-11, implemented in T-0462 (slice 6 review fix), awaiting the owners' confirmation:** two controls, with their limits stated. (1) The webhook asks the cluster whether the attested person could do any verb on any resource in any group, with no namespace (a `SubjectAccessReview` that only a cluster-wide wildcard grant satisfies) and refuses the call with `403` if so, before the real question, for decisions and reconciliations. It does not depend on a list of names, so it holds for `kubeadm:cluster-admins`, `kubernetes-admin` or an identity provider's admin group, which the `system:` rules do not catch. Cost: one more review per relayed call, and a person the cluster lets do anything decides through the bearer-token endpoint instead, so the action API is not their path. A role wildcarded in only some dimensions does not match. (2) One shared validator (`actionrules.PrintableText`) refuses, besides what `unicode.IsPrint` refuses, the characters that render as nothing (a combining grapheme joiner, the variation selectors, the Hangul fillers, the braille blank, invalid UTF-8), for the username, UID and groups of an attested identity, the owner annotation the server sets, a caller, an approval's target and a reconciliation's evidence reference (which was bounded in length only). Homoglyphs cannot be detected by it, so the claim is only "invisible and formatting characters"; what holds against a look-alike is the exact comparison and the cluster's authorization of the exact name. The residual stays, and is larger than "any person who holds the right": a compromised server can attest **any username**, which the webhook does not check exists or belongs to the groups it carries, together with a group that holds `approve`. It therefore also chooses a name that is not the owner or the submitter, so the independence and four-eyes rules are bounded by the server's honesty. The wildcard check removes only the cheapest escalation (acting as an administrator); closing the rest needs the identity verified against something the server cannot forge (for example the aggregator's signed request headers), which is not available to the webhook today. It stays in the threat model. The evidence reference of a reconciliation is held to the same validator at the endpoints, the standalone handler and the status admission of a human reconciliation, so it is the same rule whichever path it arrives by. | T-0462 |
| OD-7w | What bounds the platform records a person can cause, and what does the webhook's own log hold? | **Proposed 2026-12-11, implemented in T-0462 (slice 6 review fix), awaiting the owners' confirmation:** (1) a call is counted just before it would be recorded in the audit log, against the person's budget on that approval per kind of call (5 per ten minutes) and the approval's budget across everyone (30 per ten minutes); over either the answer is `429` with `Retry-After` (what is left of the window that blocked the call), and nothing is recorded or written (it fails closed and does not track whether earlier calls succeeded). What is bounded is what is recorded: a call that then certainly wrote nothing (the sink deduplicated an identical refusal, the entry was refused before any write, or the store answered outright that it did not take the request) gives its place back, so an outage does not lock approvers out when it ends; a write of unknown outcome (a cancelled context, a timeout, a reset, a `500`) keeps its place. Keys are the approval and the username, never the UID, the version or the channel, and the bound is shared by the bearer-token and the delegated endpoints. A call that is not recorded spends none. The refusal limiter's key also drops the UID. The bound is per webhook replica and in memory, so replicas multiply it and a restart resets it; a bound that holds across replicas would need shared state. The counters for people and for approvals are kept apart so a flood of people cannot evict an approval's (it would take more distinct approvals than the 4096 held, each of which exists). The alternative, a limit only on the person, leaves a server that can name any person with a new budget per name. (2) One line per call, from all four endpoints, in the webhook's own log: endpoint, channel, status, the kind of refusal and why, the approval's names (only after the shared rules accepted them), the remote address, a request id and, for a failure, its cause, which `actionrules.Error` now carries for the log and never shows (for an authorization that could not be answered, the adapter keeps what the API server or the authorizer said, cut short and with the caller's username, UID, groups and extra attribute values replaced; it used to replace it with a fixed sentence); it never carries the person, the token, the groups or the body. It is sampled with the rest of the controller's logs by the production logger, which bounds a flood. The alternative, also recording refused authorizations in the platform audit log, is declined for the reason in OD-7t. | T-0462 |

## Owner decisions and review history

**2026-12-03: OD-7a.** The workspace user decided to build the aggregated API. The
question was whether the platform needs both per-person isolation inside a namespace and
certificate parity on runtime-approval decisions, and whether the owners will run another
always-on component. They answered yes to all three, which is the condition under which
this design is the right one; alternative E (isolation) or H (parity) would have been
lighter for one goal, but neither solves both. Review of OD-7a added decision 11 (an
unavailable `APIService` affects the whole cluster), where state lives (decision 4),
retention (decision 9), the configured common name (decision 2) and alternative H.

**2026-12-04: OD-7b to OD-7i.** The workspace user confirmed OD-7b to OD-7g as
recommended and accepted OD-7h and OD-7i, after a review that added: failing closed on an
absent request-header CA (verified on a default API server, whose
`extension-apiserver-authentication` ConfigMap then holds only `client-ca-file`); using
the Kubernetes library; a narrow admission rule instead of the controller exemption; the
single-group catalog; chat and automation migration; and `TokenReview` retirement by
criteria.

**2026-12-04: full review of the ADR (this revision).** The review checked the text
against the code and against Kubernetes and industry practice, and found gaps that the
earlier reviews had not. Two contradicted the ADR's own decisions:
- *Approvals.* Decision 5 said the server holds no Secrets, yet recording a human decision
  validates the binding key, which is in a Secret, and admission accepts human decisions
  from one designated account. The server now delegates to the webhook (OD-7k).
- *Audit.* Decision 8 had the server write audit entries, yet audit ConfigMaps are
  creatable only by the webhook's account, and decision 5 said the server held one
  permission. The webhook now writes the entry (OD-7l).

The others: conversation memory shared by id (gap 3 of the context, OD-7m); cancel had no
mechanism (OD-7j); the API contract was unspecified, including names, idempotency,
existence disclosure, projection, errors and OpenAPI (decision 12, OD-7n); serving
certificate and `caBundle` automation, the bindings the library needs, least-privilege
RBAC scoped to namespaces, `APIService` priority and the kube-apiserver's network path
(decision 13); observability and log hygiene (decision 14); disabling every other
authentication method (decision 2); passing UID and extra to every review (decision 2);
and the platform's control-plane connectivity in the platform gate (decision 11).

**2026-12-04: OD-7j to OD-7n.** The workspace user confirmed all five as recommended. The ADR stays Proposed until the security review and the platform gate (decision 11) are done.

**2026-12-04: security review of this ADR.** The review read the design against the code
and found no critical issue and a verdict of approve with conditions. It found three
places where the ADR contradicted the code, all now corrected in the text:
- *Self-approval and the issuer (high).* The independence rule compares the pair (issuer,
  subject), and initiators are recorded with the issuer `kubernetes.io/tokenreview`. A
  distinct issuer for the action channel would have made the pair never match. The issuer
  now stays and the channel is a separate field (decision 5).
- *Audit (medium).* The webhook's audit path names the creating account and never reads
  the owner annotation, and the decision and reconciliation handlers write no audit entry
  of their own. The ADR had said it already did. Decision 8 now states this is new work.
- *Conversation id (medium).* The derivation had no framing, so owner and id strings could
  collide across owners, and the hash is not secret. Decision 4 now specifies
  length-prefixed encoding, a restricted charset and a reserved prefix.
Also added: the delegated endpoint's trust (CA without the key, audience-bound token,
forbidden subject), the full spec constraint on the narrow admission rule and UID
comparison, `409` for an already-decided approval, refusing `dryRun`, a stable CA issuer
so a renewal does not change the trust anchor, a separate probe and metrics listener,
cache time to live by action, the in-flight limit mechanism, the supply-chain note, the
agent-raised-approval case (OD-7o, decided the same day: allowed by default, with an opt-in
`requireIndependentApprover` and a `selfApproved` record), more threat-model rows, and a platform gate split
into the part that blocks acceptance and the part that blocks T-0462.

**2026-12-04: platform gate evidence.** A read-only probe of AKS 1.35.9 (server-side
dry-run, nothing persisted) showed an empty `requestheader-allowed-names`, a request-header
CA separate from the client CA, and `metrics-server` holding the reader and
auth-delegator bindings, with dry-runs of the chart's three cluster objects admitted.
A second run deployed a throwaway prototype on `k8s.io/apiserver` v0.36.0 with
request-header authentication only, and removed it afterwards. It showed that the design
works on a managed cluster, and it corrected the ADR in four places: the proxy
certificate's name is `kube-aggregator`; **AKS does forward the UID** in `X-Remote-Uid`
though it does not publish the key (an earlier version of this ADR said it forwards none),
so decision 2 gained `actionAPI.uidHeader`; the effect of an outage is narrower than the
ADR had said (namespace deletion stalls and per-group discovery returns an error, but
`kubectl api-resources` was unaffected); and the library never refuses to start and keeps
trusting a deleted ConfigMap, which a unit test on v0.36.0 confirmed, so the server's own
refusals and ConfigMap re-check are required. Decision 11 is a support matrix, and the
acceptance condition "the end-to-end test of the server", which could not exist before
acceptance, was replaced by this spike.

**2026-12-05: review of the pull request.** Seven findings from the pull-request review
were checked against the text, the code they cite and, for the fifth, the AKS cluster;
all seven were valid and are folded in. (1) A pinned common name does not make a shared
client CA safe: the ADR refused that case only without a pin, although a pin is equally
easy to request from the same CA. Decision 2 now refuses equal CAs always. (2) The
conversation id ignored the UID, so a recreated service account derived its predecessor's
id; the UID is now part of the derivation. (3) An empty `conversationID` hashed to one
shared key; an empty id now stays empty, so the runtime keeps no history. (4) "In both
lists" rejected every name on AKS, whose published list is empty; decision 2 now states
the rule exactly (the library's own rule is that an empty list allows any name). (5) The
client chose its path by reading the `APIService`, which least-privilege clients cannot do;
it now reads root discovery, verified on AKS 1.35.9 to need no rights and to tell an
absent group (`404` for the group) from an unavailable one (`503` on its version).
(6) The in-flight count missed queued instances; it now counts every non-terminal phase,
including unset and `Pending`. (7) A handler cannot tell a new decision from an existing
one or enforce the version precondition, because the store returns a decided approval
before checking the version; the shared decision function now enforces both in the one
write and reports whether it applied the decision, which also corrects the existing
endpoint.

## Consequences
- A person can chat and approve with the least privilege, with the same outcome for
  certificates and tokens, and without reading anyone else's result or conversation.
- The platform gains an always-on, security-sensitive component: an `APIService`, a
  server with replicas and a disruption budget, a service account, a serving
  certificate, monitoring, and its tests. Its availability is now part of how people use
  Kognition, and while it is down, namespace deletion and API discovery degrade across
  the cluster, not only for Kognition (decision 11).
- The approval and invocation rules must live in one package that two entry points use.
  That is a refactor of the admission code before the server can be written.
- The webhook gains one internal endpoint, restricted to the action server, and one
  decision function that both its endpoints call. The writer authority and the binding
  keys stay where they were.
- The shared proxy certificate stays a property of the cluster. The ADR says what it
  allows and does not pretend to remove it.
- `kognition-chat` changes meaning. The release notes say that holders lose direct read
  and creation of instances and gain the action resources, and `kognition-invoker` exists
  for automation.
- Cancelling an invocation, listing your own invocations and streaming are not in v1.

## Alternatives considered

| Option | Why not |
| --- | --- |
| A. Status quo (option C of ADR-0031) | Cheap and accepted for now, but no isolation between people and no certificate parity on the decision endpoints. Declined with OD-7a: the owners need both. |
| B. A controller-hosted HTTP endpoint using `TokenReview` and `SubjectAccessReview` | `TokenReview` cannot authenticate a client certificate, so certificate principals are refused; also a new endpoint to secure. |
| C. A webhook or CEL authorizer that reads label selectors (KEP-4601) | Needs an authorization configuration on the API server, which managed services do not offer customers; moves policy out of RBAC. |
| D. Impersonation by a proxy | Gives the proxy the power to act as anyone. Excluded by [ADR-0032](0032-hosted-studio-identity.md) until constrained impersonation is stable. |
| E. A per-instance Role and RoleBinding granting the creator `get` on that instance only | Needs no new server and keeps native RBAC and audit, but creates two RBAC objects per conversation (etcd load, a cache refreshed on every change), the caller cannot read the result until the controller has created them, cleanup must never leak a grant, it gives the controller its first RBAC-writing permission (bounded by escalation prevention to what it already holds, but able to grant that power to any identity), the creator has to be stamped by admission because a client-set label is not trustworthy, a person can read only by name, and it does not touch certificate parity on the decision endpoints. Declined with OD-7a: the owners need both isolation and parity. |
| F. Put the action resources in the `kognition.dev` group | Overlaps the CRDs. A separate group is how KubeVirt avoids it. |
| G. Aggregate through a generic service mesh or API gateway | Moves authentication outside Kubernetes' own flow and loses `SubjectAccessReview` for the caller. |
| H. A decision-request resource: a runtime-approval decision becomes an admission-validated `create` of a CRD, as a workflow-gate `ApprovalDecision` already is | Would give certificate parity with no new server. Not chosen because it solves only parity, and it changes the runtime-approval writer authority (a dedicated account records the human actor evidence, `docs/security.md`), a design that has been security reviewed and would need its own review. Not evaluated further because OD-7a was decided for the aggregated API. |
| I. The action server records approval decisions itself, with the binding keys, as a second designated writer | Puts the binding key in a second component and changes the single-writer design that was security reviewed. Delegating to the webhook keeps both where they are, at the cost of one internal hop and the residual in the threat model. |
| J. The action server forwards the caller's bearer token to the webhook, which authenticates it with `TokenReview` | Reintroduces the certificate gap this ADR exists to close, and moves a credential between components. |
| K. Scope conversation ids in the agent runtime instead of in the server | Closes the gap for the CRD path too, which is attractive, but changes the runtime's contract and every caller; a runtime change is a separate decision. This ADR scopes ids where it controls the caller (decision 4) and leaves the runtime alone. |

## Out of scope

Streaming and long-lived sessions; cancelling an invocation (OD-7j); listing a person's own
invocations (a server that filters by owner could serve it later); a shared team result;
changing the approval rules; standalone mode; the evidence API of ADR-0033; and hosted
Studio sign-in ([ADR-0032](0032-hosted-studio-identity.md)), which would call this API with
the person's own token.

## References

- [Kubernetes: Configure the aggregation layer][k8s-agg]
- [Kubernetes: Set up an extension API server][k8s-ext]
- [Kubernetes: APIService reference][k8s-apisvc]
- [KubeVirt: API access control][kubevirt]
- [KEP-4601: Authorize with selectors](https://www.kubernetes.dev/resources/keps/4601/)
- [Amazon EKS: Configuring control plane egress routing][eks-egress]
- [IETF draft: The Idempotency-Key HTTP header field][idem] (an Internet-Draft, cited as current practice, not as a standard)
- Self-approval precedents (OD-7o): [GitHub: deployments and environments][gh-env] ("Prevent self-review", opt-in), [GitLab: merge request approval settings][gl-mr] (author cannot approve by default), [Azure Pipelines: approvals][az-appr] (configurable per check), [NIST SP 800-53 AC-5][nist-ac5] (separation of duties)
- Who may approve, and whether machine identities may (OD-7q, 2026-12-14): [Kubernetes: certificate signing requests](https://kubernetes.io/docs/reference/access-authn-authz/certificate-signing-requests/) (approval is the `approve` verb on a signer, held by the controller manager and cert-manager), [Kubernetes: RBAC good practices](https://kubernetes.io/docs/concepts/security/rbac-good-practices/) (`escalate`, `bind`, `impersonate` and CSR `approve` as privilege-escalation paths), [Argo CD: RBAC](https://argo-cd.readthedocs.io/en/stable/operator-manual/rbac/) and [projects](https://argo-cd.readthedocs.io/en/stable/user-guide/projects/) (project roles bound to tokens), [Argo Workflows: server auth modes](https://github.com/argoproj/argo-workflows/blob/main/docs/argo-server-auth-mode.md) (`client` versus `header`), [Tekton manual approval gate](https://github.com/openshift-pipelines/manual-approval-gate), [Spinnaker manual judgment](https://github.com/spinnaker/orca/blob/master/orca-echo/src/main/java/com/netflix/spinnaker/orca/echo/util/ManualJudgmentAuthorization.java), [GitHub: custom deployment protection rules](https://docs.github.com/en/actions/how-tos/deploy/configure-and-manage-deployments/create-custom-protection-rules)
- [ADR-0031](0031-kubernetes-human-access-control.md), [ADR-0032](0032-hosted-studio-identity.md),
  [ADR-0033](0033-auditor-access-to-evidence.md), [ADR-0034](0034-standalone-client-identity-authorization.md)
- [Security guide](../security.md): RuntimeApproval Writer Authority; Resource Webhook Audit Creation

[k8s-agg]: https://kubernetes.io/docs/tasks/extend-kubernetes/configure-aggregation-layer/
[k8s-ext]: https://kubernetes.io/docs/tasks/extend-kubernetes/setup-extension-api-server/
[k8s-apisvc]: https://kubernetes.io/docs/reference/kubernetes-api/apiregistration/api-service-v1/
[kubevirt]: https://kubevirt.io/2018/KubeVirt-API-Access-Control.html
[eks-egress]: https://docs.aws.amazon.com/eks/latest/userguide/control-plane-egress.html
[idem]: https://datatracker.ietf.org/doc/draft-ietf-httpapi-idempotency-key-header/
[gh-env]: https://docs.github.com/actions/reference/workflows-and-actions/deployments-and-environments
[gl-mr]: https://docs.gitlab.com/user/project/merge_requests/approvals/settings/
[az-appr]: https://learn.microsoft.com/en-us/azure/devops/pipelines/process/approvals?view=azure-devops
[nist-ac5]: https://csrc.nist.gov/projects/cprt/catalog#/cprt/framework/version/SP_800_53_5_1_1/home?element=AC-05
