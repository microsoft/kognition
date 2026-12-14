# Install Kognition on Kubernetes

Use the fresh installer for a new release. It installs and verifies the platform,
then starts the controller. Provider setup and sample installation are separate.

## 1. Prerequisites

Prepare cluster access, cert-manager, Cilium, the Kognition CRDs and images.
The operator needs Kubernetes permissions to install admission policies and RBAC
and to run the admission checks.

- [Kubernetes setup](getting-started/kubernetes.md): complete installation steps.
- [AKS setup](getting-started/aks.md): Entra authentication, registry access and
  the AKS runtime profile.
- [Standalone Compose](standalone-compose.md): local development without the
  Kubernetes installation path.

## 2. Prepare configuration

Package the [Helm chart](../deploy/helm/kognition), configure images and any
existing-secret or database references, and select dedicated workload namespaces.
Pin the controller image by digest and make all configured images available to
the nodes.

The fresh installer generates a release-managed runtime authentication Secret by
default. Set `runtimeAuth.existingSecret` to use an operator-managed Secret in
the installation namespace instead. An explicit `runtimeAuth.create: false`
without an external Secret opts out of creation; ensure the release's expected
Secret exists before enabling components that depend on it. Direct Helm renders
do not enable Secret creation by default.

Keep values and captured installation state private. A model provider or `.env`
file is not required to install the platform.

## 3. Install

```powershell
.\bootstrap.ps1 `
    -Kubeconfig .\.local\cluster.kubeconfig `
    -Chart .\.local\charts\kognition-0.1.0.tgz `
    -Values .\.local\values.yaml `
    -Namespace kognition-system `
    -WorkloadNamespace team-a `
    -StateDirectory .\.local\kognition-install `
    -Exclusive
```

**Bash (Linux/macOS):**

```bash
go run ./tools/kognition-install fresh \
    --kubeconfig ./.local/cluster.kubeconfig \
    --chart ./.local/charts/kognition-0.1.0.tgz \
    --values ./.local/values.yaml \
    --namespace kognition-system \
    --workload-namespaces team-a \
    --state-dir ./.local/kognition-install \
    --exclusive
```

Use the archive version and paths prepared for your release. `-Exclusive` /
`--exclusive` confirms
that no other installer, GitOps process or workload writer changes the selected
scope during installation.

The controller starts last:

1. The installer checks cluster identity and refuses an existing release or
   conflicting resources.
2. Admission services and database components are installed while the controller
   has no workload permissions and zero replicas.
3. Migrations, service readiness and admission behavior are checked.
4. The installer records the verified target, grants controller permissions and
   starts the controller.
5. Successful completion requires the controller rollout to be ready.

The zero-replica stage is an internal startup sequence, not a finished installation.
If a check fails, the command returns an error and does not report the platform
ready. It never resets a cluster or installs samples as a side effect.

The `make quickstart` and `make.ps1 quickstart` targets use the same installer.
See [Kubernetes setup](getting-started/kubernetes.md) for the corresponding options.

## 4. Manual step-by-step

After the installer completes, inspect the platform using the selected kubeconfig:

```powershell
kubectl --kubeconfig .\.local\cluster.kubeconfig -n kognition-system get deployments,statefulsets,jobs
go build -o .\bin\kognitionctl.exe .\cmd\kognitionctl
```

**Bash (Linux/macOS):**

```bash
kubectl --kubeconfig ./.local/cluster.kubeconfig -n kognition-system get deployments,statefulsets,jobs
go build -o ./bin/kognitionctl ./cmd/kognitionctl
```

Select the workload namespace and kubeconfig context explicitly when using the
CLI. Follow [First agent](getting-started/first-agent.md) to configure an Agent,
grant model access and verify an invocation.

For Studio, use the same target:

```powershell
$env:KUBECONFIG = (Resolve-Path .\.local\cluster.kubeconfig).Path
.\bin\kognitionctl.exe --mode kubernetes --kube-context '<context>' `
    --namespace team-a --kube-namespace kognition-system studio
```

**Bash (Linux/macOS):**

```bash
export KUBECONFIG="$PWD/.local/cluster.kubeconfig"
./bin/kognitionctl --mode kubernetes --kube-context '<context>' \
    --namespace team-a --kube-namespace kognition-system studio
```

## 5. What you get

The installed components follow the values file. The base platform does not
include a configured model provider or a successful sample invocation.

