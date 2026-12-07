# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

#Requires -Version 7.0
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$script = Join-Path $PSScriptRoot '../Initialize-KnowledgeProviderTls.ps1'
. (Join-Path $PSScriptRoot '../KnowledgeProviderNames.ps1')
$global:tlsTest = @{ Requests = [Collections.Generic.List[object]]::new(); Applied = $null; CrdMissing = $false; WaitFails = $false; MissingDeployment = '' }

function Assert-True([bool]$Condition, [string]$Message) {
    if (-not $Condition) { throw $Message }
}

function kubectl {
    $arguments = @($args)
    $stdin = @($input)
    $global:tlsTest.Requests.Add($arguments)
    $global:LASTEXITCODE = 0
    if ($arguments -contains 'get' -and $arguments -contains 'crd') {
        if ($global:tlsTest.CrdMissing) { $global:LASTEXITCODE = 1; return }
        return 'certificates.cert-manager.io'
    }
    if ($arguments -contains 'apply') {
        $global:tlsTest.Applied = ($stdin -join "`n") | ConvertFrom-Json -AsHashtable
        return 'applied'
    }
    if ($arguments -contains 'wait') {
        if ($global:tlsTest.WaitFails) { $global:LASTEXITCODE = 1 }
        return 'condition met'
    }
    if ($arguments -contains 'deployment' -and $arguments -contains 'get') {
        if ($global:tlsTest.MissingDeployment -and ($arguments -join ' ') -match [regex]::Escape($global:tlsTest.MissingDeployment)) { return }
        return "deployment.apps/$($arguments[$arguments.IndexOf('deployment') + 1])"
    }
    if ($arguments -contains 'rollout') { return 'rolled' }
    throw "Unexpected kubectl command: $($arguments -join ' ')"
}

function Reset-State { $global:tlsTest.Requests.Clear(); $global:tlsTest.Applied = $null; $global:tlsTest.CrdMissing = $false; $global:tlsTest.WaitFails = $false; $global:tlsTest.MissingDeployment = '' }

