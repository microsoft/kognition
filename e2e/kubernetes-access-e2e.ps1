# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

<#
.SYNOPSIS
Proves the Kognition human roles on a real, disposable kind cluster (US-0120, T-0459, T-0475).

.DESCRIPTION
Creates its own kind cluster with an isolated kubeconfig, so it never touches the
current kubectl context. Installs the shipped CRDs and the human roles, then runs
internal/k8s/accesscontrol/kindaccess with two credential types (client certificate
and ServiceAccount token) through four phases that follow the roles' life cycle:

  inert        roles installed, aggregation off
  aggregated   helm upgrade with rbac.humanRoles.aggregateToBuiltIn=[view,edit]
  inert        helm upgrade back (the change is reversible)
  removed      helm uninstall (only chart-owned roles go; bindings stay)

By default the release holds only the chart's rendered human-roles template, which
needs no images or cert-manager. With -FullChart it is the real chart: the script
builds the kognition-k8s-controller image from the working tree, loads it into
kind, provisions the webhook TLS and runtime secrets itself, and installs the chart
with the admission webhook running, so the suite also proves what only a deployed
webhook can: forged ApprovalDecision approvers and AutonomyReview deciders,
run, job, chat and grant authorization with real principals, and a full-chart
helm upgrade that keeps operator-created bindings. Optional components that need
more images (gateways, memory service, PostgreSQL) are switched off.

