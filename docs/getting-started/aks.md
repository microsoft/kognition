---
title: AKS setup
description: Install Kognition on an existing Azure Kubernetes Service cluster.
---

# AKS setup

Use the [Kubernetes installation workflow](kubernetes.md) with an AKS kubeconfig
and images available to the cluster. This guide uses an existing AKS cluster,
Microsoft Entra authentication and Azure Container Registry (ACR).

## Prerequisites

- Azure CLI, kubelogin, kubectl, Helm 3 and the repository's Go toolchain. Use
  Helm 3 (CI uses v3.19.0): the installer refuses Helm 4 because its
  `--post-renderer` handling differs.
- Docker (or another OCI image builder) when you build the images from source.
- Python 3.12 or newer when packaging the chart from source.
- Permission to retrieve cluster credentials and perform the Kubernetes
  installation operations.
- Azure CNI powered by Cilium, including the Cilium policy APIs.
- cert-manager installed and ready.
- Application images and required third-party mirrors in a registry reachable
  by the nodes, with image-pull permissions already configured.

Cluster provisioning is separate. The repository provides
[Bicep infrastructure](../../infra/main.bicep) and
[parameter tooling](../../deploy/aks/New-FoundationParameters.ps1) when a new
foundation is needed.

## 1. Select the cluster

Use a dedicated kubeconfig rather than changing the default one:

```powershell
New-Item -ItemType Directory -Force .\.local | Out-Null
$ResourceGroup = '<resource-group>'
$ClusterName = '<aks-cluster>'
$Kubeconfig = Join-Path (Get-Location) '.local\aks.kubeconfig'
$Context = 'kognition-aks'

az aks get-credentials --resource-group $ResourceGroup --name $ClusterName `
    --file $Kubeconfig --context $Context
kubelogin convert-kubeconfig --kubeconfig $Kubeconfig -l azurecli
kubectl --kubeconfig $Kubeconfig --context $Context get nodes
```

**Bash (Linux/macOS):**

```bash
mkdir -p .local
resource_group='<resource-group>'
cluster_name='<aks-cluster>'
kubeconfig="$PWD/.local/aks.kubeconfig"
context='kognition-aks'

az aks get-credentials --resource-group "$resource_group" --name "$cluster_name" \
    --file "$kubeconfig" --context "$context"
kubelogin convert-kubeconfig --kubeconfig "$kubeconfig" -l azurecli
kubectl --kubeconfig "$kubeconfig" --context "$context" get nodes
```

Use the Azure CLI account and subscription that own the selected cluster.
The installer supports the kubeconfig's kubelogin exec authentication.

## 2. Verify networking and registry access

Inspect the configured network profile:

```powershell
az aks show --resource-group $ResourceGroup --name $ClusterName `
    --query '{plugin:networkProfile.networkPlugin,dataplane:networkProfile.networkDataplane}' `
    --output table
kubectl --kubeconfig $Kubeconfig --context $Context api-resources --api-group=cilium.io
```

**Bash (Linux/macOS):**

```bash
az aks show --resource-group "$resource_group" --name "$cluster_name" \
    --query '{plugin:networkProfile.networkPlugin,dataplane:networkProfile.networkDataplane}' \
    --output table
