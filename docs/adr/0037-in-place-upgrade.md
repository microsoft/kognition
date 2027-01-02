# ADR-0037: Upgrading an existing installation

- Status: Accepted, 2026-12-31. The command is not implemented yet.
- Date: 2026-12-31.
- Scope: supersedes the manual approval and report requirement in
  decision 1 of [ADR-0016](0016-installation-trust-boundary.md), and its drain of
  workloads, for a release upgrade of an installation that meets the conditions
  below. It extends the approach of
  [ADR-0028](0028-first-installation-lifecycle.md) from first installation to
  upgrade. Every other existing-release operation keeps the current protocol.

## Context

The documented way to upgrade a Kubernetes installation is `kognition-install
bootstrap` followed by the
[activation transaction](../features/knowledge-provider-execution/activation-transaction-contract.md).
It needs four acceptance reports accepted within 30 minutes of an approval that
also expires within 30 minutes. Its drain also requires the enrolled namespaces to
hold no Pods or Kognition resources. A user of a released version cannot follow it.

What is left is a plain `helm upgrade`, which is not supported and has been used
anyway:

- the controller's role bindings stay in place, so new permissions in the new
  chart's roles take effect before anything checks the new admission policies;
- admission enforcement is not verified again;
- it fails on the completed migration Job, and Helm does not upgrade CRDs.

The maintainer chose an upgrade command with automatic checks on 2026-12-31.

## Decision

Add `kognition-install upgrade`, which takes the same `--kubeconfig`, `--chart`,
`--values`, `--state-dir` and `--exclusive` options as `fresh`, and
`--current-state`: the state directory of the installation or of the last upgrade,
which holds the chart and manifest that activation verified.

### Conditions

The command refuses, before changing anything, unless all of these hold:

1. The authority namespace holds an `active` activation journal for this
   installation, and the Helm release's latest revision is `deployed`.
2. The release name, installation namespace, authority namespace and enrolled
   workload namespaces are unchanged, and the Cilium isolation profile is in use.
3. The new chart version is newer than the installed one. Downgrade is refused.
4. The chart and manifest in `--current-state` hash to the values the journal
   recorded, and the manifest of the deployed release equals that manifest,
   compared as the installer already compares a release with a reviewed manifest.
   A `helm upgrade` or rollback since activation that changed any rendered object is
   refused, including one with the same chart that touches only objects outside the
   activation inventory.
