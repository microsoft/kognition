---
title: Access control
description: Grant people and automation access to Kognition resources with Kubernetes RBAC and the kognition-* ClusterRoles.
---

# Access control

In Kubernetes mode Kognition does not run its own user directory or role
engine. Its resources are Kubernetes custom resources, so Kubernetes RBAC
decides who may read, change and run them. The chart ships a set of
`kognition-*` ClusterRoles that express the common jobs. You bind them to the
users, groups and service accounts that your cluster already authenticates.

This page covers Kubernetes mode. Standalone mode has its own authentication
and role model; see [Securing a Kognition deployment](../security.md). In standalone
mode, once a caller passes authentication and the optional group gate, no per-resource
roles apply to ordinary resources (the role model covers RuntimeApproval decisions and
execution rules), so per-person least-privilege access across tenants is a
Kubernetes-mode capability. [ADR-0032](../adr/0032-hosted-studio-identity.md)
records this and [ADR-0034](../adr/0034-standalone-client-identity-authorization.md)
proposes the follow-ons (both Proposed).

## Who is responsible for what

| Concern | Owner |
| --- | --- |
| Authenticating people (identity provider, OIDC, client certificates) and mapping them to Kubernetes users and groups | The cluster operator |
| Group membership, token lifetime and how quickly a revoked user loses access | The cluster operator and identity provider |
| The roles, the verbs they use and the checks Kognition makes | Kognition |
| Which subject is bound to which role in which namespace | The cluster operator, or a delegated `kognition-access-admin` |

Kognition reads the user and groups that the API server reports. It works with
any identity provider that the cluster is configured to use. Nothing on this
page depends on a particular provider.

## What the chart installs

