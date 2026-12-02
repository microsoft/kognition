# ADR-0033: Auditor access to evidence stored outside CRDs

- Status: Proposed.
- Date: 2026-11-30. Revised after review (see "What changed in this revision").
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

The first draft made `AuditBatch` the place writers append to, in the workspace
namespace. Review against the code found that this has three defects, and one
reader defect that any design must avoid (all under "Constraints from the code").
The design now keeps the ConfigMap ledger as the system of record and adds
`AuditBatch` as a read model that a controller projects from it. This removes the
writer switch, the rollback mode and the separate importer, and it removes the
deadlock and the loss of evidence with a namespace. The earlier design is kept as
alternative C. The audit-writer content review (OD-5e) is done and recorded in
decision 8.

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

**Constraints from the code.** These decide the design, and each was read from the
source, not assumed.

1. **Audit is write-ahead and denies on failure.** The `audit.kognition.dev`
   webhook covers `CREATE`, `UPDATE` and `DELETE` on every `kognition.dev` kind. If
   the entry cannot be stored, the handler returns an error response and the
   request is denied (`internal/k8s/webhook/webhook.go`). Today the ledger is in the
   controller namespace, which always accepts creates. If the ledger moved into the
   workspace namespace, the `NamespaceLifecycle` admission plugin would refuse to
   create an object in a namespace that is terminating
   ([admission controllers][k8s-nslc]), so the audit of every cascade delete would
   fail, the deletes would be denied, and the namespace could not finish deleting.
   The same webhook would also try to audit the creation of `AuditBatch` itself.
2. **Objects in a namespace are deleted with it.** Evidence kept only in the
   workspace namespace is destroyed by anyone who may delete that namespace, which
   is the opposite of an audit trail.
3. **The current reader writes.** `ConfigMapStore.Query` with an agent filter calls
   `ensureIdentityIndex`, which updates labels on existing batches and creates an
   index marker, using the reader's credentials. A read-only evidence role cannot do
   that, and giving it `update` would break the immutability the role depends on.
   Writers already set the agent labels at create time, so the index step is needed
   only for batches written before it existed.
4. **There is one object per event, not per batch.** The writers read (the webhook,
   the gateways and the reconcilers) call `Record` or `RecordBeforeExec`, which
   append one entry, so the ledger holds one ConfigMap per audit event. No caller of
   `RecordBatch` was found among them; T-0466 confirms this before sizing.
   `Query` lists in pages of 100 and refuses after 10 pages unless the filter names a
   workspace and an agent. Any design inherits that scale and must say what it adds.

**How comparable systems expose evidence.** Kubernetes puts evidence behind the API
so that RBAC decides: events, `pods/log` and `pods/exec` are resources or
subresources with their own verbs. Policy tools publish results as namespaced
objects (for example policy reports) that namespace RBAC reads directly; the report
is a derived view, and the engine that produced it keeps running. Where volume or
shape does not fit an object, an extension API server registered through the
aggregation layer lets the kube-apiserver authenticate the caller and authorize
against RBAC on virtual resources ([aggregation layer][k8s-agg], [extension API
server][k8s-ext]).

## Decision

1. **Auditors read evidence through Kubernetes RBAC on a Kognition resource, not
   through ConfigMaps.** No shipped role is granted `configmaps`, in any namespace.

2. **The ConfigMap ledger stays the system of record, and writers do not change.**
   Appends remain one atomic create in the controller namespace, with the same
   write-ahead and deny-on-failure behavior, the same admission protection and the
   same retention. There is no writer switch and no rollback mode, because nothing
   about the write path moves. This is what removes constraints 1 and 2: audit never
   depends on a workspace namespace being writable, and evidence outlives the
   workspace.

3. **`AuditBatch` (`kognition.dev/v1alpha1`) is a namespaced, immutable read model of
   the ledger.** One object per ledger batch, in the namespace of the workspace the
   batch belongs to (the controller namespace for entries with no workspace, today
   recorded as `cluster`). It has the source batch's name, so a repeat creates
   nothing. It carries the entries unchanged, the same workspace and agent labels,
   an annotation naming the source ConfigMap and its entry count, and `spec.digest`,
   the SHA-256 of the entries. A batch whose namespace is missing or terminating is
   not projected; the source is kept. This makes the namespace, which RBAC can
   express, carry the workspace boundary for readers, without making the namespace
   the owner of the evidence.

4. **A new access class, `evidence`, holds `AuditBatch`.** `kognition-auditor` gets
   `get`, `list` and `watch` on it in its namespace; the cluster-bound
   `kognition-platform-admin` gets read so that platform-level evidence is
   reachable. An operator who binds the auditor in the controller namespace reads
   the `cluster` entries. No other human role holds the class, and no human role
   holds `create`, `update` or `delete` on it. The catalog's rule that every shipped
   kind has exactly one class, and the test that enforces it, cover the new kind.

