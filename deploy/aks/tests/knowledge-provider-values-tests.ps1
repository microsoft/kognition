# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

#Requires -Version 7.0
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$generator = Join-Path $PSScriptRoot '../New-KnowledgeProviderValues.ps1'
$chart = Join-Path $PSScriptRoot '../../helm/kognition-knowledge-pgvector'
. (Join-Path $PSScriptRoot '../KnowledgeProviderNames.ps1')

function Assert-True([bool]$Condition, [string]$Message) {
    if (-not $Condition) { throw $Message }
}

$digest = 'sha256:' + ('b' * 64)
$arguments = @{
    ImageRegistry = 'demotest.azurecr.io'
    AdapterImageDigest = $digest
    WatchNamespace = 'kognition-work'
    WorkloadNamespace = @('kognition-work', 'team-b')
    CredentialSecret = @('sample-db', 'sample-ca')
    DatabaseAddress = 'sample-knowledge-db.sample-db-ns.svc.cluster.local:5432'
    DatabaseNamespace = 'sample-db-ns'
    DatabasePodLabel = @('app=sample-knowledge-db')
}
$names = Get-KnowledgeProviderNames
$json = & $generator @arguments
$values = $json | ConvertFrom-Json -AsHashtable
$adapter = $values.adapter
Assert-True ($adapter.enabled -eq $true) 'The adapter is enabled'
Assert-True ($adapter.image -eq "demotest.azurecr.io/kognition-knowledge-pgvector@$digest") 'The adapter image is registry-qualified and digest-pinned'
Assert-True ($adapter.tlsSecretName -eq $names.AdapterTlsSecret) 'The adapter serves the certificate the certificate script creates'
Assert-True ($adapter.clientPeerURI -eq $names.ClientPeerUri) 'The adapter trusts exactly the core client identity'
Assert-True ($adapter.databaseAddress -eq 'sample-knowledge-db.sample-db-ns.svc.cluster.local:5432') 'The database address is explicit'
Assert-True (($adapter.secretNames -join ',') -eq 'sample-db,sample-ca') 'Secret reads are limited to the named Secrets'
$clientKeys = @($adapter.networkPolicy.clients | ForEach-Object { "$($_.namespace)/$((($_.podSelector.GetEnumerator() | Sort-Object Name | ForEach-Object { "$($_.Name)=$($_.Value)" }) -join ','))" })
foreach ($expected in @(
    'kognition-system/app.kubernetes.io/component=knowledge-gateway,app.kubernetes.io/name=kognition',
    'kognition-system/app.kubernetes.io/component=k8s-controller,app.kubernetes.io/name=kognition',
    'kognition-work/kognition.dev/component=kb-ingester',
    'team-b/kognition.dev/component=kb-ingester')) {
    Assert-True ($clientKeys -contains $expected) "Missing trusted client: $expected. Found: $($clientKeys -join '; ')"
}
Assert-True (-not ($clientKeys | Where-Object { $_ -match 'runtime|agent' })) 'Agent runtimes must not be trusted clients'

$path = [IO.Path]::GetTempFileName()
try {
    $json | Set-Content $path
    $manifest = (& helm template $names.ProviderRelease $chart --namespace kognition-system --kube-version 1.30.3 -f $path) -join "`n"
    if ($LASTEXITCODE -ne 0) { throw 'Adapter Helm rendering failed.' }
    Assert-True ($manifest.Contains("name: $($names.AdapterService)")) 'The adapter workload has the name the certificate and gateway use'
    Assert-True ($manifest.Contains('port: 9443')) 'The adapter listens on the provider port'
    Assert-True ($manifest.Contains('kubernetes.io/metadata.name: "sample-db-ns"')) 'Egress is limited to the database namespace'
} finally {
    Remove-Item $path -ErrorAction SilentlyContinue
}

foreach ($bad in @('sha256:abc', 'latest', '')) {
    $rejected = $false
    $badArguments = $arguments.Clone()
    $badArguments.AdapterImageDigest = $bad
    try { & $generator @badArguments | Out-Null } catch { $rejected = $true }
    Assert-True $rejected "Adapter image digest '$bad' must be refused"
}
$command = Get-Command $generator
foreach ($required in @('CredentialSecret', 'DatabasePodLabel', 'DatabaseAddress', 'DatabaseNamespace', 'WatchNamespace', 'WorkloadNamespace', 'AdapterImageDigest')) {
    $mandatory = @($command.Parameters[$required].Attributes | Where-Object { $_ -is [Management.Automation.ParameterAttribute] -and $_.Mandatory }).Count -gt 0
    Assert-True $mandatory "$required must be mandatory"
}

Write-Output 'PASS: knowledge provider adapter values are digest-pinned, scoped to named Secrets and trust only the core callers'