With `rbac.humanRoles.enabled` set to `true` (the default) in Kubernetes mode,
the chart installs the ClusterRoles in the [role reference](#role-reference).
They are inert by default. The chart creates no bindings and does not add the
roles to the built-in `view`, `edit` or `admin` roles.

To opt in, set `rbac.humanRoles.aggregateToBuiltIn` to `["view"]`, `["edit"]` or
both. `view` joins `kognition-viewer` into the built-in `view`, and `edit` joins
`kognition-builder` and `kognition-curator` into the built-in `edit` (and so
`admin`, which includes `edit`). Everyone who already holds those built-in roles
gains the access, so review who holds them first. The aggregated roles hold no
`secrets`, no wildcards and none of the delegation or decision verbs, and
`kognition-viewer` still cannot read `SecretRef` objects. `admin` is not a target
of its own.

```bash
kubectl get clusterroles -l kognition.dev/access-role
```

The role names are fixed and cluster-wide. Install them from one release per
cluster.

Roles come in two kinds of binding:

- Namespace-bound roles are bound with a `RoleBinding` in each workload
  namespace. This is how you give a team access to its own namespaces only.
- `kognition-class-viewer` and `kognition-platform-admin` are cluster-bound.
  Bind them with a `ClusterRoleBinding`, because the kinds they cover
  (`ModelClass`, `ToolClass` and the other classes) have no namespace.

Roles are built from resource classes. Each Kognition kind belongs to exactly
one class, and a role grants verbs on classes. A new kind cannot ship without a
class, so it cannot be left out of the access model by accident.

## Bind a role

Subject names are whatever your cluster's authenticator produces. The group
below is an example.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: ai-builders-team-a-dev
  namespace: team-a-dev
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kognition-builder
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: Group
    name: ai-builders
```

Bind one role per job and combine them. RBAC is additive: a subject holds the
union of every role bound to it.

## Recommended bundles

These combinations are examples. They are not roles.

| Who | Roles |
| --- | --- |
| Agent developer | `kognition-viewer`, `kognition-class-viewer`, `kognition-builder`, `kognition-consumer`, `kognition-run-viewer` |
| Platform engineer | `kognition-viewer`, `kognition-class-viewer`, `kognition-platform-admin`, `kognition-access-admin`, `kognition-operator` |
| Governance officer | `kognition-viewer`, `kognition-policy-admin`, `kognition-grant-admin`, `kognition-autonomy-reviewer`, `kognition-auditor` |
| On-call engineer | `kognition-viewer`, `kognition-run-viewer`, `kognition-operator`, `kognition-class-viewer` |
| Knowledge engineer | `kognition-viewer`, `kognition-curator`, `kognition-class-viewer` |
| Business approver | `kognition-approver`, `kognition-run-viewer` |
| Application user | `kognition-consumer`, `kognition-run-viewer` |
| Agent chat user | `kognition-chat`, `kognition-consumer`, `kognition-viewer` (see the chat limitation below) |

Bind `kognition-consumer` and `kognition-approver` to different subjects when
the person who starts a run must not approve it. See
[Separation of duties](#separation-of-duties).

## Custom actions

Some actions are not create, read, update or delete. Kognition defines extra
RBAC verbs for them and asks the cluster whether the caller holds the verb.

| Action | RBAC rule | Checked |
| --- | --- | --- |
| Use a workflow | `workflows`, verb `use`, optionally by name | At admission, for every `WorkflowRun` creation |
| Invoke an agent | `agents`, verb `invoke`, optionally by name | At admission for an `AgentJob` that names an agent, for a `Solution` target, for an `AgentInstance` (chat) when it is created or its spec changes, and when a service that a `Solution` targets is repointed or created again |
| Author through a job | `agents`, verb `create` | At admission, for an `AgentJob` with an inline agent spec |
| Approve or reject a runtime approval | `runtimeapprovals/decision`, verbs `approve` and `reject` | By the decision endpoint |
| Reconcile a runtime approval | `runtimeapprovals/reconcile`, verb `reconcile` | By the reconciliation endpoint |
| Decide an autonomy review | `autonomyreviews/status`, verbs `update` and `patch` | At admission, and the recorded decider must be the caller. The review's expiry and its TTL denial (`system/ttl`) are accepted from the controller alone |
| Vote on a workflow approval gate | `approvaldecisions`, verb `create` | At admission, and the recorded approver must be the caller |
| Delegate a grant | the target's resource (`tools`, `models`, `memoryclaims`, `externalagents`, `agentroles`, or the shared kind), verb `grant`, optionally by name | At admission, for every grant kind and for any update that delegates something new |

Kubernetes does not create endpoints for custom verbs, so the rows differ in how
you use them. Submissions (`WorkflowRun`, `AgentJob`, `Solution`, a chat `AgentInstance`), grants, autonomy
review decisions and workflow approval votes are ordinary Kubernetes writes, so
`kubectl` works and the Kognition validating webhook checks them at admission.
Deciding or reconciling a runtime approval is different: the webhook refuses a
direct status write, so it goes through the Kognition decision endpoint, which
performs the check. The webhook authorizes the person who made the request with a
`SubjectAccessReview`. The controller's own service account is exempt, as is the
intent gateway for `Solution` targets, because they act after those checks.
An autonomy review's expiry and its automatic denial when the deadline passes
(`decidedBy: system/ttl`) are the platform's own record, so the webhook accepts them
only from the controller's service account, not from a person or any other
ServiceAccount. It knows that identity from the `KOGNITION_CONTROLLER_NAMESPACE` and
`KOGNITION_CONTROLLER_SERVICE_ACCOUNT` settings that the chart puts on the webhook
Deployment; if they are missing, no one may write them and reviews stop expiring.

You can scope `use` and `invoke` to named objects with `resourceNames` in a
custom role. Because RBAC is additive, test a scoped grant with a principal that
holds only that custom role.

To add your own role, write a `ClusterRole` or `Role` that uses the same
resources and verbs. Roles you create are yours to maintain; the chart only
manages the `kognition-*` roles.

## Verify access

Ask the cluster what you can do. These commands use your kubeconfig identity
and the cluster's authorization, in Kubernetes mode only.

```bash
kognitionctl auth can-i create workflowruns -n team-a
kognitionctl auth can-i use workflow/nightly-report -n team-a
kognitionctl auth can-i approve runtimeapproval/ra-1 --subresource decision -n team-a
kognitionctl auth list -n team-a
```

`can-i` prints `yes` or `no` and exits with status 1 for `no`. `list` shows what
you may do in one namespace. It is advisory: it does not include the
cluster-scoped classes, and some authorizers cannot list their rules. The API
server and the Kognition admission checks decide every real request.

An operator can check another user with Kubernetes itself.

```bash
kubectl auth can-i create workflowruns.kognition.dev -n team-a --as alice
```

When a request is refused, the interactive agent chat explains which access is
missing instead of waiting for a result that cannot arrive.

Local Studio in Kubernetes mode uses the same review. When your identity may not
create, update or delete a kind in the namespace you are working in, Studio marks
Deploy, Launch or Delete as unavailable and explains why in a note under the
editor bar. The note is advice from the cluster: Studio leaves a control enabled
whenever the answer is unknown (a rule limited to named objects, an authorizer
that cannot list its rules, or a failed question), and the API server still
decides every request, so a forged request for a disabled action is refused with
HTTP 403. Studio's Preview actions (chat, tool invocation and workflow runs) use
other permissions and are not marked; they fail with the server's message.

## Separation of duties

RBAC grants are additive and cannot say "not your own run". Kognition adds the
checks that it can.

- A runtime approval raised by the workflow executor records the user who
  started the run. That user cannot approve it. The decision endpoints refuse
  the request with HTTP 403.
- A workflow approval gate opens only on `ApprovalDecision` objects. The
  controller keeps a run's progress, including which gates passed, in annotations
  on the `WorkflowRun`, and admission refuses those annotations from anyone else,
  whatever their RBAC. Admission also records on each vote the run it names, so a
  later run that reuses the name inherits no votes. See
  [Approval gates](../approval-gates.md) to configure a gate and vote on it.
- A workflow approval gate can require an independent approver. Set
  `requireIndependentApprover: true` on the gate (default false), and the person
  who submitted the run cannot approve it. Admission records who submitted every
  `WorkflowRun`, and who authored every `Solution` (the author is copied onto
  the run the `Solution` starts), in the `kognition.dev/submitted-by` annotation.
  The value is the authenticated requester, so it cannot be forged or changed. An
  approving vote by that person is refused, the controller does not count it, and
  the standalone approval endpoint answers 403; they can still reject their own
  run. Where the submitter is unknown the approval is refused rather than
  guessed. That includes runs created before you upgraded, runs started by a
  `Solution` created before then, and a `Workflow` executed directly.
- Approvals raised by an agent runtime record no person in the approval itself.
  An `AutonomyClass` can set `spec.approvalPolicy.requireIndependentApprover`
  (default false): the person who owns the invocation, which is the person who
  created its `AgentInstance` (recorded in `kognition.dev/created-by`, or by
  the action API), then cannot approve the approval, though they can still
  reject it. Where nobody can be named as the owner, for example an instance
  created before you upgraded, the approval is refused too. A job's instance
  carries the person who created the `AgentJob`. An instance the controller
  started for anything else (an `Agent`'s replicas, a job created before you
  upgraded) carries no person, so the
  rule does not apply to it. Where the flag is off, bind the consumer and
  approver roles to different subjects.
- An `AgentJob` or a `Solution` cannot run something the requester could not run
  directly. Admission authorizes the requester, including when someone repoints
  an `AgentService` that a `Solution` targets, so a controller does not become a
  path around RBAC.
- A `WorkflowRun` needs `use` on the workflow named by the requester.

## Limitations

Read these before you depend on the roles.

- **Chat shows every conversation in the namespace, unless the action API is
  enabled.** Without the action API, chatting with an agent
  creates an `AgentInstance` and reads its result. `kognition-chat` holds
  `create` and `get` on `agentinstances`, and admission requires the person to
  hold `invoke` on the agent they talk to, the same right that running an
  `AgentJob` needs. RBAC cannot limit a reader to the instances they created, so
  every holder of `kognition-chat`, `kognition-run-viewer` and
  `kognition-auditor` can read the prompts, outputs and tool-call details of
  every chat in that namespace. `kognition-chat` is a separate role, and is not
  part of `kognition-consumer`, so that exposure is an explicit binding. Give
  people who must not see each other's conversations their own namespaces. The
  chat command also reads the agent on this path, so bind `kognition-viewer` (or
  `get` on `agents`) with it. With `actionAPI.enabled=true` the chart gives
  `kognition-chat` no right on `agentinstances` at all: the CLI and Studio chat
  through `agentinvocations`, where a person reads only their own result, and
  need neither `get` on `agents` nor any right on instances (see
  [Action API operations](../operations/action-api.md#chat-the-cli-and-studio)).
- **Action API rights grant nothing until the server is installed.** The roles
  carry rights on the `actions.kognition.dev` resources (`agentinvocations`,
  `runtimeapprovaldecisions` and `runtimeapprovalreconciliations`), which the
  aggregated action API serves ([ADR-0035](../adr/0035-aggregated-action-api.md)).
  The chart installs that server only with `actionAPI.enabled=true`; until then
  nothing serves them and those rights do nothing.
- **`kognition-invoker` is active now.** It is an opt-in role for trusted
  automation that creates `AgentInstance` objects directly, and it works without
  the action API. Creating an instance still needs `invoke` on the target agent,
  which admission checks. The role holds `get` but not `list` or `watch`, so it
  reads an instance by name; like `kognition-chat`, it can read any instance in
  its namespace whose name it knows, so do not bind it to people.
- **Visibility is per namespace.** RBAC cannot scope reads to the creator.
  `kognition-run-viewer` shows every run and result in the namespace.
  `kognition-data-reader` shows stored memory content. Bind them narrowly and
  separate sensitive work into its own namespace.
- **Audit evidence is projected, and it names people.** `kognition-auditor`
  reads the platform's audit evidence as `AuditBatch` segments in its namespace,
  with no access to ConfigMaps. The segments are copied from the audit ledger by
  the controller, so a new entry appears within about ten minutes, and readers
  report how far the evidence is complete. Entries carry user names (which your
  identity provider may make email addresses) and the free-text reason a reviewer
  wrote. Retention is the control over that data. See
  [Audit evidence](../operations/audit-evidence.md) for the integrity claims, what
  to export, and what each managed platform records about reads.
- **`kognition-access-admin` is a privileged delegator.** It can bind any
  namespace-bound Kognition role, including to itself. It cannot bind the
  cluster-bound roles. It can delete any `RoleBinding` in its namespace, not
  only the ones it created, because Kubernetes does not restrict deletion by
  role reference. Treat it as a namespace administrator for Kognition access.
  To protect the bindings your platform relies on, label them
  `kognition.dev/platform-binding=true` and set
  `rbac.humanRoles.protectPlatformBindings.enabled=true` (Kubernetes 1.30 or
  later, off by default). A `ValidatingAdmissionPolicy` then denies updating or
  deleting a labeled `RoleBinding` unless the caller is in `allowedGroups` or is
  `allowedUsers`; `system:masters` and the Kubernetes namespace and
  garbage-collection controllers are always allowed. Add the identity that runs
  your Helm or GitOps deployments, or it cannot update labeled bindings. Creating
  a binding is never blocked, and unlabeled bindings keep the behavior above.
- **The `credential` class.** `kognition-grant-admin` manages grants and
  `SecretRef` objects. With the `internal` backend, a `SecretRef` carries the
  credential value in its `kognition.dev/internal-secret-data` annotation, so
  reading one discloses the credential itself. Other backends reveal only where
  the credential is held. Treat `get`, `list` and `watch` on `secretrefs` as
  access to the credential. No shipped role grants access to `secrets`.
- **Grants are checked, with limits.** Admission asks whether you hold the
  `grant` verb on what a grant names before it accepts a `ToolGrant`,
  `ModelGrant`, `MemoryGrant`, `ExternalAgentGrant`, `AgentRole`,
  `AgentRoleBinding` or `CrossNamespaceGrant`. Without it, any role that could
  write a grant could delegate anything in its namespace. `kognition-grant-admin`
  holds `grant` in its namespace on the authored definitions and knowledge
  (`config` and `knowledge`), `Memory`, `ExternalAgent` and `AgentRole`. It does
  not hold it on `SecretRef`, so it cannot create an `AgentRole` over one. A
  `CrossNamespaceGrant` must live in the namespace named by `spec.from`. A
  wildcard name or `to: "*"` needs `grant` cluster-wide, which no shipped role
  holds; write a `ClusterRole` and bind it with a `ClusterRoleBinding` for the few
  people who may do that. The rules of an `AgentRole` are agent runtime verbs, so
  the check covers the kinds a rule names, not its verbs. Scope `grant` to named
  objects with `resourceNames`. The check does not stop a trusted holder of
  `grant` from granting to the wrong agent. The check runs on creation and on every
  update that is not covered by the previous grant: a new recipient, a wider verb or
  a different destination needs `grant` too, even when the target is unchanged. An
  update that changes nothing or only narrows, and delete, are never reviewed. A wildcard `verbs` rule in your own
  role would also hold `grant`, `use`, `invoke` and `approve`; list verbs.
- **Admission must fail closed.** The submission checks run in a webhook, so
  `webhook.failurePolicy` must be `Fail`, which is the default. The chart refuses
  `Ignore` unless you also set `webhook.allowFailOpen` to `true`, which is not
  supported for production.
- **Decision endpoints accept bearer tokens.** Users that cannot present a
  bearer token, such as client-certificate users, cannot call them.
- **Approvals fail closed when authorization is unavailable.** If the cluster
  reports an error evaluating the review (for example a webhook authorizer in your
  chain is down and nothing else allows), the decision endpoints answer 503 rather than allowing. A dangling RoleBinding does not cause this with native RBAC: it only appears in the denial reason.
- **Revocation takes time.** Kubernetes keeps no RBAC decision cache, but a deleted binding stops authorizing only once the API server's watch delivers the deletion (typically milliseconds on one API server, and each API server in a highly available control plane learns of it separately). Group membership works differently: a person's groups are whatever their credential presents (a certificate's organization fields, or a token's identity-provider claims; for a ServiceAccount token, its namespace), so a change takes effect when a credential with the new groups is presented. A credential issued earlier keeps its old groups until it expires. To remove access at once, delete or change the binding; to make group changes take effect quickly, keep credentials short-lived. Both behaviors are checked on a kind cluster. Token lifetime and group refresh depend on your identity integration.

## Role reference

The tables in this section are generated from the same catalog that produces
the chart's roles. Do not edit them by hand. Run `go run ./tools/access-catalog`
to regenerate them.

<!-- BEGIN GENERATED: access-catalog (go run ./tools/access-catalog) -->

### Roles

Access shows what each role grants. `read` is `get`, `list` and `watch`. `manage` is `read` plus `create`, `update`, `patch` and `delete`. Any other verb is listed by name. Names in backticks are resource classes or kinds; see [Resource classes](#resource-classes).

| Role | Bind with | Purpose | Access |
| --- | --- | --- | --- |
| `kognition-viewer` | RoleBinding | Read definitions, knowledge, policy, grants and platform resources in a namespace. | `config`, `knowledge`, `governance`, `grant`, `platform`: read |
| `kognition-run-viewer` | RoleBinding | Read runs, execution records and approval decisions, which can contain prompts and results. | `submit`, `runtime`, `decision`: read |
| `kognition-data-reader` | RoleBinding | Read stored memory content. | `data`: read |
| `kognition-builder` | RoleBinding | Create and change agent, workflow, prompt, model and tool definitions, and run evaluations. | `config`: manage; `EvaluationRun`: get, list, watch, create, delete |
| `kognition-curator` | RoleBinding | Manage knowledge bases and their indexing. | `knowledge`: manage |
| `kognition-consumer` | RoleBinding | Submit workflow runs and agent jobs and use authorized workflows and agents. | `WorkflowRun`, `AgentJob`: create; `Workflow`: use; `Agent`: invoke |
| `kognition-chat` | RoleBinding | Chat with agents the caller may invoke. With the action API a holder reads only their own results; without it, a holder can read every chat result in the namespace. | `AgentInvocation`: create, get; `AgentInstance`: create, get (only where the action API is not enabled) |
| `kognition-invoker` | RoleBinding | Create agent instances directly, which still needs `invoke` on the Agent, and read any instance in the namespace by name, for trusted automation. | `AgentInstance`: create, get |
| `kognition-operator` | RoleBinding | Inspect runs and reconcile runtime approvals. | `submit`, `runtime`, `decision`: read; `RuntimeApproval/reconcile`: reconcile; `RuntimeApprovalReconciliation`: create |
| `kognition-approver` | RoleBinding | Approve or reject runtime approvals and vote on workflow approval gates. | `RuntimeApproval`: read; `ApprovalDecision`: get, list, watch, create; `RuntimeApproval/decision`: approve, reject; `RuntimeApprovalDecision`: create |
| `kognition-autonomy-reviewer` | RoleBinding | Decide autonomy reviews. | `AutonomyReview`, `TrustProfile`: read; `AutonomyReview/status`: update, patch |
| `kognition-policy-admin` | RoleBinding | Manage policy, quota, limit and trust configuration. | `governance`: manage |
| `kognition-grant-admin` | RoleBinding | Manage grants, agent roles and secret references, and delegate the definitions they share. | `grant`, `credential`: manage; `config`, `knowledge`, `Memory`, `ExternalAgent`, `AgentRole`: grant |
| `kognition-access-admin` | RoleBinding | Bind the Kognition roles to users, groups and service accounts in a namespace. | `rbac.authorization.k8s.io roles`, `rbac.authorization.k8s.io rolebindings`: read; `rbac.authorization.k8s.io rolebindings`: create, update, patch, delete; `rbac.authorization.k8s.io clusterroles`: bind (limited to 15 named resources) |
| `kognition-auditor` | RoleBinding | Read all namespaced resources except stored memory content, including sealed audit evidence. | `config`, `knowledge`, `submit`, `runtime`, `grant`, `governance`, `decision`, `platform`, `system`, `evidence`: read |
| `kognition-class-viewer` | ClusterRoleBinding | Read the cluster-scoped classes that definitions refer to. | `class`: read |
| `kognition-platform-admin` | ClusterRoleBinding | Manage cluster-scoped classes and platform resources, and read internal controller state and audit evidence. | `class`, `platform`: manage; `system`, `evidence`: read |

### Resource classes

| Class | Meaning | Kinds |
| --- | --- | --- |
| `config` | Definitions that authors manage, such as agents, workflows, prompts, models and tools. | `Agent`, `AgentAutoscaler`, `AgentService`, `Evaluation`, `EvaluationDataset`, `IntentGateway`, `KnowledgeBaseClaim`, `MemoryClaim`, `Model`, `ModelAutoscaler`, `ModelInvocationProfile`, `Prompt`, `Solution`, `Tool`, `Workflow` |
| `knowledge` | Curated knowledge bases and their indexing. | `KnowledgeBase`, `KnowledgeBaseIndexRun`, `KnowledgeBaseIndexSchedule` |
| `submit` | Requests that start work. Creating one runs an agent or workflow. | `AgentJob`, `EvaluationRun`, `WorkflowRun` |
| `runtime` | Execution records that controllers own, which can contain prompts and results. | `AgentInstance`, `Memory`, `MemoryVolume`, `ToolInvocationRun` |
| `data` | Stored memory content. | `MemoryRecord` |
| `grant` | Delegation of capability. A grant lets one workload use another resource. | `AgentRole`, `AgentRoleBinding`, `CrossNamespaceGrant`, `ExternalAgentGrant`, `MemoryGrant`, `ModelGrant`, `ToolGrant` |
| `credential` | Credential bindings. With the `internal` backend a secret reference carries the credential value itself, so reading one discloses the credential; other backends reveal where it is held. | `SecretRef` |
| `governance` | Policy, quota, limit and trust configuration that bounds what agents may do. | `AgentCommunicationPolicy`, `AgentPolicy`, `CognitiveAdmissionPolicy`, `CognitiveLimitRange`, `CognitiveQuota`, `TrustProfile` |
| `decision` | Human decisions and their records, such as approvals and autonomy reviews. | `ApprovalDecision`, `AutonomyReview`, `RuntimeApproval` |
| `platform` | Platform-owned resources in a namespace, such as workspaces and external agents. | `ExternalAgent`, `Workspace` |
| `class` | Cluster-scoped classes that definitions refer to. | `AutonomyClass`, `KnowledgeBaseClass`, `MemoryClass`, `ModelClass`, `ToolClass` |
| `system` | Internal controller state. No role grants humans write access to it. | `AgentIdentity`, `KnowledgeBindingRecord`, `RuntimeApprovalQuotaTicket`, `RuntimeApprovalTombstone`, `TrustProfileIndex` |
| `evidence` | Sealed audit evidence the controller projects from the audit ledger. It holds user names and reviewer justifications, so only the auditor and platform administrator read it, and no human role writes it. | `AuditBatch` |
| `action` | Commands and results that the aggregated action API serves in the `actions.kognition.dev` group, not CRDs in `kognition.dev`. The server stores nothing; it still checks the right on the underlying Kognition resource, so these rights add a path and never replace that check. | `AgentInvocation`, `RuntimeApprovalDecision`, `RuntimeApprovalReconciliation` |

<!-- END GENERATED: access-catalog -->
