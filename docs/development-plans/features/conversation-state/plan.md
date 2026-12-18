# Conversation State, Durability, and Cross-Region Recovery Plan

- Status: proposed architecture and phased implementation plan; no runtime
  implementation, backend qualification, deployment, or activation is approved
  by this document.
- Date: 2026-12-01, using the feature owner's local date.
- Source baseline: `580accfa84063f71b836b755d68f66a3f816b7ed`, plus the inspected
  working tree. Existing unrelated edits were left untouched. This is not a
  clean-tree test or release attestation.
- Confirmed by the feature owner: opt-in first with existing defaults unchanged;
  pause uncertain conversations rather than risk duplicate or unauthorized
  effects; target no loss of acknowledged completed turns within the future HA
  profile's declared regional-failure model.
- Everything else below is a recommendation or an explicit open decision.
- Traces: existing runtime/checkpoint/conformance requirements FR-0600,
  FR-0601, FR-0602, FR-0603; cost/audit requirements FR-0701, FR-0702.
  Cross-installation HA and any new public resources need their own approved
  requirements and backlog allocation before implementation. This plan does
  not mark existing stories complete or allocate new permanent identifiers.

## 1. Recommendation and boundaries

Introduce a narrow, Kognition-owned conversation lifecycle with a pluggable
state backend. Start embedded: an interface is not necessarily a network
service. Offer an explicit ephemeral implementation and a qualified durable
implementation; a separately deployed remote adapter is an optional extension.
Reuse existing store, encryption, runtime checkpoint, identity, and gateway
patterns. Do not build a general-purpose storage platform, a second plugin
framework, or a replacement effect/accounting ledger.

Separate four promises:

| Profile | Promise | Does not imply |
| --- | --- | --- |
| Ephemeral | Continuity within the explicitly documented process lifetime and bounds | Survival of restart, eviction, or regional failure |
| Durable, one installation | Recovery of committed turns after the qualified process/worker/storage failures | Cross-installation identity portability or uninterrupted in-flight execution |
| Cross-installation continuation | Another enrolled installation can restore compatible committed context under current authority | Safe recovery of every interrupted effect or regional zero-loss guarantees |
| Cross-region execution HA | Globally serialized ownership/admission, qualified evidence survival, and safe regional failover | Availability during all partitions, instantaneous recovery, or exactly-once arbitrary external effects |

Qualification belongs to the complete deployment profile: backend settings,
coordinator, runtimes, effect gateways, identity/policy sources, clients, and
failure model. A backend brand, health check, or `durable: true` declaration
cannot establish the last three promises.

Chat Completions versus Responses is a separate workstream. Preserve the current
inference protocol and gateway behavior throughout initial durability delivery.
Do not remove the Responses opt-out in the
[Python provider](../../../../runtime/agent/providers.py) as a persistence fix.

## 2. Current implementation and reusable foundations

These are source observations, not newly executed installed acceptance:

| Surface | Current behavior | Planning consequence |
| --- | --- | --- |
| [Python worker](../../../../runtime/agent/main.py) | Process-local conversation LRU; 64 conversations and up to 40 user/assistant pairs. Across invocations it retains the user and final assistant messages, not the complete tool loop. Missing conversation ID selects standalone behavior. | Preserve legacy semantics unless explicitly opted in. New stateful execution needs a complete, bounded checkpoint path, not only a different dictionary. |
| [LangGraph graph](../../../../runtime/agent/graph.py) | Model/tool state exists within execution; graph compilation has no configured persistent checkpointer. | A framework checkpointer is not already wired into controller-owned recovery. |
| [Go native adapter](../../../../internal/runtime/native/native.go) | In-memory session history; versioned checkpoints include messages and invocation-profile binding; quiescent-only checkpoint and explicit resume. | Reuse the public runtime contract, but checkpoint generation alone does not persist conversations. |
| [AutoGen worker](../../../../runtime/agent/autogen_graph.py) | Imports/exports SDK state, including tool context, and uses per-turn capabilities. | Retain adapter-owned state; never replace it with a lossy common transcript. |
| [AutoGen dispatcher](../../../../internal/k8s/dispatcher/external.go) and [recovery](../../../../internal/k8s/dispatcher/recovery.go) | Controller-session/AgentInstance binding, durable prepared/claimed/terminal records, terminal readback, and worker release after persistence. | Execution recovery is reusable but does not yet link future instances into one portable conversation. Existing effect/recovery owners must remain authoritative. |
| [Recovery store](../../../../internal/store/runtime_recovery.go) | Narrow CAS transitions implemented by [PostgreSQL](../../../../internal/store/postgres/runtime_recovery.go) and [Kubernetes](../../../../internal/k8s/cost/runtime_recovery.go). | Reuse mechanisms; do not turn immutable per-execution recovery records into mutable conversation heads. |
| [Standalone chat](../../../../internal/apiserver/chat_handler.go) and [CPI dispatcher](../../../../internal/controller/cpi_dispatcher.go) | Assemble instructions and current input without retrieving preceding conversation turns. | A session ID is not a uniform continuity contract. Opt-in support must be wired or explicitly rejected, not silently ignored. |
| [Interactive invocation](../../../../cmd/kognitionctl/cmd/agent_instance_invoke.go) | Carries conversation ID through AgentInstance session context; creates a new instance for a turn. | Conversation, turn, runtime session, and AgentInstance identities must be distinct. |
| [Semantic memory](../../../../runtime/agent/memory.py) | Explicit note store/recall, governed separately. | Do not reuse semantic retrieval as an authoritative checkpoint or execution journal. |
| [Workflow collaboration](../../../workflow-collaboration.md) | Has its own AgentJob/ledger lifecycle. | Ordinary conversation continuity does not automatically make WorkflowRuns or collaboration runs cross-region portable. |

Important existing limits differ: native and AutoGen state can reach 4 MiB,
the [recovery cipher](../../../../internal/runtime/recovery/cipher.go) accepts
512 KiB plaintext, recovery stores bound ciphertext to 768 KiB, and the
Kubernetes implementation bounds the encoded record to 800 KiB. Transport and
Kubernetes object limits add independent constraints. Nested JSON, base64, and
encryption overhead mean these numbers are not interchangeable. This plan does
not change them.

Some historical ADRs and runtime profile prose predate later acceptance records.
Use inspected source, the current [testing contract](../../../testing.md), and
exact scoped receipts rather than treating an old progress paragraph as the
complete current implementation.

## 3. Decision register

`Confirmed` records an explicit owner answer. `Proposed` is the recommended
direction, not implementation authorization. `Open` blocks its dependent phase.