5. **Only the controller identity creates it, and nobody edits it.** A
   ValidatingAdmissionPolicy admits `AuditBatch` creation only from the controller
   identity, refuses every update, and admits deletion only from the controller
   (retention) and from the Kubernetes namespace controller, whose cascade deletes
   a namespace's objects. The audit handler returns early for `AuditBatch`, so the
   projection is not itself audited into the ledger, which would loop; its changes
   are recorded by the API server audit policy (decision 11).

6. **A projector copies the ledger into `AuditBatch` continuously.** It runs as the
   controller's identity, which already has `get`, `list` and `create` on ConfigMaps
   in the controller namespace and needs `create` on `AuditBatch`; the chart must
   confirm `watch` (or the projector lists on an interval). History and new evidence
   take the same path, so there is no separate import. For each source batch it
   verifies the entry count and IDs, applies the content rule of decision 8, computes
   the digest, and creates the object. A batch that carries content is not
   projected, stays in the ledger and is reported. The source is never modified. The
   projector periodically re-reads sources and compares digests; a mismatch raises
   an event and a metric, and the copy is not trusted. A failed projection never
   affects an append. It reports a lag metric and a condition; readers tell an
   auditor that evidence is projected asynchronously, and from which time it is
   complete, rather than returning a silently partial answer.

7. **Readers use the caller's own credentials on `AuditBatch` only, and never
   write.** `kognitionctl dashboard` and the trust-decision query read `AuditBatch`
   objects through the caller's kubeconfig, and a hosted Studio does so with the
   person's token (ADR-0032). `observability.QueryTrustDecisions` is unchanged. A
   new `AuditQueryStore` reads `AuditBatch` and does not call the identity-index
   step, because the projector sets the agent labels at create time. Certificate and
   token principals both work, because the kube-apiserver authenticates both.
   Nothing reads a ledger ConfigMap with an auditor's credentials: decision 1 denies
   them, so a fallback to ConfigMaps would only receive `Forbidden`.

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
   - This ADR adds three things: the digest on each projected batch, checked on
     read and on reconcile, so a copy that differs from its source is detected; the
     reconcile itself; and the API server audit of non-writer changes (decision 11),
     so an attempt by a privileged identity is recorded where operators already ship
     logs off the cluster.
   - The digest is not an anchor by itself, because anyone able to rewrite a batch
     could rewrite its digest. It becomes tamper evidence when an operator exports
     digests, or the batches, to a write-once store outside the cluster. That export
     is a deployment control, and the stable `AuditBatch` object is its source.
   - A hash chain across batches is not adopted here (alternative I).

10. **Retention, personal data and erasure.** Retention keeps its existing
    per-workspace window and now applies to both kinds with one cutoff, so the read
    model never outlives the record it copies; the projector does not delete on its
    own. `agentIdentity` carries user names, which the identity provider may make an
    email address or a directory id. The ledger is an immutable security record, so
    per-person erasure is not offered; the retention window is the control, the
    `evidence` class is auditor-only, and the guide says so for data-protection
    reviewers. Whether to pseudonymize user names is OD-5g.

11. **Reading and changing evidence is itself auditable.** Reads of `auditbatches`
    are Kubernetes API requests. The access-control guide documents an API server
    audit policy that records reads at Metadata level, and records create, update,
    patch and delete by every principal other than the controller identity (the
    projector's own writes are omitted by user, to avoid a second copy of the
    ledger in the API server log). The audit of the audit is the platform's own.

12. **Standalone mode is unchanged.** It keeps its API server, its database and the
    authentication of ADR-0003.

**Scale and cost.** The projection doubles the object count of the ledger (constraint
4), and one object per event is already the dominant cost. That is acceptable only if
it is measured: T-0466 includes a load test that reports objects, etcd size and
projection lag at a stated event rate and retention window, and the projection is
enabled by default only where the auditor role is installed (OD-5d). Batching
writers, so one object holds many events, is the real fix and is a separate change.

**Acceptance (extends TC-0413).** On a real cluster with certificate and token
principals:

- an auditor reads the batches in its namespace and not another's; a principal
  without the role is refused; no shipped role reads a ConfigMap in the controller
  namespace; no human creates, updates or deletes a batch (the admission policy
  refuses it); no reader updates or creates anything while reading;
- after the projector catches up, the auditor's query over a range returns the same
  entries (count and IDs) as an administrator's read of the ledger for that range,
  and running the projector again creates nothing;
- a batch that carries content is not projected and is reported; a copy altered
  behind the projector's back is detected by the reconcile;