5. The live objects match. The inventory that the journal recorded still matches,
   compared as a repeat activation compares it (which allows the started
   controller's replica count), and the controller's bindings are exactly the
   recorded ones. That inventory holds the admission policies and bindings, webhook
   configurations, controller roles, guard and resource admission, and the baseline
   and Cilium deny policies of each enrolled namespace. Every other object of the
   recorded manifest, such as the gateway roles, matches it too. Replica counts of
   platform Deployments, which this command sets itself, and the data of generated
   Secrets, which may have been rotated, are not compared. The guard and resource
   admission must still have at least one replica.
6. The operator passed `--retain-workloads` (see below).

cert-manager rotates the CA bundle in webhook configurations, which changes the
recorded hash. A changed webhook configuration is accepted only if it keeps its
recorded UID, matches the recorded manifest apart from the bundle, and the bundle
is the CA of the current serving certificate, with no certificate that does not
verify it.

### Steps

1. Build the values from the new chart's defaults, the deployed release's values
   and `--values`, each overriding the one before. Image digests are required as
   for `fresh`. The controller Deployment is rendered with zero `replicas`;
   `replicaCount` keeps the number to start. Render and validate the new manifest.
   Existing generated Secrets (runtime token, binding keys, gateway credentials)
   keep their live data: the installer puts it in both the reviewed render and the
   applied output, and reads the Secrets again before applying. Refuse a value that
   would replace one or change the database password.
2. Create an upgrade journal in the authority namespace that records the target
   chart, values and manifest hashes, each Helm revision, each change before it is
   made and the stage reached.
3. Stop the controller. Remove its bindings with UID preconditions, confirm that
   none remain and archive the previous activation journal. Unlike recovery, this
   does not need the executable that activated the installation.
4. Stop every other platform Deployment except the admission guard and resource
   admission, which do not use the database. This ends writes by the gateways and
   other services and keeps old ones off a schema being migrated.
5. Apply the new chart's CRDs. Refuse if a served or stored version would be
   removed.
6. Remove the completed migration Job if the new manifest no longer has it, with
   the checks the existing cleanup makes: release ownership, completion, only
   terminal Pods, UID and resource version preconditions, and confirmation that the
   Pods are gone. The chart must name that Job from everything that can change it,
   so that a new release never patches an old Job.
7. Upgrade the release with the controller and the platform Deployments stopped in
   step 4 at zero replicas, so no new service meets a partly migrated schema. The
   upgrade may remove no object of the recorded manifest except the migration Job;
   a release that must remove one is not covered. When the migration Job succeeds,
   start those Deployments at their rendered replica counts and wait for them. The
   reviewed manifest, which activation binds and the state directory keeps, is
   exactly the applied one, with those zeros. The journal records the counts to
   start separately.
8. Verify admission structurally and with the behavior probes that `fresh` uses.
9. Issue an upgrade authorization with its own version and approver
   (`kognition.dev/upgrade/v1`, `kognition-install/upgrade`), bound to the exact
   target, single use, valid for at most 30 minutes, with no synthetic reports.
10. Activate: create the reviewed bindings, then start the controller.

### Workloads keep running

Pods and their producers in enrolled namespaces are not drained or deleted. The
upgrade preserves the trust state of those namespaces; it does not establish it.
The admission policies for the controller constrain what the controller writes,
not what other writers create there, so that trust still rests on the namespaces
being dedicated (ADR-0016 decision 2). Conditions 4 and 5 detect changes to the
platform objects, not how or when a workload was created.

Without `--retain-workloads` the command lists the Pods and producers in enrolled
namespaces, marks those without a Kognition owner, and stops. The flag records the
operator's confirmation that the list is expected. An owner reference is shown to
help the review and is not proof of origin.

Objects that already exist are not admitted again. A release that tightens
admission applies the new rule to later writes only. A release that needs existing
objects rechecked must say so in its notes and refuse this command.

### Checks with workloads present

The existing activation, behavior probes and failure cleanup call a drain check
that refuses any Pod or producer in an enrolled namespace. The upgrade does not use
those rules unchanged. It adds an upgrade variant of that check which differs only
in allowing Pods and producers in enrolled namespaces. Everything else stays: the
controller stopped, no controller binding beyond the shared discovery ones, and no
Pod or producer of the controller other than its stopped Deployment and
ReplicaSets. The probes, activation snapshot, grant creation, rollout check and
failure cleanup take that variant, and the activation transaction accepts the
upgrade authorization through its own validator. `fresh` and manual activation keep
the strict rule.

### Downtime and calls in flight

Platform services and reconciliation are stopped from step 4 until the rollouts
finish. Agent runtimes keep running, but their calls to gateways fail meanwhile. A
call interrupted this way has an unknown outcome and is not repeated.

### Failure and rerun

A failure after step 3 leaves the controller stopped without bindings, and possibly
platform services stopped. Apart from a finished migration Job nothing is deleted.

Running the command again with the same state directory resumes from the upgrade
journal. A resume does not apply conditions 1, 4 and 5, and measures condition 3
against the version installed before the upgrade began. It requires that journal,
unfinished, with the same release, namespaces and authority. The journal records
each Helm revision the upgrade creates. The latest revision must be the last one
recorded, or the one after it, left by an interrupted call, whose manifest is the
recorded target. So another writer's `helm upgrade` or `helm rollback` between runs
is refused. `--exclusive` also covers the time between the runs. Values come from
the state directory, not from the release. The command first stops the controller,
removes any binding the journal records and confirms both, even if the earlier run
had reached step 10, then continues. A newer chart may replace the target. It
accepts a release left `failed`. A release left `pending-upgrade` by a killed
process needs a reviewed settlement of that Helm record, with the checks of the
existing one, which covers only admission bootstrap today.

A migration Job that used up its retries stays failed, and applying the same chart
does not run it again. On a resume the command removes the failed migration Job
that a recorded target manifest names. This needs no recorded UID, which a crash
during the Helm call could lose. The Job must be owned by the release and finished
as failed, and all its Pods must be terminal. The command deletes it with UID and
resource version preconditions and waits until the Job and its Pods are gone before
step 7 creates it again. A Job still retrying is waited for, not removed. Each
migration is applied in one transaction and recorded, so the new Job applies only
those that remain.

If the process dies during step 10, the controller may hold its bindings and be
running. They are created only after every check passed, but the rollout is
unconfirmed until a resume. When the command cannot confirm that the controller is
inactive it reports that recovery is required, never that it is inactive.

Migrations are forward only, so `helm rollback` is not supported.

### Not covered

Provider charts such as `kognition-knowledge-pgvector` are separate releases and
are upgraded with Helm. Changing enrolled namespaces, adopting an installation
without an activation journal, non-Cilium clusters, GitOps-managed installations
and standalone mode are outside this command.

## Verification

CI installs the previous release on a kind cluster with Cilium using `fresh`,
creates resources and running workloads, upgrades with the new command and checks
that the controller is active, its bindings are exactly the reviewed ones, the
resources and workloads remain, and the generated Secrets are unchanged. It then
upgrades a second time, from the first upgrade's state directory.

Negative and recovery cases: an installation changed by plain `helm upgrade`,
including a same-chart change to a gateway only, both before an upgrade and between
a failed run and its rerun; a `helm rollback` between the two; a missing or foreign
`--current-state`; a downgrade; a missing `--retain-workloads`; a rotated webhook
CA (accepted) and a foreign CA (refused); a migration Job that used up its retries,
recovered by a rerun; and an injected failure after each step followed by a rerun.
A refusal by a condition must change nothing. A failure from step 3 on must leave
the controller stopped without bindings.

## Alternatives considered

| Option | Why not |
| --- | --- |
| Keep only the manual protocol | A release user cannot follow it, so plain `helm upgrade` is used instead and skips verification. |
| Drain the enrolled namespaces, then run the existing activation | Deletes running agents and the operator's own Pods in those namespaces for every upgrade. |
| Support plain `helm upgrade` | New permissions take effect with no verification of admission. |
| Keep platform services running during the upgrade | Old services would read and write a schema while it is migrated, which no release rule or test covers. |
| No in-place upgrade in `v0.1.0` | Every release means reinstalling and recreating resources. |

## Consequences

- The command runs with the operator's permissions, like `fresh`. Its
  authorization records a bounded operation; it is not a production certification.
- An upgrade interrupts the platform for the length of the rollout.
- An installation already upgraded with plain `helm upgrade` cannot use this
  command. It is reinstalled, or recovered through the manual protocol.
- The state directory of the current installation is required. An operator who lost
  it cannot use this command.
- The manual protocol stays for drift recovery, enrollment changes and adoption.
- The upgrade drain check is a second, weaker rule next to the strict one. Its
  callers must be limited to the upgrade path.