kubectl --kubeconfig "$kubeconfig" --context "$context" api-resources --api-group=cilium.io
```

The profile must provide Cilium network and cluster-wide network policies.
Kognition uses scoped Cilium policies for workload isolation, API access and
node-health probes. On AKS, `ipBlock` rules cannot select node or Pod IPs.
See [Azure CNI powered by Cilium](https://learn.microsoft.com/en-us/azure/aks/azure-cni-powered-by-cilium).

Configure registry connectivity and pull permissions through the cluster's normal
platform process. Do not change registry network access as an installation shortcut.
For a private mirror, the [image synchronization helper](../../deploy/aks/Sync-ThirdPartyImages.ps1)
copies the declared third-party image digests from an authorized publication runner.

### Build and publish the images from source

The [release workflow](../../.github/workflows/release.yml) publishes the images to
GHCR when a `v*.*.*` tag is pushed. When no release exists, or you run a source
build, build the images and push them to your registry with
[Publish-Images.ps1](../../deploy/aks/Publish-Images.ps1). `make docker` and
`make docker-k8s` are local-development builds tagged `latest`, which the AKS
profile rejects; do not use them for an AKS installation.

The default AKS profile needs nine images: seven built from the root `Dockerfile`
(one image per target, named `kognition-<target>`) and two Python images. The
list lives in [deploy/images.json](../../deploy/images.json), and a test checks
it against what the chart renders and what the release workflow publishes.

| Image | Build |
| ----- | ----- |
| `kognition-k8s-controller`, `kognition-memory-service`, `kognition-memory-policy-gateway`, `kognition-tool-gateway`, `kognition-model-gateway`, `kognition-agent-communication-gateway`, `kognition-intent-gateway` | `docker build --target <target> .` |
| `kognition-agent-runtime` | `docker build -f runtime/agent/Dockerfile .` |
| `kognition-kb-ingester` | `docker build -f runtime/ingester/Dockerfile .` |

The command publishes only those nine unless you ask for more. Add
`-IncludeOptional` (or `-Image <name>`) when you enable a feature that uses one of
these images; the default profile does not render any of them.

| Optional image (target) | Used by |
| ----- | ----- |
| `kognition-knowledge-gateway` (`knowledge-gateway`) | `knowledgeGateway.enabled=true`, which is off by default |
| `kognition-action-server` (`action-server`) | the aggregated action API, `actionAPI.enabled=true` ([ADR-0035](../adr/0035-aggregated-action-api.md)) |
| `kognition-knowledge-pgvector` (`knowledge-pgvector`) | the provider adapter in the [knowledge provider chart](../knowledge-providers.md) (`adapter.enabled`) |
| `kognition-knowledge-azuresearch` (`knowledge-azuresearch`) | the Azure AI Search provider chart |
| `kognition-workload-identity-proxy` (`workload-identity-proxy`) | a sidecar colocated with an operator-managed worker ([runtime binding profiles](../runtime-binding-profiles.md)) |
| `kognition-agent-runtime-autogen` | the AutoGen runtime profile |

```powershell
$Registry = '<registry>.azurecr.io'
$ImageTag = "build-$(git rev-parse --short HEAD)"   # not latest, dev or main
az acr login --name $Registry.Split('.')[0]

$Published = .\deploy\aks\Publish-Images.ps1 -Registry $Registry -Tag $ImageTag
# The installer pins the controller by digest.
$ControllerDigest = $Published.ControllerImageDigest
```

**Bash (Linux/macOS):**

```bash
registry='<registry>.azurecr.io'
image_tag="build-$(git rev-parse --short HEAD)"   # not latest, dev or main
az acr login --name "${registry%%.*}"

pwsh -NoProfile -File ./deploy/aks/Publish-Images.ps1 -Registry "$registry" -Tag "$image_tag"
# The command prints "ControllerImageDigest: sha256:..."; keep that value.
controller_digest='sha256:<controller-image-digest>'
```

The command builds every selected image before it pushes any, so a failed build
leaves nothing in the registry. It builds for `linux/amd64` (the AKS node
platform) even on an Arm machine; pass `-Platform` to change that. The same
command is available as `make publish-images REGISTRY=<registry> TAG=<tag>` (add
`OPTIONAL=true`, `IMAGES=a,b` or `PIP_INDEX_URL=...` as needed).

- Build locally and push from an address your registry allows. `az acr build`
  (ACR Tasks) is rejected with a 403 by a registry whose network rules deny by
  default; do not open the registry to make it work.
- The command lists every published image as `<reference>@<digest>`. Keep the
  digest of an image you pin later, such as the provider adapter.
- The Python images install from `https://pypi.org/simple`. When that is not
  reachable from the build host, pass an HTTPS package mirror with
  `-PipIndexUrl https://<mirror>/simple`; other schemes are refused.
- If `docker build` stalls before running any step, the local engine is wedged.
  Restart the Docker or Rancher Desktop VM and rebuild; rerunning does not help.

## 3. Prepare the chart and runtime profile

Package the chart and install its CRDs using the kubeconfig and context already
selected:

```powershell
New-Item -ItemType Directory -Force .\.local\charts | Out-Null
python .\tools\distribution_notices.py charts
helm package .\deploy\helm\kognition --destination .\.local\charts
$Chart = '.\.local\charts\kognition-0.1.0.tgz'
helm show crds $Chart | kubectl --kubeconfig $Kubeconfig --context $Context apply -f -
```

**Bash (Linux/macOS):**

```bash
mkdir -p .local/charts
python3 ./tools/distribution_notices.py charts
helm package ./deploy/helm/kognition --destination ./.local/charts
chart='./.local/charts/kognition-0.1.0.tgz'
helm show crds "$chart" | kubectl --kubeconfig "$kubeconfig" --context "$context" apply -f -
```

