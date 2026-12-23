---
title: Workflow collaboration
description: Run a bounded team of Agents as one Workflow step with the Supervisor, Parallel, Handoff or Peer strategy.
---

# Workflow collaboration

A `collaboration` step runs a small team of Agents on one task inside a
Workflow. The team follows one of four strategies, stays within finite limits and
returns one result to the Workflow. The feature is available in Kubernetes mode
and is disabled by default.

## How it works

Each member turn is an ordinary `AgentJob` named `wfcj-<hash>` in the Workflow
namespace. A member therefore uses the existing agent dispatcher, runtime
credentials, model gateway and token metering; collaboration adds no separate
receiver, credential or network path.

The controller keeps the run state in a ledger ConfigMap named `wfc-<hash>`. The
ledger is owned by the Workflow or WorkflowRun and is garbage collected with it.
It records turns, messages, delegations, token use and the final outcome, and it
lets the controller resume after a restart without repeating a completed turn.

Admission restricts what a collaboration controller may write to those ledger
records. Cancelling or deleting the WorkflowRun stops the step and abandons
outstanding member jobs.

## Strategies

| Strategy | Behavior | Required block |
| --- | --- | --- |
| `Supervisor` | The coordinator delegates to specialists and produces the final result. | `supervisor.coordinator` |
| `Parallel` | Branch members run concurrently. An optional synthesizer combines their results. | `parallel.branches`, optional `parallel.synthesizer` |
| `Handoff` | One member owns the task and can transfer ownership. | `handoff.entryMember`, `handoff.maxHandoffs` |
| `Peer` | The finalizer starts the task and exchanges messages with its peers. Only the finalizer can complete the step. | `peer.finalizer` |

Exactly the block matching `strategy` must be present.

For `Parallel`, each branch receives the original resolved step input and runs
without seeing sibling results. Give branches independent assignments, such as
technical analysis and a critique of the request's assumptions. A reviewer cannot
check an analyst's draft that is still being produced. Use `Supervisor` for an
ordered analysis, draft review and revision.

The synthesizer receives the original request as its goal and the successful
branch results as separately labeled data. It writes the requested deliverable
rather than a status summary. Keep branch contributions concise and give the
synthesizer enough Agent `runtime.maxTokens` and time for the final answer.
`limits.maxTokens` bounds the whole team, so increasing it alone does not increase
an individual Agent's output allowance.

Successful execution means the member jobs and collaboration protocol completed.
It does not establish that an answer fulfills the user's request or that scientific
claims and references have been verified. Inspect the final deliverable as well
as the trace. Studio bounds each trace text preview to 4000 characters, which
does not truncate the content passed between members. A model can separately
stop at its Agent token allowance, leaving an incomplete result.

## How members collaborate

Every member runs as an AgentJob. The prompt names the members that member may
reach (its outgoing `allowedInteractions`) and the JSON reply that delegates or
hands off to one of them. Members reach each other only through this protocol:
the AgentService `delegate_to_agent` tool is withheld from collaboration runs, so
the interactions, limits and ledger cannot be bypassed.

Each turn is a new AgentJob with its own session, so a member does not remember
earlier turns. When a member continues after delegating, its prompt repeats every
result it has received so far, not only the latest ones. A coordinator can then
combine results from different specialists. Each delegation makes later prompts,
and their token use, larger, so size `limits.maxTokens` accordingly.

Each delegation or handoff edge must also be allowed by an
`AgentCommunicationPolicy` (default deny). `allowedInteractions` narrows the
policy but never widens it. The sample defines the policies it needs.

### Steer the team: guidance and member descriptions

A model that is told only the aliases it may reach can legitimately answer alone.
Two optional, author-written fields tell the team how you want the task resolved:

- `collaboration.guidance` (at most 2000 characters, multi-line) is sent to every
  member as trusted instructions, for example the order of work or what each member
  should check.