Evidence (logs and a summary) is kept in -EvidenceDirectory.
#>
param(
    [string]$NodeImage = 'kindest/node:v1.31.1',
    [string]$EvidenceDirectory = '',
    [switch]$FullChart,
    [string]$ControllerImage = 'kognition-k8s-controller:access-e2e',
    [switch]$SkipImageBuild,
    [switch]$InstallOnly,
    [switch]$KeepCluster
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$repo = Split-Path -Parent $PSScriptRoot
$runId = [DateTime]::UtcNow.ToString('yyyyMMddHHmmss')
# The Go suite refuses any context that does not start with kind-kog-access-.
$clusterName = "kog-access-$runId"
$work = Join-Path ([IO.Path]::GetTempPath()) $clusterName
$kubeconfig = Join-Path $work 'kubeconfig'
if (-not $EvidenceDirectory) { $EvidenceDirectory = Join-Path $repo "artifacts/kubernetes-access-e2e/$runId" }
$chartPath = Join-Path $repo 'deploy/helm/kognition'
$releaseNamespace = 'kognition-system'
$release = if ($FullChart) { 'kognition' } else { 'kognition-access-roles' }
$rolesChartDirectory = Join-Path $work 'roles-release'
$valuesFile = Join-Path $work 'values.yaml'
$results = [ordered]@{}

function Invoke-Native {
    param([Parameter(Mandatory = $true)][string]$File, [string[]]$Arguments = @())
    $output = & $File @Arguments 2>&1
    if ($LASTEXITCODE -ne 0) { throw "$File $($Arguments -join ' ') failed ($LASTEXITCODE):`n$($output -join "`n")" }
    return $output
}

foreach ($tool in 'kind', 'kubectl', 'helm', 'go', 'docker') {
    if (-not (Get-Command $tool -ErrorAction SilentlyContinue)) { throw "$tool is required and was not found on PATH" }
}
$null = Invoke-Native docker @('info')

New-Item -ItemType Directory -Force -Path $work, $EvidenceDirectory | Out-Null
# Every kubectl and helm call below uses this kubeconfig and nothing else.
$env:KUBECONFIG = $kubeconfig

# ---- roles-only release -------------------------------------------------------

function Get-RenderedRoles {
    param([string[]]$Aggregate = @())
    $arguments = @('template', 'roles', $chartPath, '--namespace', $releaseNamespace,
        '--set', 'mode=kubernetes', '--set', 'rbac.humanRoles.enabled=true', '--show-only', 'templates/human-roles.yaml')
    if ($Aggregate.Count -gt 0) {
        $arguments += @('--set-json', ('rbac.humanRoles.aggregateToBuiltIn=' + (ConvertTo-Json -Compress -InputObject @($Aggregate))))
    }
    $rendered = (Invoke-Native helm $arguments) -join "`n"
    if ($rendered -match '\{\{') { throw 'the rendered roles still contain template directives' }
    return $rendered
}

function Set-ReleaseRoles {
    param([string]$Rendered)
    New-Item -ItemType Directory -Force -Path (Join-Path $rolesChartDirectory 'templates') | Out-Null
    Set-Content -LiteralPath (Join-Path $rolesChartDirectory 'Chart.yaml') -Value "apiVersion: v2`nname: $release`nversion: 0.0.0`ndescription: The rendered Kognition human roles, installed on their own for the access end-to-end test." -Encoding utf8
    Set-Content -LiteralPath (Join-Path $rolesChartDirectory 'templates/roles.yaml') -Value $Rendered -Encoding utf8
}

# ---- full chart ---------------------------------------------------------------

function New-ServingCertificate {
    param($CA, [string[]]$DnsNames)
    $curve = [Security.Cryptography.ECCurve]::CreateFromFriendlyName('nistP256')
    $key = [Security.Cryptography.ECDsa]::Create($curve)
    $request = [Security.Cryptography.X509Certificates.CertificateRequest]::new("CN=$($DnsNames[0])", $key, [Security.Cryptography.HashAlgorithmName]::SHA256)
    $names = [Security.Cryptography.X509Certificates.SubjectAlternativeNameBuilder]::new()
    foreach ($name in $DnsNames) { $names.AddDnsName($name) }
    $request.CertificateExtensions.Add($names.Build())
    $request.CertificateExtensions.Add([Security.Cryptography.X509Certificates.X509KeyUsageExtension]::new([Security.Cryptography.X509Certificates.X509KeyUsageFlags]'DigitalSignature', $true))
    $usages = [Security.Cryptography.OidCollection]::new()
    $null = $usages.Add([Security.Cryptography.Oid]::new('1.3.6.1.5.5.7.3.1'))
    $request.CertificateExtensions.Add([Security.Cryptography.X509Certificates.X509EnhancedKeyUsageExtension]::new($usages, $false))
    $serial = [byte[]]::new(8)
    [Security.Cryptography.RandomNumberGenerator]::Fill($serial)
    $serial[0] = $serial[0] -band 0x7f
    $certificate = $request.Create($CA, [DateTimeOffset]::UtcNow.AddMinutes(-5), [DateTimeOffset]::UtcNow.AddDays(1), $serial)
    return @{ Certificate = $certificate.ExportCertificatePem(); Key = $key.ExportPkcs8PrivateKeyPem() }
}

function New-TlsSecret {
    param($CA, [string]$Name, [string[]]$DnsNames)
    $material = New-ServingCertificate -CA $CA -DnsNames $DnsNames
    $certificateFile = Join-Path $work "$Name.crt"
    $keyFile = Join-Path $work "$Name.key"
    Set-Content -LiteralPath $certificateFile -Value $material.Certificate -NoNewline
    Set-Content -LiteralPath $keyFile -Value $material.Key -NoNewline
    $null = Invoke-Native kubectl @('create', 'secret', 'tls', $Name, '--namespace', $releaseNamespace, "--cert=$certificateFile", "--key=$keyFile")
}

# Provisions what the chart expects an operator to bring: webhook TLS signed by a
# throwaway CA, and the runtime-auth Secret. No cert-manager is needed.
function Initialize-ChartPrerequisites {
    $service = (Invoke-Native helm @('template', $release, $chartPath, '--namespace', $releaseNamespace, '--set', 'mode=kubernetes', '--show-only', 'templates/webhook-service.yaml')) -join "`n"
    $webhookService = [regex]::Match($service, '(?m)^  name: (\S+)').Groups[1].Value
    if (-not $webhookService) { throw 'could not find the webhook Service name in the rendered chart' }
    $fullname = $webhookService -replace '-webhook$', ''
    $guard = "$fullname-admission-guard"

    $curve = [Security.Cryptography.ECCurve]::CreateFromFriendlyName('nistP256')
    $caKey = [Security.Cryptography.ECDsa]::Create($curve)
    $caRequest = [Security.Cryptography.X509Certificates.CertificateRequest]::new('CN=kognition-access-e2e-ca', $caKey, [Security.Cryptography.HashAlgorithmName]::SHA256)
    $caRequest.CertificateExtensions.Add([Security.Cryptography.X509Certificates.X509BasicConstraintsExtension]::new($true, $false, 0, $true))
    $caRequest.CertificateExtensions.Add([Security.Cryptography.X509Certificates.X509KeyUsageExtension]::new([Security.Cryptography.X509Certificates.X509KeyUsageFlags]'KeyCertSign,CrlSign', $true))
    $ca = $caRequest.CreateSelfSigned([DateTimeOffset]::UtcNow.AddMinutes(-5), [DateTimeOffset]::UtcNow.AddDays(2))
    $caBundle = [Convert]::ToBase64String([Text.Encoding]::ASCII.GetBytes($ca.ExportCertificatePem()))

    New-TlsSecret -CA $ca -Name "$fullname-webhook-tls" -DnsNames @("$fullname-webhook", "$fullname-webhook.$releaseNamespace", "$fullname-webhook.$releaseNamespace.svc", "$fullname-webhook.$releaseNamespace.svc.cluster.local")
    New-TlsSecret -CA $ca -Name "$guard-tls" -DnsNames @("$guard.$releaseNamespace.svc", "$guard.$releaseNamespace.svc.cluster.local")

    $bindingKeys = ConvertTo-Json -Compress -InputObject @(@{
            version = 1; epoch = 1; algorithm = 'HMAC-SHA-256'; domain = 'kognition.dev/runtime-approval/action/v1'; status = 'Active'
            material = [Convert]::ToBase64String([Security.Cryptography.RandomNumberGenerator]::GetBytes(32))
        })
    $tokenFile = Join-Path $work 'runtime-control-token'
    $keysFile = Join-Path $work 'runtime-approval-binding-keys.json'
    Set-Content -LiteralPath $tokenFile -Value ([Convert]::ToBase64String([Security.Cryptography.RandomNumberGenerator]::GetBytes(32))) -NoNewline
    Set-Content -LiteralPath $keysFile -Value $bindingKeys -NoNewline
    $null = Invoke-Native kubectl @('create', 'secret', 'generic', "$fullname-runtime-auth", '--namespace', $releaseNamespace,
        "--from-file=runtime-control-token=$tokenFile", "--from-file=runtime-approval-binding-keys.json=$keysFile")

    $image = $ControllerImage -split ':', 2
    # The webhook refuses to be ready unless the node's kernel clock is synchronized
    # within this bound, and a VM can toggle that, so the test cluster allows a wide one.
    $values = @"
mode: kubernetes
rbac:
  humanRoles:
    enabled: true
k8sController:
  enabled: true
  managedNamespaces: [team-a, team-b]
  image:
    repository: $($image[0])
    tag: $($image[1])
    pullPolicy: IfNotPresent
runtimeAuth:
  maximumClockSkew: 5m
webhook:
  certManager:
    enabled: false
  caBundle: $caBundle
admissionGuard:
  tls:
    existingSecret: $guard-tls
    caBundle: $caBundle
intentGateway: { enabled: false }
toolGateway: { enabled: false }
memoryService: { enabled: false }
memoryPolicyGateway: { enabled: false }
agentCommunicationGateway: { enabled: false }
postgres: { enabled: false }
"@
    Set-Content -LiteralPath $valuesFile -Value $values -Encoding utf8
}

# ---- one set of operations for either release ---------------------------------

function Install-Release {
    if ($FullChart) {
        Initialize-ChartPrerequisites
        $null = Invoke-Native helm @('install', $release, $chartPath, '--namespace', $releaseNamespace, '-f', $valuesFile, '--wait', '--timeout', '6m')
    }
    else {
        Set-ReleaseRoles (Get-RenderedRoles)
        $null = Invoke-Native helm @('install', $release, $rolesChartDirectory, '--namespace', $releaseNamespace)
    }
}

function Update-Release {
    param([string[]]$Aggregate = @())
    if ($FullChart) {
        $arguments = @('upgrade', $release, $chartPath, '--namespace', $releaseNamespace, '-f', $valuesFile, '--wait', '--timeout', '6m')
        if ($Aggregate.Count -gt 0) {
            $arguments += @('--set-json', ('rbac.humanRoles.aggregateToBuiltIn=' + (ConvertTo-Json -Compress -InputObject @($Aggregate))))
        }
        $null = Invoke-Native helm $arguments
    }
    else {
        Set-ReleaseRoles (Get-RenderedRoles -Aggregate $Aggregate)
        $null = Invoke-Native helm @('upgrade', $release, $rolesChartDirectory, '--namespace', $releaseNamespace)
    }
}

function Uninstall-Release {
    $null = Invoke-Native helm @('uninstall', $release, '--namespace', $releaseNamespace)
}

function Invoke-Phase {
    param([string]$Name, [string]$Phase)
    $log = Join-Path $EvidenceDirectory "phase-$Name.log"
    Write-Host "== phase $Name ($Phase)"
    $env:KOGNITION_ACCESS_KUBECONFIG = $kubeconfig
    $env:KOGNITION_ACCESS_PHASE = $Phase
    $env:KOGNITION_ACCESS_WEBHOOK = if ($FullChart -and $Phase -ne 'removed') { '1' } else { '0' }
    Push-Location $repo
    try {
        & go test ./internal/k8s/accesscontrol/kindaccess/ -count=1 -timeout 25m -v 2>&1 | Tee-Object -FilePath $log | Select-Object -Last 6
        $code = $LASTEXITCODE
    }
    finally { Pop-Location }
    $text = Get-Content -LiteralPath $log -Raw
    $results[$Name] = [ordered]@{
        phase    = $Phase
        webhook  = ($env:KOGNITION_ACCESS_WEBHOOK -eq '1')
        passed   = ([regex]::Matches($text, '(?m)^\s*--- PASS:')).Count
        failed   = ([regex]::Matches($text, '(?m)^\s*--- FAIL:')).Count
        skipped  = ([regex]::Matches($text, '(?m)^\s*--- SKIP:')).Count
        exitCode = $code
        log      = (Split-Path -Leaf $log)
    }
    if ($code -ne 0) { throw "phase $Name failed; see $log" }
}

$failure = $null
$imageId = $null
try {
    if ($FullChart) {
        if (-not $SkipImageBuild) {
            Write-Host "== building $ControllerImage from the working tree"
            Push-Location $repo
            try { $null = Invoke-Native docker @('build', '--target', 'k8s-controller', '-t', $ControllerImage, '.') }
            finally { Pop-Location }
        }
        $imageId = (Invoke-Native docker @('image', 'inspect', '--format', '{{.Id}}', $ControllerImage)) -join ''
    }

    Write-Host "== creating kind cluster $clusterName ($NodeImage)"
    $null = Invoke-Native kind @('create', 'cluster', '--name', $clusterName, '--image', $NodeImage, '--kubeconfig', $kubeconfig, '--wait', '180s')
    if ($FullChart) { $null = Invoke-Native kind @('load', 'docker-image', $ControllerImage, '--name', $clusterName) }

    Write-Host '== installing the shipped CRDs'
    $null = Invoke-Native kubectl @('apply', '--server-side', '-f', (Join-Path $repo 'deploy/helm/kognition/crds'))
    $null = Invoke-Native kubectl @('wait', '--for=condition=Established', 'crd', '--all', '--timeout=120s')
    # The chart reads the managed namespaces at install time.
    foreach ($namespace in @($releaseNamespace, 'team-a', 'team-b')) {
        $null = Invoke-Native kubectl @('create', 'namespace', $namespace)
    }

    Write-Host "== installing $(if ($FullChart) { 'the full chart' } else { 'the human roles as a Helm release' })"
    Install-Release
    if ($InstallOnly) {
        # For developing the suite: leave the installed cluster running.
        $KeepCluster = $true
        Write-Host "== installed; KUBECONFIG=$kubeconfig"
        return
    }
    Invoke-Phase 'install-inert' 'inert'

    Write-Host '== helm upgrade: aggregate into the built-in view and edit'
    Update-Release -Aggregate @('view', 'edit')
    Invoke-Phase 'upgrade-aggregated' 'aggregated'

    Write-Host '== helm upgrade: back to inert'
    Update-Release
    Invoke-Phase 'upgrade-inert' 'inert'

    Write-Host '== helm uninstall: remove the chart-owned roles'
    Uninstall-Release
    Invoke-Phase 'uninstall-removed' 'removed'
}
catch { $failure = $_; Write-Host "== FAILED: $($_.Exception.Message)" }
finally {
    $server = $null
    try { $server = (& kubectl version -o json 2>$null) -join "`n" | ConvertFrom-Json } catch { $server = $null }
    # Without a reachable cluster kubectl prints only the client version, and a failure that happens
    # before the cluster exists must not be replaced by an error about a missing property.
    $kubernetesVersion = if ($server -and $server.PSObject.Properties['serverVersion']) { $server.serverVersion.gitVersion } else { 'unknown' }
    if ($failure -and $FullChart) {
        # Keep what is needed to diagnose a failed install or webhook.
        try { (& kubectl get pods --all-namespaces -o wide 2>&1) | Set-Content -LiteralPath (Join-Path $EvidenceDirectory 'pods-at-failure.txt') } catch { Write-Host "could not record pods: $_" }
        try { (& kubectl logs --namespace $releaseNamespace --selector app.kubernetes.io/component=resource-webhooks --tail=200 2>&1) | Set-Content -LiteralPath (Join-Path $EvidenceDirectory 'webhook-log-at-failure.txt') } catch { Write-Host "could not record webhook logs: $_" }
    }
    $commit = (& git -C $repo rev-parse HEAD 2>$null)
    [ordered]@{
        run             = $runId
        commit          = $commit
        mode            = if ($FullChart) { 'full chart with the deployed admission webhook' } else { 'rendered human roles only' }
        controllerImage = if ($FullChart) { "$ControllerImage ($imageId)" } else { $null }
        nodeImage       = $NodeImage
        kubernetes      = $kubernetesVersion
        credentialTypes = @('client certificate (CSR API)', 'ServiceAccount token (TokenRequest)')
        phases          = $results
        succeeded       = ($null -eq $failure)
        error           = if ($failure) { $failure.ToString() } else { $null }
    } | ConvertTo-Json -Depth 6 | Set-Content -LiteralPath (Join-Path $EvidenceDirectory 'summary.json') -Encoding utf8

    if ($KeepCluster) { Write-Host "== keeping cluster $clusterName; kubeconfig: $kubeconfig" }
    else {
        Write-Host "== deleting kind cluster $clusterName"
        & kind delete cluster --name $clusterName --kubeconfig $kubeconfig 2>&1 | Out-Null
        Remove-Item -LiteralPath $work -Recurse -Force -ErrorAction SilentlyContinue
    }
}

if ($failure) { Write-Error $failure; exit 1 }
Write-Host "Kubernetes access end-to-end passed. Evidence: $EvidenceDirectory"
