# ADR-0035: An aggregated action API for end-user invocation and approval

- Status: Proposed.
- Date: 2026-12-02.
- Scope: How a person with a least-privilege role invokes an Agent and decides an
  approval in Kubernetes mode without being able to read other people's results, and
  with the same outcome whether they authenticate with a bearer token or a client
  certificate. It covers the actions `invoke`, `approve`, `reject` and `cancel`. It
  does not change what an Agent does, the approval rules themselves, standalone mode
  or hosted Studio sign-in.
- Resolves: the long-term answer to OD-1 in [ADR-0031](0031-kubernetes-human-access-control.md)
  (option D) and task T-0461 of US-0121.
- Requirements: FR-0416 and FR-0414 in [PROJECT.md](../../PROJECT.md). Story and tasks:
  US-0121, T-0461, T-0462 in [BACKLOG.md](../../BACKLOG.md).
- Builds on: [ADR-0031](0031-kubernetes-human-access-control.md) (Kubernetes RBAC is
  the source of truth; chat ships as option C with namespace-wide visibility accepted)
  and [ADR-0033](0033-auditor-access-to-evidence.md) (whose fallback, an aggregated
  evidence API, would share this server).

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
`resourceNames` ([KubeVirt access control][kubevirt]).

## Decision

1. **Add an aggregated API server for actions, in its own API group,
   `actions.kognition.dev`.** A separate group avoids any overlap with the CRDs in
   `kognition.dev`, as KubeVirt does. Each action is a create on a namespaced resource
   of that group, so RBAC, `resourceNames` and `SubjectAccessReview` apply unchanged:

   | Action | Resource (verb `create`) | Also required |
   | --- | --- | --- |
   | invoke | `agentinvocations` | `invoke` on the named Agent in `kognition.dev` |
   | approve, reject a runtime approval | `runtimeapprovaldecisions` | `approve` or `reject` on `runtimeapprovals/decision`, and the existing independence rules |
   | reconcile a runtime approval | `runtimeapprovalreconciliations` | `reconcile` on `runtimeapprovals/reconcile` |
   | cancel | `invocationcancellations` | the caller must own the invocation, or hold `cancel` on it |

   Workflow-gate votes stay `ApprovalDecision` creates: they already work for both
   credential types and need no new path. Reads of a result are `get` on
   `agentinvocations/{name}`, and the server returns it only to the caller who created
   it (decision 4). The catalog gains an access class `action` for these kinds, and the
   roles are rebuilt on them (decision 7).

2. **Authenticate only what the kube-apiserver proxied, and fail closed.** The server
   verifies the client certificate against the request-header CA from
   `extension-apiserver-authentication` and checks the common name against the
   published allowed names before it reads any `X-Remote-*` header. It refuses to start
   when the allowed-name list is empty unless an explicit setting says it is accepted,
   and it ignores identity headers on any connection that did not present a verified
   certificate. It never accepts a bearer token, a client certificate or a header from
   a client in place of this, so there is exactly one way in.

3. **Authorize every action by a `SubjectAccessReview` for the caller, with the same
   rules the CRD path enforces.** The server asks the kube-apiserver whether the caller
   may do what the table lists. The rules that live in admission today (`invoke` on the
   Agent, the approver bound to the caller, independent approval, expiry) are moved into
   a package that both the webhook and this server call, because the kube-apiserver's
   admission does not run for an aggregated request (step 5 above). A test runs the same
   cases through both paths and requires the same answer.

4. **A result belongs to the person who asked for it.** The server records the caller's
   exact authenticated username on the invocation and returns the result only to that
   username, after the `SubjectAccessReview`. Group membership does not confer
   ownership. A holder of `kognition-run-viewer` or `kognition-auditor` keeps reading
   instances as before, which is their purpose; `kognition-chat` no longer holds `get`
   on `agentinstances`. Because ownership is a string, the cluster's usernames must be
   unique across issuers. The server cannot see the kube-apiserver's authentication
   configuration and so cannot check this; identity-provider integration is the
   operator's responsibility (ADR-0031), and the guide states the requirement: set a
   username prefix, as Kubernetes' own OIDC configuration expects.

5. **The server acts for the caller and never more.** It creates the `AgentInstance` as
   its own service account, which holds only that permission, after decisions 2 and 3
   passed, and it never forwards the caller's credential or widens what the caller may
   do. It holds no `impersonate`, `bind` or `escalate` and no access to Secrets, and
   the chart asserts that.

6. **Failure is closed and visible.** If the server is down, an action fails with the
   aggregator's `503`; there is no fallback to the unscoped CRD path. The CRD path
   keeps working for people who hold its roles. The server runs with at least two
   replicas, a disruption budget, readiness tied to its ability to reach the
   kube-apiserver and the ConfigMap, and the chart reports the `APIService`
   `Available` condition. `insecureSkipTLSVerify` is not used; the chart sets the
   `caBundle`.