- `members[].description` (at most 500 characters, one line) states what a member is
  good at. A member sees its own description as its role and the descriptions of the
  members it may involve when it chooses whom to delegate to. An ExternalAgent member
  without a description is described by the skills pinned in its ExternalAgent
  `card.skills`; the live Agent Card is not read for this.

Both fields only inform the members' choices. They never grant or widen an
interaction: `allowedInteractions` and `AgentCommunicationPolicy` remain the only
authority, and a member can still decide not to delegate. Control characters are
rejected, and descriptions are collapsed to one line before they enter a prompt.

### Choose the content-size limit

Every collaboration step must explicitly set `limits.maxContentBytes` to a
positive integer. It is the user-defined UTF-8 byte limit for the resolved input,
each member's plain-text result, and each `goal`, `context` or `result` field in a
coordination payload. There is no default or fixed per-content ceiling.

For example, `maxContentBytes: 131072` permits each content item up to 128 KiB.
Choose an allowance appropriate for the requested deliverable and available
resources. The controller includes the configured limit in member prompts and
rejects oversized replies without silently truncating them. The team token budget
is independent of the byte limit, and a model may still exceed the requested bound.

The encoded coordination payload guard accounts for JSON escaping and the allowed
operation count using the configured content limit; it does not impose a separate
fixed 64 KiB ceiling. Backend limits still apply independently: the active ledger
has a 900 KiB budget, Kubernetes ConfigMap data must fit within 1 MiB, and dispatch
payloads and ExternalAgent transport limits remain bounded. A larger content
allowance does not guarantee that many large results fit in one ledger. The budget
applies to the whole ledger, including when the step finishes: the final result is
stored in the task and again in the outcome, and the results of every branch or
delegated task are kept. If the ledger would exceed the budget, the step ends as a
`StateTooLarge` failure, even if every individual reply was within `maxContentBytes`.
The result is not published and the content text is dropped from the persisted ledger,
which keeps the outcome and the token accounting. Choose a limit well below the
budget for the number of members and the size of the deliverable.

**Upgrade:** existing collaboration Workflows and stored WorkflowRun snapshots
without this field have no implicit legacy allowance. Finish active runs before
upgrading, explicitly add the field to each Workflow, update the CRDs, and create
new runs. Studio leaves this required field blank until the author chooses it.

### Choose invalid-reply correction limits

`limits.maxInvalidPayloadRetries` optionally allows a user-selected number of
correction turns **per member task**. Omitted or zero retains immediate failure;
the Supervisor sample explicitly selects `2`. Each correction is a new governed
dispatch using the same goal, released child results and quoted validation
diagnostic. It consumes the existing turn, message and token budgets and remains
subject to the step timeout, content limit and dispatch authorization.

JSON validation remains strict: code fences, XML tags, trailing data, unknown
fields and invalid operation shapes are rejected, not stripped or executed.
A plain-text reply is read as coordination when it is valid JSON whose top level,
or array item, has a `schemaVersion` starting `kognition.collaboration/`. If the
reply is not valid JSON, any object member like that, for example inside a code
fence, before trailing text or in a truncated envelope, also sends it to strict
validation. Prose that mentions the protocol, and valid JSON that only nests it,
is published unchanged.
Only completed text or coordination replies rejected by content or coordination
validation are eligible for correction. Execution failures, refusals, ambiguous
sends, cancellation, external wire-response violations and engine-level
authorization or strategy violations are not retried.

## Define a step

```yaml
steps:
  - name: review-request
    type: collaboration
    input: "{{ .Input }}"
    timeout: 10m
    collaboration:
      strategy: Parallel
      protocol: A2A
      members:
        - name: analyst
          agentRef: { name: wfteam-analyst }
        - name: reviewer
          agentRef: { name: wfteam-reviewer }
        - name: writer
          agentRef: { name: wfteam-writer }
      parallel:
        branches:
          - member: analyst
          - member: reviewer
        synthesizer: writer
      limits:
        maxTurns: 4
        maxMessages: 16
        maxDelegations: 1
        maxDelegationDepth: 1
        maxParallelTasks: 2
        maxTokens: 32768
        maxContentBytes: 131072
```

