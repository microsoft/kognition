# ADR-0033: Auditor access to evidence stored outside CRDs

- Status: Proposed.
- Date: 2026-11-30.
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

## Context

**What the evidence is and where it lives.**

- The audit ledger is a set of immutable ConfigMaps named `kognition-audit-<32
  hex>` in the controller namespace, labeled `kognition.dev/cognitive-audit`,
  `kognition.dev/audit-workspace` and `kognition.dev/audit-agent-*`, each holding
  one batch in `entries.json` (at most 900 KiB, so an append is one atomic create).
  The resource webhook and the memory gateways write them
  (`internal/k8s/audit/configmap_store.go`). A ValidatingAdmissionPolicy lets only
  the audit writers create a ConfigMap of that name and shape.
- An entry records who and what, not content: `agentIdentity` (a user name for an
  admission attempt), `workspace` (the namespace), `eventType`, `subjectKind`,
  `subjectRef`, `verb`, trace ids, and a `details` object. The writers inspected
  record identifiers (an admission attempt's `phase` and `outcome`; a memory
  operation's volume handle and record id), not record content. The event types
  also include `reasoning_step`, `tool_call`, `model_call` and `knowledge_query`,
  whose writers must be checked for the same property (decision 6).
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

**How comparable systems expose evidence.** Kubernetes puts evidence behind the API
so that RBAC decides: events, `pods/log` and `pods/exec` are resources or
subresources with their own verbs. Policy tools publish results as namespaced
objects (for example policy reports) that namespace RBAC reads directly. Where
volume or shape does not fit an object, an extension API server registered through
the aggregation layer lets the kube-apiserver authenticate the caller and authorize
against RBAC on virtual resources ([aggregation layer][k8s-agg], [extension API
server][k8s-ext]).

## Decision

1. **Auditors read evidence through Kubernetes RBAC on a Kognition resource, not
   through ConfigMaps.** No shipped role is granted `configmaps`, in any namespace.

2. **The audit ledger becomes a namespaced, immutable, controller-written resource,
   `AuditBatch` (`kognition.dev/v1alpha1`).** One object per batch, in the namespace
   of the workspace the entries belong to (the controller namespace for entries with
   no workspace, today recorded as `cluster`). The batch keeps today's properties:
   an append is one atomic create, the payload stays within the 900 KiB bound, and
   the labels that the query uses are kept. This makes the namespace, which RBAC
   can express, carry the workspace boundary.

3. **A new access class, `evidence`, holds `AuditBatch`.** `kognition-auditor` gets
   `get`, `list` and `watch` on it in its namespace; the cluster-bound
   `kognition-platform-admin` gets read so that platform-level evidence is
   reachable. No other human role holds it, and no human role holds `create`,
   `update` or `delete` on it. The catalog's rule that every shipped kind has
   exactly one class, and the test that enforces it, cover the new kind.

4. **Only the audit writers write it, and nobody edits it.** The existing
   ValidatingAdmissionPolicy for the ledger is extended to `AuditBatch`: creation
   only by the writers, no update, and deletion only by retention. The writers get
   `create` on the kind in the managed namespaces, as they do for other
   controller-written kinds.

5. **Readers use the caller's own credentials on `AuditBatch` only, so no new
   server exists.** `kognitionctl dashboard` and the trust-decision query read
   `AuditBatch` objects through the caller's kubeconfig, and a hosted Studio does so
   with the person's token (ADR-0032). The query logic
   (`observability.QueryTrustDecisions`) is unchanged. It works for certificate and
   token principals alike, because the kube-apiserver authenticates both. Nothing
   reads a legacy ledger ConfigMap with an auditor's credentials: decision 1 denies
   them, so a reader that fell back to ConfigMaps would only receive `Forbidden`.

6. **Entries stay metadata.** A writer that needs to point at content records an
   identifier or a digest, never the content, so that the `evidence` class does not
   carry the `data` class by the back door (TC-0413). The first task of T-0466 is to
   review the `reasoning_step`, `tool_call`, `model_call` and `knowledge_query`
   writers against this rule and add a test that fails if an entry's `details`
   carries a prompt, a result or record content.

7. **Migration is a privileged copy into `AuditBatch`, not a read by the auditor.**
   A chart value selects where writers append: `crd` (the default) or `configmap`
   (today's behavior, kept for one release as a rollback). History moves by an
   importer that runs as the controller's identity. The chart already gives that
   identity `get`, `list` and `create` on ConfigMaps in the controller namespace, and
   decision 4 gives it `create` on `AuditBatch`, so it is the party that can read the
   legacy ledger and write the new one without widening any human role:
   - It copies each legacy ledger ConfigMap into one `AuditBatch` in the batch's
     workspace namespace. The copy is one to one, because a batch already holds a
     single workspace (`AppendBatch` enforces it), and it keeps the object name,
     which is derived from the entry IDs. A repeat therefore creates nothing, and
     the importer is safe to run again, to resume, and to catch batches written to
     ConfigMaps just before the switch.
   - Entries are copied unchanged. An annotation records the source ConfigMap and
     the entry count, and the importer verifies the count and the set of entry IDs
     before it marks a batch done.
   - It applies the content rule of decision 6 to each batch. A batch whose
     `details` carry content is not imported, stays where it is, and is reported,
     so migration cannot widen who can read content.
   - Legacy ConfigMaps keep their admission protection until retention removes
     them. Retention covers both kinds for the window.
   - Until the importer reports that it is complete, the readers tell an auditor
     that evidence before a stated time is not yet available to the role, rather
     than returning a silently partial answer.

   In `configmap` mode an auditor sees no ledger evidence at all, only CRD evidence;
   that is the accepted cost of the rollback and is documented. Platform
   administrators who hold cluster-wide rights can still read legacy ConfigMaps
   directly. Switching back from `crd` to `configmap` does not copy `AuditBatch`
   objects back; they stay readable under RBAC.

8. **Reading evidence is itself auditable.** Reads of `auditbatches` are Kubernetes
   API requests. The access-control guide documents an API server audit policy rule
   that records them at Metadata level, so the audit of the audit is the platform's
   own.

9. **Standalone mode is unchanged.** It keeps its API server, its database and the
   authentication of ADR-0003.

**Acceptance (extends TC-0413).** On a real cluster with certificate and token
principals: an auditor reads the batches in its namespace and not another's; a
principal without the role is refused; no shipped role can read a ConfigMap in the
controller namespace; no human can create, update or delete a batch (the webhook
refuses it); no reader uses an auditor's credentials on a ConfigMap; after the
importer completes, the auditor's query over a range returns the same entries
(count and IDs) as an administrator's read of the legacy ConfigMaps for that range;
running the importer again creates nothing; a legacy batch that carries content is
not imported and is reported; before completion the readers state the coverage gap;
and the content rule's test passes for every writer.

## Open decisions

| ID | Question | Proposed default | Blocks |
| --- | --- | --- | --- |
| OD-5a | Use a CRD (decision 2) or an aggregated evidence API (option D)? | CRD: no new component, native RBAC, works with the existing readers. | T-0466 |
| OD-5b | Who reads `evidence`? | `kognition-auditor` in its namespace and `kognition-platform-admin` cluster-wide. | T-0466 |
| OD-5c | How does old evidence reach the auditor? | A controller-identity importer copies each legacy batch into an `AuditBatch` (decision 7). The auditor never reads ConfigMaps, so a dual read with its credentials is not an option. | T-0466 |
| OD-5d | Which writer is the default in the first release? | `crd`, shipped in the same release as the importer and the reader changes, with `configmap` selectable for one release as a rollback. A `configmap` default would leave all new evidence unreadable to the auditor. | T-0466 |
| OD-5e | Do any current writers record content in `details`? | Unknown for the reasoning, tool, model and knowledge writers; review first (decision 6). | T-0466 |

## Consequences

- The auditor role works the way every other role does: bind it in a namespace and
  it reads that namespace's evidence, with `kubectl` or Kognition tools, and the
  integration with the person's identity provider is unchanged.
- The ledger moves from one namespace to the namespaces it describes, so a team's
  evidence lives, and is deleted with, its workspace. Platform events stay in the
  controller namespace.
- The platform gains a CRD and its schema, admission rule, printer columns, and an
  importer (with its progress report) for as long as legacy batches exist. Object size and etcd load are the same as the
  ConfigMaps they replace (the 900 KiB bound and the 1.5 MiB object limit do not
  change), but a `list` returns whole batches, so readers must page and filter by
  the labels.
- `agentIdentity` carries user names. The `evidence` class is therefore
  auditor-only, and the guide says why.
- If the object count or the retention window makes a CRD unsuitable, the fallback
  is option D, which the same extension server planned for US-0121 could host as
  virtual read-only resources.

## Alternatives considered

| Option | Why not |
| --- | --- |
| A. Grant auditors `configmaps` in the controller namespace | Reads every ConfigMap there and every workspace's evidence; RBAC cannot narrow it by label or hashed name. Contradicts ADR-0031. |
| B. Keep ConfigMaps but write them in each workspace namespace | A role then needs `configmaps` in the workspace namespace and reads every ConfigMap there, including the team's own configuration. |
| C. `AuditBatch` CRD (chosen) | See the decision. |
| D. An aggregated evidence API (virtual read-only resources) | Server-side filtering and no etcd growth, but a new always-on component with its own availability, TLS and registration. Kept as the fallback and as a candidate for the US-0121 extension server. |
| E. A controller-hosted HTTP endpoint that does TokenReview and SubjectAccessReview | TokenReview authenticates a bearer token and cannot authenticate a client certificate, so certificate principals, which the kind tier proves matter, would be refused. Also a new component. |
| F. A webhook or CEL authorizer that reads label selectors (KEP-4601) | Needs an authorization configuration on the API server, which managed services do not offer to customers, and moves policy out of RBAC. |
| G. Migrate by a dual read with the auditor's credentials | Cannot work: the auditor is denied ConfigMaps (decision 1), so the legacy read returns `Forbidden`, and ignoring that error silently drops legacy evidence. Granting ConfigMaps to make it work is option A. |
| H. Write every batch to both a ConfigMap and an `AuditBatch` | Two creates are not one atomic append, so a failure between them leaves the stores different. A one-time, idempotent copy by a privileged identity keeps the append atomic and the stores comparable. |

## Out of scope

Changing what the platform records; evidence held in other ConfigMaps (model-call
health, cost, runtime approval records), which are operational state and not
auditor evidence and keep their admission protection; an auditor's write access to
anything; and retention policy beyond keeping the existing window.

## References

- [KEP-4601: Authorize with selectors][kep-4601]
- [Kubernetes: Configure the aggregation layer][k8s-agg]
- [Kubernetes: Set up an extension API server][k8s-ext]
- [ADR-0003: API server authentication](0003-apiserver-authentication.md)

[kep-4601]: https://www.kubernetes.dev/resources/keps/4601/
[k8s-agg]: https://kubernetes.io/docs/tasks/extend-kubernetes/configure-aggregation-layer/
[k8s-ext]: https://kubernetes.io/docs/tasks/extend-kubernetes/setup-extension-api-server/