Use the [guides and samples](guides/README.md) to add tools, memory, knowledge,
workflows or evaluation. Review each sample's endpoints, namespace, credentials
and validation scope before applying it.

### Configure an Azure tenant

The optional Azure-backed samples use
[Configure.ps1](../deploy/azure-samples/Configure.ps1) to bind existing Foundry
deployments and prepare sample identity and Blob resources. It does not install
or activate Kognition.

Inspect its parameters before selecting the subscription, resource names,
deployments and workload namespaces:

```powershell
Get-Help .\deploy\azure-samples\Configure.ps1 -Detailed
```

**Bash (Linux/macOS), with PowerShell 7 installed:**

```bash
pwsh -NoProfile -Command 'Get-Help ./deploy/azure-samples/Configure.ps1 -Detailed'
```

Invoke the selected provisioning parameters from Bash with
`pwsh -NoProfile -File ./deploy/azure-samples/Configure.ps1`; this is the same
helper, not a separate Bash provisioning implementation.

Pass those selected parameters with `-ValidateOnly` before provisioning. Review
the resource changes, costs and credential outputs before running without that
switch. Generated credentials and `.env` stay local; do not commit them.
See [model invocation profiles](model-invocation-profiles.md) when selecting the
required `ChatInvocationContract`.

## 6. Test it

Complete the [first-agent walkthrough](getting-started/first-agent.md), then
inspect resource status and events. A ready Agent, successful ingestion and a
completed retrieval request are different results; verify the capability you need.

## 7. Troubleshooting

| Symptom | Action |
| --- | --- |
| Existing release or conflicting resource | Use the upgrade/recovery procedure; do not overwrite or reset it. |
| Image pull fails | Check the registry reference, node access and digest availability. |
| Installer reports an unsupported Helm version | Install Helm 3 and put it first on `PATH`; the installer refuses Helm 4 before creating any state. |
| `docker build` stalls before any step | The local engine is wedged; restart the Docker or Rancher Desktop VM and rebuild. |
| Migration fails | Inspect the retained Job and database logs; preserve the state directory. |
| Admission or controller check fails | Keep the failed installation state and follow the reported recovery path. |
| Controller remains at zero replicas after an error | Resolve the failed check; do not manually scale past it. |
| Model invocation fails after installation | Inspect model configuration, grants, credentials, runtime status and events. |

## 8. Uninstall

Stop new workload submissions, settle running work and apply the required data
retention or deletion policy before uninstalling.
Follow the [drain procedure](features/knowledge-provider-execution/drain-verification-contract.md)
and [installation/recovery reference](features/knowledge-provider-execution/installation-recovery-contract.md)
for an existing installation. Do not remove finalizers to bypass unfinished work.

### Remove a disposable or fully owned installation

The sequence below deletes every Kognition resource and all of its data. Use it
only on a cluster you own outright, and never on a cluster that hosts another
Kognition installation (CRDs are cluster-wide). Do the drain procedure's freeze and
in-flight steps (its steps 1 and 2) first. Do **not** do its steps 3 and 4 (stop the
controller, revoke its grants) before step 1 below: those steps exist to migrate to a
new controller, and here they would leave nothing to complete finalizers. The order
matters: every custom resource, namespaced and cluster-scoped, is deleted while the
controller is still running, so its finalizers can complete. For example, the
cluster-scoped `ModelClass` carries the controller's `kognition.dev/model-class-protection`
finalizer, and a CRD cannot be removed while such an object remains.