7. **Roles.** `kognition-chat` is rebuilt to hold `create` on `agentinvocations` and
   `get` on its own results, `invoke` on Agents, and nothing on `agentinstances`.
   `kognition-approver` gains `create` on `runtimeapprovaldecisions` beside its existing
   `approve` and `reject` verbs, and `kognition-operator` gains `create` on
   `runtimeapprovalreconciliations` beside `reconcile`. The existing endpoints and the
   CRD path stay, so nothing that works today stops working, and the CRD path remains
   the supported route for automation. Retiring the `TokenReview` endpoints is a later
   decision (OD-7g).

8. **Every action is audited twice, by the platform and by the cluster.** The server
   writes an audit entry before it acts, with the caller's username and the action,
   through the existing write-ahead audit path (ADR-0033's ledger). The kube-apiserver
   records the request as received in its own audit log where one exists. T-0462
   confirms on a real cluster that the second record names the caller, instead of
   assuming it.

9. **Limits.** The server enforces a request size, a per-caller rate and concurrency
   limit, and a timeout, and v1 is request and response with polling: no streaming. A
   result is retained for a configured window and deleted after it.

10. **Shares nothing it does not need.** The server may later host ADR-0033's evidence
    API as a second group in the same binary if that fallback is ever taken; this ADR
    does not require it and adds no code for it.

**Acceptance (extends TC-0409 and TC-0410).** On a real cluster, for a client-certificate
principal and a ServiceAccount-token principal alike:

- an action is allowed or refused exactly as the table says, including with
  `resourceNames` scoping, and the two credential types never differ;
- a person invokes an Agent they hold `invoke` on and reads their own result; another
  holder of `kognition-chat` in the same namespace cannot read it, by name or by list;
  a wrong Agent or a wrong namespace is refused;
- a request that reaches the server directly, without the aggregator's certificate, with
  a certificate from another CA, or with a common name that is not allowed, is refused
  even when it carries valid-looking identity headers;
- the server refuses to start with an empty allowed-name list unless explicitly told
  otherwise;
- the same cases give the same answer through the webhook and through the server, and a
  runtime approval decided through the old endpoint and through the action API is
  recorded identically;
- with the server stopped, actions fail closed and the CRD path is unaffected;
- an approval cannot be made by its submitter where independence is required;
- the audit entry names the caller, and the kube-apiserver audit record is checked;
- the server's service account holds no `impersonate`, `bind`, `escalate` or Secrets
  access.

## Threat model

Assets: the content of invocations and results; the decision on an approval; the
authority that an invocation runs with.

Actors: a legitimate holder of `kognition-chat`; another such holder trying to read
someone else's result; a user with no role; a workload in the cluster that can reach
the server's Service; an operator or tool that holds the kube-apiserver's proxy client
certificate and key; a compromised extension API server in the same cluster.

| Threat | Mitigation | Residual |
| --- | --- | --- |
| A client forges `X-Remote-User` to act as someone else (spoofing) | The server reads identity headers only from a connection with a verified aggregator certificate (decision 2); no other credential is accepted | None for a client without the aggregator's key |
| A workload in the cluster calls the Service directly | Same: no verified certificate, no identity. A NetworkPolicy narrows who can connect, but the kube-apiserver's address is not stable on managed clusters, so the certificate is the control | Reachability alone gives nothing |
| The empty allowed-name setting accepts any common name | The server refuses to start with it unless explicitly accepted (decision 2) | An operator who accepts it widens trust knowingly |
| **The aggregator uses one client certificate for every extension server** (a holder of its key, or another extension server that obtained it, can present any identity to us) | Authorization is still a `SubjectAccessReview` for the claimed user, so a forged caller can do only what that user could already do; the key is the kube-apiserver's own and has the same standing as the kube-apiserver | Accepted and stated: an attacker with that key can act as any user toward every extension server. This is a property of the Kubernetes aggregation layer, not of this design |
| One holder reads another's result (information disclosure) | Ownership by exact username, checked on every read (decision 4); `kognition-chat` has no `get` on instances | Platform roles that read instances by design (`run-viewer`, `auditor`, administrators) still can |
| Two issuers present the same username and share results | The guide requires a username prefix; the server cannot see the cluster's authentication configuration, so it cannot check | If the operator does not set one, those two people are the same person to us. This is the operator's integration responsibility |
| An action bypasses the checks that admission applies to the CRD path (elevation) | The rules are one shared package, and a parity test runs both paths (decision 3) | A new rule added to only one path is caught by the parity test, not by the compiler |
| The server is used as a confused deputy to run something the caller may not | The `invoke` check by `SubjectAccessReview` happens before the instance is created; the server never forwards the caller's credential or widens it (decision 5) | None identified |
| The server's own account is stolen | It holds one permission, no `impersonate`, `bind`, `escalate` or Secrets (decision 5), and the chart asserts it | Bounded to creating instances |
| The server is unavailable (denial of service) | Closed failure, replicas and a disruption budget, `APIService` condition reported (decision 6); the CRD path is unaffected | Actions through this path are down for the duration |
| A caller floods the server | Size, rate, concurrency and time limits per caller (decision 9) | Limits are per replica unless a shared limiter is added |
| A forged or replayed approval | Approval needs `approve` or `reject`, the independence rule and expiry, all by the shared package; the action is a single create the API server has already authenticated and authorized | A bearer token stolen from its owner is the owner |
| An action leaves no trace | Write-ahead audit entry (decision 8) plus the kube-apiserver's record, verified by a test | Where a managed platform does not export reads or the audit policy omits the request, only the platform's entry exists; the guide says so |
| The aggregated API conflicts with a CRD | Separate group (decision 1) | None |
| Version skew between the server, the CRDs and the chart | The server and the chart ship together; the server checks the CRD version it needs at start and reports not-ready | A mixed rollout can briefly refuse actions |

## Open decisions

| ID | Question | Proposed default | Blocks |
| --- | --- | --- | --- |
| OD-7a | Build the aggregated API (this ADR), or grant each caller access to their own instance with a per-instance Role and RoleBinding created by the controller (alternative E)? | The aggregated API, because it also gives certificate parity on the decision endpoints and a single place for limits and audit. E is the lighter choice if isolation is the only goal; the owners should pick E if they will not run another always-on component. | T-0462 |
| OD-7b | The API group name. | `actions.kognition.dev`, separate from `kognition.dev`. | T-0462 |
| OD-7c | Refuse to start with an empty allowed-name list? | Yes, with an explicit opt-out. | T-0462 |
| OD-7d | Owner semantics: exact username only, or username or any group the owner shares? | Exact username only; a team result is a shared namespace. | T-0462 |
| OD-7e | Streaming in v1? | No: request, response and polling. Revisit with a measured need. | T-0462 |
| OD-7f | Remove `get agentinstances` from `kognition-chat` when this ships? | Yes. Holding it defeats the isolation. | T-0462 |
| OD-7g | Retire the `TokenReview` runtime-approval endpoints once the action API ships? | Keep them for one release, document that certificates use the action API, then decide with usage evidence. | T-0462 |

## Consequences

- A person can chat and approve with the least privilege, with the same outcome for
  certificates and tokens, and without reading anyone else's result.
- The platform gains an always-on, security-sensitive component: an `APIService`, a
  server with replicas and a disruption budget, a service account, a certificate
  bundle, and its tests. Its availability is now part of how people use Kognition.
- The approval and invocation rules must live in one package that two entry points use.
  That is a refactor of the admission code before the server can be written.
- The shared proxy certificate stays a property of the cluster. The ADR says what it
  allows and does not pretend to remove it.
- `kognition-chat` changes meaning. The release notes say that holders lose direct read
  of instances and gain the action resources.

## Alternatives considered

| Option | Why not |
| --- | --- |
| A. Status quo (option C of ADR-0031) | Cheap and accepted for now, but no isolation between people and no certificate parity on the decision endpoints. Remains the answer if the owners decline OD-7a. |
| B. A controller-hosted HTTP endpoint using `TokenReview` and `SubjectAccessReview` | `TokenReview` cannot authenticate a client certificate, so certificate principals are refused; also a new endpoint to secure. |
| C. A webhook or CEL authorizer that reads label selectors (KEP-4601) | Needs an authorization configuration on the API server, which managed services do not offer customers; moves policy out of RBAC. |
| D. Impersonation by a proxy | Gives the proxy the power to act as anyone. Excluded by [ADR-0032](0032-hosted-studio-identity.md) until constrained impersonation is stable. |
| E. A per-instance Role and RoleBinding granting the creator `get` on that instance only | Needs no new server and keeps native RBAC and audit, but creates two RBAC objects per conversation (etcd load, a cache refreshed on every change), the caller cannot read the result until the controller has created them, cleanup must never leak a grant, and it does not touch certificate parity on the decision endpoints. A reasonable fallback; see OD-7a. |
| F. Put the action resources in the `kognition.dev` group | Overlaps the CRDs. A separate group is how KubeVirt avoids it. |
| G. Aggregate through a generic service mesh or API gateway | Moves authentication outside Kubernetes' own flow and loses `SubjectAccessReview` for the caller. |

## Out of scope

Streaming and long-lived sessions; a shared team result; changing the approval rules;
standalone mode; the evidence API of ADR-0033; and hosted Studio sign-in
([ADR-0032](0032-hosted-studio-identity.md)), which would call this API with the
person's own token.

## References

- [Kubernetes: Configure the aggregation layer][k8s-agg]
- [Kubernetes: Set up an extension API server](https://kubernetes.io/docs/tasks/extend-kubernetes/setup-extension-api-server/)
- [KubeVirt: API access control][kubevirt]
- [KEP-4601: Authorize with selectors](https://www.kubernetes.dev/resources/keps/4601/)
- [ADR-0031](0031-kubernetes-human-access-control.md), [ADR-0032](0032-hosted-studio-identity.md),
  [ADR-0033](0033-auditor-access-to-evidence.md), [ADR-0034](0034-standalone-client-identity-authorization.md)

[k8s-agg]: https://kubernetes.io/docs/tasks/extend-kubernetes/configure-aggregation-layer/
[kubevirt]: https://kubevirt.io/2018/KubeVirt-API-Access-Control.html
