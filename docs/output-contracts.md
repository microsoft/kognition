---
title: Output contracts
description: Ask an Agent or Workflow for a JSON object and check what comes back.
---

# Output contracts

An output contract says what an output must look like. Kognition **asks the
model for that format** and then **checks the result**. The check never changes
a run's phase and never retries.

```yaml
outputContract:
  format: JSON                    # the only format today
  requiredFields: [en, es, fr]    # optional top-level keys
  validateOnly: false             # optional; true checks without asking
```

`requiredFields` accepts up to 64 unique, nonblank keys of at most 128
characters. Keys are case-sensitive and literal, so `review.score` is one key.
Extra keys are allowed, and a key with a `null` value counts as present. No
types, facts or quality are checked. The design is recorded in
[ADR-0036](adr/0036-output-contract-enforcement.md).

## Where to set it

| You run | Set it | Applies to |
| --- | --- | --- |
| A Workflow or WorkflowRun | `spec.outputContract` on the Workflow, or **Output contract** in the Studio workflow editor | The step that writes the output |
| One `AgentJob` | `spec.outputContract` | That job |
| An Agent in Studio | **Reply as a JSON object** above the chat (Kubernetes mode) | That message |
| An Agent every time | `spec.outputContract` on the Agent, or **Output contract** in the Studio agent editor | Every direct call on a [covered path](#what-is-covered) |

```yaml
apiVersion: kognition.dev/v1alpha1
kind: AgentJob
metadata:
  name: summarize
spec:
  agentRef:
    name: writer
  input: Summarize the release notes.
  outputContract:
    format: JSON
    requiredFields: [summary]
```

### Which contract wins

1. A contract given for the call (the `AgentJob`, the Studio chat option or the
   Workflow) wins.
2. Otherwise the Agent's `spec.outputContract` applies to **direct calls only**:
   `AgentJob`, `AgentInstance`, and chat from Studio or `kognitionctl chat` in
   Kubernetes mode. Evaluation runs and Solutions create `AgentJob`s, so they
   use it too.
3. Workflow steps and team members **never** use the Agent's default. Only the
   Workflow's contract applies to them.

## In a Workflow

Only the turn that writes the output is asked:

- an agent step with no outgoing edge;
- the synthesizer of a `Parallel` [team step](workflow-collaboration.md) with no
  outgoing edge.

Earlier steps and other team members reply as usual, so you do not need to put
"reply in JSON" in their instructions.

A step whose text feeds a later step is never asked. A cyclic workflow where
every step has an outgoing edge is checked but not asked.

The published output comes from a step with no outgoing edge. If none produced
output, the run keeps the latest upstream output but reports
`MissingTerminalOutput` instead of approving a draft. The run saves the contract
in `status.snapshotSpec`, so editing the Workflow later does not change it.

## How Kognition asks

It uses two mechanisms together.

**An instruction**, added to the current user message when the model is called:

```text
Output format: reply with exactly one JSON object and nothing else. Do not use
Markdown or code fences. The object must include these top-level keys: ["en", "es"].
```

The instruction is not stored in the job input, the conversation history or the
step templates. Your own prompts stay as you wrote them.

**JSON mode** (`response_format: {"type": "json_object"}`), for providers that
have it:

| Model provider | Instruction | JSON mode |
| --- | --- | --- |
| Foundry, Azure OpenAI, OpenAI-compatible, OpenAI | Yes | Yes |
| Anthropic, Bedrock, Ollama | Yes | No |

If a provider or the Model Gateway refuses JSON mode (for example, an older
deployment or a [model invocation profile](model-invocation-profiles.md) that
forbids structured output), the turn continues with the instruction only, and so
does the rest of that invocation.

## Read the result

`status.validation` on the `WorkflowRun`, `AgentJob` or `AgentInstance`:

```yaml
validation:
  status: Failed                  # Passed or Failed
  reason: MissingRequiredFields
  missingFields: [fr]
  formatRequest: JSONMode         # JSONMode, Instruction or absent
```

Studio shows it under a workflow run or a chat reply, and
`kognitionctl workflow logs` prints it for workflow runs. For an `AgentJob`, read
it with `kubectl get agentjob <name> -o jsonpath='{.status.validation}'`.

| `reason` | Meaning |
| --- | --- |
| `ContractSatisfied` | Passed. |
| `InvalidJSON` | Empty or malformed JSON, duplicate keys, text after the object, or Markdown code fences. |
| `ExpectedJSONObject` | Valid JSON, but not an object. |
| `MissingRequiredFields` | See `missingFields`. |
| `MissingTerminalOutput` | No step that writes the output produced any. |

`formatRequest` is absent with `validateOnly: true`, with
`MissingTerminalOutput`, and on the paths listed under
[what is covered](#what-is-covered) that do not ask the model yet.

A missing `validation` means nothing was checked, not that the output passed.
Failed executions, unfinished runs and runs without a contract have none.

## If the check fails

- **`completionReason: TokenLimit`:** the reply was cut off. Raise the Agent's
  `spec.runtime.maxTokens` or ask for a shorter answer.
- **`formatRequest: Instruction` with `InvalidJSON`:** the provider has no JSON
  mode or refused it. Use a provider with JSON mode, or restate the format in the
  writer's instructions.
- **`MissingRequiredFields`:** describe what each key should contain in the
  writer's instructions. Neither mechanism guarantees particular keys.
- **No `formatRequest` at all:** the path is not covered yet (below), or the
  controller and runtime images are older than this feature.

## What is covered

| Path | Asks the model | Checks the result |
| --- | --- | --- |
| Workflow agent steps and `Parallel` synthesizer | Yes | Yes |
| `AgentJob`, `AgentInstance` and Studio chat in Kubernetes mode | Yes | Yes |
| API server chat and `AgentService` invoke endpoints | Not yet | No |
| Standalone mode (`kognitionctl` local server and Studio) | Not yet | Workflows and `AgentJob` |
| `Supervisor`, `Handoff` and `Peer` teams | Not yet | The workflow's final output |
| `Parallel` without a synthesizer | No: the output is a manifest of branch results | Yes |
| Agents with runtime class `autogen` | Not yet | Yes |
| Agent-to-agent delegation | No | No |

Custom external runtimes receive the contract in the invocation request and may
ignore it.

With the [action API](adr/0035-aggregated-action-api.md) installed, Studio does not
offer a per-message option; set the contract on the Agent instead.

## Check without asking

Set `validateOnly: true` when your prompts already describe the format, or when
you only want to measure how often a writer meets it. Nothing is added to the
model call.

## Upgrade

Apply the updated CRDs (Helm does not upgrade them) and deploy every Kognition
image from the same release. Previously completed runs are not checked again.

If you roll images one at a time, upgrade the Model Gateway before the agent
runtimes, and roll it back after them. An older gateway reports a refused JSON
mode as an outage, so a newer runtime would retry and then fail the run instead
of continuing with the instruction.

A Workflow that already has `outputContract` will now ask its last step for the
format. Set `validateOnly: true` to keep the earlier, check-only behavior.
