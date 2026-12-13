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
AgentInstances, keeps working.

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

Terminating namespaces then finish. By design a client that chooses its path by discovery uses the
CRD path again; the CLI and Studio move to the action API in a later slice, so today nothing
depends on the group. The next `helm upgrade` recreates the `APIService`. To retire the server on
its own, delete the `APIService` first and then remove the release; `helm uninstall` removes it
with the server.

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

Not verified, and tracked in the ADR's acceptance list (slice 12): how EKS and GKE reach the server and
answer the wildcard access review the approval relay makes; a decision recorded by a person; the
measured effect of stopping the server on discovery and namespace deletion with this chart; the CA
key rotation above; and the kube-apiserver's audit entries for the group.

An upgrade with `helm upgrade` leaves the controller at the chart's zero replicas, because the
installer's activation scales it up afterwards. Pass `k8sController.replicas` (or run the activation)
or the controller stops and no Agent reconciles.