Use the archive version emitted by `helm package`. See
[Kubernetes setup](kubernetes.md#2-package-the-chart-and-install-its-crds) for
the shared prerequisites.

The AKS profile uses a single persistent PostgreSQL instance, the gateway services,
AKS disk storage and no public application ingress. Configure separate
availability, backup and recovery requirements before production use.

Set your published image references and run the profile installer:

```powershell
$Registry = '<registry>.azurecr.io'
$ImageTag = '<release-image-tag>'
$ControllerDigest = 'sha256:<controller-image-digest>'

.\deploy\aks\Install-RuntimeBase.ps1 `
    -Kubeconfig $Kubeconfig -Context $Context -ChartPackage $Chart `
    -Namespace kognition-system -WorkloadNamespace team-a `
    -ImageRegistry $Registry -ImageTag $ImageTag `
    -ControllerImageDigest $ControllerDigest `
    -CreateWorkflowBindingAdminGroup `
    -StateDirectory .\.local\aks-kognition-install -Exclusive
```

**Bash (Linux/macOS):**

```bash
registry='<registry>.azurecr.io'
image_tag='<release-image-tag>'
controller_digest='sha256:<controller-image-digest>'

pwsh -NoProfile -File ./deploy/aks/Install-RuntimeBase.ps1 \
    -Kubeconfig "$kubeconfig" -Context "$context" -ChartPackage "$chart" \
    -Namespace kognition-system -WorkloadNamespace team-a \
    -ImageRegistry "$registry" -ImageTag "$image_tag" \
    -ControllerImageDigest "$controller_digest" \
    -CreateWorkflowBindingAdminGroup \
    -StateDirectory ./.local/aks-kognition-install -Exclusive
```

The AKS profile helper requires PowerShell 7 on Linux/macOS as well as Windows;
see [command shells](../README.md#command-shells). It generates the same AKS
values in both environments. Do not substitute a bare Helm install.

This wrapper uses the same checked fresh installer. It does not provision Azure
resources, publish images or configure inference endpoints.

### Workflow binding administrators

`-CreateWorkflowBindingAdminGroup` enables Workflow execution and makes
[Initialize-BindingAdminGroup.ps1](../../deploy/aks/Initialize-BindingAdminGroup.ps1)
create (or reuse) the Microsoft Entra security group
`kognition-workflow-binding-admins`. It adds the signed-in Azure CLI user and
passes the group's object ID to the chart as the only binding administrator.

- Run it with an Azure CLI account that may create Entra groups. Without that
  permission, ask an Entra administrator to create the group and pass its object
  ID with `-WorkflowBindingAdminGroupId <guid>` instead.
- The cluster must use AKS-managed Entra integration (the repository's
  [Bicep foundation](../../infra/modules/cluster.bicep) does). AKS then presents
  group object IDs to Kubernetes, which the admission webhook matches. On a
  cluster without Entra integration no user can administer bindings.
- Add other operators with `az ad group member add --group <object-id> --member-id <user-object-id>`.
  Membership is the approval authority; keep it small and reviewed.
- Omit both options to install without Workflow execution.
- Add `-EnableWorkflowCollaboration` to also enable Workflow collaboration steps
  (see [Workflow collaboration](../workflow-collaboration.md)). It requires a binding administrator group.

### Several namespaces, knowledge storage and in-cluster Tools

These options extend the installer for the [sample matrix](../sample-matrix.md)
and for Agents that use in-cluster Tools or pgvector-backed KnowledgeBases:

- `-WorkloadNamespace team-a,team-b` enrolls several dedicated workload
  namespaces. `default` and `kube-*` namespaces are refused. For the governed
  [sample profile](../sample-matrix.md#governed-installer-profile), enroll the
  seven namespaces its `namespaceMap` maps the workload namespaces to.
- `-EnableKnowledgePgvector` deploys the in-cluster pgvector database that
  KnowledgeBase ingestion writes to. The chart's published default password
  (`kognition_kb`) is never used: the installer generates a random 32-character
  password and keeps it in the private installation values under the state
  directory, so keep that directory private. Without the switch no knowledge
  database is created.
- `-ToolGatewayPrivateEgress` lists the in-cluster Tool targets the Tool Gateway
  may reach. By default its NetworkPolicy denies private addresses (public HTTPS
  is allowed separately), so a call to an in-cluster Tool fails with `ToolTimeout`.
  Each rule needs a namespace selector, a pod selector and ports. Pass the
  hashtable list from a PowerShell session:

  ```powershell
  -ToolGatewayPrivateEgress @(@{
      namespaceSelector = @{ 'kubernetes.io/metadata.name' = 'kognition-providers' }
      podSelector = @{ app = 'tool-sandbox' }
      ports = @(8080)
  })
  ```

  See [Security](../security.md) for the matching `toolGateway.privateEgress`
  chart value.
- `-EnableKnowledgeGateway` deploys the Knowledge Gateway and points the controller
  at the pgvector provider adapter. It needs the provider certificates to exist
  first; see the next section.

### Knowledge provider for the governed samples

Provider-backed KnowledgeBases (the pgvector ones in the
[sample matrix](../sample-matrix.md)) need the Knowledge Gateway, the pgvector
provider adapter and a TLS PostgreSQL with the `vector` extension. The sequence
below uses cert-manager (already required on the cluster) and the scripts in
`deploy/aks`. Do the steps in order; step 2 is the runtime install above with one
extra switch:

1. Create the namespaces, then the provider certificates. They must exist before
   the runtime install, because the controller and the gateway mount them. The
   installer accepts namespaces that already exist, so create the installation
   namespace and every workload namespace you will enroll:

   ```powershell
   foreach ($ns in 'kognition-system', 'kognition-work') {
       kubectl --kubeconfig $Kubeconfig --context $Context create namespace $ns
   }
   ```

   **Bash (Linux/macOS):**

   ```bash
   for ns in kognition-system kognition-work; do
     kubectl --kubeconfig "$kubeconfig" --context "$context" create namespace "$ns"
   done
   ```

   One namespaced CA then issues a client identity for the controller and gateway,
   the gateway's serving certificate and the adapter's serving certificate:

   ```powershell
   .\deploy\aks\Initialize-KnowledgeProviderTls.ps1 -Kubeconfig $Kubeconfig -Context $Context
   ```

   **Bash (Linux/macOS):**

   ```bash
   pwsh -NoProfile -File ./deploy/aks/Initialize-KnowledgeProviderTls.ps1 \
       -Kubeconfig "$kubeconfig" -Context "$context"
   ```

2. Publish the two extra images
   (`-IncludeOptional`, or `-Image kognition-knowledge-gateway,kognition-knowledge-pgvector`)
   and keep the adapter's digest. Then install the runtime with
   `-EnableKnowledgeGateway` (add `-EnableKnowledgePgvector` for inline
   KnowledgeBases) as in the command above.
3. Create the sample database. This is a **sample fixture, not a production
   database**: a single TLS-only PostgreSQL in the `kognition-sample-db`
   namespace, with a least-privilege role, the reviewed schema, and the Secrets
   `sample-db` and `sample-ca` in `kognition-work`. It reuses the digest-pinned
   pgvector mirror from `Sync-ThirdPartyImages.ps1`. Skip it and provide your own
   database and Secrets for anything other than a sample run.

   ```powershell
   .\deploy\aks\Install-SampleKnowledgeDatabase.ps1 -Kubeconfig $Kubeconfig -Context $Context `
       -ImageRegistry $Registry
   ```

   **Bash (Linux/macOS):**

   ```bash
   pwsh -NoProfile -File ./deploy/aks/Install-SampleKnowledgeDatabase.ps1 \
       -Kubeconfig "$kubeconfig" -Context "$context" -ImageRegistry "$registry"
   ```

4. Install the provider chart with the adapter enabled. The values script limits
   the adapter to the Secrets it needs and trusts only the gateway, the
   controller and ingestion Jobs in the listed namespaces, never Agent runtimes:

   ```powershell
   $values = .\deploy\aks\New-KnowledgeProviderValues.ps1 -ImageRegistry $Registry `
       -AdapterImageDigest 'sha256:<adapter-image-digest>' `
       -WatchNamespace kognition-work -WorkloadNamespace kognition-work `
       -CredentialSecret sample-db,sample-ca `
       -DatabaseAddress sample-knowledge-db.kognition-sample-db.svc.cluster.local:5432 `
       -DatabaseNamespace kognition-sample-db `
       -DatabasePodLabel 'app.kubernetes.io/name=sample-knowledge-db'
   $values | Set-Content .\.local\adapter-values.json
   helm upgrade --install kognition-knowledge deploy/helm/kognition-knowledge-pgvector `
       --kubeconfig $Kubeconfig --kube-context $Context `
       --namespace kognition-system -f .\.local\adapter-values.json --wait
   ```

   **Bash (Linux/macOS):**

   ```bash
   pwsh -NoProfile -File ./deploy/aks/New-KnowledgeProviderValues.ps1 \
       -ImageRegistry "$registry" -AdapterImageDigest 'sha256:<adapter-image-digest>' \
       -WatchNamespace kognition-work -WorkloadNamespace kognition-work \
       -CredentialSecret sample-db,sample-ca \
       -DatabaseAddress sample-knowledge-db.kognition-sample-db.svc.cluster.local:5432 \
       -DatabaseNamespace kognition-sample-db \
       -DatabasePodLabel 'app.kubernetes.io/name=sample-knowledge-db' \
       > ./.local/adapter-values.json
   helm upgrade --install kognition-knowledge deploy/helm/kognition-knowledge-pgvector \
       --kubeconfig "$kubeconfig" --kube-context "$context" \
       --namespace kognition-system -f ./.local/adapter-values.json --wait
   ```

   The scripts share default release names: `kognition` for the runtime
   (`-Release`) and `kognition-knowledge` for this chart (`-ProviderRelease`).
   If you change either, pass the same value to `Install-RuntimeBase.ps1`,
   `Initialize-KnowledgeProviderTls.ps1` and `New-KnowledgeProviderValues.ps1`,
   and use the same release name for `helm upgrade --install`.

Set the `knowledgeBackend.host` in your governed sample profile to
`sample-knowledge-db.kognition-sample-db.svc.cluster.local` and install the
samples. The sample installer checks the gateway, the adapter and the Secrets
first and names each one that is missing. Remove the fixture with
`kubectl --kubeconfig $Kubeconfig --context $Context delete namespace kognition-sample-db`;
it holds only sample data.

#### Renewing the certificates

cert-manager issues the three leaf certificates for 90 days and renews them 15 days
before they expire; the CA lasts a year. The Knowledge Gateway, the pgvector adapter
and the Azure AI Search adapter read their certificate and trust bundle from the
mounted Secret for each new connection, so a renewal needs no action: the renewed
certificate is served as soon as Kubernetes refreshes the mounted files (within a
minute or two). If a renewed file cannot be loaded, the process keeps the previous
certificate and logs `knowledge TLS reload failed`; watch for that message.

Images built before [#105](https://github.com/microsoft/kognition/issues/105) read
their certificates once, at startup. They keep serving the old certificate after a
renewal, and TLS connections to them fail once it expires. For those images, restart
the Pods between the renewal and the expiry:

```powershell
.\deploy\aks\Initialize-KnowledgeProviderTls.ps1 -Kubeconfig $Kubeconfig -Context $Context -RestartConsumers
```

**Bash (Linux/macOS):**

```bash
pwsh -NoProfile -File ./deploy/aks/Initialize-KnowledgeProviderTls.ps1 \
    -Kubeconfig "$kubeconfig" -Context "$context" -RestartConsumers
```

The command is safe to repeat. Each certificate's renewal and expiry time are in its status:

```bash
kubectl --kubeconfig "$kubeconfig" --context "$context" --namespace kognition-system get certificate \
    -o custom-columns='NAME:.metadata.name,RENEWAL:.status.renewalTime,EXPIRES:.status.notAfter'
```

## 4. Verify and configure an agent

```powershell
kubectl --kubeconfig $Kubeconfig --context $Context -n kognition-system get pods
kubectl --kubeconfig $Kubeconfig --context $Context -n kognition-system rollout status `
    deployment/kognition-k8s-controller --timeout=120s
```

**Bash (Linux/macOS):**

```bash
kubectl --kubeconfig "$kubeconfig" --context "$context" -n kognition-system get pods
kubectl --kubeconfig "$kubeconfig" --context "$context" -n kognition-system rollout status \
    deployment/kognition-k8s-controller --timeout=120s
```

Then configure an approved model and its credentials in `team-a`, preferably using
workload identity where supported by the selected provider. Follow
[First agent](first-agent.md) to create the Agent and ModelGrant and verify a turn.

To give other people access, bind the `kognition-*` ClusterRoles to the Entra
groups that AKS presents to Kubernetes, using a `RoleBinding` in each workload
namespace. The roles are installed unbound; see
[Access control](../concepts/access-control.md). Creating and managing the
groups is outside Kognition.

For additional profile details, see the [AKS deployment reference](../../deploy/aks/README.md)
and [kubelogin authentication guidance](https://learn.microsoft.com/en-us/azure/aks/kubelogin-authentication).
