# ADR-0033: Auditor access to evidence stored outside CRDs

- Status: Accepted by workspace user on 2026-12-02, with every open decision decided
  as proposed (OD-5a to OD-5j).
- Date: 2026-11-30. Revised twice after review (see "What changed in this revision").
- Scope: How a person with the auditor role reads the platform's audit evidence in
  Kubernetes mode, under the same role model as everything else. The evidence
  today is the audit ledger kept in immutable ConfigMaps and the trust-decision
  query built on it. It does not change what is recorded, or standalone mode.
- Resolves: OD-5 in [ADR-0031](0031-kubernetes-human-access-control.md).
- Requirements: FR-0415 in [PROJECT.md](../../PROJECT.md). Stories and tasks:
  US-0123, T-0465, T-0466 in [BACKLOG.md](../../BACKLOG.md).
- Builds on: [ADR-0031](0031-kubernetes-human-access-control.md) (Kubernetes RBAC
  is the source of truth; the auditor role covers CRD evidence) and
  [ADR-0032](0032-hosted-studio-identity.md) (a hosted Studio reads as the person).

## What changed in this revision

**First revision.** The first draft made `AuditBatch` the place writers append to,
in the workspace namespace. That deadlocks namespace deletion and destroys evidence
with the namespace (constraints 1 and 2). The ConfigMap ledger therefore stays the
system of record and `AuditBatch` became a read model that a controller projects.

**Second revision (this one).** A review of each aspect against upstream practice and
the code changed these points:

- The projection is a **sealed, compacted segment with a per-namespace hash chain**,
  not a one-to-one mirror. A mirror doubles an object count that is already one per
  event, and gives no basis for tamper evidence. Established systems aggregate
  (Kyverno aggregates ephemeral reports into policy reports) and chain by digest
  after the fact (AWS CloudTrail digest files), off the write path.
- **Admission no longer restricts deletion of `AuditBatch`.** Anything in a
  namespace that cannot be deleted blocks the namespace from terminating, and the
  namespace controller's identity differs between clusters. The read model is
  rebuildable, so RBAC and the reconcile protect it instead.
- **Immutability is a CRD CEL transition rule**, not only a webhook.
- **Decision 11 was wrong for managed clusters**, where the customer cannot set the
  API server audit policy. It now states what each platform offers and its limit.
- **Retention had a gap**: the sweep covers only live Workspaces that set a TTL, so
  evidence of a deleted Workspace, and the `cluster` entries, are never expired.
- The projector's permission is **scoped to the managed namespaces** through the
  controller's existing per-namespace Roles, not cluster-wide.
- Writers were reviewed (OD-5e, decision 8); free text is the stated exception.

## Context

**What the evidence is and where it lives.**

- The audit ledger is a set of immutable ConfigMaps named `kognition-audit-<32
  hex>` in the controller namespace, labeled `kognition.dev/cognitive-audit`,
  `kognition.dev/audit-workspace` and `kognition.dev/audit-agent-*`, each holding
  one batch in `entries.json` (at most 900 KiB, so an append is one atomic create).
  The resource webhook and the memory gateways write them
  (`internal/k8s/audit/configmap_store.go`). A ValidatingAdmissionPolicy lets only
  the audit writers create a ConfigMap of that name and shape.
- An entry records who and what: `agentIdentity` (a user name for an admission
  attempt or an API server change), `workspace` (the namespace), `eventType`,
  `subjectKind`, `subjectRef`, `verb`, trace ids and a `details` object.
- The trust-decision query, `GET
  /apis/kognition.dev/v1alpha1/namespaces/{namespace}/trust-decisions`, is served
  by the standalone API server, which is deployed only in standalone mode. In
  Kubernetes mode no query service exists. `kognitionctl dashboard` instead builds
  an audit store from the caller's own kubeconfig and reads the ConfigMaps directly.

**The gap.** In Kubernetes mode an auditor can read the ledger only if their
Kubernetes identity may `get` and `list` ConfigMaps in the controller namespace, and
no shipped role grants that, by design: ADR-0031 keeps every human role away from
the controller namespace and from Secrets. So `kognition-auditor` covers CRD
evidence and cannot use the trust-decision view (plan gap G3). The obvious grant is
the wrong one, for reasons RBAC itself fixes:

- RBAC rules name resources, namespaces and, optionally, object names. They cannot
  name a label or field selector. Only an authorizer that reads selectors (a
  webhook or CEL authorizer, KEP-4601, Kubernetes 1.31 and later) can, and managed
  clusters do not let a customer add one ([KEP-4601][kep-4601]).
- The ledger objects have hashed names and a mixed set of workspaces in one
  namespace, so a rule cannot select "the batches of team-a". A role that reads
  ConfigMaps in the controller namespace reads every ConfigMap there, including
  other platform state and every workspace's evidence.

**Constraints from the code and the platform.** These decide the design. Each was
read from the source or the upstream documentation, not assumed.

1. **Audit is write-ahead and denies on failure.** The `audit.kognition.dev`
   webhook covers `CREATE`, `UPDATE` and `DELETE` on every `kognition.dev` kind. If
   the entry cannot be stored, the handler returns an error response and the
   request is denied (`internal/k8s/webhook/webhook.go`). Today the ledger is in the
   controller namespace, which always accepts creates. If the ledger moved into the
   workspace namespace, the `NamespaceLifecycle` admission plugin would refuse to
   create an object in a terminating namespace ([admission controllers][k8s-nslc]),
   so the audit of every cascade delete would fail, the deletes would be denied, and
   the namespace could not finish deleting. The same webhook would also audit the
   creation of `AuditBatch` itself.
2. **Objects in a namespace are deleted with it, and an undeletable object blocks
   it.** Evidence kept only in the workspace namespace is destroyed by anyone who may
   delete that namespace. Conversely, the namespace controller must delete every
   object in the namespace before it can go, so an admission rule that refuses that
   delete leaves the namespace stuck in `Terminating`.
3. **The current reader writes.** `ConfigMapStore.Query` with an agent filter calls
   `ensureIdentityIndex`, which updates labels on existing batches and creates an
   index marker, using the reader's credentials. A read-only evidence role cannot do
   that, and giving it `update` would break the immutability the role depends on.
   Writers already set the agent labels at create time, so the index step is needed
   only for batches written before it existed.
4. **There is one object per event, not per batch.** The writers read (the webhook,
   the gateways and the reconcilers) call `Record` or `RecordBeforeExec`, which
   append one entry; the only callers of `RecordBatch` found are tests. So the ledger
   holds one ConfigMap per audit event. `Query` lists in pages of 100 and refuses
   after 10 pages (1,000 objects) unless the filter names a workspace and an agent.
   Any design inherits that scale and must say what it adds.
5. **The customer cannot set the API server audit policy on a managed cluster.**
   The provider runs its own policy and the customer chooses what to export. On AKS
   the `kube-audit-admin` category excludes `get` and `list`, and only the costlier
   `kube-audit` includes reads; on GKE reads are Data Access logs, off by default;
   on EKS the audit log type is off by default.
6. **Retention does not cover everything.** The sweep (`internal/k8s/audit/retention.go`,
   leader-elected, hourly) lists Workspaces and deletes only for those that set
   `retention.auditLogTTL`. A Workspace with no TTL is never swept, and once its
   Workspace object is deleted nothing sweeps its ledger batches, so they, and the
   user names in them, are kept forever. Entries recorded as `cluster` have no
   Workspace and are never swept.
7. **The controller's permissions are already per namespace.** The chart renders a
   Role for each namespace the controller manages, including `get`, `list`, `watch`,
   `create` and `delete` on ConfigMaps. A projector needs the same for `auditbatches`
   in those namespaces, which is narrower than a cluster-wide grant, and it cannot
   project into a namespace the controller does not manage.

**How comparable systems expose evidence.** Kubernetes puts evidence behind the API
so that RBAC decides: events, `pods/log` and `pods/exec` are resources or
subresources with their own verbs. Policy tools publish results as namespaced
objects (for example policy reports) that namespace RBAC reads directly; the report
is a derived view, high-volume intermediate records are aggregated before they reach
it, and the engine that produced it keeps running. AWS CloudTrail delivers log files
and, separately, an hourly signed digest file that lists each log file's SHA-256 and
the signature of the previous digest, so tampering, deletion and reordering are
detectable after the fact ([log file integrity][cloudtrail]). Where volume or shape
does not fit an object, an extension API server registered through the aggregation
layer lets the kube-apiserver authenticate the caller and authorize against RBAC on
virtual resources ([aggregation layer][k8s-agg], [extension API server][k8s-ext]).

