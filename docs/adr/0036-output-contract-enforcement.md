# ADR-0036: Ask the model for output that meets an output contract

- Status: Accepted by the workspace user on 2026-12-24.
- Date: 2026-12-24.
- Scope: What Kognition does when a Workflow, Agent or `AgentJob` declares an
  output contract. It covers how the model is asked for the format, which turns
  are asked, and what is reported. It does not add new formats or schema types,
  and it does not retry a turn whose output fails the check.
- Related: [Output contracts](../output-contracts.md), the guide that describes
  the behavior for users.

## Context

A `Workflow` could declare `outputContract: {format: JSON}`. Kognition checked
the final output against it and did nothing else: the model was never told that
JSON was wanted. A run whose last prompt did not ask for JSON therefore failed
with `InvalidJSON` even though the person had asked for a JSON output. Single
Agents had no output contract at all.

## Priorities

1. Choosing a JSON contract should produce JSON without extra prompt work.
2. It must work with every supported model provider, not only some.
3. It must not change stored inputs, conversation history or run phases.
4. A person must be able to tell how the format was requested.

## Decision

1. **One contract type** is accepted on `Workflow`, `Agent` and `AgentJob`
   specs: `format: JSON`, optional `requiredFields` and optional `validateOnly`.
2. **Kognition asks by default.** It asks the model for the format and then
   checks the result. `validateOnly: true` keeps the earlier behavior and only
   checks.
3. **Two request mechanisms are layered.**
   - An *instruction* that names the format and the required keys is added to
     the current user turn when the model is called. It is not stored in the
     input, the conversation history or the audit record. Field names are JSON
     encoded. It has the same authority as the input, not the system prompt.
   - *JSON mode* (`response_format: {type: json_object}`) is also sent to
     OpenAI-compatible, Azure OpenAI and Foundry models. If the provider or the
     Model Gateway refuses it, the turn continues with the instruction only.
4. **One effective contract per invocation**, resolved when the `AgentInstance`
   is dispatched:
   - a contract given for the call (`AgentJob` spec, Studio or a workflow step)
     wins;
   - otherwise the Agent's default applies, to direct calls only. It never
     applies to workflow steps or team members, which would otherwise be forced
     into a format their workflow did not ask for.
5. **In a workflow, only the turn that writes the output is asked:** agent steps
   with no outgoing edge, and the synthesizer of a `Parallel` team step that has
   no outgoing edge.
6. **The result is reported** in `status.validation`: `status`, `reason`,
   `missingFields` and `formatRequest` (`JSONMode` or `Instruction`).
   `formatRequest` is omitted when nothing was requested or the runtime did not
   say. A failed check never changes the run phase and never retries.

## Delivery

| Phase | Scope | Status |
| --- | --- | --- |
| 1 | Agent runtime path: `AgentJob`, Agent instances, workflow agent steps, `Parallel` synthesizer, Studio in Kubernetes mode | Delivered with this ADR |
| 2 | Direct model calls: the API server chat and `AgentService` invoke endpoints, and standalone mode | Planned |
| 3 | `Supervisor`, `Handoff` and `Peer` team writers, whose coordination messages are also JSON | Planned |

Until a phase is delivered, its paths do not ask the model for the format. Which
of them still check the output is listed in
[output contracts](../output-contracts.md#what-is-covered).

Not covered: agent-to-agent delegation, Agents with runtime class `autogen`
(they run through the checkpoint recovery bridge), a `Parallel` step without a
synthesizer (its output is a platform-built manifest), and per-call contracts
through the action API (Agent defaults apply).

## Alternatives considered

| Option | Why not |
| --- | --- |
| Keep checking only | Meets none of priority 1. This is what failed. |
| Strict structured outputs (`json_schema`) | Needs a type for every field and forbids extra keys; the contract names keys and allows extras. Provider support is narrower. May be added with a richer contract. |
| JSON mode alone | Anthropic, Bedrock and Ollama do not accept it through the Model Gateway, and OpenAI rejects it unless a message mentions JSON. |
| Instruction alone | Works everywhere but gives no provider guarantee of valid JSON. |
| Controller appends the instruction to the job input | Changes stored inputs and their digests, and repeats in conversation history. |
| Retry until the check passes | Costs extra model calls and can repeat tool side effects. |

## Consequences

- A JSON contract on an existing Workflow now changes the last step's prompt.
  Set `validateOnly: true` to keep the earlier behavior.
- Output can still fail: a token limit can cut it short, a model can refuse,
  and neither mechanism guarantees the required keys.
- A provider that refuses JSON mode costs one rejected request per invocation.
- `AgentJob` authorization treats a changed contract like a changed input,
  because its required keys reach the model.
- Custom external runtimes receive the contract in the invocation body and may
  ignore it. The check still runs.
