# ADR-0035: An aggregated action API for end-user invocation and approval

- Status: Proposed. The owners decided OD-7a on 2026-12-03 and confirmed OD-7b to OD-7i
  on 2026-12-04 (see the two owner sections below). The security review and the platform
  gate in decision 11 are still pending; the ADR is not accepted until they are done.
- Date: 2026-12-02. Amended 2026-12-03 (OD-7a) and 2026-12-04 (confirmations).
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
   published allowed names before it reads any `X-Remote-*` header. It uses the
   Kubernetes library for this (`k8s.io/apiserver` delegated authentication, already a
   dependency of the module) and does not reimplement request-header authentication;
   the code this ADR adds is only the refusals below. It refuses to start, and reports
   not-ready, in each of these cases, and says which:
   - the ConfigMap has no `requestheader-client-ca-file`. This is the state of an API
     server started without the `--requestheader-*` flags, which was verified on a
     default API server: the aggregation layer is off, and a server that carried on
     would have nothing to authenticate against;
   - the allowed-name list is empty, unless an explicit setting says it is accepted.
   It ignores identity headers on any connection that did not present a verified
   certificate. The operator may configure the expected common names (the chart value
   `actionAPI.aggregatorCommonNames`, for example `front-proxy-client`); when set, the
   server requires the certificate's name to be in both lists. That is the way to run
   on a platform that publishes an empty list without accepting any name. What each
   target platform publishes is a verification gate for T-0462 (decision 11), not an
   assumption. It never accepts a bearer token, a client certificate or a header from
   a client in place of this, so there is exactly one way in.

3. **Authorize every action by a `SubjectAccessReview` for the caller, with the same
   rules the CRD path enforces.** The server asks the kube-apiserver whether the caller
   may do what the table lists, through the library's delegated authorizer, which caches
   decisions, so polling a result does not become a review per poll. The rules that live
   in admission today (`invoke` on the
   Agent, the approver bound to the caller, independent approval, expiry) are moved into
   a package that both the webhook and this server call, because the kube-apiserver's
   admission does not run for an aggregated request (step 5 above). A test runs the same
   cases through both paths and requires the same answer. The access catalog today knows
   one group, `kognition.dev`, and rejects CRDs from any other; T-0462 extends it to a
   second, non-CRD group with an `action` class and the new verb `cancel`, and the roles
   stay generated from it and checked for drift, never hand-written.

4. **A result belongs to the person who asked for it.** The server records the caller's
   exact authenticated username on the invocation and returns the result only to that
   username, after the `SubjectAccessReview`. The server has no storage of its own:
   `agentinvocations` is a virtual resource backed by the `AgentInstance` it creates.
   The owner is an annotation on that instance, and a read of `agentinvocations/{name}`
   reads the instance with the server's account, compares the annotation with the
   caller, and returns a projection of the result. Admission refuses the owner
   annotation from anyone but the action server's account, as it already does for the
   execution-routing annotation, so no other holder can set or change it. The label
   `kognition.dev/created-by` is set by the client and is never used for ownership.
   Group membership does not confer
   ownership. A holder of `kognition-run-viewer` or `kognition-auditor` keeps reading
   instances as before, which is their purpose; `kognition-chat` no longer holds `get`
   on `agentinstances`. Because ownership is a string, the cluster's usernames must be
   unique across issuers and must not be reassigned to another person. The server cannot
   see the kube-apiserver's authentication configuration and so cannot check this;
   identity-provider integration is the operator's responsibility (ADR-0031), and the
   guide states two requirements: set a username prefix, as Kubernetes' own OIDC
   configuration expects, and take the username from a claim that is not reused, such as
   `sub`, not one a provider may reassign, such as `email`. Which claim is the default for
   Kognition's own servers is still open as OD-6e in
   [ADR-0034](0034-standalone-client-identity-authorization.md); until the owners settle
   it, the guide carries the requirement.