[samples/workflows/collaboration.yaml](../samples/workflows/collaboration.yaml)
contains runnable Parallel and Supervisor workflows and their member Agents.

## Rules enforced at admission

- `timeout` is required, greater than zero and at most 24 hours. `retry`,
  `agentRef` and `toolRef` are not allowed on the step.
- `input` must be non-blank.
- `protocol` is `A2A`.
- A team has 2 to 8 members. Aliases are lowercase DNS labels of at most 32
  characters, starting with a letter. **Members must be distinct Agents.**
- `allowedInteractions` (`from`/`to` member aliases) is required for Supervisor,
  Handoff and Peer, and must be empty for Parallel. Self and duplicate
  interactions are rejected.
- The Supervisor coordinator, the Handoff entry member and the Peer finalizer
  (which starts the run) need at least one
  outgoing interaction. `handoff.maxHandoffs` is between 1 and
  `limits.maxDelegations`.
- Parallel needs 2 to 8 branches, each a distinct member. The synthesizer must not
  also be a branch.
- The required limits are `maxTurns` (1-100), `maxMessages` (1-500),
  `maxDelegations` (1-100), `maxDelegationDepth` (1-5), `maxParallelTasks`
  (1-8), `maxTokens` and `maxContentBytes` (both greater than zero).
- `maxInvalidPayloadRetries` is optional and must be non-negative; omitted or
  zero disables correction turns.

## Token accounting

Member runtimes report usage in the result artifact metadata under
`kognition.dev/usage` as `{"totalTokens": n}`. The controller sums reported usage
against `limits.maxTokens`, including the member call that accepts or rejects a
handoff and completed member calls whose replies are empty or invalid. If a member
reports no usable count, the controller
charges the whole remaining allowance rather than assuming zero, so an
unmetered member cannot bypass the limit. Model gateway metering of the member
Agent still applies independently.

## Enable collaboration

Set the Helm value on a release that already enables the Workflow executor:

```yaml
k8sController:
  workflowExecutor:
    enabled: true
    collaboration:
      enabled: true
```

Without it, admission rejects `collaboration` steps. Enabling it grants the
controller update on ConfigMaps in managed namespaces, restricted by admission to
collaboration ledgers. The chart's Custom Resource Definitions are install-only;
apply updated CRDs with `kubectl apply` when upgrading an existing cluster.

## Validate the final WorkflowRun output

Set `spec.outputContract` on a Workflow or choose **Output contract** in Studio.
The contract applies to the single published `WorkflowRun.status.output`, not to
individual steps or member replies. It works with or without a team step.

```yaml
spec:
  outputContract:
    format: JSON
    requiredFields: [summary, findings, recommendations]
```

Ask the final writer for a JSON object in its instructions. The contract does
not modify prompts. Omit `requiredFields` to check only the object shape, or
supply up to 64 unique, nonblank keys of at most 128 characters each. Keys are
case-sensitive and literal, so `review.score` is one key. Extra keys are allowed.
A key with a `null` value is present. No type, factual or quality checks apply.

The run saves the contract in `status.snapshotSpec` on first execution. A later
edit to the template does not change that run. When execution reaches `Ready`,
inspect `status.validation`, Studio or `kognitionctl workflow logs`. For example,
a writer returning `{"summary":null,"findings":[]}` produces:

```yaml
status:
  phase: Ready
  validation:
    status: Failed
    reason: MissingRequiredFields
    missingFields: [recommendations]
```

A matching object reports `Passed` with `ContractSatisfied`. A non-object reports
`Failed` with `ExpectedJSONObject`. Empty or malformed JSON, duplicate keys,
trailing values and Markdown fences report `Failed` with `InvalidJSON`.
The report preserves the output and never retries, changes execution phase or
requests another model call. Missing validation means no check was reported,
not a pass. Runs without a contract, unfinished runs and failed executions have
no report. Update both Workflow and WorkflowRun CRDs before deploying the new
controller. Previously completed runs are not revalidated.

