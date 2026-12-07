# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

#Requires -Version 7.0
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$installer = Join-Path $PSScriptRoot '../Install-RuntimeBase.ps1'
$global:aksFreshTest = @{ Calls = 0; Fail = $false; ValuesPath = ''; Workloads = 'team-a'; Values = $null }

function Assert-True([bool]$Condition, [string]$Message) {
    if (-not $Condition) { throw $Message }
}

function go {
    $arguments = @($args)
    $global:aksFreshTest.Calls++
    Assert-True (($arguments[0..2] -join ' ') -eq 'run ./tools/kognition-install fresh') 'AKS must use the shared fresh installer'
    Assert-True ($arguments -contains '--exclusive') 'Installation must require exclusive writes'
    foreach ($pair in @(
        @('--namespace', 'demo-system'),
        @('--release', 'demo'),
        @('--workload-namespaces', $global:aksFreshTest.Workloads),
        @('--context', 'disposable-demo')
    )) {
        Assert-True ($arguments[[Array]::IndexOf($arguments, $pair[0]) + 1] -eq $pair[1]) "Wrong target option $($pair[0])"
    }
    $path = $arguments[[Array]::IndexOf($arguments, '--values') + 1]
    $global:aksFreshTest.ValuesPath = $path
    $values = Get-Content -LiteralPath $path -Raw | ConvertFrom-Json -AsHashtable
    $global:aksFreshTest.Values = $values
    Assert-True ($values.k8sController.image.digest -eq ('sha256:' + ('a' * 64))) 'Controller image must be digest pinned'
    Assert-True (($values.k8sController.managedNamespaces -join ',') -eq $global:aksFreshTest.Workloads) 'Only the selected workload namespaces are enrolled'
    Assert-True ($values.runtimeAuth.create -and -not $values.runtimeAuth.existingSecret) 'The fresh renderer must create runtime credentials once'
    Assert-True (-not $values.postgres.auth.existingSecret) 'The fresh installer must prepare its new database credentials'
    Assert-True ($values.admissionGuard.stdioIsolationProfile -eq 'cilium') 'Cilium isolation must remain enabled'
    $global:LASTEXITCODE = $(if ($global:aksFreshTest.Fail) { 1 } else { 0 })
}

function kubectl { throw 'The AKS wrapper must not mutate the cluster before the shared installer checks freshness.' }
function helm { throw 'The AKS wrapper must not bypass the shared installer.' }
function az { throw 'Application installation must not change Azure infrastructure.' }
function docker { throw 'Image publication must be a separate operation.' }

try {
    $parameters = @{
        Kubeconfig = 'reviewed.kubeconfig'; Context = 'disposable-demo'; ChartPackage = 'chart.tgz'
        Namespace = 'demo-system'; WorkloadNamespace = 'team-a'; Release = 'demo'
        ImageRegistry = 'demotest.azurecr.io'; ImageTag = 'build-123'
        ControllerImageDigest = 'sha256:' + ('a' * 64); Exclusive = $true
    }
    & $installer @parameters
    Assert-True ($global:aksFreshTest.Calls -eq 1) 'The wrapper must run one shared installation'
    Assert-True (-not (Test-Path -LiteralPath $global:aksFreshTest.ValuesPath)) 'Temporary values must be removed after capture'
    $global:aksFreshTest.Fail = $true
    $failed = $false
    try { & $installer @parameters } catch { $failed = $true }
    Assert-True $failed 'A failed fresh installer must not be reported as ready'
    Assert-True (-not (Test-Path -LiteralPath $global:aksFreshTest.ValuesPath)) 'Temporary values must be removed after failure'
    $parameters.Exclusive = $false
    $before = $global:aksFreshTest.Calls
    $failed = $false
    try { & $installer @parameters } catch { $failed = $true }
    Assert-True ($failed -and $global:aksFreshTest.Calls -eq $before) 'Missing exclusive-write confirmation must fail before invoking tools'
    $parameters.Exclusive = $true
    $global:aksFreshTest.Fail = $false
    $global:aksFreshTest.Workloads = 'team-a,team-b'
    $parameters.WorkloadNamespace = @('team-a', 'team-b')
    $parameters.EnableKnowledgePgvector = $true
    $parameters.EnableKnowledgeGateway = $true
    $parameters.ProviderRelease = 'demo-knowledge'
    $parameters.ToolGatewayPrivateEgress = @(@{ namespaceSelector = @{ 'kubernetes.io/metadata.name' = 'tools' }; podSelector = @{ app = 'sandbox' }; ports = @(8080) })
    & $installer @parameters
    $installed = $global:aksFreshTest.Values
    Assert-True ($installed.kbPgvector.enabled -eq $true -and $installed.kbPgvector.auth.password -match '^[A-Za-z0-9]{32}$') 'Knowledge pgvector is enabled with a generated password'
    Assert-True ($installed.toolGateway.privateEgress[0].podSelector.app -eq 'sandbox') 'Approved Tool targets reach the installed values'
    Assert-True ($installed.knowledgeGateway.enabled -eq $true -and $installed.knowledgeGateway.tls.secretName -eq 'demo-knowledge-client-tls') 'The Knowledge Gateway switch reaches the installed values with the release-scoped Secret names'
    Assert-True ($installed.knowledgeGateway.provider.address -like 'demo-knowledge-pgvector.demo-system.svc.cluster.local:*') 'A custom provider release reaches the installed gateway values'
    Write-Output 'PASS: AKS fresh installation delegates target selection, credentials and controller startup to the checked installer.'
} finally {
    Remove-Variable aksFreshTest -Scope Global
    foreach ($name in @('go', 'kubectl', 'helm', 'az', 'docker')) {
        Remove-Item -LiteralPath "Function:$name"
    }
}