## Decision

1. **Auditors read evidence through Kubernetes RBAC on a Kognition resource, not
   through ConfigMaps.** No shipped role is granted `configmaps`, in any namespace.

2. **The ConfigMap ledger stays the system of record, and writers do not change.**
   Appends remain one atomic create in the controller namespace, with the same
   write-ahead and deny-on-failure behavior and the same admission protection. There
   is no writer switch and no rollback mode, because nothing about the write path
   moves. Audit never depends on a workspace namespace being writable (constraint
   1), and evidence outlives the workspace (constraint 2).

3. **`AuditBatch` (`kognition.dev/v1alpha1`) is a sealed, immutable segment of the
   ledger, projected for one namespace.** Workspace and namespace are the same (the
   webhook and the gateways record the request namespace), so there is one chain per
   namespace, and entries recorded as `cluster` project into the controller
   namespace. A segment:
   - holds the ledger entries of that workspace that the projector had not yet
     covered when it sealed, in timestamp order, cut at a time window (proposed five
     minutes) and at a size bound well under today's 900 KiB (proposed 256 KiB, so a
     page of list results stays small). An empty window produces no object, so the
     object count tracks activity, not time;
   - carries `spec.sequence` (a per-namespace counter), `spec.previousDigest`,
     `spec.digest` (SHA-256 over the canonical entries and the previous digest),
     `spec.from` and `spec.to` (the earliest and latest entry time), and the list of
     ledger batches it covers;
   - is labeled for server-side selection: a day label and the agent labels the
     ledger already uses. A late ledger batch whose entries predate an already
     sealed segment lands in the next segment with its original timestamps, so
     readers widen a day range by one day;
   - is named by its sequence, so creating segment N is a compare-and-swap on the
     name: a second projector (for example after a failover) cannot fork the chain,
     it gets `AlreadyExists`, re-reads and continues.

   The projector's only state is the segments themselves: what is covered is the
   union of what existing segments list. A restart, a crash between two creates, or
   a backfill of history therefore resumes without a separate import.

4. **A new access class, `evidence`, holds `AuditBatch`.** `kognition-auditor` gets
   `get`, `list` and `watch` on it in its namespace; the cluster-bound
   `kognition-platform-admin` gets read so that platform-level evidence is
   reachable. An operator who binds the auditor in the controller namespace reads the
   `cluster` entries. No other human role holds the class, and no human role holds
   `create`, `update` or `delete` on it. The catalog's rule that every shipped kind
   has exactly one class, and the test that enforces it, cover the new kind.

5. **Immutability and creation are enforced by the API, and deletion is left to RBAC.**
   - A CRD validation rule `self == oldSelf` on `spec` makes every segment immutable
     with no webhook in the path.
   - A ValidatingAdmissionPolicy admits creation only from the controller identity.
   - Admission does **not** restrict deletion. No human role has `delete` (decision
     4), so RBAC protects it; the namespace controller can always delete it, on any
     cluster and whatever identity it runs as (constraint 2); and a deleted segment
     is detected and re-created by the reconcile (decision 6) while its source
     ledger remains. Retention (decision 10) deletes by the controller.
   - The `audit.kognition.dev` webhook does not audit `AuditBatch`: the webhook
     configuration excludes the resource with a `matchConditions` expression, and
     the handler also returns early for it, so the projection does not write
     entries into the ledger it projects. Its changes are recorded by the API server
     audit where one exists (decision 11).

6. **A leader-elected projector builds the segments.** It runs as the controller's
   identity. The chart adds `auditbatches` (`get`, `list`, `watch`, `create`,
   `delete`) to the controller's existing per-namespace Roles (constraint 7); it
   already has `get`, `list` and `watch` on ConfigMaps. For each namespace it:
   verifies each source batch's entry count and IDs; applies the content rule of
   decision 8 and, for a batch that fails it, does not project, leaves it in the
   ledger and reports it; seals a segment per decision 3; and, on a schedule,
   recomputes digests from the ledger and compares them with the segments and with
   the chain (sequence gaps, `previousDigest` mismatches). A mismatch or a missing
   segment raises an event and a metric, and a missing segment is re-created from
   the ledger. The source is never modified. A failed projection never affects an
   append; it surfaces as a lag metric and a condition. A namespace the controller
   does not manage cannot be projected: its batches stay in the ledger and the
   projector reports them, so that is a visible gap, not a silent one. Readers tell
   an auditor that evidence is projected asynchronously, and from which time it is
   complete.