| ID | Topic | Recommendation or question | Status / gate |
| --- | --- | --- | --- |
| D01 | Compatibility | Disabled-by-default opt-in; omitted fields retain existing behavior. | Confirmed |
| D02 | Failure priority | Pause when ownership, authorization, or effects are uncertain; never silently replay. | Confirmed |
| D03 | HA completion guarantee | No loss of acknowledged completed turns under a declared regional-failure model; accept added latency or unavailability. Numerical RTO and exact failure coverage remain open. | Target confirmed; details gate HA |
| D04 | Deployment shape | Embedded lifecycle and backend interface first; remote adapter optional, not a mandatory microservice. | Proposed; contract gate |
| D05 | Initial durable backend | Reuse PostgreSQL infrastructure where available. Evaluate bounded native Kubernetes persistence separately. Remote and multi-region profiles qualify independently. | Proposed; backend gate |
| D06 | Configuration surface | Operator-managed typed backend reference and workspace eligibility; Agent selection only within that authority. Decide whether existing configuration suffices before adding a new public kind. No caller-supplied URLs or free-form credential bags. | Open; schema gate |
| D07 | Conversation access | Bind authenticated owner/tenant and Agent scope. Define separate continue/read/export/delete/share permissions; an ID is not a credential. No default cross-user sharing. | Proposed; authority gate |
| D08 | State compatibility | Pin Agent incarnation/configuration, runtime/checkpoint schema, and invocation contract. Incompatible changes require a new conversation or explicit reviewed migration. Logical cross-installation bindings require a separate transfer contract. | Proposed; adapter/HA gates |
| D09 | Turn conflicts | One active turn per conversation; caller supplies stable turn ID and expected version. Reject competing stale submissions rather than auto-queue, merge, or branch. | Proposed; public contract gate |
| D10 | Retained content authority | Preserve provenance of tool/memory/knowledge/delegated content. Decide whether revocation blocks continuation or permits a reviewed safe transformation; opaque state without enforceable lineage cannot bypass revocation. | Open; authority gate |
| D11 | Retention and deletion | Explicit idle/absolute content expiry, replay-evidence horizon, backup retention, and legal-hold policy. Do not automatically inherit execution recovery's seven-day default or thirty-day ceiling. | Open; storage gate |
| D12 | Long contexts | Bound state and model input separately. Initially reject over-budget state explicitly; compaction/summarization is a separately approved semantic change, not automatic truncation. | Proposed; adapter gate |
| D13 | Client lifecycle | Distinguish accepted, provisional output, committed completion, blocked, and uncertain. Define disconnect/cancel, polling, and retry behavior across CLI, Studio, and API. | Open; client gate |
| D14 | Distributed commit | Choose durable repair intents/conditional promotion between conversation head, checkpoints, and existing effect/accounting owners; no unsupported cross-store transaction claim. | Open; execution gate |
| D15 | HA coordination | Active-active capacity with one globally fenced owner per conversation. Specify linearization points and fencing enforcement at every dispatch boundary. | Proposed; HA gate |
| D16 | HA identity and governance | Enrolled logical deployment/tenant/Agent identities mapped to local immutable identities; consistent live policy/revocation and global accounting authority. Never copy UIDs to manufacture equivalence. | Open; HA gate |
| D17 | Disaster restore | Coordinated restore plus anti-rollback/reconciliation barrier before new effects. Never make old database state eligible for execution merely because it was restored successfully. | Proposed; operations gate |
| D18 | Backend guarantees | Conformance must test actual conditional writes, read visibility, retention, recovery, and acknowledged failure behavior; eventual LWW is insufficient for execution ownership. | Proposed; backend gate |
| D19 | Inference APIs | Qualify Responses separately through existing model invocation contracts; retain Chat Completions behavior. Neither protocol determines durability. | Proposed; independent workstream |
| D20 | Scope | Deliver ordinary conversation continuity first. No initial automatic runtime/backend migration, conversation branching, arbitrary mid-tool resume, workflow federation, or exactly-once claim. | Proposed; phase approval |

Before implementation, resolve applicable rows in a new ADR and detailed
contract; do not rewrite accepted ADRs. Use the existing requirement/backlog
allocation process rather than inventing permanent IDs in code or tests.

## 4. Minimal target contracts

### 4.1 Separate identities and ownership

- A conversation is a scoped, versioned context lineage across turns.
- A turn has an immutable idempotency ID, canonical request digest, expected
  parent version, submitter attribution, and an authorized execution binding.
- A runtime session/AgentInstance is an execution location, not the conversation.
- A checkpoint has immutable content identity, adapter/schema version, complete
  protocol-required context, and exact compatibility metadata.
- An installation identity is distinct from a logical deployment identity.
  Equal namespace/Agent names in two clusters do not establish equivalence.
- Existing Model/Tool/Memory/Communication approval, effect, quota, and audit
  records remain the only authorities for their operations. A conversation
  coordinator references them; it does not duplicate their claim ownership.

Bind backend identity/configuration and content-policy version for the lifetime
of a conversation. A backend configuration edit cannot silently redirect it.

### 4.2 Narrow backend and coordinator responsibilities

Backend contract: create-if-absent, bounded immutable checkpoint/turn storage,
conditional version transitions, lookup after ambiguous acknowledgment, and
bounded retention/deletion. Describe supported failure guarantees explicitly.
For remote storage, use existing provider registration patterns where suitable,
authenticated service identity, verified transport, explicit egress, deadlines,
typed errors, and scoped credentials outside worker pods.