5. **The server acts for the caller and never more.** It creates the `AgentInstance` as
   its own service account, which holds only that permission, after decisions 2 and 3
   passed, and it never forwards the caller's credential or widens what the caller may
   do. It holds no `impersonate`, `bind` or `escalate` and no access to Secrets, and
   the chart asserts that.

   **Admission treats that account narrowly; it is not added to the controller's
   exemption list.** Admission requires `invoke` on the Agent for whoever creates an
   instance, so the server's account would be refused, and the only existing way past
   that check, `exemptUsernames`, skips every rule, including the routing-annotation rule.
   Instead, admission gets one rule for this account: it may create an instance only with
   the owner annotation set to a non-empty username, it may not set the routing
   annotation, and no other account may set the owner annotation. The server's own
   integrity is still the boundary, because it chooses the owner it records: an attacker
   who controls it can start any Agent in a managed namespace as any owner. That is the
   residual stated in the threat model, and it is why the server's account, image and
   deployment are in scope of the security review.

6. **Failure is closed and visible.** If the server is down, an action fails with the
   aggregator's `503`; there is no fallback to the unscoped CRD path. The CRD path
   keeps working for people who hold its roles. The server runs with at least two
   replicas, a disruption budget, readiness tied to its ability to reach the
   kube-apiserver and the ConfigMap, and the chart reports the `APIService`
   `Available` condition. `insecureSkipTLSVerify` is not used; the chart sets the
   `caBundle`.

7. **Roles and rollout.** `kognition-chat` is rebuilt to hold `create` on `agentinvocations` and
   `get` on its own results, `invoke` on Agents, and nothing on `agentinstances`.
   `kognition-approver` gains `create` on `runtimeapprovaldecisions` beside its existing
   `approve` and `reject` verbs, and `kognition-operator` gains `create` on
   `runtimeapprovalreconciliations` beside `reconcile`. The existing endpoints stay, so
   approvals that work today keep working. Chat does change: today the CLI and Studio
   chat create an `AgentInstance` and poll it with `get agentinstances`, which
   `kognition-chat` is about to lose. So:
   - The CLI and Studio move to the action API in the same change that removes the rights.
     A client chooses its path by discovering the `APIService`: when the group is not
     installed it uses the CRD path, with the namespace-wide visibility ADR-0031 accepted;
     when the group is installed but unavailable it fails, and never falls back
     (decision 6). The two cases are told apart by the `APIService`'s existence, not by
     whether a call succeeded.
   - **Automation.** Before this ADR, `kognition-chat` was the only shipped role that could
     create an instance, and the ADR said the CRD path stayed the route for automation.
     Both cannot hold once chat loses `create`. The chart therefore ships an opt-in role
     for automation (`kognition-invoker`) that holds `create` on `agentinstances` and
     `get` on `agentinstances` in the namespaces it is bound in, with admission still
     requiring `invoke` on the Agent. It is a distinct role so that granting a person chat
     never grants them read of everyone's results. Its name and scope go through the
     catalog like any other role.
   - The release notes say that `kognition-chat` holders lose direct read and creation of
     instances and gain the action resources.
   Retiring the `TokenReview` endpoints is OD-7g.