try {
    $names = Get-KnowledgeProviderNames -Namespace demo-system -Release demo
    & $script -Context disposable -Namespace demo-system -Release demo 6>$null
    $items = @($global:tlsTest.Applied.items)
    function Get-Item([string]$Kind, [string]$Name) {
        $found = @($items | Where-Object { $_.kind -eq $Kind -and $_.metadata.name -eq $Name })
        Assert-True ($found.Count -eq 1) "Expected exactly one $Kind/$Name, found $($found.Count)."
        return $found[0]
    }
    Assert-True (@($items | Where-Object { $_.metadata.namespace -ne 'demo-system' }).Count -eq 0) 'Everything is created in the installation namespace'
    $null = Get-Item 'Issuer' $names.SelfSignedIssuer
    $ca = Get-Item 'Certificate' $names.CaSecret
    Assert-True ($ca.spec.isCA -eq $true -and $ca.spec.secretName -eq $names.CaSecret) 'The CA certificate is a CA stored in its own Secret'
    Assert-True ($ca.spec.issuerRef.name -eq $names.SelfSignedIssuer) 'The CA is self-signed'
    $issuer = Get-Item 'Issuer' $names.CaIssuer
    Assert-True ($issuer.spec.ca.secretName -eq $names.CaSecret) 'The CA issuer signs with the CA Secret'

    $client = Get-Item 'Certificate' $names.ClientTlsSecret
    Assert-True (($client.spec.uris -join ',') -eq $names.ClientPeerUri) 'The client identity is the core peer URI'
    Assert-True (($client.spec.usages -join ',') -eq 'client auth,digital signature') 'The client certificate is client-only'
    $runtime = Get-Item 'Certificate' $names.RuntimeTlsSecret
    Assert-True ($runtime.spec.dnsNames -contains $names.GatewayHost -and $runtime.spec.dnsNames -contains $names.GatewayService) 'The runtime certificate covers the gateway Service names'
    Assert-True ($runtime.spec.usages -contains 'server auth' -and $runtime.spec.usages -notcontains 'client auth') 'The runtime certificate is server-only'
    $adapter = Get-Item 'Certificate' $names.AdapterTlsSecret
    Assert-True ($adapter.spec.dnsNames -contains $names.AdapterHost) 'The adapter certificate covers the adapter Service name'
    Assert-True (($adapter.spec.uris -join ',') -eq $names.ProviderPeerUri) 'The adapter identity is the provider peer URI'
    Assert-True ($adapter.spec.usages -contains 'server auth' -and $adapter.spec.usages -notcontains 'client auth') 'The adapter certificate is server-only'
    foreach ($leaf in @($client, $runtime, $adapter)) {
        Assert-True ($leaf.spec.issuerRef.name -eq $names.CaIssuer -and $leaf.spec.issuerRef.kind -eq 'Issuer') "$($leaf.metadata.name) is issued by the namespaced CA"
        Assert-True ($leaf.spec.privateKey.algorithm -eq 'ECDSA' -and $leaf.spec.privateKey.rotationPolicy -eq 'Always') "$($leaf.metadata.name) rotates its key"
        Assert-True (-not $leaf.spec.ContainsKey('isCA')) "$($leaf.metadata.name) is not a CA"
    }
    $waits = @($global:tlsTest.Requests | Where-Object { $_ -contains 'wait' })
    Assert-True ($waits.Count -ge 1) 'Readiness of the certificates is awaited'
    Assert-True (@($global:tlsTest.Requests | Where-Object { ($_ -join ' ') -match '--context disposable' }).Count -eq $global:tlsTest.Requests.Count) 'Every kubectl call uses the selected context'
    Assert-True (@($global:tlsTest.Requests | Where-Object { $_ -contains 'rollout' }).Count -eq 0) 'Consumers are not restarted unless asked'

    # The gateway and the adapter read their certificates once, so a renewal needs a restart before the old one expires.
    Reset-State
    & $script -Context disposable -Namespace demo-system -Release demo -RestartConsumers 6>$null
    $restarts = @($global:tlsTest.Requests | Where-Object { $_ -contains 'restart' } | ForEach-Object { ($_ -join ' ') })
    Assert-True ($restarts.Count -eq 2) "Both certificate consumers are restarted, got: $($restarts -join ' | ')"
    foreach ($deployment in @($names.GatewayService, $names.AdapterService)) {
        Assert-True (@($restarts | Where-Object { $_ -match "deployment/$([regex]::Escape($deployment))" -and $_ -match '--namespace demo-system' }).Count -eq 1) "$deployment is restarted in the installation namespace"
    }
    Assert-True (@($global:tlsTest.Requests | Where-Object { $_ -contains 'status' }).Count -eq 2) 'The restarts are awaited'

    Reset-State
    $global:tlsTest.MissingDeployment = $names.AdapterService
    & $script -Context disposable -Namespace demo-system -Release demo -RestartConsumers 6>$null
    $restarts = @($global:tlsTest.Requests | Where-Object { $_ -contains 'restart' } | ForEach-Object { ($_ -join ' ') })
    Assert-True ($restarts.Count -eq 1 -and $restarts[0] -match $names.GatewayService) 'A consumer that is not installed yet is skipped, not an error'

    Reset-State
    $global:tlsTest.CrdMissing = $true
    $failed = $false
    try { & $script -Context disposable -Namespace demo-system -Release demo 6>$null } catch { $failed = $_.Exception.Message -match 'cert-manager' }
    Assert-True $failed 'A missing cert-manager must be named'
    Assert-True ($null -eq $global:tlsTest.Applied) 'Nothing is applied without cert-manager'

    Reset-State
    $global:tlsTest.WaitFails = $true
    $failed = $false
    try { & $script -Context disposable -Namespace demo-system -Release demo 6>$null } catch { $failed = $_.Exception.Message -match 'not become ready' }
    Assert-True $failed 'A certificate that does not become ready must fail the script'
    Write-Output 'PASS: knowledge provider certificates use a namespaced cert-manager CA with separate client and server identities.'
} finally {
    Remove-Variable tlsTest -Scope Global
    Remove-Item -LiteralPath Function:kubectl
}