Coordinator: authorize admission/content release, sequence turns, resolve
compatibility, coordinate the existing execution path, conditionally publish a
committed conversation head, and recover incomplete bookkeeping without a second
effect. It may be an internal component; it is not a new execution framework.

For HA, either this backend or another qualified authority must provide globally
serialized ownership/admission. Advertising CAS locally in each write region is
not global coordination. Split content and coordination storage only if necessary,
with an explicit repair protocol and no distributed-transaction fiction.

An in-memory backend can serialize locally but cannot certify cross-process or
cross-region durability. Durable backend failure is an explicit unavailable or
blocked condition, never a fallback to RAM, a new empty conversation, or a
different provider.

### 4.3 Turn admission and completion

Proposed lifecycle vocabulary, not new public enum values:

1. Authenticate and authorize; resolve scope, exact configuration, backend,
   expected conversation version, limits, and idempotency digest.
2. Conditionally admit a turn against its parent version and ownership epoch.
   The same ID and digest returns retained status, subject to current access.
   Reusing an ID with different content/scope is a conflict. An ambiguous write
   is resolved by reading the same identity, not allocating a new one.
3. Restore only a committed compatible quiescent checkpoint. Admit a fresh
   execution through current policy, existing claims, and budgets. Never retain
   bearer credentials in a checkpoint or use old authorization as current proof.
4. Execute with bounded events and immutable turn identity. Earlier streamed
   output is provisional; a connection loss is not evidence that execution failed.
5. Persist the terminal result, complete checkpoint, usage, and required receipts.
   Where stores differ, record repairable intent and reconcile by exact identity.
6. Conditionally promote the conversation head only after required durable facts
   are confirmed. Return committed completion only after this barrier. Failed
   publication after a known completed execution is bookkeeping recovery, not
   permission to run the model or tools again.

Every transition needs a defined linearization point and crash-recovery action.
Keep effect outcome, accounting completion, conversation publication, and
client delivery distinct. A turn may have run even if no client received a reply.
No subsequent turn may skip an unresolved predecessor.

Cancellation first fences new admission/dispatch. Already committed operations
may still complete; cancellation acknowledgment and drained execution differ.
Specify treatment of partial tool effects, model refusals, approvals, and failed
turns before enabling the profile. A cancelled or approval-blocked execution is
not automatically a reusable checkpoint.

### 4.4 State fidelity, compatibility, and size

- Persist protocol-required messages/items, tool call/result IDs, adapter context,
  and documented replayable opaque items. Do not promise access to private model
  reasoning or invent a common format that strips SDK state.
- Keep a user-visible transcript as a bounded projection if required, never a
  second authoritative history that can diverge from the checkpoint.
- Durable content references need the same retention/access/integrity guarantees
  as inline data, including attachments, images, files, citations, and remote
  provider handles. An expiring URL is not durable content.
- Pin compatibility separately from live authorization: instructions and
  runtime/invocation formats cannot silently change, while permission revocation
  must still take effect. Reject unsupported restore before allocating execution.
- Restore must not deserialize executable factories, import arbitrary components,
  or trust persisted instruction roles supplied by an untrusted caller.
- Negotiate the effective maximum across runtime, serialization, encryption,
  transport, backend object, and model-context limits. Test worst-case escaping
  and nested encodings at exact boundaries, not only average text.
- No automatic backend/runtime migration, summarization, trimming, or fork.
  Any later transformation needs explicit authority, lineage, versioning,
  accounting for extra inference, and proof that it cannot replay prior effects.

## 5. Authority, privacy, and operations decisions

### 5.1 Access and previously authorized content

Current permission to invoke an Agent does not necessarily authorize reading a
prior user's conversation. Enforce scope before revealing existence, status,
checkpoint content, or results. Scope idempotency records accordingly and
recheck authorization on duplicate requests and polling.

Restored history can carry data whose MemoryGrant, knowledge access, delegation
policy, or sharing permission was later revoked. A result already copied into
opaque SDK state cannot be protected by checking only the next tool call.
Define retained provenance and conservative handling before durable restore.
For an initial strict profile, blocking continuation when content cannot be
released safely is preferable to silent leakage or unsound redaction.