8. **Every action is audited twice, by the platform and by the cluster.** The server
   writes an audit entry before it acts, with the caller's username and the action,
   through the existing write-ahead audit path (ADR-0033's ledger). The kube-apiserver
   records the request as received in its own audit log where one exists. T-0462
   confirms on a real cluster that the second record names the caller, instead of
   assuming it.

9. **Limits.** The server enforces a request size, a per-caller rate and concurrency
   limit, and a timeout, and v1 is request and response with polling: no streaming. A
   result is retained for a configured window and deleted after it. `AgentInstance`
   has no retention today (completed instances are never removed), so this is new work
   in T-0462: the controller deletes a completed instance that carries the owner
   annotation once the window has passed. Instances created through the CRD path are
   not affected.

10. **Shares nothing it does not need.** The server may later host ADR-0033's evidence
    API as a second group in the same binary if that fallback is ever taken; this ADR
    does not require it and adds no code for it.

11. **An unavailable `APIService` affects the whole cluster, so availability is a
    requirement and not an optimization.** The namespace controller lists every
    namespaced API before it finishes deleting a namespace. While this server is
    unavailable, namespace deletion stalls with `NamespaceDeletionDiscoveryFailure`
    anywhere in the cluster, and API discovery (`kubectl api-resources`, and clients
    that discover groups) reports errors for every user, not only Kognition's. The
    mitigations are these.
    - The group exposes `create` and `get` only: no `list`, `delete` or
      `deletecollection`, and it stores nothing (decision 4), so the server never has
      content to remove. This does not avoid the discovery failure while the server is
      down; it keeps the server out of every delete.
    - At least two replicas spread across nodes or zones, a disruption budget, a
      priority class, and a rollout strategy that never drops below one ready replica.
    - Readiness fails on loss of the kube-apiserver or the ConfigMap, so the aggregator
      stops routing to a replica that cannot answer, and a rolling update never leaves
      the group without one.
    - `helm uninstall` removes the `APIService` with the server, and the install guide
      says to remove the `APIService` first if the server is being retired separately.
    - The operations guide carries the symptom, the one-line diagnosis
      (`kubectl get apiservice` and the namespace conditions) and the recovery.
    - A test stops the server on a real cluster and records what discovery and a
      namespace deletion do, so the consequence is measured and documented, not assumed.

    **Platform gate.** Before T-0462 is considered done, the guide records for AKS, EKS
    and GKE: that an `APIService` for a customer extension is supported; what
    `extension-apiserver-authentication` publishes for `requestheader-allowed-names`;
    and whether the platform's own audit log records requests proxied to an extension
    server. Where a platform publishes an empty list, the guide requires the
    configured common name from decision 2.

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
  access;
- no holder other than the server's account can set or change the owner annotation on an
  instance, and a read of an invocation whose annotation was removed or changed by
  anyone else is refused;
- with the server stopped on a real cluster, the effect on API discovery and on
  namespace deletion is recorded, and the recovery in the guide restores both;
- a completed instance is deleted once the retention window has passed, and an instance
  created through the CRD path is not;
- the server reports not-ready and refuses to serve when the request-header CA is absent
  from the ConfigMap, tested on an API server started without the `--requestheader-*`
  flags and again with them;
- the server's account can create an instance only with the owner annotation, cannot set
  the routing annotation, and no other account can set or change the owner annotation;
- a client with the `APIService` installed and unavailable fails and does not fall back to
  the CRD path, and a client with no `APIService` uses the CRD path;
- `kognition-chat` holds nothing on `agentinstances` and `kognition-invoker` holds what
  decision 7 says, both generated from the catalog with the drift check passing;
- the usage counter for the `TokenReview` endpoints exists and is labelled by credential
  type.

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
| The server's own account is stolen, or the server is compromised | It holds one permission, no `impersonate`, `bind`, `escalate` or Secrets (decision 5), and the chart asserts it. Admission lets the account create an instance only with an owner annotation and never with the routing annotation, and lets no one else set the owner | **Not merely "creating instances":** whoever controls the server can start any Agent in a managed namespace as any owner, because the server chooses the owner it records and the `invoke` check is made by the server, not by admission. The server's integrity is the boundary; its account, image and deployment are in scope of the security review |
| The server is unavailable (denial of service) | Closed failure, replicas and a disruption budget, `APIService` condition reported (decision 6); the CRD path is unaffected | Actions through this path are down for the duration. **Namespace deletion and API discovery degrade cluster-wide until it is back** (decision 11); mitigated by availability requirements, measured by a test and documented, not removed |
| A caller floods the server | Size, rate, concurrency and time limits per caller (decision 9) | Limits are per replica unless a shared limiter is added |
| A forged or replayed approval | Approval needs `approve` or `reject`, the independence rule and expiry, all by the shared package; the action is a single create the API server has already authenticated and authorized | A bearer token stolen from its owner is the owner |
| An action leaves no trace | Write-ahead audit entry (decision 8) plus the kube-apiserver's record, verified by a test | Where a managed platform does not export reads or the audit policy omits the request, only the platform's entry exists; the guide says so |
| The aggregated API conflicts with a CRD | Separate group (decision 1) | None |
| Version skew between the server, the CRDs and the chart | The server and the chart ship together; the server checks the CRD version it needs at start and reports not-ready | A mixed rollout can briefly refuse actions |

## Open decisions

| ID | Question | Proposed default | Blocks |
| --- | --- | --- | --- |
| OD-7a | Build the aggregated API (this ADR), or grant each caller access to their own instance with a per-instance Role and RoleBinding created by the controller (alternative E)? | **Decided 2026-12-03: build the aggregated API.** See "Owner decision on OD-7a" below. | T-0462 |
| OD-7b | The API group name. | **Confirmed 2026-12-04:** `actions.kognition.dev`, separate from `kognition.dev`. | T-0462 |
| OD-7c | Refuse to start with an empty allowed-name list? | **Confirmed 2026-12-04:** yes, with an explicit opt-out; extended to refuse when the request-header CA is absent (decision 2). | T-0462 |
| OD-7d | Owner semantics: exact username only, or username or any group the owner shares? | **Confirmed 2026-12-04:** exact username only; a team result is a shared namespace. The guide requires a username prefix and a non-reused claim (decision 4); OD-6e stays open in ADR-0034. | T-0462 |
| OD-7e | Streaming in v1? | **Confirmed 2026-12-04:** no: request, response and polling, with cached authorization and a per-caller rate limit (decisions 3 and 9). Revisit with a measured need. | T-0462 |
| OD-7f | Remove `get agentinstances` from `kognition-chat` when this ships? | **Confirmed 2026-12-04:** yes, and `create` with it, in the same change that moves the CLI and Studio to the action API, chosen by discovery of the `APIService` (decision 7). | T-0462 |
| OD-7g | Retire the `TokenReview` runtime-approval endpoints once the action API ships? | **Confirmed 2026-12-04, as amended:** retire by criteria, not by release count. The endpoints stay until the certificate-parity test passes on a real cluster, the CLI and Studio use the action API, and a usage counter by credential type (added in T-0462; nothing in the repository calls the endpoints today and they have no metrics) has stayed at zero for a period the owners set. | T-0462 |
| OD-7h | How does automation create instances once `kognition-chat` loses `create`? | **Confirmed 2026-12-04:** an opt-in `kognition-invoker` role, distinct from chat (decision 7). | T-0462 |
| OD-7i | How does admission treat the action server's account? | **Confirmed 2026-12-04:** a narrow rule, not the controller's exemption (decision 5). | T-0462 |

## Owner decision on OD-7a

**Decided by the workspace user on 2026-12-03: build the aggregated API.** The question
was whether the platform needs both per-person isolation inside a namespace and
certificate parity on runtime-approval decisions, and whether the owners will run
another always-on component. The owners answered yes to all three, which is the
condition under which this design is the right one. With only one of those goals,
alternative E (isolation) or alternative H (parity) would have been lighter; neither
solves both, and the owners need both.

This decision approves the direction and unblocks T-0462's design. It does not accept
the ADR: OD-7b to OD-7g keep their proposed defaults until the owners confirm them, and
the security review of the server, the shared rules package and the owner annotation
is still required before the server merges. These amendments came from reviewing
OD-7a, and each is a condition of implementation:

1. **Decision 11 is new.** An unavailable `APIService` stalls namespace deletion and
   degrades API discovery cluster-wide. The first draft did not say so. The mitigations,
   the measurement and the platform gate are in decision 11.
2. **Where state lives is now stated** (decision 4): the server has no storage, an
   invocation is the backing `AgentInstance`, and the owner is a protected annotation.
3. **Retention is new work** (decision 9): instances have no retention today.
4. **A configured common name** (decision 2) lets the server run on a platform that
   publishes an empty allowed-name list without accepting any name.
5. **Alternative H** was missing from the alternatives and is recorded below.

## Owner confirmation, 2026-12-04

The workspace user confirmed OD-7b to OD-7g as recommended after a review of each against
the code and the Kubernetes documentation, and accepted two decisions that review added
(OD-7h, OD-7i). The review changed the ADR in these ways, all conditions of
implementation:

1. **Fail closed on an absent aggregator CA** (decision 2). Verified on a default API
   server: `extension-apiserver-authentication` then holds only `client-ca-file`.
2. **Use the Kubernetes library** for request-header authentication and delegated,
   cached authorization (decisions 2 and 3); `k8s.io/apiserver` is already a dependency.
3. **The server's account is not exempted wholesale** from admission (decision 5), and
   the threat model no longer says its compromise is "bounded to creating instances".
4. **The catalog is single-group today** and must be extended, with roles still generated
   (decision 3).
5. **Chat and automation migration** (decision 7): clients move with the role change, and
   an opt-in role covers automation.
6. **OD-7g uses criteria and a counter**, because the endpoints have no callers in the
   repository and no metrics.
7. **Username stability** (decision 4) is a guide requirement until OD-6e is settled.

The ADR stays Proposed. Two things remain before T-0462's server merges: the security
review (the server, the shared rules package, the owner annotation and the admission
rule for the server's account), and the platform gate in decision 11.

## Consequences

- A person can chat and approve with the least privilege, with the same outcome for
  certificates and tokens, and without reading anyone else's result.
- The platform gains an always-on, security-sensitive component: an `APIService`, a
  server with replicas and a disruption budget, a service account, a certificate
  bundle, and its tests. Its availability is now part of how people use Kognition, and
  while it is down, namespace deletion and API discovery degrade across the cluster,
  not only for Kognition (decision 11).
- The approval and invocation rules must live in one package that two entry points use.
  That is a refactor of the admission code before the server can be written.
- The shared proxy certificate stays a property of the cluster. The ADR says what it
  allows and does not pretend to remove it.
- `kognition-chat` changes meaning. The release notes say that holders lose direct read
  of instances and gain the action resources.

## Alternatives considered

| Option | Why not |
| --- | --- |
| A. Status quo (option C of ADR-0031) | Cheap and accepted for now, but no isolation between people and no certificate parity on the decision endpoints. Declined with OD-7a: the owners need both. |
| B. A controller-hosted HTTP endpoint using `TokenReview` and `SubjectAccessReview` | `TokenReview` cannot authenticate a client certificate, so certificate principals are refused; also a new endpoint to secure. |
| C. A webhook or CEL authorizer that reads label selectors (KEP-4601) | Needs an authorization configuration on the API server, which managed services do not offer customers; moves policy out of RBAC. |
| D. Impersonation by a proxy | Gives the proxy the power to act as anyone. Excluded by [ADR-0032](0032-hosted-studio-identity.md) until constrained impersonation is stable. |
| E. A per-instance Role and RoleBinding granting the creator `get` on that instance only | Needs no new server and keeps native RBAC and audit, but creates two RBAC objects per conversation (etcd load, a cache refreshed on every change), the caller cannot read the result until the controller has created them, cleanup must never leak a grant, it gives the controller its first RBAC-writing permission (bounded by escalation prevention to what it already holds, but able to grant that power to any identity), the creator has to be stamped by admission because a client-set label is not trustworthy, a person can read only by name, and it does not touch certificate parity on the decision endpoints. Declined with OD-7a: the owners need both isolation and parity. |
| H. A decision-request resource: a runtime-approval decision becomes an admission-validated `create` of a CRD, as a workflow-gate `ApprovalDecision` already is | Would give certificate parity with no new server. Not chosen because it solves only parity, and it changes the runtime-approval writer authority (a dedicated account records the human actor evidence, `docs/security.md`), a design that has been security reviewed and would need its own review. Not evaluated further because OD-7a was decided for the aggregated API. |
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
