# Workflow Feature Demos

Six runnable demos, one per major workflow feature documented in
`TUTORIAL.md`. Each manifest is self-contained except for two shared
agents (`wfdemo-llm`, `wfdemo-classifier`) defined in `_agents.yaml`.

## Optional Sample Server

[tool-sandbox.yaml](tool-sandbox.yaml) contains an OpenAPI/MCP demonstration
server. It belongs to the samples, not the Kognition platform. The base Helm
chart and platform installer do not install it. Platform MCP clients remain
available to connect to an operator-selected MCP server.

Install the sample server only on a test cluster with Kognition's ToolClass CRD
already installed. Installation needs permission to create the listed resources,
including the namespace and cluster-scoped ToolClasses. Cleanup requires listing
Tools across namespaces to check references. Use an explicit context:

```powershell
.\samples\workflows\tool-sandbox.ps1 -Action Install -Context '<test-context>' -WhatIf
.\samples\workflows\tool-sandbox.ps1 -Action Install -Context '<test-context>'
```

**Bash (Linux/macOS), with PowerShell 7 installed:**

```bash
pwsh -NoProfile -File ./samples/workflows/tool-sandbox.ps1 -Action Install -Context '<test-context>' -WhatIf
pwsh -NoProfile -File ./samples/workflows/tool-sandbox.ps1 -Action Install -Context '<test-context>'
```

Add `-Kubeconfig <path>` when needed. The script applies only the sample server
manifest and waits for its Deployment. It creates a namespace, ConfigMap,
Deployment, Service and two shared sample ToolClasses; it does not install
agents, models, credentials or other workflow samples. The endpoint is
`http://tool-sandbox.samples-tool-sandbox.svc.cluster.local:8080/mcp`.
The server has no application authentication and is intended for synthetic
demonstrations on a trusted isolated test network, not production or public
exposure. Do not send sensitive inputs to it.

### Test MCP Without an Agent or Model

Forward the sample Service to loopback in a separate terminal:

The forwarding command works in either shell:

```sh
kubectl --context '<test-context>' -n samples-tool-sandbox port-forward --address 127.0.0.1 service/tool-sandbox 18080:8080
```

In another terminal, initialize the sample session, list tools and invoke the
synthetic greeting:

```powershell
$uri = 'http://127.0.0.1:18080/mcp'
Invoke-RestMethod -Uri $uri -Method Post -ContentType application/json -Body '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"sample-client","version":"1"}}}'
Invoke-RestMethod -Uri $uri -Method Post -ContentType application/json -Body '{"jsonrpc":"2.0","method":"notifications/initialized"}'
Invoke-RestMethod -Uri $uri -Method Post -ContentType application/json -Body '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}'
Invoke-RestMethod -Uri $uri -Method Post -ContentType application/json -Body '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sandbox-greet","arguments":{"who":"sample-user"}}}'
```

**Bash (Linux/macOS):**

```bash
uri='http://127.0.0.1:18080/mcp'
curl --fail --silent --show-error "$uri" -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"sample-client","version":"1"}}}'
curl --fail --silent --show-error "$uri" -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","method":"notifications/initialized"}'
curl --fail --silent --show-error "$uri" -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}'
curl --fail --silent --show-error "$uri" -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sandbox-greet","arguments":{"who":"sample-user"}}}'
```

The list contains `sandbox-greet`; the invocation returns a greeting and synthetic
demo timestamp. No external model or provider credential is needed for this
protocol test. Stop the port-forward with Ctrl+C afterward.

## Layout

```
samples/workflows/
├── _agents.yaml                # shared agents (apply first)
├── collaboration.yaml          # collaboration (team) steps; needs the collaboration Helm flag
├── conditional-branching.yaml  # CEL edge conditions
├── external-agent.yaml         # remote A2A team member; needs the external agents Helm flag and allow-list
├── parallel-dispatch.yaml      # fan-out / fan-in + maxParallelSteps
├── tool-sandbox.yaml           # in-cluster OpenAPI+MCP tool server (apply before tool-steps-http)
├── tool-sandbox.ps1            # explicit-context sample server install and cleanup
├── tool-steps-http.yaml        # type=tool steps (OpenAPI + MCP) + AgentPolicy grants
├── quorum-approval.yaml        # multi-approver gate
├── retries-and-errors.yaml     # step retry + continueOnError
└── shared-memory.yaml          # per-run shared MemoryClaim
```

## Prerequisites in `default` namespace

- `SecretRef/foundry-creds`
- `Model/gpt-6-luna`
- `MemoryClass/redis-fast` (for `shared-memory.yaml`)

