# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

<#
.SYNOPSIS
Builds the first-party Kognition images from source and pushes them to a registry.

.DESCRIPTION
Publishes the images listed in deploy/images.json. By default it publishes the
images the default AKS profile renders. It builds every selected image before
pushing any, so a failed build never leaves a partial set in the registry, and it
prints the controller image digest that Install-RuntimeBase.ps1 pins.

Authenticate to the registry first (for example `az acr login`). The script never
changes registry network rules.

.PARAMETER Registry
Registry host and optional path, for example myregistry.azurecr.io.

.PARAMETER Tag
Versioned tag. latest, dev and main are refused.

.PARAMETER IncludeOptional
Also publish the images used by optional features (Knowledge Gateway, provider
adapters, worker sidecar, AutoGen runtime profile).

.PARAMETER All
Publish every image the release workflow publishes, including the standalone ones.

.PARAMETER Image
Publish only the named image repositories, for example kognition-knowledge-gateway.

.PARAMETER Platform
Target platform. Defaults to linux/amd64, the AKS node platform, even when this
machine is a different architecture.

.PARAMETER PipIndexUrl
HTTPS package index for the Python images when pypi.org is not reachable.
#>
#Requires -Version 7.0
[CmdletBinding()]
param(
    [Parameter(Mandatory)][ValidatePattern('^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:\d+)?(/[a-z0-9._-]+)*$')][string]$Registry,
    [Parameter(Mandatory)][ValidatePattern('^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$')][string]$Tag,
    [switch]$IncludeOptional,
    [switch]$All,
    [string[]]$Image = @(),
    [ValidatePattern('^linux/[a-z0-9]+(/v\d+)?$')][string]$Platform = 'linux/amd64',
    [string]$PipIndexUrl = ''
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false

if ($Tag -in @('latest', 'dev', 'main')) { throw 'Use a versioned build tag, not latest, dev or main.' }
if ($PipIndexUrl -and $PipIndexUrl -notmatch '^https://[^\s]+$') { throw 'PipIndexUrl must be an HTTPS URL.' }

$repoRoot = Resolve-Path (Join-Path $PSScriptRoot '../..')
$catalog = @((Get-Content -Raw (Join-Path $repoRoot 'deploy/images.json') | ConvertFrom-Json).images)

$Image = @($Image | ForEach-Object { $_ -split ',' } | Where-Object { $_ })
if ($Image.Count -gt 0) {
    $unknown = @($Image | Where-Object { $_ -notin $catalog.repository })
    if ($unknown.Count -gt 0) { throw "Unknown image: $($unknown -join ', '). Known: $($catalog.repository -join ', ')" }
    $selected = @($catalog | Where-Object { $_.repository -in $Image })
} else {
    $tiers = @('required')
    if ($IncludeOptional) { $tiers += 'optional' }
    if ($All) { $tiers = @('required', 'optional', 'standalone') }
    $selected = @($catalog | Where-Object { $_.tier -in $tiers })
}

$built = foreach ($entry in $selected) {
    $reference = "$Registry/$($entry.repository):$Tag"
    $arguments = @('build', '--platform', $Platform, '-t', $reference)
    if ($entry.kind -eq 'go') {
        $arguments += @('--target', $entry.target)
    } else {
        $arguments += @('-f', $entry.dockerfile)
        $buildArgs = $entry.PSObject.Properties['buildArgs']
        if ($buildArgs) {
            foreach ($property in $buildArgs.Value.PSObject.Properties) {
                $arguments += @('--build-arg', "$($property.Name)=$($property.Value)")
            }
        }
        if ($PipIndexUrl) { $arguments += @('--build-arg', "PIP_INDEX_URL=$PipIndexUrl") }
    }
    $arguments += '.'
    Write-Host "Building $reference"
    Push-Location $repoRoot
    try { & docker @arguments | Write-Host } finally { Pop-Location }
    if ($LASTEXITCODE -ne 0) { throw "docker build failed for $($entry.repository). Nothing was pushed." }
    [pscustomobject]@{ Repository = $entry.repository; Reference = $reference }
}

$published = foreach ($item in $built) {
    Write-Host "Pushing $($item.Reference)"
    $output = (& docker push $item.Reference | Out-String)
    $pushExit = $LASTEXITCODE
    Write-Host $output
    if ($pushExit -ne 0) { throw "docker push failed for $($item.Reference). Authenticate to the registry and retry." }
    $match = [regex]::Match($output, 'digest: (sha256:[a-f0-9]{64})')
    if (-not $match.Success) { throw "docker push did not report a digest for $($item.Reference)." }
    [pscustomobject]@{ Repository = $item.Repository; Reference = $item.Reference; Digest = $match.Groups[1].Value }
}

$controller = $published | Where-Object { $_.Repository -eq 'kognition-k8s-controller' } | Select-Object -First 1
$controllerDigest = if ($controller) { $controller.Digest } else { $null }
Write-Host ''
Write-Host "Published $(@($published).Count) image(s) at tag $Tag."
foreach ($item in $published) { Write-Host "  $($item.Reference)@$($item.Digest)" }
if ($controllerDigest) { Write-Host "ControllerImageDigest: $controllerDigest" }

[pscustomobject]@{
    Registry = $Registry
    Tag = $Tag
    Images = @($published)
    ControllerImageDigest = $controllerDigest
}