7. **Readers use the caller's own credentials on `AuditBatch` only, and never
   write.** `kognitionctl dashboard` and the trust-decision query read `AuditBatch`
   objects through the caller's kubeconfig, and a hosted Studio does so with the
   person's token (ADR-0032). `observability.QueryTrustDecisions` is unchanged. A
   new `AuditQueryStore` selects by the day and agent labels, pages with a small
   limit, verifies the chain over what it read and reports a break, and does not call
   the identity-index step. Certificate and token principals both work, because the
   kube-apiserver authenticates both. Nothing reads a ledger ConfigMap with an
   auditor's credentials: decision 1 denies them, so a fallback to ConfigMaps would
   only receive `Forbidden`.

8. **Entries hold identifiers and bounded justification text, never content. Result
   of the writer review (OD-5e).** The code that builds an entry for every event type
   with a writer in `internal/` was read for what it puts in `details`. None records a
   prompt, a result, record content or an object body, with the exception below:
   - `tool_call`, `model_call` and `communication` entries carry the normalized trust
     decision (outcome, reason code, resource references and versions, session and
     capability ids). The model gateway documents that it retains no prompts,
     provider responses, credentials or parameters.
   - `knowledge_query` carries the request id, mode, and the knowledge base,
     configuration and instance identifiers; not the query text or results.
   - `memory_op` carries the volume handle and record id; not the record.
   - `reasoning_step` is written only by the reasoning canary, and carries sizes and
     SHA-256 digests of the expected and actual output, token counts and a reason
     code; not the output.
   - `spec_change`, `grant_change` and `admission_attempt` carry the kind, the name,
     the verb, and for an attempt a fixed `phase` and `outcome`; not the object.
   - `trust_change` carries the profile, the class transition and an event id.
   - **Exception: human- or system-authored text.** `autonomy_review` carries
     `decidedBy` (a user name) and `reason`, the free text the reviewer wrote, and a
     `communication` trust decision may carry a `reason` (capped by the writer). These
     are justifications, not agent data, but they are free text a person typed, so
     they can hold anything. The rule is that these fields are allowed, are length
     capped, and are documented as visible to every holder of `evidence`; reviewers
     are told not to put secrets or personal data in them.
   - `session_start` and `session_end` are declared but have no writer in `internal/`
     today. Any new writer is subject to the same rule.

   So the `evidence` class does not carry the `data` class by the back door, with that
   exception stated. The rule stays enforced, not just observed: T-0466 adds a test
   that fails if an entry's `details` carries a prompt, a result or record content
   outside the allowed justification fields, and the projector applies the same check
   to every batch it copies (TC-0413).

9. **Integrity: what is claimed, and what is not.**
   - The ledger is protected by admission: only the writers create, nothing updates,
     and only retention deletes. That stops people and tools that act through the
     API under RBAC. It does not stop a principal that can disable or edit the
     admission policy, a cluster administrator, or anyone who can write etcd. This
     ADR does not claim otherwise.
   - The projection adds a per-namespace hash chain, built by one sequencer that is
     off the write path (the projector), so the order problem that rules out a
     writer-side chain does not arise (alternative I). A deleted, reordered or
     altered segment breaks the chain and is detected by the reader and the reconcile.
     This is the CloudTrail model without its signature.
   - A chain is detection only against someone who cannot also rewrite it. It becomes
     tamper evidence when its head digest is anchored outside the cluster. The
     projector therefore exposes the latest sequence and digest of each chain as a
     metric and an event, and operators export them, or the segments, to a write-once
     store or a signed log. Signing the head (as CloudTrail signs its digests, or with
     a transparency log) needs key management that is a deployment decision, so v1
     leaves it to the operator (alternative K).
   - Completeness is relative to the ledger: the chain proves the segments match the
     ledger, not that nothing was withheld from the ledger. The write-ahead rule and
     admission protect that side.

