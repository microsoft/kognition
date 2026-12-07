# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

<#
.SYNOPSIS
Creates the mutual-TLS certificates between Kognition and the pgvector knowledge provider adapter.

.DESCRIPTION
Uses cert-manager in the installation namespace: a self-signed bootstrap Issuer
signs a dedicated CA, and a namespaced CA Issuer issues three leaf certificates
with separate identities: the core client (controller and Knowledge Gateway), the
Knowledge Gateway's serving certificate for Agent runtimes, and the adapter's
serving certificate. The CA is private to this namespace and trusts nothing else.

Run it after the namespace exists and before installing the runtime base with
-EnableKnowledgeGateway. It is safe to repeat; cert-manager keeps existing keys
until renewal.
#>
#Requires -Version 7.0
[CmdletBinding()]
param(
    [Parameter(Mandatory)][ValidateNotNullOrEmpty()][string]$Context,
    [string]$Kubeconfig = '',
    [ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$Namespace = 'kognition-system',
    [ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$Release = 'kognition',
    [ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$ProviderRelease = 'kognition-knowledge',
    [ValidateRange(30, 600)][int]$TimeoutSeconds = 180,
    # Restart the Knowledge Gateway and the pgvector adapter. Current images reload renewed certificates on their own;
    # use this for images built before that change, which read them once at startup, after cert-manager renews the
    # certificates (15 days before the 90-day expiry) and before they expire.
    [switch]$RestartConsumers
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
. (Join-Path $PSScriptRoot 'KnowledgeProviderNames.ps1')
$names = Get-KnowledgeProviderNames -Namespace $Namespace -Release $Release -ProviderRelease $ProviderRelease

$kubeArguments = @('--context', $Context)
if ($Kubeconfig) { $kubeArguments = @('--kubeconfig', $Kubeconfig) + $kubeArguments }

$null = & kubectl @kubeArguments get crd certificates.cert-manager.io -o name 2>$null
if ($LASTEXITCODE -ne 0) { throw 'cert-manager is not installed in the selected cluster (certificates.cert-manager.io is missing). Install and verify it first.' }

function New-Leaf([string]$Name, [string[]]$Usages, [string[]]$DnsNames, [string[]]$Uris) {
    $spec = [ordered]@{
        secretName = $Name
        duration = '2160h'
        renewBefore = '360h'
        privateKey = [ordered]@{ algorithm = 'ECDSA'; size = 256; rotationPolicy = 'Always' }
        usages = $Usages
        uris = $Uris
        issuerRef = [ordered]@{ name = $names.CaIssuer; kind = 'Issuer'; group = 'cert-manager.io' }
    }
    if ($DnsNames.Count -gt 0) { $spec.dnsNames = $DnsNames }
    return [ordered]@{
        apiVersion = 'cert-manager.io/v1'; kind = 'Certificate'
        metadata = [ordered]@{ name = $Name; namespace = $Namespace }
        spec = $spec
    }
}

$items = @(
    [ordered]@{
        apiVersion = 'cert-manager.io/v1'; kind = 'Issuer'
        metadata = [ordered]@{ name = $names.SelfSignedIssuer; namespace = $Namespace }
        spec = [ordered]@{ selfSigned = [ordered]@{} }
    }
    [ordered]@{
        apiVersion = 'cert-manager.io/v1'; kind = 'Certificate'
        metadata = [ordered]@{ name = $names.CaSecret; namespace = $Namespace }
        spec = [ordered]@{
            isCA = $true
            commonName = 'Kognition knowledge provider CA'
            secretName = $names.CaSecret
            duration = '8760h'
            renewBefore = '720h'
            privateKey = [ordered]@{ algorithm = 'ECDSA'; size = 256 }
            issuerRef = [ordered]@{ name = $names.SelfSignedIssuer; kind = 'Issuer'; group = 'cert-manager.io' }
        }
    }
    [ordered]@{
        apiVersion = 'cert-manager.io/v1'; kind = 'Issuer'
        metadata = [ordered]@{ name = $names.CaIssuer; namespace = $Namespace }
        spec = [ordered]@{ ca = [ordered]@{ secretName = $names.CaSecret } }
    }
    (New-Leaf $names.ClientTlsSecret @('client auth', 'digital signature') @() @($names.ClientPeerUri))
    (New-Leaf $names.RuntimeTlsSecret @('server auth', 'digital signature') @($names.GatewayService, "$($names.GatewayService).$Namespace.svc", $names.GatewayHost) @())
    (New-Leaf $names.AdapterTlsSecret @('server auth', 'digital signature') @($names.AdapterService, "$($names.AdapterService).$Namespace.svc", $names.AdapterHost) @($names.ProviderPeerUri))
)
$manifest = [ordered]@{ apiVersion = 'v1'; kind = 'List'; items = $items } | ConvertTo-Json -Depth 12

$null = $manifest | & kubectl @kubeArguments apply -f - -o name
if ($LASTEXITCODE -ne 0) { throw 'Applying the certificate resources failed; nothing was changed beyond what kubectl reported.' }

foreach ($certificate in @($names.CaSecret, $names.ClientTlsSecret, $names.RuntimeTlsSecret, $names.AdapterTlsSecret)) {
    Write-Host "Waiting for certificate $certificate"
    $null = & kubectl @kubeArguments --namespace $Namespace wait --for=condition=Ready "certificate/$certificate" "--timeout=${TimeoutSeconds}s"
    if ($LASTEXITCODE -ne 0) { throw "Certificate $certificate did not become ready within ${TimeoutSeconds}s. Inspect it with: kubectl --namespace $Namespace describe certificate $certificate" }
}
Write-Host "Knowledge provider certificates are ready in namespace $Namespace."

if ($RestartConsumers) {
    foreach ($deployment in @($names.GatewayService, $names.AdapterService)) {
        $found = & kubectl @kubeArguments --namespace $Namespace get deployment $deployment --ignore-not-found -o name
        if ($LASTEXITCODE -ne 0) { throw "Cannot look up deployment $deployment." }
        if (-not $found) { Write-Host "Deployment $deployment is not installed yet; nothing to restart."; continue }
        Write-Host "Restarting $deployment so it serves the current certificate"
        $null = & kubectl @kubeArguments --namespace $Namespace rollout restart "deployment/$deployment"
        if ($LASTEXITCODE -ne 0) { throw "Restarting $deployment failed." }
        $null = & kubectl @kubeArguments --namespace $Namespace rollout status "deployment/$deployment" "--timeout=${TimeoutSeconds}s"
        if ($LASTEXITCODE -ne 0) { throw "Deployment $deployment did not finish restarting within ${TimeoutSeconds}s." }
    }
}
