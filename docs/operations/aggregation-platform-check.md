---
title: Aggregation platform check
description: Check, read-only, whether a cluster can host the aggregated action API, and record the result per platform.
---

# Aggregation platform check

The aggregated action API ([ADR-0035](../adr/0035-aggregated-action-api.md)) relies on
the Kubernetes aggregation layer. Whether a platform works is not one question, so each
item has a defined outcome in the design: it works, it works with a stated setting, or
the design refuses to run. This check reports those outcomes for a cluster. It
**changes nothing**: the only write it issues is a server-side dry-run, and it prints
no certificate bodies.

## Run it

Use an explicit kubeconfig. The check never relies on the global context.

```powershell
go run ./tools/check-aggregation --kubeconfig .\.local\cluster.kubeconfig --context my-cluster
go run ./tools/check-aggregation --kubeconfig .\.local\cluster.kubeconfig --output json > result.json
```

**Bash (Linux/macOS):**

```bash
go run ./tools/check-aggregation --kubeconfig ./.local/cluster.kubeconfig --context my-cluster
go run ./tools/check-aggregation --kubeconfig ./.local/cluster.kubeconfig --output json > result.json
```

Run it as the identity that will install the chart. The result describes both the
platform and what that identity may do.

| Exit code | Meaning |
| --- | --- |
| `0` | The platform works, possibly with a stated setting. |
| `1` | A check was refused or could not be established, or the cluster could not be reached. |
| `2` | Bad arguments. Nothing was contacted. |

## What it checks

| Item | What it looks at | Outcome |
| --- | --- | --- |
| ConfigMap | `kube-system/extension-apiserver-authentication` is readable. | Missing means the API server has no aggregation layer: refused. Unreadable means the identity lacks `get`: unknown. |
| Request-header CA | The ConfigMap publishes a parseable `requestheader-client-ca-file`. | Missing or unparseable: refused. |
| CA separation | No certificate and no signing key appears in both the request-header CA and the client CA. | A shared certificate, or a shared signing key in different certificates (for example a re-issued CA), is refused. A shared CA makes a name check meaningless, because anyone who can obtain a client certificate can ask for the aggregator's name, and a pinned name changes nothing. An unpublished client CA is unknown. |
| Allowed names | `requestheader-allowed-names`. | A non-empty list passes. An empty list accepts any name signed by the request-header CA, so it **works with a setting**, `actionAPI.acceptAnyAggregatorName=true`, and only when the CAs are proven separate. A value that is not a JSON list of names is unknown. |
| UID header | `requestheader-uid-headers`. | Published passes. Unpublished is advisory: ownership falls back to the username. A value that is not a JSON list of names is unknown. |
| Installer rights | Server-side dry-run create of an `APIService`, a `RoleBinding` to `extension-apiserver-authentication-reader`, and a `ClusterRoleBinding` to `system:auth-delegator`. | Forbidden, invalid, bad request or not found: refused. Anything else, such as a timeout, throttling or a server error, says nothing about the object and is unknown. |

A refusal of an installer check alone is not reported as a platform refusal. It can mean the
identity lacks a right, or that an admission policy rejects the object even for an
administrator. The output says whether the platform authentication checks passed, and does
not say so when one of them could not be established. Run the check again as the installing
identity, and inspect the admission policies if it is still refused.

## What it does not prove

It reads what the platform publishes and what the installer may create. It cannot show
that the platform forwards a UID, strips a client-supplied header, or lets its control
plane reach the server's port. The end-to-end test on each platform that ADR-0035 requires
before the server is done covers those. Set `actionAPI.uidHeader` only after that test.

## Support matrix

Each row is evidence from one run, with its Kubernetes version and date. Add a row by
running the check on the platform and committing the JSON result's fields here.

| Platform | Kubernetes | Date | Result | Notes |
| --- | --- | --- | --- | --- |
| AKS (Azure CNI with Cilium, Free tier) | 1.35.9 | 2026-12-07 | `works-with-setting` | Request-header CA separate from the client CA. `requestheader-allowed-names` is empty, so `actionAPI.acceptAnyAggregatorName=true` is needed until the proxy name (`kube-aggregator`) is pinned. `requestheader-uid-headers` is not published, although the platform forwards `X-Remote-Uid`. All three installer dry-runs admitted. |
| EKS | not run | | unverified | Expected to work, because `metrics-server` is an `APIService` on EKS. That is not evidence. |
| GKE | not run | | unverified | As for EKS. |

AKS Automatic, GKE Autopilot and enforce-mode policy are not covered by any row.

A shared client and request-header CA is refused wherever it occurs. On such a platform the
action API is not installed, and clients stay on the CRD path described in ADR-0031.