The published output comes from a terminal step, one with no outgoing edge. If
no terminal step produced output, the run still publishes the latest upstream
output, but a contracted run reports `Failed` with `MissingTerminalOutput`
rather than certifying an intermediate draft. This includes a terminal step that
a condition skipped. A cyclic workflow with no terminal step validates the
published output as usual.

## Studio

In Kubernetes mode, Kognition Studio edits a collaboration step in its **Team**
step editor. It supports all four strategies, members, interactions and limits,
shows the admission rules as problems before deployment and updates references
when a member is renamed. A **Team guidance** section edits `guidance`, and each
member has a **Description** field. In standalone mode the editor is read-only because
collaboration needs the Kubernetes executor. Server-side admission remains the
authority. Each member has a **Kind** selector (Agent or External agent); an
external member offers the ExternalAgents of the Workflow namespace, reports
missing or duplicate references as problems and warns that prompt data leaves
the platform.

In the run trace, AgentJob status messages match the phase badges: running is
blue, pending or waiting is yellow, successful completion is green and failure
is red. Dispatch failure reasons remain red even if the AgentJob itself completed.
The trace shows each task's correction count against its configured allowance;
correction requests are yellow and include the quoted validation diagnostic.

## Model completion reasons

Inspect `status.completionReason` on an AgentInstance or AgentJob and
`status.stepStatuses[].completionReason` on a WorkflowRun. The workflow logs
command shows the reason under `MODEL STOP`. Studio shows the step reason and
individual team results separately. A team with a final writer reports that
writer's final generation, not a combination of earlier specialist results.
A join without a model has no generation reason of its own.

| Reason | Interpretation |
| --- | --- |
| `Stop` | The provider reported a normal stop. This does not establish answer quality. |
| `TokenLimit` | The provider reported a generation limit. The answer may be incomplete. |
| `ToolCall` | The generation requested tool use. A later generation can have a different reason. |
| `Filtered` | The provider reported filtering. |
| `Unknown` | No recognized signal was available. Older records may omit the field. |

These values describe the last generation, not cumulative token usage. A short
answer can hit a model limit. A long answer can stop normally and still have a
clipped Studio preview. The reason does not change `Ready`, trigger a retry,
raise budgets or cause additional model calls. Deploy the updated CRDs before
updating controllers so Kubernetes retains the new optional status fields.

For team tasks, the controller reads each reason from the member's retained
AgentJob rather than storing it in the collaboration ledger. The version-1 ledger
format is unchanged, so earlier controllers can still read in-flight runs. After
a controller restart the reason is recovered from the AgentJob; if that AgentJob
has been deleted, the task shows no reason.

## External agents

A team member can be a remote agent that Kognition does not run, reached over
A2A. Set `externalAgentRef` instead of `agentRef` on the member. Exactly one of
the two is allowed, `serviceRef` is not allowed with an external agent, and the
ExternalAgent must be in the Workflow namespace. An external member cannot
delegate to an Agent member; the router and runtime refuse that interaction.
It also cannot be the Supervisor coordinator, the Parallel synthesizer or the
Peer finalizer; admission rejects that, so a local Agent always decides the result.

```yaml
members:
  - name: reviewer
    externalAgentRef: { name: partner-compliance }
```

Two resources describe the remote side:

- `ExternalAgent` names the endpoint (`host:port`, a fully qualified DNS name, no
  IP address), pins the Agent Card by `card.digest` (`sha256:` plus 64 lowercase
  hex characters) and refers to a SecretRef holding the bearer token through
  `credentialRef`. Optional `limits` bound the calls. The spec is immutable; to
  change it, create a new ExternalAgent. The workflow author never sees the
  token; only the controller transport resolves it.
- `ExternalAgentGrant` authorizes the `invoke` verb for one Workflow
  (`workflowRef`) or a selector of Workflows (`workflowSelector`) on one
  ExternalAgent. A live grant is required at every send, so deleting it stops
  new sends immediately.

