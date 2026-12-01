# Separation-of-duties review record (EPIC-0025, US-0117)

Findings and residuals from the hardening tasks. Each entry states what was
verified in source, what changed, and what is accepted.

## T-0450 Self-approval

| Decision path | Submitter evidence | Result |
| --- | --- | --- |
| `RuntimeApproval` raised by the workflow executor (`spec.executorAction.initiator`) | The authenticated submitter (`tokenreview` issuer and username), bound into the approval by the exact-action binding | **Closed.** `store.ErrSelfApproval` rejects a decision whose actor equals the initiator, in the Kubernetes store and the PostgreSQL store. The decision endpoints answer `403`. The approval stays pending and unchanged, and a different approver can still decide it. |
| `RuntimeApproval` raised by an agent runtime | None. The approval records the Agent, instance and session, not a human | **Residual.** There is no person to compare. A person who started a chat turn can hold `approver` and decide an approval it triggered. Separate the roles between subjects. |
| `ApprovalDecision` workflow gate vote | None durable on the `WorkflowRun`. The submission receipt exists only for protected submissions and lives for one minute | **Residual.** `spec.approver` is bound to the caller, but the caller is not compared with the run submitter. Closing this needs a durable submitter record on the run, which is not part of stack 1. |

Operator guidance for the residuals: do not bind `kognition-consumer` and
`kognition-approver` to the same subject where independence matters, and use the
recommended bundles in the plan, which keep them apart (Diego versus Business
approver).

Evidence: `TestIsSelfDecision`, `TestKubernetesRuntimeApprovalInitiatorCannotDecideItsOwnAction`,
`TestRuntimeApprovalDecisionHandlerMapsSelfApprovalToForbidden` and
`TestWriteRuntimeApprovalStoreErrorMapsSelfApprovalToForbidden`. Each was written
first and failed before the check existed. A forged identity against a real API
server is verified in the kind tier (T-0459).

## T-0451 Controller-mediated creation paths

Rule applied (plan principle 6): bounded controller-owned provisioning that
follows from an object the author may create is allowed. A user-selected
definition or delegated capability must not exceed what the author could select
directly.

