---
title: Approval gates
description: Pause a Workflow until people approve a step, set how many must approve, and vote.
---

# Approval gates

An approval gate holds a Workflow step until enough people approve it. One
rejection fails the run. Gates are defined the same way in every mode, and the
voting steps below apply to Kubernetes mode. For standalone mode, see
[Standalone mode](#standalone-mode).

## Add a gate

```yaml
spec:
  steps:
    - name: drafter
      agentRef: { name: writer }
    - name: publisher
      agentRef: { name: publisher }
  edges:
    - { from: drafter, to: publisher }
  approvalGates:
    - from: drafter
      to: publisher
      requiredApprovers: 2
      timeout: 30m
      requireIndependentApprover: true
```

| Field | Meaning |
| --- | --- |
| `from`, `to` | Step names, both required. The gate holds the `to` step. Use one gate for each `to` step, because only the first one applies. |
| `requiredApprovers` | How many different people must approve. Omitted, `0` or `1` means one. |
| `timeout` | How long the gate waits before the run is rejected, such as `30m`, `2h` or `1h30m`. Omitted means no limit. |
| `requireIndependentApprover` | `true` stops the person who started the run from approving it. The default is `false`. |

Write `timeout` with `s`, `m` or `h`. A day unit such as `1d` is not valid. The
platform currently accepts an invalid value and ignores it, so the gate waits
with no limit.

## Set the number of approvals in Studio

1. Open the Workflow and select the **Builder** tab.
2. Expand **Approval Gates**.
3. Set **Required approvers**. Blank means one.
4. Select **Deploy**.

The Builder has no field for `requireIndependentApprover`. Set it in the **YAML**
tab. A run keeps the definition it started with, so start a new run after you
change a gate.

## Give people permission to approve

Each approver needs their own identity and two roles in the Workflow's
namespace: `kognition-approver` to vote and `kognition-run-viewer` to see runs.
The chart installs these roles but binds them to nobody.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: release-approvers
  namespace: team-a
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kognition-approver
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: Group
    name: release-approvers
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: release-approver-runs
  namespace: team-a
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kognition-run-viewer
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: Group
    name: release-approvers
```

Group and user names are whatever your cluster's authenticator reports. See
[Access control](concepts/access-control.md).

## Approve or reject

### In Studio

Open the run while it waits. The approval box shows who has approved and how
many more people are needed. Enter an optional reason, then select **Approve**
or **Reject**.

Studio votes as you: your kubeconfig user, or your sign-in on hosted Studio.
If the gate needs more approvals, other people give them from their own Studio or
with `kubectl`.

### With kubectl

Find your username:

```sh
kubectl auth whoami
```

Save the vote as `decision.yaml`:

```yaml
apiVersion: kognition.dev/v1alpha1
kind: ApprovalDecision
metadata:
  generateName: release-1-publisher-
  namespace: team-a
spec:
  workflowRunRef:
    name: release-1
  step: publisher            # the gate's `to` step
  decision: approve          # or deny
  approver: alice@example.com
  reason: Reviewed the draft.
```

`approver` must be exactly the username that `kubectl auth whoami` reports. The
run has to exist already, because a vote for a missing run never counts.

```sh
kubectl create -f decision.yaml
```

Every vote is a new object, and `generateName` gives it a unique name. You can
reuse the file, for example to reject after you approved. Use `kubectl create`,
because `kubectl apply` needs a fixed `name`.

For a gate inside a loop, each iteration needs its own votes. Set
`spec.iteration` to the number after `@` in the run's `status.activeStep`.

## Check a waiting run

```sh
kubectl -n team-a get workflowrun release-1 -o jsonpath="{.status.conditions[?(@.type=='Ready')].reason}"
kubectl -n team-a get approvaldecisions.kognition.dev
```

A waiting run reports `WaitingApproval`. The second command lists every vote with
its run, step, decision and approver.

## How votes count

- Each person counts once, however many votes they create.
- One rejection fails the run with the reason `ApprovalRejected`, whatever
  number of approvals the gate requires. A person who already approved can still
  reject while the gate waits.
- A gate that times out fails the run in the same way and records an
  `ApprovalTimedOut` event.
- A vote belongs to one run. A later run that reuses the name needs new votes.
- A vote cannot be edited after it is created.
- Only the platform records which gates have passed. Editing the run's progress
  annotations is refused.

With `requireIndependentApprover`, Kognition records who submitted the run and
refuses their approval. That person can still reject it. A run with no recorded
submitter cannot be approved through such a gate.

## Try a gate on your own

To test a flow alone, set `requiredApprovers: 1` and leave
`requireIndependentApprover` off.

A gate that needs two people needs two identities. A cluster administrator can
test one by binding `kognition-approver` to a test user, setting `approver` to
that user and running `kubectl create --as=<user> -f decision.yaml`. Remove the
binding afterwards.
This also means that anyone allowed to impersonate users can cast votes in their
names, so limit who holds that permission.

## Troubleshooting

| What you see | What to check |
| --- | --- |
| The run still waits after you approved. | The gate needs more people. A second vote from you does not count. |
| `spec.approver ... must match the requesting user` | Use the exact username from `kubectl auth whoami`. |
| The vote is forbidden. | You need `kognition-approver` in the run's namespace. |
| The vote was created but the run does not move. | Check the run name, `step` and `iteration`, and that the run existed when you voted. |
| The gate never times out. | Check that `timeout` uses `s`, `m` or `h`. |

## Standalone mode

The standalone API server takes votes on the run itself. The request body has
`step`, `decision` (`approve` or `reject`), and optional `approver` and
`comment`. The server records each vote in `status.approvalRecords`.

**Bash (Linux/macOS):**

```bash
curl -X POST \
  http://localhost:8080/apis/kognition.dev/v1alpha1/namespaces/default/workflowruns/release-1/approval \
  -H "Authorization: Bearer $KOGNITION_API_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"step":"publisher","decision":"approve","comment":"Reviewed"}'
```

**PowerShell (Windows):**

```powershell
Invoke-RestMethod -Method Post `
  -Uri 'http://localhost:8080/apis/kognition.dev/v1alpha1/namespaces/default/workflowruns/release-1/approval' `
  -Headers @{ Authorization = "Bearer $env:KOGNITION_API_TOKEN" } `
  -ContentType application/json `
  -Body '{"step":"publisher","decision":"approve","comment":"Reviewed"}'
```

With authentication enabled, the server records your authenticated name and
ignores `approver`. Without authentication, it trusts whatever the caller sends,
so a multi-person gate proves nothing. In that case `approver` is still required
to approve a gate whose `requiredApprovers` is above 1, and the server answers
400 without it. `requireIndependentApprover` needs authentication.

`kognitionctl approve` does not decide Workflow gates.

## Related

- [Quorum approval sample](../samples/workflows/quorum-approval.yaml) and its
  [vote template](../samples/workflows/approval-decision.template.yaml).
- [Access control](concepts/access-control.md), including separation of duties.
