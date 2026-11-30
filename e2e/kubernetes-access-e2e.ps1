# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

<#
.SYNOPSIS
Proves the Kognition human roles on a real, disposable kind cluster (US-0120, T-0459).

.DESCRIPTION
Creates its own kind cluster with an isolated kubeconfig, so it never touches the
current kubectl context. Installs the shipped CRDs and the chart's rendered human
roles as a real Helm release, then runs internal/k8s/accesscontrol/kindaccess with
two credential types (client certificate and ServiceAccount token) through four
phases that follow the roles' life cycle:

  inert        roles installed, aggregation off
  aggregated   helm upgrade with rbac.humanRoles.aggregateToBuiltIn=[view,edit]
  inert        helm upgrade back (the change is reversible)
  removed      helm uninstall (only chart-owned roles go; bindings stay)

The release holds the chart's rendered human-roles template, not the full chart, so
it needs no images or cert-manager. Checks that need the deployed admission webhook
are a separate increment. Evidence (logs and a summary) is kept in -EvidenceDirectory.
#>
param(
    [string]$NodeImage = 'kindest/node:v1.31.1',
    [string]$EvidenceDirectory = '',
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
$release = 'kognition-access-roles'
$releaseNamespace = 'kognition-system'
$chartDirectory = Join-Path $work 'roles-release'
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

function Get-RenderedRoles {
    param([string[]]$Aggregate = @())
    $arguments = @('template', 'roles', (Join-Path $repo 'deploy/helm/kognition'), '--namespace', $releaseNamespace,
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
    New-Item -ItemType Directory -Force -Path (Join-Path $chartDirectory 'templates') | Out-Null
    Set-Content -LiteralPath (Join-Path $chartDirectory 'Chart.yaml') -Value "apiVersion: v2`nname: $release`nversion: 0.0.0`ndescription: The rendered Kognition human roles, installed on their own for the access end-to-end test." -Encoding utf8
    Set-Content -LiteralPath (Join-Path $chartDirectory 'templates/roles.yaml') -Value $Rendered -Encoding utf8
}

function Invoke-Phase {
    param([string]$Name, [string]$Phase)
    $log = Join-Path $EvidenceDirectory "phase-$Name.log"
    Write-Host "== phase $Name ($Phase)"
    $env:KOGNITION_ACCESS_KUBECONFIG = $kubeconfig
    $env:KOGNITION_ACCESS_PHASE = $Phase
    Push-Location $repo
    try {
        & go test ./internal/k8s/accesscontrol/kindaccess/ -count=1 -timeout 25m -v 2>&1 | Tee-Object -FilePath $log | Select-Object -Last 6
        $code = $LASTEXITCODE
    }
    finally { Pop-Location }
    $text = Get-Content -LiteralPath $log -Raw
    $results[$Name] = [ordered]@{
        phase    = $Phase
        passed   = ([regex]::Matches($text, '(?m)^\s*--- PASS:')).Count
        failed   = ([regex]::Matches($text, '(?m)^\s*--- FAIL:')).Count
        skipped  = ([regex]::Matches($text, '(?m)^\s*--- SKIP:')).Count
        exitCode = $code
        log      = (Split-Path -Leaf $log)
    }
    if ($code -ne 0) { throw "phase $Name failed; see $log" }
}

$failure = $null
try {
    Write-Host "== creating kind cluster $clusterName ($NodeImage)"
    $null = Invoke-Native kind @('create', 'cluster', '--name', $clusterName, '--image', $NodeImage, '--kubeconfig', $kubeconfig, '--wait', '180s')

    Write-Host '== installing the shipped CRDs'
    $null = Invoke-Native kubectl @('apply', '--server-side', '-f', (Join-Path $repo 'deploy/helm/kognition/crds'))
    $null = Invoke-Native kubectl @('wait', '--for=condition=Established', 'crd', '--all', '--timeout=120s')

    Write-Host '== installing the human roles as a Helm release'
    Set-ReleaseRoles (Get-RenderedRoles)
    $null = Invoke-Native helm @('install', $release, $chartDirectory, '--namespace', $releaseNamespace, '--create-namespace')
    Invoke-Phase 'install-inert' 'inert'

    Write-Host '== helm upgrade: aggregate into the built-in view and edit'
    Set-ReleaseRoles (Get-RenderedRoles -Aggregate @('view', 'edit'))
    $null = Invoke-Native helm @('upgrade', $release, $chartDirectory, '--namespace', $releaseNamespace)
    Invoke-Phase 'upgrade-aggregated' 'aggregated'

    Write-Host '== helm upgrade: back to inert'
    Set-ReleaseRoles (Get-RenderedRoles)
    $null = Invoke-Native helm @('upgrade', $release, $chartDirectory, '--namespace', $releaseNamespace)
    Invoke-Phase 'upgrade-inert' 'inert'

    Write-Host '== helm uninstall: remove the chart-owned roles'
    $null = Invoke-Native helm @('uninstall', $release, '--namespace', $releaseNamespace)
    Invoke-Phase 'uninstall-removed' 'removed'
}
catch { $failure = $_ }
finally {
    $server = $null
    try { $server = (Invoke-Native kubectl @('version', '-o', 'json')) -join "`n" | ConvertFrom-Json } catch { $server = $null }
    $commit = (& git -C $repo rev-parse HEAD 2>$null)
    [ordered]@{
        run            = $runId
        commit         = $commit
        nodeImage      = $NodeImage
        kubernetes     = if ($server) { $server.serverVersion.gitVersion } else { 'unknown' }
        credentialTypes = @('client certificate (CSR API)', 'ServiceAccount token (TokenRequest)')
        phases         = $results
        succeeded      = ($null -eq $failure)
        error          = if ($failure) { $failure.ToString() } else { $null }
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