- deleting a workspace namespace that holds batches completes, with no delete denied
  because of audit, and the source ledger batches stay readable by an administrator
  until retention removes them;
- stopping the projector does not fail an append or deny an admission; readers
  report the lag instead;
- the audit webhook does not write an entry for an `AuditBatch`; and the content
  rule's test passes for every writer.

## Open decisions

| ID | Question | Proposed default | Blocks |
| --- | --- | --- | --- |
| OD-5a | Read model `AuditBatch` (decision 3), an aggregated evidence API (option D), or `AuditBatch` as the primary store (option C)? | Read model: no new always-on server, native RBAC, writers and fail-closed audit unchanged. | T-0466 |
| OD-5b | Who reads `evidence`? | `kognition-auditor` in its namespace and `kognition-platform-admin` cluster-wide. | T-0466 |
| OD-5c | How does old evidence reach the auditor? | The projector backfills it by the same path as new evidence (decision 6). The auditor never reads ConfigMaps. | T-0466 |
| OD-5d | Is the projection on by default? | On when the shipped auditor role is installed, because it doubles ledger objects and has no reader otherwise. | T-0466 |
| OD-5e | Do current writers record content in `details`? | **Resolved by review (decision 8): no agent data; reviewer and system justification text is allowed, capped and documented.** Kept as a standing test. | — |
| OD-5f | How much tamper evidence does the first release claim? | Admission immutability, digest and reconcile, and API server audit of non-writer changes (decision 9). No hash chain, and no built-in external export. | T-0466 |
| OD-5g | Are user names in entries pseudonymized? | No: kept for the retention window, documented for data-protection review. | T-0466 |
| OD-5h | What projection lag is acceptable? | Target under one minute; raise a condition and an alert past five. | T-0466 |

## Consequences

- The auditor role works the way every other role does: bind it in a namespace and
  it reads that namespace's evidence, with `kubectl` or Kognition tools, and the
  integration with the person's identity provider is unchanged.
- The write path, its atomicity and its fail-closed behavior are untouched, and a
  team's evidence survives the deletion of its namespace until retention removes it,
  readable by platform administrators. After a workspace is deleted its auditor can
  no longer read it through that namespace; this is the intended separation.
- The platform gains a CRD, its admission rule, a projector with a lag metric and a
  reconcile, a read-only reader and an audit policy recipe. It does not gain a
  server. The cost is a second copy of the ledger (constraint 4) and a bounded lag.
- Evidence read through `AuditBatch` is eventually consistent. Readers state the
  coverage time instead of presenting partial results as complete.
- `agentIdentity` carries user names. The `evidence` class is therefore
  auditor-only, and the guide says why.
- Integrity is stronger than before in what it detects and no stronger against a
  cluster administrator. Customers who need that add the external write-once export.
- If the object count makes a CRD copy unsuitable, the fallback is option D, which
  the extension server planned for US-0121 could host as virtual read-only
  resources.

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
| I. A hash chain across batches | Needs a total order across concurrent writers (webhook replicas, gateways), so it serializes appends or adds a sequencer on the write-ahead path. Per-writer chains do not prove completeness. Revisit together with an external anchor. |
| J. A finalizer that keeps workspace batches until retention ends | Blocks namespace deletion for the whole retention window, which operators will override by removing the finalizer, destroying the evidence anyway. |
| K. Require an external write-once sink | Right for regulated customers, but mandates infrastructure outside the cluster for every install. Offered as an optional deployment control (decision 9). |

## Out of scope

Changing what the platform records; batching writers; evidence held in other
ConfigMaps (model-call health, cost, runtime approval records), which are operational
state and not auditor evidence and keep their admission protection; an auditor's
write access to anything; an external write-once export; and retention policy
beyond keeping the existing window.

## References

- [KEP-4601: Authorize with selectors][kep-4601]
- [Kubernetes: Admission controllers, NamespaceLifecycle][k8s-nslc]
- [Kubernetes: Auditing][k8s-audit]
- [Kubernetes: Configure the aggregation layer][k8s-agg]
- [Kubernetes: Set up an extension API server][k8s-ext]
- [ADR-0003: API server authentication](0003-apiserver-authentication.md)

[kep-4601]: https://www.kubernetes.dev/resources/keps/4601/
[k8s-nslc]: https://kubernetes.io/docs/reference/access-authn-authz/admission-controllers/#namespacelifecycle
[k8s-audit]: https://kubernetes.io/docs/tasks/debug/debug-cluster/audit/
[k8s-agg]: https://kubernetes.io/docs/tasks/extend-kubernetes/configure-aggregation-layer/
[k8s-ext]: https://kubernetes.io/docs/tasks/extend-kubernetes/setup-extension-api-server/