10. **Retention, personal data and erasure.**
    - Retention keeps the per-workspace TTL and applies it to both kinds with one
      cutoff, so a segment is deleted only when every entry in it is past the cutoff.
      The projector does not delete on its own; the existing leader-elected sweep does.
    - The sweep gains a platform-level retention for ledger batches that no live
      Workspace governs: a Workspace with no TTL, a deleted Workspace, and `cluster`
      entries (constraint 6). It is a chart value that must be set explicitly when the
      auditor role is installed, so no install keeps user names forever by default
      (OD-5i). Segments of a deleted namespace go with it; its ledger batches are
      then governed by this retention.
    - `agentIdentity` carries user names, which the identity provider may make an
      email address or a directory id, and the ledger is an immutable security
      record. Per-person erasure is therefore not offered: the retention window is
      the control, the `evidence` class is auditor-only, and the guide says so for
      data-protection reviewers, who decide the window for their jurisdiction.
      Pseudonymizing user names at write time would weaken the evidence, so it is
      not adopted (OD-5g).

11. **Reading and changing evidence is itself auditable, as far as the platform
    allows.** Reads of `auditbatches` are Kubernetes API requests, and the guide
    states what each platform records (constraint 5):
    - On a self-managed cluster, an API server audit policy rule records reads at
      Metadata level, and records create, update, patch and delete by every principal
      other than the controller identity (omitted by user, so the projector's writes
      do not become a second copy of the ledger).
    - On a managed cluster the customer cannot set that policy. The guide names the
      export to enable (on AKS `kube-audit`, not `kube-audit-admin`, which omits
      reads; on GKE Data Access logs; on EKS the audit log type) and its cost.
    - Where reads are not exported, the reconcile still records each change, and the
      reader can log its own query (user, namespace, range) to the caller's side. The
      guide says plainly which reads cannot be audited on that platform.

12. **Standalone mode is unchanged.** It keeps its API server, its database and the
    authentication of ADR-0003.

**Scale and cost.** The ledger is one object per event (constraint 4), and a
one-to-one mirror would double it. Segments make the added object count depend on
activity and window, not on event count: at most one segment per namespace per window
that has events, plus size splits, against one ledger object per event. The ledger
itself is unchanged, and batching its writers is the real fix and a separate change.
T-0466 includes a load test that reports objects, etcd size, projection lag and the
cost of a day-range read at a stated event rate and retention window.

**Acceptance (extends TC-0413).** On a real cluster with certificate and token
principals:

- an auditor reads the segments in its namespace and not another's; a principal
  without the role is refused; no shipped role reads a ConfigMap in the controller
  namespace; no human creates, updates or deletes a segment; no reader updates or
  creates anything while reading;
- after the projector catches up, the auditor's query over a range returns the same
  entries (count and IDs) as an administrator's read of the ledger for that range,
  and running the projector again creates nothing;
- two projectors started together produce one chain; a segment deleted or altered
  behind the projector's back, a sequence gap and a `previousDigest` mismatch are each
  detected, and a deleted segment is re-created;
- a batch that carries content is not projected and is reported; a batch in a
  namespace the controller does not manage is reported;
- deleting a workspace namespace that holds segments completes, with no delete denied
  because of audit and no segment blocking termination, and the ledger batches stay
  readable by an administrator until retention removes them;
- retention removes batches of a Workspace with no TTL, of a deleted Workspace and of
  `cluster` only according to the platform retention value, and never deletes a
  segment that still holds an unexpired entry;
- stopping the projector fails no append and denies no admission, and readers report
  the lag;
- the audit webhook does not write an entry for an `AuditBatch`; and the content
  rule's test passes for every writer.

## Open decisions

| ID | Question | Proposed default | Blocks |
| --- | --- | --- | --- |
| OD-5a | Read model `AuditBatch` (decision 3), an aggregated evidence API (option D), or `AuditBatch` as the primary store (option C)? | Read model of sealed segments: no new always-on server, native RBAC, writers and fail-closed audit unchanged. | T-0466 |
| OD-5b | Who reads `evidence`? | `kognition-auditor` in its namespace and `kognition-platform-admin` cluster-wide. | T-0466 |
| OD-5c | How does old evidence reach the auditor? | The projector backfills it by the same path as new evidence (decision 3). The auditor never reads ConfigMaps. | T-0466 |
| OD-5d | Is the projection on by default? | On when the shipped auditor role is installed, because it has no reader otherwise. | T-0466 |
| OD-5e | Do current writers record content in `details`? | **Resolved by review (decision 8): no agent data; reviewer and system justification text is allowed, capped and documented.** Kept as a standing test. | — |
| OD-5f | How much tamper evidence does the first release claim? | Admission immutability, the projector's hash chain with reconcile, and exported head digests (decision 9). No built-in signing or external sink; operators anchor the head. | T-0466 |
| OD-5g | Are user names in entries pseudonymized? | No: kept for the retention window and documented for data-protection review. | T-0466 |
| OD-5h | What segment window and projection lag are acceptable? | A five-minute window, so lag is under ten minutes; a condition and an alert past thirty. | T-0466 |
| OD-5i | What retention applies to batches no Workspace governs? | A required chart value when the auditor role is installed; proposed 365 days, for the owners and data-protection reviewers to confirm. | T-0466 |
| OD-5j | Which namespaces can be projected? | Those the controller manages. Others are reported, not silently skipped. | T-0466 |