| Author object | What the controller creates | Verdict |
| --- | --- | --- |
| `MemoryClaim` | A `MemoryVolume` in the same namespace, deterministic name, owner reference to the claim ([memory_reconciler.go](../../../../internal/controller/memory_reconciler.go)). No `MemoryGrant`. | **Bounded provisioning.** Allowed. |
| `KnowledgeBaseIndexSchedule` | `KnowledgeBaseIndexRun` children in the same namespace for the `KnowledgeBase` it names; the curator role already holds both kinds ([kb_indexschedule_reconciler.go](../../../../internal/controller/kb_indexschedule_reconciler.go)). | **Bounded provisioning.** Allowed. |
| `AgentAutoscaler` | Changes `spec.replicas` of the same-namespace `Agent` it names ([agent_autoscaler_reconciler.go](../../../../internal/controller/agent_autoscaler_reconciler.go)). | **Accepted.** `AgentAutoscaler` and `Agent` are both `config`, so no shipped role can scale an Agent it could not already edit. A custom role that grants the autoscaler without the Agent would gain scaling authority; operators must not split them. |
| `Evaluation` and `EvaluationRun` | `EvaluationRun`, then target and judge `AgentJob`s in the same namespace ([evaluation_reconciler.go](../../../../internal/controller/evaluation_reconciler.go)). | **Accepted named exception.** Evaluating is part of authoring, so the builder holds `evaluationruns` create. The spend is the evaluation's own and is bounded by its dataset. |
| Workflow collaboration steps | `AgentJob`s for the members the workflow admits, limited by `allowedInteractions` and communication policy ([transport.go](../../../../internal/collaboration/jobtransport/transport.go)). | **By design.** `use` on a Workflow authorizes running its steps. Execution is under the controller, not the submitter, so `invoke` on each member is not checked for the submitter. The workflow author's definition is the boundary. Recorded so operators treat editing a Workflow as granting its reachable Agents. |
| `Solution` with a `target` | `AgentJob` for an Agent or AgentService, or `WorkflowRun` for a Workflow, chosen by the author ([solution_reconciler.go](../../../../internal/controller/solution_reconciler.go), `compileTargetExecution`). Before T-0469 the run started with no `create` check on `agentjobs` or `workflowruns` and no `use` or `invoke` check. | **Finding, fixed (T-0469).** A builder, who cannot submit work, could start any Agent or Workflow in the namespace through a Solution. Admission now authorizes the requesting user, see below. |
| `Solution` generated resources | `Agent`, `Tool`, `Workflow`, `MemoryClaim`, and an `AgentPolicy` fixed to `enforce: true` over the Solution's own agents. | **Bounded provisioning.** The first four are `config` the builder may create. The policy only restricts. |
| `AgentJob` (found by the second review round on #54) | The AgentJob reconciler copies `spec.agentSpec` into a new `Agent` and turns `spec.agentRef` into an `AgentInstance` ([agent_job_reconciler.go](../../../../internal/controller/agent_job_reconciler.go), `ensureInlineAgent`, `createInstance`), with no check on the submitter. | **Finding, fixed (T-0470).** A consumer, who holds `create` on `agentjobs`, could author an Agent through an inline spec and run any Agent regardless of a scoped `invoke` grant. Admission now authorizes the requesting user, see below. |

Not adopted from the survey: it called `AgentAutoscaler` an escalation, but both kinds
are `config` and the builder holds both, so there is no escalation in the shipped
roles. It also classed workflow collaboration as a finding; it is the intended
meaning of `use`.

Open, no change here: the `WorkflowRun` the Solution controller creates carries no
protected-submission annotation, so it is also outside the `use` check (G7, T-0467).
That is now covered for Solution targets by the admission check below.

### T-0469 Solution target authorization

When a `Solution` sets `spec.target` the validating webhook asks the cluster, for
the requesting user, whether that user could start the target directly:

| Target | Required |
| --- | --- |
| `Agent` | `create` on `agentjobs`, verb `invoke` on that Agent |
| `AgentService` | `create` on `agentjobs`, verb `invoke` on the Agent the service names (the service must exist) |
| `Workflow` | `create` on `workflowruns`, verb `use` on that Workflow |

The check runs on create and on any update that changes the target or goal, so the
controller's own metadata updates are not re-reviewed. It fails closed: an
unavailable or erroring `SubjectAccessReview`, an anonymous user, an unresolvable
AgentService and an unsupported kind are all denied. `resourceNames` scoping applies.

Consequences for operators:

- A user, group or GitOps service account that applies a `Solution` with a target
  needs the rights above. `kognition-builder` alone is not enough; add
  `kognition-consumer` (or equivalent) for the same subject.
- The intent gateway creates Solutions for its own authenticated callers. Its
  service account is an operator-bound identity and is exempt through
  `KOGNITION_SOLUTION_TARGET_EXEMPT_SERVICE_ACCOUNTS`, set by the chart. Its callers'
  authority is the gateway's own authentication, not this check.
- `Solution` is now routed to the validating webhook, so the existing Solution
  spec validator also runs in Kubernetes mode.

Evidence: unit tests for the hook and the reviewer, a handler test, a chart test,
and a real-API-server test (`TestSolutionTargetIsAuthorizedAgainstRealRBAC`) in which
the shipped builder is denied, the shipped consumer is allowed in its own namespace
and denied in another, and `resourceNames` limits the workflow. The kind tier
(T-0459) exercises the deployed webhook.

**AgentService targets (found by the independent code review of the stack).** The
hook resolves an `AgentService` to its Agent when the `Solution` is admitted, but
the controller resolves it again from the live service on every recompile, and any
`Solution` spec change recompiles. Reviewing only a changed target or goal would let
an author who can edit the service repoint it and then edit an unrelated `Solution`
field. For an `AgentService` target the hook now treats any spec change as needing a
fresh review against the Agent the service reaches now; an identical spec (a
metadata-only update) is still not reviewed, and other target kinds keep the narrower
comparison.

**Closed (T-0474).** Repointing the `AgentService` is now authorized at the moment it
happens. The validating webhook handles `AgentService` updates: when `agentRef`
changes and at least one `Solution` in the namespace targets the service, the
requester must hold `invoke` on the new Agent. The reasoning is the confused-deputy
rule used throughout this review: whoever causes the work to run must be allowed to
run it. Creating a service under a name that a `Solution` targets is reviewed in the
same way, because a `Solution` refers to its service by name and deleting then
creating the service would otherwise be a repoint (found by review of #69). Updates
that keep `agentRef` and services that no `Solution` targets are not
reviewed. It fails closed on an anonymous user, a review error, a missing reviewer or
store, an unreadable `Solution` list, or an empty new Agent name. Immutability was
not chosen, because it would break the common practice of repointing a service to a
new Agent. Limits: only `Solution` targets are covered (an `AgentJob` names an Agent
directly), and the check authorizes the person who repoints, not each `Solution`
author again. A repointer who may invoke the new Agent can therefore expose it to the
authors of the `Solution`s that target the service; that follows from granting
`update agentservices`, which the builder holds, so bind it with the same care as
`invoke`.

### T-0470 AgentJob submission authorization

The validating webhook now asks the cluster, for the requesting user, whether that
user could do directly what the AgentJob will do on their behalf:

| AgentJob field | Required |
| --- | --- |
| `spec.agentRef` | verb `invoke` on that Agent |
| `spec.agentSpec` (inline) | `create` on `agents` |

Both are required when both are set. The check runs on create and on updates that
change the agent, revision, inline spec or input, and fails closed like the Solution
check. The only exemption is the controller service account, which creates jobs for
Solutions, Workflows and Evaluations after their own checks; it is derived from
`KOGNITION_CONTROLLER_SERVICE_ACCOUNT`, the only platform identity with `create` on
`agentjobs`.

Consequences for operators:

- `kognition-consumer` can run any Agent it may `invoke` (unscoped by default; scope
  it with `resourceNames` on a custom role) but cannot define one. A subject that
  submits inline jobs needs `create` on `agents`, for example `kognition-builder`.
- `kognition-builder` alone cannot run an Agent through a job, because it holds no
  `invoke`.
- Workflow collaboration jobs and Evaluation jobs are created by the controller and
  keep their own boundaries (the Workflow definition and the named Evaluation
  exception above).

Evidence: unit tests for the hook, a handler test, the chart test, and
`TestAgentJobIsAuthorizedAgainstRealRBAC` on a real API server (consumer allowed to
run, denied to author, denied across namespaces; builder denied to run, allowed to
define; a scoped `invoke` grant limits the Agent).

### G10 access-admin revocation authority

`TestAccessAdminRevocationAuthorityIsBoundedToRevocation` characterizes it on a real
API server. For a RoleBinding to a role outside the allowlist, access-admin cannot
create it, cannot add itself to it by patching, and cannot restore it; it can delete
it, and cannot delete in another namespace. So the exposure is revocation and
availability of bindings in its own namespace, not escalation. The plan documents it
as namespace-wide revocation authority. T-0471 adds an optional, default-off admission
policy (`rbac.humanRoles.protectPlatformBindings`) that denies updating or deleting a
RoleBinding labeled `kognition.dev/platform-binding=true` unless the caller is in an
operator-listed set; it is a `ValidatingAdmissionPolicy`, so it needs no webhook.
It guards update as well as delete (an edit is also revocation), never create, and
removing the label does not escape it because the policy reads the previous object.

### T-0467 Authorization of every WorkflowRun creation

`create` on `workflowruns` cannot be limited to a name, so the per-workflow `use`
grant was only a boundary on the protected submission path. Admission now asks the
cluster whether the requesting user may `use` the Workflow named by
`spec.workflowRef` for every `WorkflowRun` creation, and for updates that change the
workflow, input or parameters. It fails closed (review error, missing reviewer,
anonymous user). The controller service account is the only exemption, because it
creates runs for Solution targets after the Solution check. The protected path keeps
its own check on the exact Workflow revision; the hook adds to it and does not
replace it.

Operator impact: a subject that creates runs needs `use` on the Workflow as well as
`create` on `workflowruns`. The shipped consumer role holds both; a custom role that
held only `create` stops working, which is the intended boundary.

**A started run's reference is immutable (found by review of #60).** The
`WorkflowRunReconciler` snapshots the Workflow into `status.snapshotSpec` on first
execution and runs the snapshot from then on, whatever `spec.workflowRef` says.
Reviewing a *changed* reference would therefore check a Workflow that is not the one
executing: an updater who may use Workflow A, but not B, could repoint (or clear) the
reference of a run executing B's snapshot, change its input and pass the check. The
hook now rejects any change to `spec.workflowRef`, including clearing it, once either
the stored or the submitted object carries a snapshot. The rule applies to every
identity, the exempt controller account included, and is decided before any review.
Input and parameter changes on a started run keep the reference, so they are reviewed
against the Workflow that is executing. Before the run starts there is no snapshot and
a repoint stays an ordinary change reviewed against the new Workflow. Exposure was
limited to principals holding `update` on `workflowruns`, which no shipped role does
(the consumer only creates), but a custom role could.

Evidence: unit tests for the hook, a handler test, the chart test (runs reach the
validating webhook), `TestOrdinaryWorkflowRunIsAuthorizedAgainstRealRBAC` on a
real API server (consumer allowed, builder denied, namespaces isolated, and a role
with `create` plus `use` on one workflow limited to that workflow), and regression
tests for the started-run rule at hook level (repoint, repoint plus input change,
clearing, snapshot in the stored, submitted or both objects, the exempt controller,
input changes reviewed against the running Workflow) and through the real webhook
handler, which also proves the snapshot survives the conversion.

### T-0472 Fail-closed admission

`webhook.failurePolicy` defaulted to `Fail` but the schema accepted `Ignore`, which
makes every authorization decision made in admission fail open while the webhook is
unavailable. The schema now accepts only `Fail` or `Ignore`, and the chart refuses to
render `Ignore` unless `webhook.allowFailOpen=true` is set, which is documented as
unsupported for production. The workflow executor requirement (always `Fail`) is
unchanged and is still enforced when the opt-out is set. Chart tests cover the
default, the refusal, the explicit opt-out and an invalid value.

### T-0473 User identity in admission reviews

The admission `UserInfo` now carries the authenticated `uid`, the webhook handler
populates it and the `SubjectAccessReview` sends it, so authorizers keyed on `uid`
see the same identity the workflow `use` review already sent.

### T-0477 Autonomy review expiry and TTL denial are controller-only

Found by review of the kind tier (#76). The `AutonomyReview` validator accepted a
TTL denial (`status.decision: Denied`, `reason: TTL expired`,
`decidedBy: system/ttl`) and the first write of `status.expiresAt` from any
ServiceAccount, because it tested only the `system:serviceaccount:` prefix. A
ServiceAccount-token approver could therefore record a denial attributed to the
platform, and any ServiceAccount could choose a review's deadline. A person's client
certificate was already refused.

| Written by | Before | Now |
| --- | --- | --- |
| The controller's service account | Accepted | Accepted |
| Another ServiceAccount (a token principal, a gateway) | Accepted | Refused: `only the controller may ...` |
| A person | Refused | Refused |

The validator receives the controller's username the same way the
`AgentIdentity` and `RuntimeApproval` validators do: the first username derived from
`KOGNITION_CONTROLLER_NAMESPACE` and `KOGNITION_CONTROLLER_SERVICE_ACCOUNT`, which the
chart sets on both the controller and the webhook Deployments. With no controller
identity configured, nobody may write platform-owned review status, so a missing
setting fails closed: a person still decides in their own name, and reviews stop
expiring until the setting is restored. The standalone API server has no controller
identity and its controller manager writes the store directly, so it is unaffected.
A RuntimeApproval writer ServiceAccount is not the controller and is refused.

Evidence: a table-driven unit test (every writer, the expiry and the denial,
malformed and moved expiries, a decided review, no configured identity), a test that
the production hooks and the controller assembly pass the identity from the
environment (a RuntimeApproval writer and a same-named account in another namespace
are refused), an envtest through a real API server and the real HTTP admission path
with impersonated users, and the kind tier on the deployed webhook: a certificate and
a token principal are refused, and the identity the chart configures as the controller
(read from the webhook Deployment; the test speaks as it by impersonation, because the
chart scales the controller to zero until it is activated) is accepted for the expiry
and the TTL denial while a person, another ServiceAccount and a same-named account in
another namespace are refused. The unit tests fail against the previous prefix check.