1. Delete the Kognition resources in every namespace, then the cluster-scoped ones
   (the classes). Use `--all-namespaces`: samples can create namespaces outside the
   enrolled list. If a delete times out, read the resource's events and fix the cause;
   do not patch finalizers (see "What can block the removal" below).

   ```powershell
   $groups = 'kognition.dev', 'pgvector.knowledge.kognition.dev'
   foreach ($group in $groups) {
       foreach ($kind in (kubectl api-resources --api-group=$group --namespaced=true -o name)) {
           # The runtime-approval records are held on purpose: see step 3.
           $wait = if ($kind -like 'runtimeapproval*') { 'false' } else { 'true' }
           kubectl delete $kind --all --all-namespaces --wait=$wait --timeout=300s
       }
   }
   foreach ($group in $groups) {
       foreach ($kind in (kubectl api-resources --api-group=$group --namespaced=false -o name)) {
           kubectl delete $kind --all --wait=true --timeout=300s
       }
   }
   ```

   ```bash
   for group in kognition.dev pgvector.knowledge.kognition.dev; do
     for kind in $(kubectl api-resources --api-group="$group" --namespaced=true -o name); do
       # The runtime-approval records are held on purpose: see step 3.
       wait=true
       case "$kind" in runtimeapproval*) wait=false ;; esac
       kubectl delete "$kind" --all --all-namespaces --wait="$wait" --timeout=300s
     done
   done
   for group in kognition.dev pgvector.knowledge.kognition.dev; do
     for kind in $(kubectl api-resources --api-group="$group" --namespaced=false -o name); do
       kubectl delete "$kind" --all --wait=true --timeout=300s
     done
   done
   ```

   `AgentIdentity` deletes are refused ("automatic AgentIdentity deletion is reserved
   for the controller"). That is expected: the controller removes them with their
   Agents, so ignore those errors and check that none remain afterwards. The
   runtime-approval kinds are deleted without waiting. The controller keeps
   `runtimeapprovaltombstones` and `runtimeapprovalquotatickets` for up to 90 days, and
   step 3 releases them. Step 3 does **not** release a live `runtimeapprovals` object (one
   still waiting for its decision or its evidence); see
   ["What can block the removal"](#what-can-block-the-removal).

2. Uninstall the Helm releases, sample and provider releases before the platform
   (list them with `helm list -A`):

   ```bash
   helm uninstall sample-governance --namespace kognition-samples-governance   # each sample release
   helm uninstall kognition-knowledge --namespace kognition-system   # if installed
   helm uninstall kognition --namespace kognition-system
   ```

   Helm removes the chart's cluster-scoped roles, webhook configurations and
   admission policies with the release.

3. Retire the runtime-approval retention records. The controller is gone now, so
   nothing else releases them, and they would keep the namespaces and CRDs in
   `Terminating` for up to 90 days. This destroys the installation's runtime binding
   keys first and only then releases the records. See
   ["What can block the removal"](#what-can-block-the-removal) for what it does and
   when not to use it. Look at the plan, then run it:

   ```bash
   kognitionctl retire-runtime-approvals
   kognitionctl retire-runtime-approvals --execute --confirm "$(kubectl config current-context)"
   ```

   Use `--control-namespace` and `--key-secret` if the installation does not use the
   defaults (`kognition-system`, `kognition-runtime-auth`). It keeps a record of its
   intent and outcome in `kognition-runtime-approvals-retirement-<time>.json`
   (`--audit-file`).

4. Delete the namespaces: every workload namespace, any other namespace the samples
   created, the installation namespace
   (`kognition-system` by default) and the installation-authority namespace
   (`kognition-installation-authority` by default). Wait until they are gone:

   ```bash
   kubectl delete namespace team-a kognition-system kognition-installation-authority --wait=true --timeout=300s
   ```

5. Delete what the installer created outside Helm: the `kognition-controller`
   ClusterRoleBinding, then the Kognition CRDs (this also deletes any remaining
   custom resources):

   ```bash
   kubectl delete clusterrolebinding kognition-controller --ignore-not-found
   kubectl get crd -o name | grep 'kognition\.dev$' | xargs kubectl delete
   ```

6. Remove the local installer state directory (for example
   `.local/kognition-install`) once the cluster is clean. Keep it while an
   installation has failed: the [recovery procedure](features/knowledge-provider-execution/installation-recovery-contract.md)
   needs it, and a reinstall requires a new, empty state directory.

Platform dependencies such as cert-manager are not part of Kognition and are not
removed.

### What can block the removal

Two kinds of object are held by the controller on purpose. A delete on them times
out, and they keep their namespace and the CRDs from finishing deletion. Do not
patch their finalizers as part of a normal removal.

- **Runtime-approval retention records.** Once an Agent has invoked a Tool, the
  controller keeps a `RuntimeApprovalTombstone` as a replay fence until its
  `spec.retentionDeadline`. The chart default is `runtimeApprovalTombstoneRetention: 2160h`
  (90 days), and the controller refuses a shorter one. The matching
  `RuntimeApprovalQuotaTicket` is released only after its tombstone is gone, so it waits
  for the same deadline. Until then the namespace and the CRDs stay in `Terminating`.
  A tombstone answers a replayed invocation only while the runtime binding key that
  signed it is retained, so the fence has no purpose once the keys are destroyed and
  nothing that can create a `RuntimeApproval` is running.
  - **Supported route:** after the Helm releases are uninstalled, run
    `kognitionctl retire-runtime-approvals` (step 3 above). It refuses while any workload in
    the control namespace still uses the key Secret, records its intent before it changes
    anything, deletes the key Secret and the key-state Lease, checks that they stay
    deleted, and only then releases the retention finalizers of the tombstones and quota
    tickets. It leaves live `RuntimeApprovals` alone, because their decision evidence may
    not be delivered yet. Without `--execute` it prints the plan.
  - **Do not use it if the installation will be reinstalled with the same keys.** An
    installation that preprovisions its keys (for example through GitOps) relies on this
    fence to refuse a replayed invocation after the reinstall. Wait for the deadline, or
    leave the CRDs and the namespace in place.
  - **The keys must really be gone.** The command can vouch only for what it deleted. It
    looks, in every namespace, for Pods and for Deployments, StatefulSets, DaemonSets,
    ReplicaSets, ReplicationControllers, CronJobs and unfinished Jobs that read the keys (by
    the key-ring environment variable as well as by Secret name), and in the control
    namespace it also resolves `envFrom` sources, ConfigMaps and Secrets with any name; a source it
    cannot read is a refusal. It refuses a key ring in a Secret other than the one named, a
    Secret with the chart's label or the name given in another namespace, a key-state Lease
    in another namespace, and a Secret that Helm, an owner, Flux, Argo CD, External Secrets
    or Sealed Secrets manages. It checks again after deleting that no workload started using
    the keys and that the Secret did not come back within `--settle` (default 5 seconds). It
    cannot see a source that carries no such marker, or one that refreshes more slowly than
    `--settle`, or a key ring supplied to a workload in another namespace through `envFrom`:
    remove those yourself first, and raise `--settle` if you cannot.
  - **Live `RuntimeApprovals` are left in place**, because their decision evidence may not
    be delivered yet. The controller that would compact them is gone, so each one keeps its
    namespace and the `runtimeapprovals` CRD in `Terminating`. The command reports how many
    there are. Releasing their finalizers is an owner decision to make after confirming
    that their decisions and evidence are delivered or no longer needed.
  - **Releasing the finalizers by hand** discards the replay fence without any of these
    checks and is an owner decision.
- **Provider-backed KnowledgeBases with no binding.** The controller releases a
  KnowledgeBase whose class uses a `backendRef` in one of two ways. When
  `status.backendBinding` records a deletion-safe reclaim policy, it cleans up through the
  knowledge provider first, which needs the controller to be installed with one
  (`knowledgeGateway.enabled` with a provider configured). When there is no binding, it
  releases the KnowledgeBase only if it can show that provider work never started: before
  the first call that could reach the provider, the controller records a
  `ProviderWorkStarted` condition on the KnowledgeBase, so a KnowledgeBase with no
  binding, no completed index (`status.generation` is 0) and no such condition never
  reached the provider. A KnowledgeBase created before the provider exists is this
  case, including when the ingester is enabled without a provider: the launcher cannot
  create a provider Job, so the condition is not recorded. It fails with `IngestFailed`,
  and deleting it succeeds and raises a `ProviderCleanupNotNeeded` event that says why.
  - **A KnowledgeBase that did start provider work but has no binding is still held**, with
    `ProviderCleanupRequired: knowledge backend binding has no deletion-safe reclaim policy`.
    The binding is recorded after the ingestion Job has written, so a controller that
    stopped in between leaves data in the store and no binding, and releasing the
    KnowledgeBase would orphan that data. Check
    `kubectl get knowledgebase <name> -o jsonpath='{.status.conditions}'` for
    `ProviderWorkStarted`, and the external store for data scoped to the KnowledgeBase. When
    the store holds nothing, releasing the finalizer is the store owner's decision.
  - **Installing the provider does not release a KnowledgeBase that is already deleting.**
    It goes straight to cleanup, which refuses a missing binding before any ingestion can run.
  - **Upgrades.** A KnowledgeBase whose provider ingestion began before the controller
    recorded `ProviderWorkStarted`, and that never got a binding, has no such condition until
    its next ingest attempt records it. Deleting one before that releases it without cleanup,
    so on an installation that predates this behaviour check the store for such
    KnowledgeBases first.