**Owner confirmation, 2026-12-02.** The owners accepted this ADR with every proposed
default above. Three points are conditions of implementation, not open questions, and
T-0466's tests must prove them on a real cluster: the namespace controller can delete
`AuditBatch` objects when a workspace namespace is deleted (decision 5); the
controller's per-namespace Role is the only new permission the projector needs
(decision 6); and the segment size, window and the cost of a range read are measured
by the load test before the projection is enabled by default ("Scale and cost", OD-5d).
Security review of the projector's permission and the creation policy happens on the
T-0466 pull request.

## Implementation notes (T-0466)

Implemented in one change. The decisions above stand. These are the choices the
implementation made where the ADR left room, and the one place it differs.

**One difference from the text: the platform retention has a default.** Decision
10 and OD-5i say the value is required when the auditor role is installed, so no
install keeps user names forever by default. A required value with no default
would fail the render of every existing Kubernetes-mode install and every test that
renders the default chart, so `auditEvidence.platformRetention` defaults to
`8760h` (the proposed 365 days) and `"0"` is the explicit way to keep evidence
forever. The intent holds (no install keeps it forever by default), and the
upgrade note says that evidence no Workspace governs, kept forever before, is now
removed after a year. The owners can still require an explicit value.

**Decisions the implementation made.**

- **Rebuild of a missing segment is a replay checked against a recorded digest.**
  The sealing algorithm is deterministic. For a gap, the projector replays it over
  the ledger batches no segment covers and creates the result only if it
  reproduces the digest the next segment recorded as `previousDigest`. If it does
  not (for example a late batch fell in the same window, or the ledger batch has
  been removed by retention), the gap stays reported and nothing is invented.
- **A deleted newest segment is detected through the Workspace status.** No later
  segment records its digest, so the projector keeps the head sequence and digest in
  `status.auditEvidence` of the namespace's Workspace and in memory. A namespace
  with no Workspace is protected only for the life of the process.
- **Retention deletes only a contiguous prefix of a chain, and never the newest
  segment.** Segments are not strictly time ordered (a late batch seals into a later
  segment), so deleting by age alone would leave a false gap. Ledger batches are
  deleted first, and the sweep and the projector share a lock so a sweep never runs
  inside a pass. A Workspace with an invalid TTL is protected, not swept.
- **A pass costs the ledger's names, not its payloads.** The projector lists
  ledger metadata, reads a payload only for a batch no segment covers, and
  reads segments through the manager's cache with `spec.entries` stripped, checking
  links only. The digests are recomputed hourly from the uncached reader.
- **Readers widen a day range only at its start.** The day label names a segment's
  first entry and a segment holds nothing earlier, so a segment labeled after the
  last day cannot matter. The load test showed widening both sides read an extra day.
- **Reader results state coverage.** `QueryTrustDecisions` returns
  `evidenceCompleteThrough` and `evidenceLagging` when the store reports them, and
  the all-namespaces dashboard query skips namespaces the caller holds no evidence
  role in.
- **The content rule is a check, not a convention.** `CheckAuditEntryContent` refuses
  details that carry a prompt, result, record or credential key at any depth, an
  oversized string outside the two justification fields, or details over 64 KiB. The
  projector applies it to every batch, and every audit store used by a writer's test
  applies it to every entry that writer records, so a writer that starts recording
  content fails its own test.
- **The creation policy joins the activation inventory.** It is always rendered and
  must exist before the controller can create a segment, so the activation
  verifier now pins eleven policies and bindings, not ten.