The digest is the SHA-256 of the RFC 8785 (JCS) form of the Agent Card as the
endpoint serves it, with `signatures` removed. The card is fetched for each call
without the token, and the call fails if the digest differs.

[samples/workflows/external-agent.yaml](../samples/workflows/external-agent.yaml)
shows a Parallel team with one external member. Replace its placeholder
endpoint, digest and token Secret before applying.

### Enable external agents

```yaml
k8sController:
  workflowExecutor:
    enabled: true
    collaboration:
      enabled: true
      externalAgents:
        enabled: true
        egressAllowList:
          - agents.partner.example.com:443
```

The allow-list takes `host:port` or `*.domain:port` entries (the wildcard never
matches the bare domain). An empty list permits nothing. It reaches the
controller and the webhook as `KOGNITION_EXTERNAL_AGENT_ALLOWLIST`, and is
enforced at admission, in the ExternalAgent status reconciler and in the
transport, which also refuses private and link-local addresses. The switch is
`KOGNITION_EXTERNAL_AGENTS_ENABLED`. External agents need Kubernetes mode and
collaboration.

### What leaves the platform

- The member prompt, and the data it carries, is sent to the remote endpoint.
  The remote operator is outside Kognition's identity, metering, tool and audit
  boundary.
- The reply is untrusted input. It is passed to later members as data, not as
  instructions.
- A send is written to the audit log (communication plane) before it is made.
- If the outcome of a send is unknown (a timeout, a dropped connection, or a
  reply that is only a Message with no task result), the send is treated as
  ambiguous and is never repeated automatically.
- The concurrent-call cap is local to each controller process; it is not shared
  between replicas.

## Failure and outcomes

Before the first dispatch, the controller fails the step if the resolved input
is blank or exceeds the step's configured `limits.maxContentBytes`.

A step fails with a reason such as `MemberFailed`, `MemberRejected`,
`MemberRequestedInput`, `InvalidPayload` or `NoResult`, or when it reaches a
limit or its timeout. An optional Parallel branch may fail without failing the
step. Completed turns stay recorded in the ledger.

`NoResult` means the completed reply is blank or cannot supply an allowed terminal
operation. A non-empty plain-text reply over the configured content limit fails with
`InvalidPayload` and a message identifying the size limit. Both outcomes retain
reported token usage; failure to use a reply does not mean the model call was free.
Structured reply failures retain their validation detail, such as `trailing data`.
When configured, invalid completed replies receive correction turns up to
`maxInvalidPayloadRetries` per task. Exhaustion reports
`InvalidPayloadRetriesExhausted` with the last validation error. Every rejected
reply remains recorded in its dispatch reason and charged for its token usage.
When a required Parallel branch fails, the remaining work is cancelled and the
synthesizer is not started.

## Limits of the current design

- Member turns use the member Agent's existing runtime invocation. The wire
  exchange between the controller and a member is an AgentJob, not a native A2A
  network connection between members.
- Members cannot be the same Agent twice in a team.
- A member cannot ask a human for input; such a request fails the step.
- External agents are team members only. A standalone external step in a
  Workflow is not supported, and an ExternalAgent is limited to the namespace
  of the Workflow that references it.
- The allow-list is a host-name check in admission and in the transport, which
  also refuses private and link-local addresses. Kubernetes NetworkPolicy cannot
  match DNS names, so the policy only opens allow-listed ports other than 443,
  excluding private, link-local and CGNAT ranges. The controller already needs
  `0.0.0.0/0:443` for the Kubernetes API and CPI and policies are additive, so for
  the default HTTPS port the network adds no restriction beyond the transport.
- `cr_state_metrics` does not include ExternalAgent or ExternalAgentGrant.
- This design has not had an independent security-owner review. The earlier
  [plan and reviews](development-plans/features/workflow-collaboration/plan.md)
  describe a different, unbuilt receiver design.