Prepare these prerequisites explicitly; installing the platform does not create
them or authorize sample execution.

`collaboration.yaml` additionally requires
`k8sController.workflowExecutor.collaboration.enabled=true`; admission rejects its
workflows otherwise, so the apply-everything commands below skip it. Apply it
separately on an installation that enables collaboration. See
[Workflow collaboration](../../docs/workflow-collaboration.md).

The automated compatible sample installer includes both local team workflows
when collaboration is enabled, together with their member Agents and
ModelGrants. For release qualification, use `samples-full-qualify` instead of
manually applying every manifest. It requires executor and collaboration
capabilities before writes, installs the bundle and verifies real parallel and
supervisor runs. It checks the actual member prompts against the run ledger,
including independent branch inputs, ordered review and final result delivery.
Run `go test ./internal/collaboration/jobtransport -run TestSampleTeamInformationFlow`
from the repository root with PowerShell 7 for an offline check using the sample
manifests, real dispatch code and synthetic replies. See
[local Agent Team qualification](../../docs/sample-matrix.md#require-local-agent-team-qualification)
for profile prerequisites, token costs and retained run evidence.

The parallel sample assigns independent technical analysis and critical review
of the user's request, then asks the writer to produce the complete deliverable.
Neither branch waits for the other's draft. Its bounded branch notes and larger
writer allowance support longer requests such as comparative articles. Use the
supervisor sample when the reviewer must inspect the analyst's findings in order.
The samples do not have a literature-search tool, so scientific references and
claims still need independent verification. A successful run and nonempty output
are execution checks, not a content-quality guarantee.

`external-agent.yaml` additionally requires
`k8sController.workflowExecutor.collaboration.externalAgents.enabled=true`, an
`egressAllowList` entry for its endpoint, and a real endpoint, card digest and
token Secret in place of its placeholders. It sends workflow data outside the
cluster, so the apply-everything commands skip it too.

`approval-decision.template.yaml` is a template, not a sample: it holds placeholder
approvers and votes on a WorkflowRun that you start yourself from
`quorum-approval.yaml`, so admission rejects it as written. Follow the steps in its
header instead, and keep it out of the apply-everything commands below.

## Apply everything

```powershell
kubectl apply -f samples/workflows/_agents.yaml
Get-ChildItem samples/workflows/*.yaml -Exclude _agents.yaml, approval-decision.template.yaml, collaboration.yaml, external-agent.yaml |
  ForEach-Object { kubectl apply -f $_.FullName }
```

**Bash (Linux/macOS):**

```bash
kubectl apply -f samples/workflows/_agents.yaml
for manifest in samples/workflows/*.yaml; do
  case "$manifest" in samples/workflows/_agents.yaml|samples/workflows/approval-decision.template.yaml|samples/workflows/collaboration.yaml|samples/workflows/external-agent.yaml) continue ;; esac
  kubectl apply -f "$manifest" || exit 1
done
```

## Inspect

The inspection commands work in Bash and PowerShell:

```sh
kubectl -n default get workflows.kognition.dev -l app.kubernetes.io/part-of=workflow-demos
kubectl -n default get agents.kognition.dev   -l app.kubernetes.io/part-of=workflow-demos
```

## Trigger any demo

Replace `<wf>` with the workflow name and `<input>` with any string:

```yaml
apiVersion: kognition.dev/v1alpha1
kind: WorkflowRun
metadata:
  name: <wf>-test-1
  namespace: default
spec:
  workflowRef:
    name: <wf>
  input: "<your input>"
```

See the comment header of each demo file for a ready-to-paste `WorkflowRun`
and any post-trigger commands (approvals, memory verification, etc.).

## Tear down

Use the selected test context in either shell:

```sh
kubectl --context '<test-context>' -n default delete workflows,workflowruns,agents,tools,toolgrants,agentpolicies,agentroles,agentrolebindings -l app.kubernetes.io/part-of=workflow-demos
```

After deleting demo Tools that reference `sandbox-openapi` or `sandbox-mcp`,
remove the optional server:

```powershell
.\samples\workflows\tool-sandbox.ps1 -Action Uninstall -Context '<test-context>'
```

**Bash (Linux/macOS):**

```bash
pwsh -NoProfile -File ./samples/workflows/tool-sandbox.ps1 -Action Uninstall -Context '<test-context>'
```

The script refuses cleanup while Tools still reference either shared ToolClass.
It deletes only the named server resources and ToolClasses, retaining the
namespace and any unrelated resources. This check is a cleanup guard, not a
transactional lock; do not concurrently create new references during cleanup.