Conversation persistence must not expand the set of backend writes available to
LLM tools. Workers receive only the scoped checkpoint needed for a turn, not
storage master credentials or arbitrary access to other conversations.

### 5.2 Encryption, retention, deletion, and backups

- Reuse reviewed encryption primitives/key delivery, not necessarily the existing
  AAD schema verbatim: it is bound to an execution instance. New conversation
  envelopes need a new reviewed domain/version binding tenant, logical scope,
  checkpoint identity/version, configuration, and expiry.
- Authentication/integrity is not rollback protection. Add a committed-version
  authority; a correctly encrypted old checkpoint must not replace newer state.
- Define key rotation/removal across both regions, retained read keys, recovery
  credentials, key loss, and deletion. Missing keys block restore explicitly.
- Separate content expiry from replay/uncertainty evidence. Never age-delete an
  unresolved claim or use a blanket TTL over all records.
- Fence admission before deletion and drain admitted operations. Specify when
  content, projections, attachments, replicas, caches, exports, and backups are
  erased, and what minimal protected tombstone/evidence remains.
- Specify legal holds, data residency/region allow-lists, tenant offboarding,
  backend uninstall, and export permissions. Do not imply immediate backup
  erasure when the selected backup system cannot provide it.
- Test restore from an older database backup against newer external effect,
  quota, revocation, key, and deletion evidence. Recover under a new recovery
  generation and reconcile before re-enabling dispatch; never recover by
  deleting claims or automatically resubmitting uncertain turns.

### 5.3 Availability, bounds, and observability

Define limits for concurrent/idle conversations, active turns, serialized bytes,
storage per tenant, request rates, retention work, and pending reconciliation.
Charge model history and any future compaction calls correctly; state storage
does not make input tokens free. Define state-service costs separately.

Define typed client-visible unavailable/conflict/incompatible/expired/uncertain
conditions and recovery procedures. Logs, traces, metrics, and audit contain
safe identifiers and dispositions, not checkpoint plaintext, raw provider
errors, credentials, or high-cardinality conversation labels.

Readiness should distinguish available-to-read from eligible-to-execute.
Use bounded retries for storage reads/idempotent operations, with exact
identities and post-timeout lookup; do not extend those policies to effectful
dispatch. Recovery work must not starve fresh authorized traffic.

## 6. Cross-installation and regional HA

Treat enrolled installations as one coordinated logical deployment for the
qualified scope, not arbitrary independent clusters sharing a transcript store.

Prerequisites:

1. Stable logical deployment, workspace, Agent, conversation, and execution IDs,
   with reviewed mappings to immutable cluster-local identities. Preserve the
   original execution binding in evidence; do not spoof or clone Kubernetes UIDs.
2. A globally authoritative ownership/admission history and fencing epoch, with
   stale epochs rejected before new gateway dispatch and state promotion.
   Local Kubernetes leader election is not a cross-cluster lock.
3. A specified authority/freshness model for policy, revocations, approvals,
   grants, quotas, usage, replay receipts, and key distribution. Independent
   cluster-local copies cannot each authorize the full shared budget.
4. Defined recovery of already-issued capabilities and already-admitted effects.
   Lease expiry, a new epoch, or load-balancer failover does not prove that the
   previous worker stopped or that a third-party effect did not happen.
5. Compatible runtimes and Agent/model/tool bindings, reachable authorized
   dependencies, and adequate standby capacity. Region-local endpoint names
   and artifact references must not be mistaken for portable bindings.
6. Stable request IDs through client/proxy retries, conditional turn admission,
   health-aware routing, and reconnect/status semantics. Random round-robin and
   sticky routing alone do not provide correctness.
7. An explicit failover/failback and partition-healing procedure. No immediate
   automatic failback, conflicting ownership merges, or competing replays.
8. A recovery-point and recovery-time matrix for each authority and failure,
   including total loss of a region, asymmetric partition, storage outage,
   key/identity outage, stale returning region, and operator database restore.