- **The audit webhook is excluded twice,** by a `matchConditions` expression in the
  webhook configuration and by an early return in the handler.

**Verification.** On a real API server (envtest, RBAC enabled): the CRD installs within
the CEL cost budget; a certificate and a token auditor read exactly their namespace's
entries, with only GET requests, and are `Forbidden` elsewhere; no shipped role writes
a segment or reads a ConfigMap; the CRD rejects any change to a segment's `spec`; the
rendered creation policy admits only the controller. On a kind cluster with the chart:
the deployed webhook's ledger is projected and read back identically by both credential
types, a namespace with segments terminates, the ledger keeps its evidence, a deleted
segment is rebuilt, and the webhook records nothing for an `AuditBatch`.

**Load test (the owners' condition for enabling the projection by default).** One
namespace, 20,000 one-entry ledger batches over three days, 5-minute windows, on a single
envtest API server on a shared laptop, so read as orders of magnitude, not production
figures: 20,000 ledger objects (28.2 MiB as JSON) became 864 segments (14.5 MiB; the
largest 18 KiB against the 256 KiB bound), 4.3% of the object count. The first pass over
the whole ledger (a backfill, one payload read per batch) took one to two and a half
minutes. Walking the 864 segments with every digest and the chain verified took about
3 s, and a one-day read about 3 to 4 s; listing metadata and segments for an idle pass
took 6.6 s uncached, which the controller's cache and hourly verification reduce. The
ledger's one-object-per-event cost (about 1.4 KiB each) remains the dominant storage and
listing cost; batching its writers is still the separate fix. The test is
`TestAuditProjectionLoad` and is skipped unless `KOGNITION_AUDIT_LOAD` is set.

**Owner confirmation, 2026-12-03.** After reading the load test, the owners confirmed that the projection stays on by default (OD-5d), that `auditEvidence.platformRetention` keeps its `8760h` default instead of being a required value (the one difference above), and that the activation inventory pins eleven policies and bindings.

**Known limits.** Two projectors that are both active against a stale cache could seal
the same batch twice; leader election prevents it and the compare-and-swap on the segment
name still keeps one chain. Evidence for a namespace the controller does not manage is
reported, not projected. The deployed webhook exclusion is covered by the kind test, but
the run that removed the exclusion to prove that test fails was inconclusive because the
webhook was unavailable at the time; the handler's exclusion is proven by a unit test.

## Consequences

- The auditor role works the way every other role does: bind it in a namespace and
  it reads that namespace's evidence, with `kubectl` or Kognition tools, and the
  integration with the person's identity provider is unchanged.
- The write path, its atomicity and its fail-closed behavior are untouched, and a
  team's evidence survives the deletion of its namespace in the ledger until retention
  removes it, readable by platform administrators. After a workspace is deleted its
  auditor can no longer read it through that namespace; this is the intended
  separation.
- The platform gains a CRD, its admission rule, a projector with a chain, a lag
  metric and a reconcile, a read-only reader and an audit recipe per platform. It does
  not gain a server. The cost is a bounded lag, a compacted second copy of the ledger
  and a leader-elected component that must be monitored.
- Evidence read through `AuditBatch` is eventually consistent. Readers state the
  coverage time instead of presenting partial results as complete.
- Retention now has an owner for every batch, which closes a gap that exists today.
- `agentIdentity` carries user names. The `evidence` class is therefore
  auditor-only, and the guide says why.
- Integrity is stronger than before in what it detects, and no stronger against a
  cluster administrator unless the chain head is anchored outside the cluster.
- Reads cannot be audited on every managed platform, and the guide says which.
- If the object count makes a CRD copy unsuitable even with segments, the fallback is
  option D, which the extension server planned for US-0121 could host as virtual
  read-only resources.

## Alternatives considered

| Option | Why not |
| --- | --- |
| A. Grant auditors `configmaps` in the controller namespace | Reads every ConfigMap there and every workspace's evidence; RBAC cannot narrow it by label or hashed name. Contradicts ADR-0031. |
| B. Keep ConfigMaps but write them in each workspace namespace | A role then needs `configmaps` in the workspace namespace and reads every ConfigMap there, including the team's own configuration. Also has the termination deadlock and the loss of evidence with the namespace. |
| C. `AuditBatch` as the primary store, written by the writers in the workspace namespace (the first draft) | Creating an object in a terminating namespace is refused, so the write-ahead audit of cascade deletes fails and the namespace cannot finish deleting; evidence is deleted with the namespace; every writer needs a new permission in every namespace; it needs a writer switch, a rollback mode and a one-time import; and the audit webhook would audit its own batches. |
| D. An aggregated evidence API (virtual read-only resources) | Server-side filtering and no etcd growth, but a new always-on component with its own availability, TLS and registration. Kept as the fallback and as a candidate for the US-0121 extension server. |
| E. A controller-hosted HTTP endpoint that does TokenReview and SubjectAccessReview | TokenReview authenticates a bearer token and cannot authenticate a client certificate, so certificate principals, which the kind tier proves matter, would be refused. Also a new component. |
| F. A webhook or CEL authorizer that reads label selectors (KEP-4601) | Needs an authorization configuration on the API server, which managed services do not offer to customers, and moves policy out of RBAC. |
| G. Read old evidence with the auditor's credentials (dual read) | Cannot work: the auditor is denied ConfigMaps (decision 1), so the legacy read returns `Forbidden`, and ignoring that error silently drops evidence. Granting ConfigMaps to make it work is option A. |
| H. Write every batch to both a ConfigMap and an `AuditBatch` | Two creates are not one atomic append, so a failure between them leaves the stores different. A projection from the system of record is rebuildable and keeps the append atomic. |
| I. A hash chain built by the writers | Needs a total order across concurrent writers (webhook replicas, gateways), so it serializes appends or adds a sequencer on the write-ahead path. Per-writer chains do not prove completeness. The projector is a single sequencer off that path, which is why the chain is built there (decision 9). |
| J. A finalizer that keeps workspace batches until retention ends | Blocks namespace deletion for the whole retention window, which operators will override by removing the finalizer, destroying the evidence anyway. |
| K. Sign the chain head, or require an external write-once sink, in v1 | Right for regulated customers, and CloudTrail signs its digests, but it needs key management or infrastructure outside the cluster for every install. The head is exported so operators can anchor or sign it. |
| L. A one-to-one `AuditBatch` per ledger batch | Simple and idempotent, but one object per event doubles an object count that already stresses etcd and listing, and gives no unit to chain. Segments are the aggregation step comparable systems take. |
| M. Restrict deletion of `AuditBatch` by admission | Protects a copy that is rebuildable from the ledger, and risks a namespace stuck in `Terminating` if the namespace controller's identity differs from the one the rule allows (it does between clusters). RBAC and the reconcile protect it instead. |
| N. Pseudonymize `agentIdentity` at write time | Removes the main value of the record, who did what, and needs a mapping that is itself personal data. Retention is the control. |

## Out of scope

Changing what the platform records; batching the ledger's writers; evidence held in
other ConfigMaps (model-call health, cost, runtime approval records), which are
operational state and not auditor evidence and keep their admission protection; an
auditor's write access to anything; signing the chain head and an external write-once
export (supported by exposing the head); and the legal choice of a retention window.

## References

- [KEP-4601: Authorize with selectors][kep-4601]
- [Kubernetes: Admission controllers, NamespaceLifecycle][k8s-nslc]
- [Kubernetes: Auditing][k8s-audit]
- [Kubernetes: CustomResourceDefinition validation rules][k8s-cel]
- [AWS CloudTrail: Log file integrity validation][cloudtrail]
- [Kubernetes: Configure the aggregation layer][k8s-agg]
- [Kubernetes: Set up an extension API server][k8s-ext]
- [ADR-0003: API server authentication](0003-apiserver-authentication.md)

[kep-4601]: https://www.kubernetes.dev/resources/keps/4601/
[k8s-nslc]: https://kubernetes.io/docs/reference/access-authn-authz/admission-controllers/#namespacelifecycle
[k8s-audit]: https://kubernetes.io/docs/tasks/debug/debug-cluster/audit/
[k8s-cel]: https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definitions/#validation-rules
[cloudtrail]: https://docs.aws.amazon.com/awscloudtrail/latest/userguide/cloudtrail-log-file-validation-intro.html
[k8s-agg]: https://kubernetes.io/docs/tasks/extend-kubernetes/configure-aggregation-layer/
[k8s-ext]: https://kubernetes.io/docs/tasks/extend-kubernetes/setup-extension-api-server/
