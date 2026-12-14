---
title: Action API operations
description: Install, secure, monitor and recover the aggregated action API server, and understand what its outage affects cluster-wide.
---

# Action API operations

The aggregated action API ([ADR-0035](../adr/0035-aggregated-action-api.md)) is an extra server in
the `actions.kognition.dev` group. People start Agents and decide RuntimeApprovals through it as
themselves, and the cluster's own authorization decides whether they may. The chart installs it only
when you ask (`actionAPI.enabled=true`).

> **An unavailable server affects the whole cluster.** The group is registered with an
> `APIService`. While it is unavailable, a namespace being deleted stays `Terminating`, and
> clients that read the group's discovery see an error. Pods, namespaces and the rest of the API
> keep working. Read [When the server is unavailable](#when-the-server-is-unavailable) before you
> enable it.

## Before you enable it

| Requirement | Why | Check |
| --- | --- | --- |
| `mode=kubernetes`, `webhook.enabled=true` and `webhook.failurePolicy=Fail` | The admission webhook is what stops anyone except the action server from recording who owns an invocation, and with fail-open admission a CRD writer could forge that during a webhook outage. The chart refuses to render without it, even with `webhook.allowFailOpen`. It also refuses a service account name shared with the controller or the platform. | `helm template` fails with the reason. |
| The cluster hosts aggregated APIs safely | The request-header CA must be separate from the client CA, and the platform must publish allowed names or you must pin one. | [Aggregation platform check](aggregation-platform-check.md). |
| cert-manager, or your own certificate | The serving certificate and the `caBundle` are automated so neither can go stale. | `kubectl get crd certificates.cert-manager.io`. |
| One installation per cluster | The `APIService` name and the `kognition-*` roles are cluster-wide. | |
| Two or more nodes, ideally two zones | One replica makes every restart an outage. The chart refuses fewer than two replicas and spreads them. | |

## Enable it

```yaml
actionAPI:
  enabled: true
  # When the platform publishes no allowed aggregator names (AKS today), pin the proxy's name.
  aggregatorCommonNames: [kube-aggregator]
```

Publish the image first (`deploy/aks/Publish-Images.ps1 -Image kognition-action-server`, or
`-IncludeOptional`). The server image is `kognition-action-server`; it is not part of the default
profile.

The chart then renders:

| Object | Purpose |
| --- | --- |
| Deployment, Service, PodDisruptionBudget, PriorityClass | Two replicas spread across zones and nodes. A rollout never drops below the replicas it has. A budget keeps one replica through a node drain. |
| `Issuer`, CA `Certificate`, CA `Issuer`, serving `Certificate` | The serving certificate is issued under a long-lived CA (ten years, key never rotated), so renewing the certificate does not change the CA the API server trusts. |
| `APIService` `v1alpha1.actions.kognition.dev` | Priority `2000` and `15`, an injected `caBundle`, never `insecureSkipTLSVerify`. |
| `RoleBinding` in `kube-system`, `ClusterRoleBinding` | `extension-apiserver-authentication-reader` and `system:auth-delegator`, the two bindings the Kubernetes extension-server guide describes. The second gives the server cluster-wide `create` on `tokenreviews` and `subjectaccessreviews`, and nothing else. |
| `Role` and `RoleBinding` in each managed namespace | `create`, `get` and `list` on `agentinstances`. No `watch`, `update`, `patch` or `delete` (retention deletes through the controller), no Secrets, no `RuntimeApproval`. |
| Environment on the resource webhook and the controller | The server's service account and the audience of its token, so the delegated approval endpoints exist and admission recognises the account. |

Install without cert-manager by setting `actionAPI.tls.certManager.enabled=false`,
`actionAPI.tls.existingSecret` (a `kubernetes.io/tls` Secret that serves
`<release>-kognition-action-server.<namespace>.svc`) and `actionAPI.tls.caBundle` (base64 PEM of the
CA that signed it). You own the renewal, and an expired certificate is an outage.

### Chat, the CLI and Studio

`kognitionctl chat` and Studio choose their path from root discovery (`GET /apis`), which every
authenticated person may read, so nobody needs a right on `apiservices`.

| Discovery | Chat does |
| --- | --- |
| Lists `actions.kognition.dev` | Creates an `AgentInvocation` with a fresh `clientToken` and polls it. It reads nothing else, so a person needs `kognition-chat` and `invoke` on the Agent, and no `get` on `agents` or on instances. If the server does not answer, chat fails and says so. It never reads instances instead, because that path is not scoped to the person. |
| Does not list it | Creates and reads an `AgentInstance`, as before. |
| Cannot be read | Fails with the error. It does not guess. |

The action API returns no runtime session id, so `kognitionctl chat -o json` and Studio report
`sessionID` as empty on this path. Multi-turn memory is keyed by `conversationID` (`--session` in
the CLI), which both paths honour.

The `kognition-chat` role follows `actionAPI.enabled`. While it is false, chat holds `create` and
`get` on `agentinstances` (every holder can read every chat result in the namespace, as
[access control](../concepts/access-control.md#limitations) says). When it is true, chat holds
only `create` and `get` on `agentinvocations`, and a person reads only their own results.
`kognition-invoker` is unchanged and is the role for automation that creates instances directly.

**Upgrade the CLI and Studio first.** Enabling the action API removes chat's direct rights in the
same `helm upgrade`, and a `kognitionctl` from before this change still uses the direct path. Its
chat then fails with `Forbidden`.

To check a person's right, run `kubectl auth can-i create agentinvocations.actions.kognition.dev -n <namespace>`;
`kognitionctl auth can-i` covers the Kognition resources and not this group.

### Exploring the API with kubectl

The server publishes an OpenAPI v3 document for the group, which the cluster's aggregator serves
under `/openapi/v3/apis/actions.kognition.dev/v1alpha1`. Any authenticated person can read it (the
platform's `system:discovery` role covers `/openapi/*`), and `kubectl` uses it:

```sh
kubectl explain agentinvocations.spec --api-version=actions.kognition.dev/v1alpha1
kubectl explain runtimeapprovaldecisions.spec.decision --api-version=actions.kognition.dev/v1alpha1
```

An `AgentInvocation` can also be created from a file, with `kubectl create`. The server names what it
creates, so the file may not carry a `metadata.name`:

```yaml
apiVersion: actions.kognition.dev/v1alpha1
kind: AgentInvocation
spec:
  agentRef: {name: support-bot}
  message: Summarise yesterday's incidents.
  clientToken: nightly-summary-2026-12-13
```

```sh
kubectl create -n team-a -f invocation.yaml   # prints agentinvocation.actions.kognition.dev/inv-...
kubectl get --raw "/apis/actions.kognition.dev/v1alpha1/namespaces/team-a/agentinvocations/$INVOCATION"
```

Only `create` and `get` exist on invocations, so `kubectl get agentinvocations` (a list) is refused
with `MethodNotAllowed`: the server serves no list, and a person reads only their own. `kubectl apply`
and `kubectl edit` do not work, because the API has no update. The server refuses
`--dry-run=server` (`dryRun is not supported`) and any field it does not know. Repeating a create with
the same `clientToken` prints `created` again and names the same invocation.

**When a command fails with `500` or `503`, it may still have been carried out.** The server can fail
after it wrote: it may be unable to read the webhook's answer to a decision that was recorded, or a
create may time out after it persisted. Do not assume nothing happened, and retry as the command allows:

| Command | Retrying safely |
| --- | --- |
| `AgentInvocation` | Repeat the same request with the same `clientToken`: it answers the invocation if it was made and starts it if not. Without a `clientToken` a repeat can start a second invocation, so send one. |
| `RuntimeApprovalDecision` | Read the approval (`kubectl get runtimeapprovals`), or repeat the same decision as the same person, which answers what was recorded. If the approval changed meanwhile, the answer is `409`. |
| `RuntimeApprovalReconciliation` | Read the approval first: once a reconciliation is recorded, a repeat is a `409`, because only an `Uncertain` execution can be reconciled. |

A read (`GET` of an invocation) changes nothing and can always be repeated.

### The server and the resource webhook

Approvals are recorded by the resource webhook, never by the server. The server calls the webhook's
delegated endpoints over TLS with a projected service account token that has an audience of its
own. It receives the webhook's certificate as a CA file and never its private key. The control
namespace is part of this trust boundary: anyone who can mint tokens for the server's account there
could present a token of that audience. Keep it restricted.

The webhook's certificate is a self-signed leaf, so each renewal is a new trust anchor and the
kubelet rewrites the mounted file. The server follows the file on every call. There is a short
window after a renewal when the file and the webhook disagree; approvals fail with `503` and can be
retried.

## Network policy

With `networkPolicy.enabled=true` the chart renders a policy for the server, and **refuses to render
it** unless it can prove three paths that, if blocked, look like an outage:

| Path | Values |
| --- | --- |
| The kube-apiserver reaching the serving port | `actionAPI.networkPolicy.apiServerIngressCIDRs`, `actionAPI.networkPolicy.apiServerIngressFrom` (peers), or `actionAPI.networkPolicy.ciliumApiServerIngress=true`. The kube-apiserver's address is not stable and on managed clusters is not a pod, so the chart cannot guess it. **On AKS its traffic arrives from the `konnectivity-agent` pods in `kube-system`, and the Cilium `kube-apiserver` entity alone leaves the `APIService` `FailedDiscoveryCheck` with a timeout** (verified on AKS 1.35.9). Use `apiServerIngressFrom: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: kube-system}}, podSelector: {matchLabels: {app: konnectivity-agent}}}]`. |
| The kubelet's probes | `networkPolicy.kubeletProbeIngressCIDRs` or `networkPolicy.ciliumHostProbeIngress=true`. |
| The server reaching the Kubernetes API | `networkPolicy.kubernetesApiEgressCIDRs` or `networkPolicy.ciliumApiServerEgress=true`. |

The probe and metrics port serves no authentication and is open to the kubelet and, when you enable
the ServiceMonitor, to the namespace in `actionAPI.networkPolicy.monitoringNamespaceSelector`.
Egress is DNS, the Kubernetes API and the resource webhook.

**Cilium and the installer.** The installer's activation verifies every Cilium policy in the control
namespace and refuses one it does not recognise. The server's are recognised: its probe policy, its
ingress policy (own pods, the `kube-apiserver` and `host` entities, one TCP port; refused if
broader or without the server in the same release), and its access to the Kubernetes API, which the
installation's one scoped egress policy grants by selecting the server. The native NetworkPolicy,
including `apiServerIngressFrom`, is not part of that check.

## Monitoring

All of it is opt-in under `actionAPI.monitoring`.

| Alert | Fires when | Needs |
| --- | --- | --- |
| `KognitionActionAPIUnavailable` | The kube-apiserver marks the `APIService` unavailable (`aggregator_unavailable_apiservice`). The one that matters most. | The kube-apiserver's metrics in the same Prometheus. Without them it never fires. |
| `KognitionActionAPINoReadyReplica` | No replica trusts the platform: every one is down, unscraped or unready (`kognition_action_api_platform_trusted`). | The ServiceMonitor. Not rendered without it. |
| `KognitionActionAPINotTrustingThePlatform` | Any replica cannot validate the aggregation layer, so it is not ready. It reads a state gauge because an unready replica stops receiving requests, and a counter of refusals would stop moving. The metrics `Service` publishes unready addresses so such a replica is still scraped. | The ServiceMonitor. Not rendered without it. |
| `KognitionActionAPIServerErrors` | More than 5% of requests that reach it fail with `internal` or `unavailable`, which includes a webhook that cannot be reached. | The ServiceMonitor. Not rendered without it. |
| `KognitionActionAPIServingCertificateExpiring` | The serving certificate is within seven days of expiry and has not renewed. | cert-manager's metrics. |

Audit `actions.kognition.dev` at the `Metadata` level in the kube-apiserver's audit policy. At
`Request` or `RequestResponse` the audit log stores the prompts and results.

## When the server is unavailable

**Symptom.** A namespace you deleted stays `Terminating` although it is empty, with the condition
`NamespaceDeletionDiscoveryFailure=True` and reason `DiscoveryFailed`. `kubectl get apiservice`
shows `v1alpha1.actions.kognition.dev` with `Available` `False`. Requests to the group answer `503`.
Everything outside the group, including `kubectl get pods` and the CRD path to Agents and
AgentInstances, keeps working. `kubectl explain` for the group's kinds fails too (kubectl reports that
the server has no resource type `agentinvocations`), because it works from the group's discovery and
its OpenAPI document. Measured on kind: the `APIService` reports unavailable
within seconds of the last replica stopping, and a namespace deleted after that sticks within about
six seconds; one deleted in the gap before aggregated discovery notices can still finish.

**Diagnose.**

```sh
kubectl get apiservice v1alpha1.actions.kognition.dev
kubectl get apiservice v1alpha1.actions.kognition.dev -o jsonpath='{.status.conditions[?(@.type=="Available")]}'
kubectl -n <release-namespace> get deploy,pods -l app.kubernetes.io/component=action-server
kubectl -n <release-namespace> get certificate
```

| `Available` reason | Meaning | Look at |
| --- | --- | --- |
| `FailedDiscoveryCheck` with `401` | The server refused the aggregator's name. | `actionAPI.aggregatorCommonNames`, the allowed names in `kube-system/extension-apiserver-authentication`. |
| `FailedDiscoveryCheck` with a certificate error | The `caBundle` does not match the serving certificate. | The injected `caBundle`, the leaf and the CA `Certificate`, cert-manager's logs. |
| `FailedDiscoveryCheck` with a timeout, or `MissingEndpoints` | The kube-apiserver cannot reach a ready replica. | The pods, readiness (`/readyz` reports why on the probe port), and the network policy. |
| `ServiceNotFound` | The Service is gone. | The release. |

A replica that cannot read the platform's `ConfigMap` or validate it reports not ready on purpose,
so the aggregator stops routing to it. It is not restarted, because a restart would not help.

**Recover.** Fix the cause above. If the group must stop affecting the cluster at once, delete the
`APIService`:

```sh
kubectl delete apiservice v1alpha1.actions.kognition.dev
```

Terminating namespaces then finish. A client that chooses its path from discovery then finds no
group and uses the direct path, **which `kognition-chat` no longer holds while `actionAPI.enabled`
is true**, so chat answers `Forbidden` until the chart is upgraded with `actionAPI.enabled=false`
(which removes the server and gives chat its instance rights back), or people who must keep
working are given `kognition-invoker`. While the group is listed but the server is down, chat fails
with a message that says so, and does not read instances instead. The next `helm upgrade` recreates
the `APIService`. To retire the server on its own, delete the `APIService` first and then remove the
release; `helm uninstall` removes it with the server.

## Watching the bearer-token endpoints

The webhook also serves two bearer-token endpoints that record a decision or a reconciliation for a
caller the API server authenticated with a token. They are the path a cluster administrator and a
service account use, and the one people used before the action API. They are retired by criteria and
not by a date ([ADR-0035](../adr/0035-aggregated-action-api.md), OD-7g), and one criterion is that
nobody uses them for a period the owners set. The webhook counts every call to its four approval
endpoints:

| Metric | Meaning |
| --- | --- |
| `kognition_runtime_approval_requests_total{endpoint,channel,credential,code}` | How often, and with what result. `channel` is `bearer-token` or `action-api`. `credential` is the kind of credential: `person` (an authenticated username that is not a service account, a cluster administrator included), `service-account`, `action-server` (the server relaying a person's decision), `rejected` (a credential that was not accepted) or `none` (no credential identified: none sent, a malformed request, or an authentication that could not be asked). `code` is the HTTP status. |
| `kognition_runtime_approval_last_request_timestamp_seconds{endpoint,channel,credential}` | The Unix time of the last call, with the same `channel` and `credential`. It answers "has anyone called in the last N days". |

A label never carries who the caller was, so the metrics say that someone used an endpoint and not
who; the audit log names the person for every decision and reconciliation that could change an
approval.

The webhook's pods serve metrics only when `observability.metrics.serviceMonitor.enabled` is true,
as the controller's do: then they listen on `8080`, the chart renders a `Service`
(`<release>-kognition-webhook-metrics`) and a `ServiceMonitor` (`<release>-kognition-webhook`), and the
webhook's `NetworkPolicy` admits the scrape. Without it the metrics exist and nothing can read them,
so enable it before you start the period you are measuring.

Calls that sent no credential or a rejected one, such as a scanner, are recorded too, so the
bearer-token channel is not quiet on an exposed endpoint. Judge the credentials that were accepted,
and judge them by the timestamp. The counter cannot answer "any call in the last 30 days": a series
starts at its first call, so `increase` reads that call as zero, and a pod that has been idle for
months still exposes its old total, so a test on the total reports use forever.

```promql
max_over_time(kognition_runtime_approval_last_request_timestamp_seconds{channel="bearer-token", credential=~"person|service-account"}[30d]) > time() - 30 * 24 * 3600
```

Each result is a pod, endpoint and credential kind that was called in the last 30 days, and its
value is the time of that call. **No result is the criterion.** The `max_over_time` is there so that
a pod that restarted, or one that has gone, still counts for the calls it served inside the window.
A pod that restarted forgets its own last call, so keep the metrics' retention longer than the
period. A result with `service-account` or `person` is expected for as long as a cluster
administrator or an automation decides there, and is not an error. The endpoints are not retired
today, and the criteria do not cover those callers. This query has not been run against a
Prometheus: the cluster used for verification has none.

## Certificates

The serving certificate renews on its own (valid 90 days, renewed 30 days before expiry). The CA that
signs it is valid for ten years and renews a year before expiry, **with the same key**, so a renewed
CA certificate still verifies every certificate it signed. Neither renewal changes what the
`APIService` trusts.

Rotating the CA's **key** is different, and is not automated. The API server must trust the old and
the new CA at the same time while certificates move, and in cert-manager mode the injector copies
one CA only. A procedure that should work is to install with `actionAPI.tls.certManager.enabled=false`,
a serving Secret and an `actionAPI.tls.caBundle` that holds both CAs, move the serving certificate
to the new CA, and then drop the old one from the bundle. **It has not been exercised on a cluster**
(see below), so rehearse it first.

## Verification status

Verified on AKS 1.35.9 (Azure CNI with Cilium, cert-manager 1.21.3), 2026-12-13, from the chart in this
repository:

- The `APIService` reaches `Available` with the chart's certificate chain once the kube-apiserver's
  path is admitted (the konnectivity agents, above). Before that it was `FailedDiscoveryCheck`.
- Discovery lists the three resources, an invocation created through the API ran the Agent and
  returned its output with token usage, and repeating the `clientToken` returned the same name.
- Renewing the serving certificate (the Secret was deleted and cert-manager re-issued it) kept the
  `caBundle` unchanged, and over 45 checks two seconds apart the `APIService` was never unavailable
  and discovery never failed.
- cert-manager fills `ca.crt` in the webhook certificate's Secret, and it is identical to `tls.crt`.
- A decision posted through the API reached the resource webhook over its CA and token and was
  answered by the webhook (`400 invalid identity`, the designed refusal of a `system:masters`
  caller), so the relay path works. A decision by a real person was not tried.
- The controller stamped `actions.kognition.dev/completed-at` on the finished instance.
- Chat through the CLI and Studio (slice 10, 2026-12-13, impersonating a person who holds
  `kognition-chat` and `kognition-consumer` but not `kognition-viewer`): with the action API enabled
  and the chat role holding only `agentinvocations`, `kognitionctl chat` and Studio's invoke
  endpoint answered through the server, a `--session` conversation kept its history, and a
  `kognitionctl` from before the change failed with `Forbidden`. With `actionAPI.enabled=false` the
  `APIService` was gone, discovery no longer listed the group, chat held `agentinstances` again, and
  and the new CLI used the direct path. Turning it back on restored the first state. A hosted Studio
  was not run; a local Studio was, through its invoke endpoint.
- The approval endpoint counter (slice 11): with the webhook's metrics port enabled by hand (the
  cluster has no Prometheus-operator CRDs, so a `ServiceMonitor` could not be applied), a call with
  no token, one with a token the cluster refuses and one with a service account's token were
  counted as `none` (401), `rejected` (401) and `service-account` (403) on the bearer-token
  endpoint. The `ServiceMonitor` path itself is covered by the chart's tests and not by a scrape.

Verified on kind (v1.31.1, no cert-manager, kindnet), by `e2e/kubernetes-action-api-e2e.ps1` and the
`Action API end-to-end (kind)` workflow, with the full chart and `actionAPI.enabled`. The matrix and
the isolation checks ran with a client-certificate and a ServiceAccount-token principal; the others
used one credential or the administrator's, as each item says:

- The `APIService` reaches `Available`; discovery lists the three resources.
- The OpenAPI v3 document (slice 13) is fetched by the aggregator from the server and published under
  `/openapi/v3`; a person with only `kognition-viewer`, with either credential type, can read it
  through the API server; it lists the three kinds with the group-version-kind extension. Real
  `kubectl` (v1.37, against kind v1.31) explains `agentinvocations.spec`,
  `agentinvocations.status`, `runtimeapprovaldecisions.spec` and the dispositions of a
  reconciliation, creates an invocation with `kubectl create -f`, and a request with a field the API
  does not have is refused. The document's properties, required fields, enums, lengths and patterns
  are checked against the Go types and validators in the server's unit tests.
- The authorization matrix agrees with the access catalog for every shipped role and both credential
  types (8 requests allowed and 604 refused, none disagreeing).
- A person who holds `invoke` on one Agent can invoke that Agent and not another, and reads only their
  own invocation; another holder of `kognition-chat` gets the same `404` as for a name that does not
  exist; the same `clientToken` returns the same invocation, and a different spec under it is `409`.
- Admission refuses everything but the server's own create (other session keys, a pinned revision, the
  routing annotation, an anonymous owner), and refuses the owner annotation from the
  `kognition-invoker` role.
- The server's account holds only what the chart lists: no `impersonate`, `bind`, `escalate`, Secrets or
  `RuntimeApproval` write.
- A call straight to the server, with an administrator's credential or with forged `X-Remote-*` headers,
  is `401`.
- With the action API on, the shipped `kognition-chat` role holds no verb on `agentinstances` (checked
  by access review for both credential types), so the direct path cannot go around ownership;
  `kognition-invoker` still holds `create` and `get` there.
- No prompt or bearer token appears in the server's or the webhook's logs, and no username in the
  server's, including after refusals; the scan covers every principal the run issued, those the tests
  made for themselves included. Results were not searched for.
- A decision by a person (slice 14, certificate principals; the approvals were created as the
  controller's identity, because nothing on kind raises one): the cluster records the person's own name
  under `kubernetes.io/tokenreview`, never the server's account, with the `action-api` channel in its
  evidence, and the platform's audit ledger holds an `attempt_approve` entry naming the person with
  the server's account as the actor that relayed it. Where the autonomy class requires an independent
  approver, the invocation's owner cannot approve (`403`, with a `refuse_approve` ledger entry) and
  can reject; where it does not, the owner can approve and the decision is marked `selfApproved`. A
  stale version is `409`; repeating your own decision answers the recorded result and changes
  nothing; another person's decision of a decided approval is `409`; two people deciding at once
  apply exactly one. A person without the right to decide, and a cluster administrator, are `403`.
  The same decision through the bearer-token endpoint and through the action API is recorded
  identically except for the channel and the decider's name. **A ServiceAccount cannot decide through
  the action API** (`400`): the webhook cannot verify the identity the server relays, so it refuses the
  `system:` names a compromised server would reach for first (a limited mitigation, not a guarantee), and every ServiceAccount is a
  `system:` name. A ServiceAccount that holds the right to approve decides through the bearer-token
  endpoint, where the webhook verifies its own token, and where the same owner rule applies. That
  endpoint stays for service accounts and administrators (the ADR's OD-7q and OD-7g, confirmed
  2026-12-14).
- Renewing the serving certificate under the same CA reached every replica in 60 to 80 seconds
  (two runs), with the `APIService` `Available` at every check and the `caBundle` unchanged.
- With the server stopped, the `APIService` reported `Available=False` about a second after the stop,
  aggregated discovery reported the group failing at the same time, an action answered `503`, discovery
  of the group answered `503`, root discovery still listed the group, and the CRD path kept working. A
  namespace deleted then stayed `Terminating` with `NamespaceDeletionDiscoveryFailure=True` about six
  seconds after the delete, as on AKS. Counted from starting the server again: aggregated discovery
  worked after about 2 seconds, the namespace finished after about 3, and the `APIService` was
  `Available` and an invocation succeeded after about 7 (one run; the figures are in the evidence
  directory). Deleting the `APIService` finished a stuck namespace in about a second, and recreating it
  from the saved object brought the group back.

A namespace deleted in the gap between the `APIService` turning unavailable and aggregated discovery
catching up is finished against the last good discovery document and does not stick. The suite waits
for the discovery failure before it deletes the namespace for that reason.

Limits of the kind run, which the ADR's acceptance list repeats: the kube-apiserver authorizes a
request before it proxies it, so a fault in the server's own authorization is not visible here (a test
that made the server allow everything still passed the matrix) and is covered by the server's unit
tests; kindnet does not enforce the NetworkPolicy; kind publishes no UID header, so ownership is by
username; and a reconciliation by a person, the CA key rotation and the kube-apiserver's audit entries
for the group were not exercised.

Not verified, and tracked in the ADR's acceptance list: how EKS and GKE reach the server and
answer the wildcard access review the approval relay makes (no such cluster was available; they stay open
in the backlog); a reconciliation by a person; the CA key rotation above; and the kube-apiserver's audit
entries for the group.

An upgrade with `helm upgrade` leaves the controller at the chart's zero replicas, because the
installer's activation scales it up afterwards. Pass `k8sController.replicas` (or run the activation)
or the controller stops and no Agent reconciles.
