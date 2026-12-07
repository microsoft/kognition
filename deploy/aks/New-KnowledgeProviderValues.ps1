# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

<#
.SYNOPSIS
Renders Helm values for the pgvector knowledge provider adapter (kognition-knowledge-pgvector chart).

.DESCRIPTION
The adapter accepts calls only from the Knowledge Gateway, the controller and
KnowledgeBase ingestion Jobs in the listed workload namespaces. It never trusts
Agent runtimes. The output contains no credentials.
#>
#Requires -Version 7.0
[CmdletBinding()]
param(
    [Parameter(Mandatory)][ValidatePattern('^[a-z0-9.-]+(:\d+)?(/[a-z0-9._-]+)*$')][string]$ImageRegistry,
    [Parameter(Mandatory)][ValidatePattern('^sha256:[a-f0-9]{64}$')][string]$AdapterImageDigest,
    # The namespace whose KnowledgeBases and Secrets the adapter reads.
    [Parameter(Mandatory)][ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$WatchNamespace,
    [Parameter(Mandatory)][ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string[]]$WorkloadNamespace,
    # The only Secrets the adapter may read: database credentials and the database CA.
    [Parameter(Mandatory)][ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string[]]$CredentialSecret,
    [Parameter(Mandatory)][ValidatePattern('^[a-z0-9.-]+:\d{1,5}$')][string]$DatabaseAddress,
    [Parameter(Mandatory)][ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$DatabaseNamespace,
    # Labels that select the database pods, as key=value (usable from any shell).
    [Parameter(Mandatory)][ValidatePattern('^[A-Za-z0-9._/-]+=[A-Za-z0-9._-]+$')][string[]]$DatabasePodLabel,
    [ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$Namespace = 'kognition-system',
    [ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$Release = 'kognition',
    [ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$ProviderRelease = 'kognition-knowledge'
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$databasePodSelector = @{}
foreach ($label in $DatabasePodLabel) { $key, $value = $label -split '=', 2; $databasePodSelector[$key] = $value }
. (Join-Path $PSScriptRoot 'KnowledgeProviderNames.ps1')
$names = Get-KnowledgeProviderNames -Namespace $Namespace -Release $Release -ProviderRelease $ProviderRelease

$clients = @(
    @{ namespace = $Namespace; podSelector = @{ 'app.kubernetes.io/name' = $Release; 'app.kubernetes.io/component' = 'knowledge-gateway' } }
    @{ namespace = $Namespace; podSelector = @{ 'app.kubernetes.io/name' = $Release; 'app.kubernetes.io/component' = 'k8s-controller' } }
)
foreach ($workload in $WorkloadNamespace) {
    $clients += @{ namespace = $workload; podSelector = @{ 'kognition.dev/component' = 'kb-ingester' } }
}

[ordered]@{
    adapter = [ordered]@{
        enabled = $true
        image = "$ImageRegistry/kognition-knowledge-pgvector@$AdapterImageDigest"
        watchNamespace = $WatchNamespace
        secretNames = @($CredentialSecret)
        tlsSecretName = $names.AdapterTlsSecret
        clientPeerURI = $names.ClientPeerUri
        databaseAddress = $DatabaseAddress
        networkPolicy = [ordered]@{
            enabled = $true
            ciliumApiServerEgress = $true
            ciliumHostProbeIngress = $true
            clients = $clients
            databaseNamespace = $DatabaseNamespace
            databasePodSelector = $databasePodSelector
            databasePort = [int]($DatabaseAddress -split ':')[-1]
        }
    }
} | ConvertTo-Json -Depth 10
