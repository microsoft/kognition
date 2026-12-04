---
title: Audit evidence
description: Read, verify, retain and export the platform's audit evidence in Kubernetes mode.
---

# Audit evidence

In Kubernetes mode the platform records who did what in an audit ledger. A
controller copies the ledger into sealed, hash-chained `AuditBatch` segments in
each namespace, and `kognition-auditor` reads those segments with ordinary
Kubernetes RBAC. No Kognition role reads ConfigMaps, so an auditor never sees
other platform state or another team's evidence.
[ADR-0033](../adr/0033-auditor-access-to-evidence.md) gives the reasoning.

## What is stored

| Part | Where | Who writes | Who reads |
| --- | --- | --- | --- |
| The ledger (system of record) | Immutable ConfigMaps named `kognition-audit-<32 hex>` in the installation namespace | The resource webhook and the gateways, before the action they describe runs | Platform administrators with ConfigMap access. No shipped role. |
| `AuditBatch` segments (a read model) | One chain per namespace, in that namespace. Entries recorded as `cluster` go to the installation namespace. | Only the controller | `kognition-auditor` in the namespace, and `kognition-platform-admin` everywhere |

A segment holds the ledger entries the projector had not yet covered, in time
order, for one time window (five minutes by default) and up to 256 KiB. It carries
a sequence number, the digest of the segment before it, and its own digest. An
empty window creates nothing.

Entries hold identifiers, digests and reason codes. They never hold prompts,
results or record content. Two fields are free text a person or the system wrote,
and every holder of the evidence class can read them: the `reason` of an
autonomy-review decision and the `reason` of a communication trust decision. They
are length capped. Tell reviewers not to put secrets or personal data in them.
Entries also carry user names, which your identity provider may make email
addresses.

## Read the evidence

```sh
# Segments of a namespace, newest last
kubectl get auditbatches -n team-a

# The same through Kognition
kognitionctl dashboard    # Trust decisions view, per namespace
```

Both use your own credentials, so a person without the auditor role gets
`Forbidden`. The dashboard shows only the namespaces you may read. Selecting by
day and agent uses labels (`kognition.dev/audit-day`, one `kognition.dev/audit-agent-*`
label per agent identity), and a range is widened by one day because the day
label names a segment's first entry.

Evidence is projected asynchronously. A window is sealed after it closes, so
entries appear within about two windows (ten minutes by default). Readers state
how far the evidence is complete: the dashboard result carries
`evidenceCompleteThrough` and `evidenceLagging`, and the Workspace reports
`status.auditEvidence`.

A reader verifies what it reads. It recomputes every digest and, when a read
covers the whole chain, every link and the sequence. A segment that fails makes
the query fail with an error that names the segment, not return partial evidence
as complete.

## What the chain proves and what it does not

- Admission protects the ledger: only the writers create, nothing updates, only
  retention deletes. That stops people and tools that act through the API under
  RBAC.
- The chain detects a segment that was deleted, reordered or altered, and the
  projector reports it. A segment cannot be edited in place: the CRD rejects any
  change to its `spec`.
- A cluster administrator, anyone who can disable or edit the admission policy,
  and anyone who can write etcd can still rewrite both the ledger and the chain.
  The chain becomes tamper evidence only when its head digest is kept somewhere
  they cannot change. **Export it** (below).
- The chain proves the segments match the ledger. It cannot prove nothing was
  withheld from the ledger; the write-ahead rule and admission protect that side.

### Anchor the chain outside the cluster

The projector publishes the head of each chain:

```promql
kognition_audit_chain_head_info{namespace="team-a"}
```

The `digest` label is the head digest and the value is its sequence. Scrape it
and keep the value in a write-once store or a signed log (for example an object
store with a retention lock, or a transparency log). To check a chain later,
compare the stored head with the digest of the segment at that sequence.
Signing the head needs key management that differs per organization, so the
platform exposes the digest and leaves the anchoring to you.

## Monitor the projection

| Metric | Meaning |
| --- | --- |
| `kognition_audit_projection_lag_seconds{namespace}` | Age of the oldest ledger batch not yet projected. |
| `kognition_audit_projection_pending_batches{namespace}` | Ledger batches not yet projected. |
| `kognition_audit_chain_head_sequence{namespace}` | Sequence of the newest segment. |
| `kognition_audit_chain_head_info{namespace,digest}` | Digest of the newest segment. |
| `kognition_audit_chain_problems{namespace}` | Defects in the chain. Alert on any value above zero. |
| `kognition_audit_unprojected_batches{reason}` | Batches left out: `content`, `malformed`, `too-large` or `unmanaged`. |
| `kognition_audit_segments_created_total{kind}` | Segments created, `new` or `rebuilt`. |

