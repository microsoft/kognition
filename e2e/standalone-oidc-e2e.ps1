# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

<#
.SYNOPSIS
    Proves the standalone CLI's credential plugin against a real OpenID Connect provider.
.DESCRIPTION
    Starts a disposable Dex container, installs a pinned int128/kubelogin, and runs the
    kognitionctl tests that sign in with the real plugin and check the token with the
    same verifier the standalone API server uses (ADR-0034, TC-0426). The container and
    the temporary directory are removed when the run ends. Needs docker and go.
#>
param(
    [string]$DexImage = 'ghcr.io/dexidp/dex:v2.41.1',
    [string]$KubeloginVersion = 'v1.32.2',
    [int]$Port = 5556,
    [switch]$KeepContainer
)

$ErrorActionPreference = 'Stop'
$repository = Resolve-Path (Join-Path $PSScriptRoot '..')
$configuration = Join-Path $PSScriptRoot 'standalone-oidc/dex.yaml'
$name = "kognition-oidc-e2e-$([guid]::NewGuid().ToString('N').Substring(0, 8))"
$work = Join-Path ([IO.Path]::GetTempPath()) $name

if ($Port -ne 5556) {
    throw 'The issuer URL in dex.yaml is http://127.0.0.1:5556/dex; change both together.'
}

try {
    New-Item -ItemType Directory -Force $work | Out-Null
    Write-Host "== installing kubelogin $KubeloginVersion"
    $env:GOBIN = $work
    & go install "github.com/int128/kubelogin@$KubeloginVersion"
    if ($LASTEXITCODE -ne 0) { throw 'go install kubelogin failed' }
    $kubelogin = Get-ChildItem $work -Filter 'kubelogin*' | Select-Object -First 1
    if (-not $kubelogin) { throw 'kubelogin was not installed' }

    Write-Host "== starting $DexImage"
    & docker run -d --name $name -p "127.0.0.1:${Port}:5556" -v "$((Resolve-Path $configuration).Path):/etc/dex/config.yaml:ro" $DexImage dex serve /etc/dex/config.yaml | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'docker run failed' }
    $issuer = "http://127.0.0.1:$Port/dex"
    $ready = $false
    for ($attempt = 0; $attempt -lt 60 -and -not $ready; $attempt++) {
        try { $ready = (Invoke-WebRequest -UseBasicParsing "$issuer/.well-known/openid-configuration").StatusCode -eq 200 } catch { Start-Sleep -Seconds 1 }
    }
    if (-not $ready) { & docker logs $name; throw 'Dex did not become ready' }

    $env:KOGNITION_TEST_DEX_ISSUER = $issuer
    $env:KOGNITION_TEST_KUBELOGIN = $kubelogin.FullName
    $env:KOGNITION_TEST_DEX_CLIENT_ID = 'kognition'
    $env:KOGNITION_TEST_DEX_CLIENT_SECRET = 'kognition-secret'
    $env:KOGNITION_TEST_DEX_USERNAME = 'admin@example.com'
    $env:KOGNITION_TEST_DEX_PASSWORD = 'password'
    Write-Host '== running the end-to-end tests'
    Push-Location $repository
    try {
        # -v shows skips: a skipped run proves nothing, so require the tests to have run.
        $output = & go test ./cmd/kognitionctl/cmd/ -run 'TestRealKubelogin' -count=1 -v 2>&1
        $output | ForEach-Object { Write-Host $_ }
        if ($LASTEXITCODE -ne 0) { throw 'the end-to-end tests failed' }
        if (($output -join "`n") -notmatch '--- PASS: TestRealKubeloginTokenFromDexAuthenticatesAgainstTheServersVerifier' -or ($output -join "`n") -match '--- SKIP') {
            throw 'the end-to-end tests were skipped or did not run'
        }
    }
    finally { Pop-Location }
    Write-Host 'Standalone OIDC end-to-end passed.'
}
finally {
    if (-not $KeepContainer) { & docker rm -f $name 2>&1 | Out-Null }
    Remove-Item -Recurse -Force $work -ErrorAction SilentlyContinue
}