For the owner's zero-loss target, only acknowledge completed turns after all
required state and evidence have the qualified survival guarantee. An isolated
region may have to stop acknowledging completion. Consensus availability and
quorum placement must be evaluated for the actual topology; two AKS clusters
alone do not guarantee a safe, available coordination quorum.

The guarantee covers retained acknowledged completions, not content deliberately
expired or erased under an authorized lifecycle policy. Specify the covered
failures, tolerated concurrent failures, retention window, dependencies, and
restore assumptions. A request-accepted acknowledgment or provisional streamed
token is not a committed completion. Define separate RTO targets for restoring
service and resolving an individual uncertain turn; the latter cannot promise
automatic recovery when an external outcome is unknowable.

For a Cosmos DB for NoSQL-backed remote service, validate the deployed account
configuration and protocol, not only the product:

- Multi-region writes do not support strong consistency. Regional `_etag`
  checks may both succeed locally before cross-region conflict resolution.
- LWW, custom conflict merging, session tokens, or independently incremented
  counters cannot retroactively prevent two external effects.
- Consider qualified single-writer/failover and consistency arrangements, or a
  separate consensus-backed ownership authority, with measured latency and
  failure behavior. A separate lock does not by itself make asynchronously
  replicated results or replay receipts meet zero-loss completion guarantees.
- Place any required transactional items within the supported transaction scope;
  Cosmos DB multi-item transactions are scoped to a logical partition.
- Protect nonterminal claims from TTL and eviction; qualify backup, failover,
  and acknowledged data survival for the exact selected consistency settings.

