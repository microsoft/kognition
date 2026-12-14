# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

<#
.SYNOPSIS
Proves the aggregated action API on a real, disposable kind cluster (US-0121, T-0462, ADR-0035).

.DESCRIPTION
Creates its own kind cluster with an isolated kubeconfig, so it never touches the current kubectl
context. Builds the controller and action-server images from the working tree, loads them into kind,
provisions the certificates the chart expects an operator to bring (the webhook's and the action
server's, each under a throwaway CA, so cert-manager is not needed), and installs the full chart with
actionAPI.enabled. Then runs internal/k8s/accesscontrol/kindaccess, which authenticates as the same
roles with two credential types (a client certificate from the CSR API and a ServiceAccount token),
in three phases:

  main      the APIService becomes Available; discovery; authorization of every action for every
            shipped role and both credential types; per-person isolation and idempotent create;
            what admission lets the server's account do; what the server's account holds; refusal of
            a direct call; the server's logs
  renewal   the serving certificate is renewed under the same CA: the APIService stays Available,
            its caBundle does not change, and the server serves the new certificate
  outage    the server is stopped: actions fail closed, the CRD path keeps working, and the effect on
            API discovery and on namespace deletion is measured, then recovered

Evidence (logs, the measurements and a summary) is kept in -EvidenceDirectory.
#>
param(
    [string]$NodeImage = 'kindest/node:v1.31.1',
    [string]$EvidenceDirectory = '',
    [string]$ControllerImage = 'kognition-k8s-controller:action-api-e2e',
    [string]$ActionServerImage = 'kognition-action-server:action-api-e2e',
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
if (-not $EvidenceDirectory) { $EvidenceDirectory = Join-Path $repo "artifacts/kubernetes-action-api-e2e/$runId" }
# The Go tests run in their package directory, so a relative path would point somewhere else there.
$EvidenceDirectory = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($EvidenceDirectory)
$chartPath = Join-Path $repo 'deploy/helm/kognition'
$releaseNamespace = 'kognition-system'
$release = 'kognition'
$valuesFile = Join-Path $work 'values.yaml'
$results = [ordered]@{}

function Invoke-Native {
    param([Parameter(Mandatory = $true)][string]$File, [string[]]$Arguments = @())
    $output = & $File @Arguments 2>&1
    if ($LASTEXITCODE -ne 0) { throw "$File $($Arguments -join ' ') failed ($LASTEXITCODE):`n$($output -join "`n")" }
    return $output
}

function Split-ImageReference {
    param([string]$Reference)
    # The tag follows the last colon after the last slash; an earlier colon is a registry port.
    $slash = $Reference.LastIndexOf('/')
    $colon = $Reference.LastIndexOf(':')
    if ($Reference.Contains('@') -or $colon -le $slash -or $colon -eq $Reference.Length - 1) {
        throw "image '$Reference' must be <repository>:<tag> (a digest is not supported here)"
    }
    return @($Reference.Substring(0, $colon), $Reference.Substring($colon + 1))
}

foreach ($tool in 'kind', 'kubectl', 'helm', 'go', 'docker') {
    if (-not (Get-Command $tool -ErrorAction SilentlyContinue)) { throw "$tool is required and was not found on PATH" }
}
$null = Invoke-Native docker @('info')

New-Item -ItemType Directory -Force -Path $work, $EvidenceDirectory | Out-Null
# Every kubectl and helm call below uses this kubeconfig and nothing else.
$env:KUBECONFIG = $kubeconfig

# ---- certificates the chart expects an operator to bring ------------------------

function New-CertificateAuthority {
    param([string]$Name)
    $curve = [Security.Cryptography.ECCurve]::CreateFromFriendlyName('nistP256')
    $key = [Security.Cryptography.ECDsa]::Create($curve)
    $request = [Security.Cryptography.X509Certificates.CertificateRequest]::new("CN=$Name", $key, [Security.Cryptography.HashAlgorithmName]::SHA256)
    $request.CertificateExtensions.Add([Security.Cryptography.X509Certificates.X509BasicConstraintsExtension]::new($true, $false, 0, $true))
    $request.CertificateExtensions.Add([Security.Cryptography.X509Certificates.X509KeyUsageExtension]::new([Security.Cryptography.X509Certificates.X509KeyUsageFlags]'KeyCertSign,CrlSign', $true))
    return $request.CreateSelfSigned([DateTimeOffset]::UtcNow.AddMinutes(-5), [DateTimeOffset]::UtcNow.AddDays(2))
}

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

# Provisions what the chart expects an operator to bring: webhook TLS under one throwaway CA, the
# action server's serving certificate under another, and the runtime-auth Secret.
function Initialize-ChartPrerequisites {
    $service = (Invoke-Native helm @('template', $release, $chartPath, '--namespace', $releaseNamespace, '--set', 'mode=kubernetes', '--show-only', 'templates/webhook-service.yaml')) -join "`n"
    $webhookService = [regex]::Match($service, '(?m)^  name: (\S+)').Groups[1].Value
    if (-not $webhookService) { throw 'could not find the webhook Service name in the rendered chart' }
    $fullname = $webhookService -replace '-webhook$', ''
    $guard = "$fullname-admission-guard"
    $script:actionServerName = "$fullname-action-server"
    $script:actionServerSecret = "$fullname-action-server-tls"

    $webhookCA = New-CertificateAuthority -Name 'kognition-action-api-e2e-webhook-ca'
    $webhookBundle = [Convert]::ToBase64String([Text.Encoding]::ASCII.GetBytes($webhookCA.ExportCertificatePem()))
    New-TlsSecret -CA $webhookCA -Name "$fullname-webhook-tls" -DnsNames @("$fullname-webhook", "$fullname-webhook.$releaseNamespace", "$fullname-webhook.$releaseNamespace.svc", "$fullname-webhook.$releaseNamespace.svc.cluster.local")
    New-TlsSecret -CA $webhookCA -Name "$guard-tls" -DnsNames @("$guard.$releaseNamespace.svc", "$guard.$releaseNamespace.svc.cluster.local")

    # The action server's CA is kept: the renewal phase issues a new leaf under it, which is what a
    # cert-manager renewal does, and the APIService's caBundle must not change.
    $script:actionServerCA = New-CertificateAuthority -Name 'kognition-action-api-e2e-action-server-ca'
    $script:actionServerDnsNames = @("$script:actionServerName.$releaseNamespace.svc", "$script:actionServerName.$releaseNamespace.svc.cluster.local")
    $actionServerBundle = [Convert]::ToBase64String([Text.Encoding]::ASCII.GetBytes($script:actionServerCA.ExportCertificatePem()))
    New-TlsSecret -CA $script:actionServerCA -Name $script:actionServerSecret -DnsNames $script:actionServerDnsNames
    $script:actionServerBundle = $actionServerBundle
    Set-Content -LiteralPath (Join-Path $work 'action-server-ca.crt') -Value $script:actionServerCA.ExportCertificatePem() -NoNewline
    Set-Content -LiteralPath (Join-Path $work 'action-server-ca.key') -Value ([Security.Cryptography.X509Certificates.ECDsaCertificateExtensions]::GetECDsaPrivateKey($script:actionServerCA).ExportPkcs8PrivateKeyPem()) -NoNewline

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

    $controller = Split-ImageReference $ControllerImage
    $actionServer = Split-ImageReference $ActionServerImage
    # The webhook refuses to be ready unless the node's kernel clock is synchronized within this bound,
    # and a VM can toggle that, so the test cluster allows a wide one. kind's kube-apiserver
    # publishes its aggregator's name (front-proxy-client), so no name is pinned here.
    $values = @"
mode: kubernetes
rbac:
  humanRoles:
    enabled: true
k8sController:
  enabled: true
  managedNamespaces: [team-a, team-b]
  image:
    repository: $($controller[0])
    tag: $($controller[1])
    pullPolicy: IfNotPresent
runtimeAuth:
  maximumClockSkew: 5m
webhook:
  certManager:
    enabled: false
  caBundle: $webhookBundle
admissionGuard:
  tls:
    existingSecret: $guard-tls
    caBundle: $webhookBundle
actionAPI:
  enabled: true
  image:
    repository: $($actionServer[0])
    tag: $($actionServer[1])
    pullPolicy: IfNotPresent
  tls:
    certManager:
      enabled: false
    existingSecret: $script:actionServerSecret
    caBundle: $actionServerBundle
intentGateway: { enabled: false }
toolGateway: { enabled: false }
memoryService: { enabled: false }
memoryPolicyGateway: { enabled: false }
agentCommunicationGateway: { enabled: false }
postgres: { enabled: false }
"@
    Set-Content -LiteralPath $valuesFile -Value $values -Encoding utf8
}

# ---- phases ----------------------------------------------------------------------

function Invoke-Phase {
    param([string]$Name, [string]$Pattern, [string[]]$Measurements = @())
    $log = Join-Path $EvidenceDirectory "phase-$Name.log"
    Write-Host "== phase $Name"
    $env:KOGNITION_ACCESS_KUBECONFIG = $kubeconfig
    $env:KOGNITION_ACCESS_PHASE = 'inert'
    $env:KOGNITION_ACTION_E2E_PHASE = $Name
    $env:KOGNITION_ACCESS_WEBHOOK = '1'
    $env:KOGNITION_ACCESS_ACTION_API = '1'
    $env:KOGNITION_ACTION_E2E_EVIDENCE = $EvidenceDirectory
    $env:KOGNITION_ACTION_E2E_CA_CERT = Join-Path $work 'action-server-ca.crt'
    $env:KOGNITION_ACTION_E2E_CA_KEY = Join-Path $work 'action-server-ca.key'
    $env:KOGNITION_ACTION_E2E_CA_BUNDLE = $script:actionServerBundle
    Push-Location $repo
    try {
        & go test ./internal/k8s/accesscontrol/kindaccess/ -run $Pattern -count=1 -timeout 40m -v 2>&1 | Tee-Object -FilePath $log | Select-Object -Last 8
        $code = $LASTEXITCODE
    }
    finally { Pop-Location }
    $text = Get-Content -LiteralPath $log -Raw
    $results[$Name] = [ordered]@{
        pattern  = $Pattern
        passed   = ([regex]::Matches($text, '(?m)^\s*--- PASS:')).Count
        failed   = ([regex]::Matches($text, '(?m)^\s*--- FAIL:')).Count
        skipped  = ([regex]::Matches($text, '(?m)^\s*--- SKIP:')).Count
        exitCode = $code
        log      = (Split-Path -Leaf $log)
    }
    if ($code -ne 0) { throw "phase $Name failed; see $log" }
    foreach ($measured in $Measurements) {
        if (-not (Test-Path -LiteralPath (Join-Path $EvidenceDirectory "action-api-measurements-$measured.json"))) {
            throw "phase $Name passed but wrote no measurements for '$measured' to $EvidenceDirectory"
        }
    }
}

$failure = $null
$controllerImageId = $null
$actionServerImageId = $null
try {
    if (-not $SkipImageBuild) {
        Push-Location $repo
        try {
            Write-Host "== building $ControllerImage from the working tree"
            $null = Invoke-Native docker @('build', '--target', 'k8s-controller', '-t', $ControllerImage, '.')
            Write-Host "== building $ActionServerImage from the working tree"
            $null = Invoke-Native docker @('build', '--target', 'action-server', '-t', $ActionServerImage, '.')
        }
        finally { Pop-Location }
    }
    $controllerImageId = (Invoke-Native docker @('image', 'inspect', '--format', '{{.Id}}', $ControllerImage)) -join ''
    $actionServerImageId = (Invoke-Native docker @('image', 'inspect', '--format', '{{.Id}}', $ActionServerImage)) -join ''

    Write-Host "== creating kind cluster $clusterName ($NodeImage)"
    $null = Invoke-Native kind @('create', 'cluster', '--name', $clusterName, '--image', $NodeImage, '--kubeconfig', $kubeconfig, '--wait', '180s')
    $null = Invoke-Native kind @('load', 'docker-image', $ControllerImage, '--name', $clusterName)
    $null = Invoke-Native kind @('load', 'docker-image', $ActionServerImage, '--name', $clusterName)

    Write-Host '== installing the shipped CRDs'
    $null = Invoke-Native kubectl @('apply', '--server-side', '-f', (Join-Path $repo 'deploy/helm/kognition/crds'))
    $null = Invoke-Native kubectl @('wait', '--for=condition=Established', 'crd', '--all', '--timeout=120s')
    # The chart reads the managed namespaces at install time.
    foreach ($namespace in @($releaseNamespace, 'team-a', 'team-b')) {
        $null = Invoke-Native kubectl @('create', 'namespace', $namespace)
    }

    Write-Host '== installing the full chart with the action API'
    Initialize-ChartPrerequisites
    $null = Invoke-Native helm @('install', $release, $chartPath, '--namespace', $releaseNamespace, '-f', $valuesFile, '--wait', '--timeout', '8m')
    if ($InstallOnly) {
        # For developing the suite: leave the installed cluster running.
        $KeepCluster = $true
        Write-Host "== installed; KUBECONFIG=$kubeconfig"
        return
    }

    Invoke-Phase 'main' '^TestActionAPI(Available|Authorization|Isolation|Admission|Holds|OpenAPI|Direct|Decision|Owner|TwoPeople|Refuses|DoesNotTake|Logs)'
    Invoke-Phase 'renewal' '^TestActionAPIRenewal' @('renewal')
    Invoke-Phase 'outage' '^TestActionAPIOutage' @('outage')
}
catch { $failure = $_; Write-Host "== FAILED: $($_.Exception.Message)" }
finally {
    $server = $null
    try { $server = (& kubectl version -o json 2>$null) -join "`n" | ConvertFrom-Json } catch { $server = $null }
    # Without a reachable cluster kubectl prints only the client version, and a failure that happens
    # before the cluster exists must not be replaced by an error about a missing property.
    $kubernetesVersion = if ($server -and $server.PSObject.Properties['serverVersion']) { $server.serverVersion.gitVersion } else { 'unknown' }
    if ($failure) {
        # Keep what is needed to diagnose a failed install, the server or the webhook.
        try { (& kubectl get pods --all-namespaces -o wide 2>&1) | Set-Content -LiteralPath (Join-Path $EvidenceDirectory 'pods-at-failure.txt') } catch { Write-Host "could not record pods: $_" }
        try { (& kubectl get apiservice v1alpha1.actions.kognition.dev -o yaml 2>&1) | Set-Content -LiteralPath (Join-Path $EvidenceDirectory 'apiservice-at-failure.yaml') } catch { Write-Host "could not record the APIService: $_" }
        try { (& kubectl logs --namespace $releaseNamespace --selector app.kubernetes.io/component=action-server --tail=300 --all-containers 2>&1) | Set-Content -LiteralPath (Join-Path $EvidenceDirectory 'action-server-log-at-failure.txt') } catch { Write-Host "could not record the action server's logs: $_" }
        try { (& kubectl logs --namespace $releaseNamespace --selector app.kubernetes.io/component=resource-webhooks --tail=300 2>&1) | Set-Content -LiteralPath (Join-Path $EvidenceDirectory 'webhook-log-at-failure.txt') } catch { Write-Host "could not record webhook logs: $_" }
    }
    $commit = (& git -C $repo rev-parse HEAD 2>$null)
    [ordered]@{
        run               = $runId
        commit            = $commit
        controllerImage   = "$ControllerImage ($controllerImageId)"
        actionServerImage = "$ActionServerImage ($actionServerImageId)"
        nodeImage         = $NodeImage
        kubernetes        = $kubernetesVersion
        credentialTypesAvailable = @('client certificate (CSR API)', 'ServiceAccount token (TokenRequest)')
        phases            = $results
        succeeded         = ($null -eq $failure)
        error             = if ($failure) { $failure.ToString() } else { $null }
    } | ConvertTo-Json -Depth 6 | Set-Content -LiteralPath (Join-Path $EvidenceDirectory 'summary.json') -Encoding utf8

    if ($KeepCluster) { Write-Host "== keeping cluster $clusterName; kubeconfig: $kubeconfig" }
    else {
        Write-Host "== deleting kind cluster $clusterName"
        & kind delete cluster --name $clusterName --kubeconfig $kubeconfig 2>&1 | Out-Null
        Remove-Item -LiteralPath $work -Recurse -Force -ErrorAction SilentlyContinue
    }
}

if ($failure) { Write-Error $failure; exit 1 }
Write-Host "Action API end-to-end passed. Evidence: $EvidenceDirectory"
