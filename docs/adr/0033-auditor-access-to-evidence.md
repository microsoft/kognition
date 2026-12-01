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

5. **Readers use the caller's own credentials, so no new server exists.**
   `kognitionctl dashboard` and the trust-decision query read `AuditBatch` objects
   through the caller's kubeconfig, and a hosted Studio does so with the person's
   token (ADR-0032). The query logic (`observability.QueryTrustDecisions`) is
   unchanged. It works for certificate and token principals alike, because the
   kube-apiserver authenticates both.

6. **Entries stay metadata.** A writer that needs to point at content records an
   identifier or a digest, never the content, so that the `evidence` class does not
   carry the `data` class by the back door (TC-0413). The first task of T-0466 is to
   review the `reasoning_step`, `tool_call`, `model_call` and `knowledge_query`
   writers against this rule and add a test that fails if an entry's `details`
   carries a prompt, a result or record content.

7. **Migration is by dual read, not by rewriting.** A chart value selects where
   writers append: `configmap` (today's behavior, the default in the first release)
   and `crd`. The query reads both for the retention window, so a switch loses
   nothing, and old ConfigMaps keep their admission protection until retention
   removes them. The default moves to `crd` in a later release.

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
refuses it); a switch of the writer between `configmap` and `crd` leaves the query
result unchanged; and the content rule's test passes for every writer.

## Open decisions

| ID | Question | Proposed default | Blocks |
| --- | --- | --- | --- |
| OD-5a | Use a CRD (decision 2) or an aggregated evidence API (option D)? | CRD: no new component, native RBAC, works with the existing readers. | T-0466 |
| OD-5b | Who reads `evidence`? | `kognition-auditor` in its namespace and `kognition-platform-admin` cluster-wide. | T-0466 |
| OD-5c | Migrate old batches or only read both? | Read both for the retention window; no rewrite. | T-0466 |
| OD-5d | Does the first release keep `configmap` as the default writer? | Yes, with `crd` opt-in, then flip after a release. | T-0466 |
| OD-5e | Do any current writers record content in `details`? | Unknown for the reasoning, tool, model and knowledge writers; review first (decision 6). | T-0466 |

## Consequences

- The auditor role works the way every other role does: bind it in a namespace and
  it reads that namespace's evidence, with `kubectl` or Kognition tools, and the
  integration with the person's identity provider is unchanged.
- The ledger moves from one namespace to the namespaces it describes, so a team's
  evidence lives, and is deleted with, its workspace. Platform events stay in the
  controller namespace.
- The platform gains a CRD and its schema, admission rule, printer columns and a
  second reader for a while. Object size and etcd load are the same as the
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
