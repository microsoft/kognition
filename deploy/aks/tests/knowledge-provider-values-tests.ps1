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
    'kognition-system/app.kubernetes.io/component=knowledge-gateway,app.kubernetes.io/instance=kognition,app.kubernetes.io/name=kognition',
    'kognition-system/app.kubernetes.io/component=k8s-controller,app.kubernetes.io/instance=kognition,app.kubernetes.io/name=kognition',
    'kognition-work/kognition.dev/component=kb-ingester',
    'team-b/kognition.dev/component=kb-ingester')) {
    Assert-True ($clientKeys -contains $expected) "Missing trusted client: $expected. Found: $($clientKeys -join '; ')"
}
Assert-True (-not ($clientKeys | Where-Object { $_ -match 'runtime|agent' })) 'Agent runtimes must not be trusted clients'

# A bash caller passes comma-separated lists as one argument to `pwsh -File`; each item must still be validated one by one.
$viaFile = pwsh -NoProfile -File $generator -ImageRegistry demotest.azurecr.io -AdapterImageDigest $digest -WatchNamespace kognition-work `
    -WorkloadNamespace kognition-work,team-b -CredentialSecret sample-db,sample-ca -DatabaseAddress db.x.svc:5432 -DatabaseNamespace x `
    -DatabasePodLabel app=a,tier=b | ConvertFrom-Json -AsHashtable
Assert-True ($LASTEXITCODE -eq 0 -and (($viaFile.adapter.secretNames -join ',') -eq 'sample-db,sample-ca')) 'A comma-separated credential list must work through pwsh -File'
Assert-True (@($viaFile.adapter.networkPolicy.clients | Where-Object { $_.podSelector.ContainsKey('kognition.dev/component') }).Count -eq 2) 'A comma-separated namespace list must work through pwsh -File'
Assert-True ($viaFile.adapter.networkPolicy.databasePodSelector.tier -eq 'b') 'A comma-separated label list must work through pwsh -File'
$null = pwsh -NoProfile -File $generator -ImageRegistry demotest.azurecr.io -AdapterImageDigest $digest -WatchNamespace kognition-work `
    -WorkloadNamespace kognition-work -CredentialSecret 'bad name,sample-ca' -DatabaseAddress db.x.svc:5432 -DatabaseNamespace x -DatabasePodLabel app=a 2>&1
Assert-True ($LASTEXITCODE -ne 0) 'Each item of a comma-separated list is still validated'

# The trusted-caller selectors must match the real Pods of the core chart for a release that is not named after the chart.
$coreChart = Join-Path $PSScriptRoot '../../helm/kognition'
$demoArguments = $arguments.Clone(); $demoArguments.Namespace = 'demo-system'; $demoArguments.Release = 'demo'; $demoArguments.ProviderRelease = 'demo-knowledge'
$demoAdapter = (& $generator @demoArguments) | ConvertFrom-Json -AsHashtable
$demoRuntime = (& (Join-Path $PSScriptRoot '../New-RuntimeValues.ps1') -ImageRegistry demotest.azurecr.io -ImageTag build-123 -ReleaseFullname demo -Namespace demo-system -ProviderRelease demo-knowledge -EnableKnowledgeGateway) -join "`n"
$runtimePath = [IO.Path]::GetTempFileName()
try {
    $demoRuntime | Set-Content $runtimePath
    $core = (& helm template demo $coreChart --namespace demo-system --kube-version 1.30.3 -f $runtimePath) -join "`n"
    if ($LASTEXITCODE -ne 0) { throw 'Core chart rendering failed.' }
} finally {
    Remove-Item $runtimePath -ErrorAction SilentlyContinue
}
foreach ($component in @('knowledge-gateway', 'k8s-controller')) {
    $deployment = @($core -split '(?m)^---\s*$' | Where-Object { $_ -match '(?m)^kind: Deployment' -and $_ -match "(?m)^  name: demo-$component\s*$" })[0]
    Assert-True ($null -ne $deployment) "demo-$component is rendered"
    $podLabels = @{}
    $template = $deployment.Substring($deployment.IndexOf('  template:'))
    foreach ($match in [regex]::Matches($template.Substring(0, [Math]::Min(700, $template.Length)), '(?m)^\s+(app\.kubernetes\.io/[a-z]+): (\S+)\s*$')) { $podLabels[$match.Groups[1].Value] = $match.Groups[2].Value.Trim('"') }
    $client = @($demoAdapter.adapter.networkPolicy.clients | Where-Object { $_.podSelector['app.kubernetes.io/component'] -eq $component })[0]
    Assert-True ($null -ne $client) "The adapter trusts the $component"
    foreach ($key in $client.podSelector.Keys) {
        Assert-True ($podLabels[$key] -eq $client.podSelector[$key]) "Selector $key=$($client.podSelector[$key]) does not match the real $component Pod labels ($($podLabels | ConvertTo-Json -Compress))"
    }
}

# A custom provider release is used consistently by the runtime values, the adapter values and the certificates.
$demoNames = Get-KnowledgeProviderNames -Namespace demo-system -Release demo -ProviderRelease demo-knowledge
$demoGateway = ($demoRuntime | ConvertFrom-Json -AsHashtable).knowledgeGateway
Assert-True ($demoGateway.provider.address -eq "$($demoNames.AdapterHost):9443" -and $demoNames.AdapterService -eq 'demo-knowledge-pgvector') 'The runtime targets the custom provider release adapter'
Assert-True ($demoGateway.provider.networkPolicy.podSelector['app.kubernetes.io/name'] -eq 'demo-knowledge-pgvector') 'The runtime egress selects the custom provider release adapter'
Assert-True ($demoAdapter.adapter.tlsSecretName -eq $demoNames.AdapterTlsSecret) 'The adapter uses the custom release certificate'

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