Alert when lag stays above `auditEvidence.projection.lagThreshold` (30 minutes by
default; the Workspace then reports `lagging: true`) and on any chain problem.
Stopping the projector never fails an audit append or denies an admission. The
ledger keeps recording, and the projector catches up when it runs again. The first
pass over a large existing ledger creates at most 50 segments per namespace per
minute, so a backfill takes several passes.

| Event or finding | Meaning and action |
| --- | --- |
| Event `AuditChainBroken` on a segment | A segment is altered, missing or out of order. The projector never edits evidence. It re-creates a deleted segment only when rebuilding it from the ledger reproduces the digest the next segment recorded. Otherwise the gap stays reported. Treat it as a security finding. |
| Event `AuditBatchNotProjected` on a ledger ConfigMap | The batch carries content the evidence class must not hold, or its name does not match its entries. It stays in the ledger and is not copied. A new writer that records content is a defect to fix. |
| `unmanaged` in `kognition_audit_unprojected_batches` | Evidence for a namespace the controller does not manage. It stays in the ledger and is not projected. Add the namespace to `k8sController.managedNamespaces` if auditors need it. |

## Retention and personal data

Each Workspace sets `spec.retention.auditLogTTL`. One cutoff applies to the
ledger batches and the segments of that namespace. A segment is deleted only when
every entry in it is past the cutoff, only as part of the oldest run of expired
segments, and never the newest one, so the chain stays contiguous and keeps its
anchor.

Evidence no live Workspace governs (a Workspace with no TTL, a deleted Workspace,
and `cluster` entries) is removed by `auditEvidence.platformRetention`, which is
`8760h` (365 days) by default. Set `"0"` to keep it until you remove it, only with
your data-protection reviewers. A Workspace with an invalid TTL is protected
until you fix it.

Per-person erasure is not offered. The record is an immutable security record, so
the retention window is the control, the evidence class is auditor-only, and your
reviewers choose the window for your jurisdiction. Deleting a Workspace's
namespace removes its segments; its ledger batches stay readable by an
administrator until retention removes them.

## Record who reads and changes the evidence

Reads of `auditbatches` are Kubernetes API requests. What is recorded depends on
who runs the API server:

- **Self-managed.** Add this to the API server audit policy, with the controller's
  ServiceAccount from `KOGNITION_CONTROLLER_SERVICE_ACCOUNT` on the webhook
  Deployment (so the projector's own writes do not become a second copy of the
  ledger):

  ```yaml
  rules:
    - level: None
      users: ["system:serviceaccount:<installation-namespace>:<controller-service-account>"]
      resources: [{group: kognition.dev, resources: ["auditbatches"]}]
    - level: Metadata
      resources: [{group: kognition.dev, resources: ["auditbatches"]}]
  ```

- **AKS.** Export the `kube-audit` diagnostic category. `kube-audit-admin` omits
  `get` and `list`, so it would not show who read evidence. `kube-audit` costs more.
- **GKE.** Enable Data Access audit logs; reads are not logged by default.
- **EKS.** Enable the `audit` control plane log type; it is off by default.

Where reads are not exported, the platform still records each change to a segment
through the projector's reconcile, and says plainly that those reads cannot be
audited on that platform.

## Upgrade notes

- The chart installs the `AuditBatch` CRD and the projector is on whenever
  `rbac.humanRoles.enabled` is true. `kognitionctl dashboard` reads `AuditBatch`
  now and no longer reads the ledger ConfigMaps. After you upgrade, wait for the
  projector's first passes (see lag) before expecting history in the dashboard.
- `auditEvidence.platformRetention` defaults to 365 days. Evidence that no
  Workspace governs, which was kept forever before, is now removed after that
  period. Set `"0"` to keep the previous behavior.
- Nothing about writing evidence changed. Appends, their fail-closed behavior and
  the admission protection of the ledger are the same.

## Standalone mode

Standalone mode is unchanged. It keeps its database and the authentication in
[ADR-0003](../adr/0003-apiserver-authentication.md).