References checked for this analysis:
[multi-region writes](https://learn.microsoft.com/en-us/azure/cosmos-db/multi-region-writes),
[transactions and global OCC](https://learn.microsoft.com/en-us/azure/cosmos-db/database-transactions-optimistic-concurrency),
and [reliability](https://learn.microsoft.com/en-us/azure/reliability/reliability-cosmos-db-nosql).
These documents do not qualify a Kognition adapter or deployment.

## 7. Delivery sequence and stop gates

Each phase is a separately reviewable change. No phase silently enables the next.
Freeze exact source/configuration baselines and classify unrelated failures
before comparing results. Do not expand this into a provider API migration.

| Phase | Deliverable | Prerequisites | Exit / stop gate |
| --- | --- | --- | --- |
| P0 | Current-path characterization and approved ADR/contracts; behavior matrix for standalone CPI/chat, HTTP native, Go native, AutoGen, CLI, Studio, and Workflow boundaries | This plan reviewed | Applicable D04-D20 decisions resolved; permanent traceability allocated; baseline evidence and intentional behavior differences recorded |
| P1 | Narrow backend/coordinator contract, ephemeral reference implementation, deterministic conformance harness; feature unwired | P0 | CAS, request identity, scope, bounds, and ambiguous-write tests pass; no changes to legacy routes |
| P2 | Opt-in single-installation durable backend and encrypted state lifecycle, preferably reusing PostgreSQL infrastructure | P1; D05-D07, D10-D12 resolved | Real backend restart/concurrency/retention/key tests; qualified size budget; no RAM fallback or raw credentials in workers; migration/rollback rehearsal |
| P3 | Complete checkpoint continuation through Go native and Python/LangGraph adapters | P2; D08, D14 resolved | Full context/tool binding preserved after fresh worker/controller restore; unknown outcomes fenced; legacy prompt/wire behavior unchanged |
| P4 | AutoGen conversation-to-turn linkage without changing its existing one-turn execution claim ownership | P2; shared contract from P3 | Real pinned SDK preserves history/effect receipts; bound restore and cleanup pass; no replay or loosened UID/configuration checks |
| P5 | API-server chat/CPI, HTTP dispatch, CLI, and Studio opt-in wiring; explicit unsupported responses until each path is ready | P3 for native; P4 for AutoGen; D09, D13 resolved | Same declared stateful guarantees on every advertised path; public request/response compatibility, cancel/reconnect/idempotency and authorization tests pass |
| P6 | Versioned remote-adapter protocol and registration using existing extension patterns, only for a selected concrete integration | P1-P2; external trust/configuration contract approved | Actual remote adapter conformance, transport identity, fault injection, safe installation/removal, and capability rejection verified; single-region qualification does not imply HA |
| P7 | Cross-installation identity/authority transfer and global admission/dispatch fencing behind a separately disabled HA profile | P3-P6 for participating runtimes; D03, D15-D18 resolved | Both installations share coherent execution authority; cross-cluster mappings and stale-owner dispatch tests pass; no workflow federation claim |
| P8 | Regional failure, partition-heal, failback, capacity, and disaster-restore campaign | P7; reviewed isolated target, failure model, RTO and cost approval | Zero loss of acknowledged completions and no duplicate authorized effect initiation under declared faults; unresolved effects remain blocked; recovery runbooks exercised |
| P9 | Limited explicit enrollment, observation, and expansion | Applicable P0-P8 receipts; feature/operator approvals | No default changes. Each qualified profile publishes exact guarantees, limitations, backend settings, source/artifact identities, and rollback procedure |

P6 protocol design can proceed independently after its prerequisites; activation
must use a qualified runtime path. P4 and P5 should be split per adapter/entry
point rather than merge as one broad refactor. Do not advertise a combination
that has not passed its own matrix.

### Compatibility and rollback rules

- Keep absent settings, existing manifests, flags, environment, response shapes,
  status meanings, checkpoints, authentication, gateway routing, retries, and
  inference payloads unchanged in the legacy profile.
- Do not auto-import worker-local histories or rewrite existing execution recovery
  records. Offer explicit new-conversation enrollment first.
- Prefer additive versioned schema/storage changes. Existing accepted migration
  bytes and ADRs remain immutable. Review generated API/schema/chart copies and
  the SQL disposition inventory when those surfaces change.
- Reject opted-in requests on unsupported runtime/backend/old component versions
  before any provider contact. Test mixed-version clients/controllers/workers.
- Feature disablement stops new enrollment/dispatch; it does not erase state,
  refund unknown operations, or route existing durable conversations into legacy
  stateless execution. Retained status and maintenance recovery remain available.
- Do not downgrade to a binary that cannot interpret active claims or envelopes.
  Drain to a compatible point or keep the affected profile paused. Retain keys,
  schema, receipt protection, and backend bindings until safe retirement.
- No cluster changes, paid inference, dependency upgrades, chart activation,
  source commits, or default promotion are authorized by this planning task.

## 8. Required regression and failure matrix

Every row needs deterministic assertions over exact model calls, tool/memory
effects, usage/settlement writes, conversation version, and client-visible state.
Silence or a successful HTTP status alone is not evidence.

| Area | Required cases / measurable acceptance |
| --- | --- |
| Legacy compatibility | Opt-in disabled and omitted: compare public payloads, prompt context, provider protocol, output/status, token accounting and model/tool contact counts against the recorded baseline on every existing path. |
| Basic continuity | At least three turns including a tool call; fresh worker and controller between turns; next model input contains exact retained protocol context and call/result IDs. Previously completed effects are not invoked again. |
| Scope | Same conversation ID in different tenants/users/Agents/deployments cannot disclose or modify other state; authorize read, continue, export, delete, polling and duplicate retrieval independently. |
| Concurrency | Two instances, tabs, or regions submit against one version; exactly one active turn is admitted. Identical retries return one retained identity; changed payload under the same ID conflicts. |
| Store ambiguity | Drop acknowledgment after create/claim/checkpoint/terminal write/head promotion; reconnect/read the same IDs. No new turn ID, silent empty history, duplicate publication, or effectful redispatch. |
| Dispatch ambiguity | Crash before claim, after claim, before send, after provider/tool acceptance, and after remote effect before receipt persistence; never infer not-executed from timeout or missing result. Unresolved cases remain blocked. |
| Commit ordering | Interrupt each boundary between runtime result, checkpoint, usage, quota, audit, existing effect receipt, and head promotion. Known results finish bookkeeping without inference; final completion is withheld until the declared barrier. |
| Cancel and approvals | Cancel races admission/send; approval waiting, expiry, denial, revoke, and stale approval after restore. No automatic replay, premature drained acknowledgment, or checkpoint bypass. |
| Content authorization | Revoke content/Agent/model/tool access between turns and during restore; ensure forbidden historical bytes are not sent to the next model, shown in status, or released through exports. |
| Compatibility | Recreate same-name Agent/profile with a new UID; change config, invocation protocol, SDK/checkpoint version, backend binding, or model contract. Reject unsupported state without allocating an execution or silently migrating it. |
| Size and fidelity | Empty state, Unicode, escaped JSON, attachments, tool-rich and opaque SDK context, exact effective byte/token boundary and boundary plus one; no malformed tool pairs or silent truncation. |
| Crypto | Wrong tenant/config/version/AAD/key, tampering, nonce handling, hot rotation/removal, expiry, and replay of authentic older ciphertext. No plaintext/tokens/keys in logs or status. |
| Retention/deletion | Idle and absolute expiry, cleanup races, holds, tenant deletion, pending effects, backend uninstall, orphan payloads, and tombstones; no deletion of unresolved claims or resurrection by retry. |
| Backup restore | Restore older content and control records with newer completed effects, revocations, settlements, and deletion evidence; block stale execution until reconciled under recovery generation. |
| Remote failures | Authentication/transport failure, partition, stale read, local-only CAS, 429/5xx, delayed/duplicated replies, payload limits, backend removal and inconsistent capability claims; fail explicitly without fallback. |
| HA | Simultaneous admission, asymmetric partition, delayed stale worker, old capabilities, loss of a region, unavailable quorum, failback and partition healing. No new stale-owner dispatch; ambiguous admitted effects stay fenced. |
| HA data survival | Destroy the qualified failed region after committed completion; recover exact result/checkpoint and required receipt/accounting facts in the survivor, with zero second execution. Exercise each declared fault, not only planned failover. |
| Clients/streaming | Stable IDs through load balancer/proxy retries; disconnect before/after final commit; poll/reconnect from another installation. Provisional output is not presented as durable completion. |
| Resource behavior | Tenant storage limits, concurrent sessions, cleanup backlog, bounded recovery queries, latency under retained history, standby capacity and dependency outage; measure rather than infer guarantees. |
| Packaging | Feature-off/on render, secrets/RBAC/network boundaries, protected records, API conversions/schemas, old consumers and migration copies. Rollback does not weaken replay protection. |

Reuse and extend existing
[runtime conformance](../../../../internal/conformance/runtime_suite.go),
[native checkpoint regressions](../../../../internal/runtime/native/native_test.go),
[SDK state tests](../../../../runtime/agent/test_autogen_graph.py),
[dispatcher tests](../../../../internal/k8s/dispatcher/external_test.go),
[encryption tests](../../../../internal/runtime/recovery/cipher_test.go),
[PostgreSQL recovery tests](../../../../internal/store/postgres/runtime_recovery_test.go),
and [Kubernetes recovery tests](../../../../internal/k8s/cost/runtime_recovery_test.go).
These tests establish only their existing scope; new conversation and HA
acceptance must be added explicitly.

Run the smallest affected tests first, then affected consumer suites and
required CI under [change-based gates](../../../development-gates.md) and
[testing](../../../testing.md). Use real PostgreSQL and actual SDK workers for
their storage/state promises, real API-server tests for schema/admission, and
reviewed isolated installations for network/secret/multi-region boundaries.
Emulators and fake Kubernetes clients cannot certify regional failure behavior.
Keep skipped tests and unresolved pre-existing failures visible.

## 9. Planning outcome and next approval

This plan identifies the work; it does not prove absence of regressions or
establish a working durable/HA profile. Current runtime code and defaults remain
unchanged. No existing profile is automatically upgraded to a stronger guarantee.

Next: review D04-D14 and D20 for the first single-installation durable slice,
select the initial backend and authority/retention policy, and approve a scoped
ADR plus P0 characterization. Resolve D03 and D15-D18 before dependent HA work.
Keep the separate Responses API workstream behind its own invocation-contract,
provider/gateway, state-fidelity, streaming, and accounting qualification gates.
