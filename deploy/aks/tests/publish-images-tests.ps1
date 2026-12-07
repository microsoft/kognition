# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

#Requires -Version 7.0
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$scriptPath = Join-Path $PSScriptRoot '../Publish-Images.ps1'
$repoRoot = Resolve-Path (Join-Path $PSScriptRoot '../../..')
$catalog = (Get-Content -Raw (Join-Path $repoRoot 'deploy/images.json') | ConvertFrom-Json).images
$global:publishImageTestState = @{
    BuildFailure = ''
    Requests = [Collections.Generic.List[object]]::new()
}

function Assert-True([bool]$Condition, [string]$Message) {
    if (-not $Condition) { throw $Message }
}

function Assert-Throws([scriptblock]$Action, [string]$Pattern, [string]$Message) {
    try { & $Action } catch {
        if ($_.Exception.Message -match $Pattern) { return }
        throw "$Message Unexpected error: $($_.Exception.Message)"
    }
    throw "$Message Nothing was thrown."
}

function Get-FakeDigest([string]$Reference) {
    $hash = [Security.Cryptography.SHA256]::HashData([Text.Encoding]::UTF8.GetBytes($Reference))
    return 'sha256:' + [Convert]::ToHexString($hash).ToLowerInvariant()
}

function docker {
    $arguments = @($args)
    $state = $global:publishImageTestState
    $state.Requests.Add($arguments)
    $global:LASTEXITCODE = 0
    if ($arguments[0] -eq 'build') {
        $tag = $arguments[($arguments.IndexOf('-t') + 1)]
        if ($state.BuildFailure -and $tag -like "*$($state.BuildFailure)*") { $global:LASTEXITCODE = 1 }
        return 'simulated build output'
    }
    if ($arguments[0] -eq 'push') {
        return "The push refers to repository`n$($arguments[1].Split(':')[0]): digest: $(Get-FakeDigest $arguments[1]) size: 1234"
    }
    throw "Unexpected docker command: $($arguments -join ' ')"
}

function Invoke-Publish([hashtable]$Parameters) {
    $global:publishImageTestState.Requests.Clear()
    $global:publishImageTestState.BuildFailure = ''
    return & $scriptPath -Registry demotest.azurecr.io -Tag build-123 @Parameters 6>$null
}

function Get-Requests([string]$Verb) {
    return @($global:publishImageTestState.Requests | Where-Object { $_[0] -eq $Verb })
}

# The default set is exactly what the default AKS profile renders.
$result = Invoke-Publish @{}
$required = @($catalog | Where-Object tier -eq 'required' | ForEach-Object repository | Sort-Object)
Assert-True ($required.Count -eq 9) "Expected nine required images, found $($required.Count)."
$pushed = @(Get-Requests 'push' | ForEach-Object { ($_[1] -split '[/:]')[-2] } | Sort-Object)
Assert-True (($pushed -join ',') -eq ($required -join ',')) "Default publication must push exactly the required images. Pushed: $($pushed -join ', ')"
Assert-True (@(Get-Requests 'build').Count -eq 9) 'Every required image must be built once.'
$controllerRef = 'demotest.azurecr.io/kognition-k8s-controller:build-123'
Assert-True ($result.ControllerImageDigest -eq (Get-FakeDigest $controllerRef)) 'The controller digest the installer pins must come from the pushed controller image.'
Assert-True (@($result.Images).Count -eq 9) 'The result lists every published image.'

# Go images build a named target; Python images build their own Dockerfile; both target the cluster platform.
$controllerBuild = @(Get-Requests 'build' | Where-Object { $_ -contains $controllerRef })[0]
Assert-True (($controllerBuild -join ' ') -match '--target k8s-controller') 'Go images build their Dockerfile target.'
Assert-True (($controllerBuild -join ' ') -match '--platform linux/amd64') 'Images target linux/amd64 unless told otherwise.'
$runtimeBuild = @(Get-Requests 'build' | Where-Object { $_ -contains 'demotest.azurecr.io/kognition-agent-runtime:build-123' })[0]
Assert-True (($runtimeBuild -join ' ') -match '-f runtime/agent/Dockerfile') 'The runtime image builds its own Dockerfile.'
Assert-True (($runtimeBuild -join ' ') -match 'KOGNITION_RUNTIME_PROFILE=native') 'The runtime image keeps its profile build argument.'
Assert-True (($controllerBuild -join ' ') -notmatch 'PIP_INDEX_URL') 'Go images do not receive the Python mirror.'

# The package mirror reaches Python images only, and only over HTTPS.
$null = Invoke-Publish @{ PipIndexUrl = 'https://mirror.example.com/pypi/simple/' }
$pythonBuilds = @(Get-Requests 'build' | Where-Object { ($_ -join ' ') -match 'runtime/(agent|ingester)/Dockerfile' })
Assert-True ($pythonBuilds.Count -eq 2) 'Both required Python images are built.'
foreach ($build in $pythonBuilds) {
    Assert-True (($build -join ' ') -match 'PIP_INDEX_URL=https://mirror\.example\.com/pypi/simple/') 'Python builds receive the mirror.'
}
Assert-Throws { Invoke-Publish @{ PipIndexUrl = 'http://mirror.example.com/simple' } } 'HTTPS' 'A non-HTTPS package mirror must be refused.'
Assert-True (@(Get-Requests 'build').Count -eq 0) 'Refusing a mirror must happen before any build.'

# Optional images are opt-in; -All adds the standalone images and matches the release set.
$null = Invoke-Publish @{ IncludeOptional = $true }
$withOptional = @($catalog | Where-Object tier -in 'required', 'optional').Count
Assert-True (@(Get-Requests 'push').Count -eq $withOptional) '-IncludeOptional adds the optional images.'
$null = Invoke-Publish @{ All = $true }
Assert-True (@(Get-Requests 'push').Count -eq $catalog.Count) '-All publishes every image.'

# Explicit selection, including the controller digest when the controller is not selected.
$result = Invoke-Publish @{ Image = @('kognition-intent-gateway') }
Assert-True (@(Get-Requests 'push').Count -eq 1) '-Image publishes only the named image.'
Assert-True ($null -eq $result.ControllerImageDigest) 'No controller digest is reported when the controller was not published.'
Assert-Throws { Invoke-Publish @{ Image = @('kognition-not-an-image') } } 'Unknown image' 'An unknown image name must be refused.'

# `pwsh -File` passes a comma-separated list as one string.
$null = Invoke-Publish @{ Image = @('kognition-intent-gateway,kognition-kb-ingester') }
Assert-True (@(Get-Requests 'push').Count -eq 2) 'A comma-separated -Image value selects each named image.'

# Every published image is listed with its digest, so a later step (for example the provider adapter) can pin it.
$global:publishImageTestState.Requests.Clear()
$printed = (& $scriptPath -Registry demotest.azurecr.io -Tag build-123 -Image kognition-knowledge-pgvector,kognition-k8s-controller 6>&1 | Where-Object { $_ -is [Management.Automation.InformationRecord] } | ForEach-Object { "$($_.MessageData)" }) -join "`n"
foreach ($repository in @('kognition-knowledge-pgvector', 'kognition-k8s-controller')) {
    $reference = "demotest.azurecr.io/${repository}:build-123"
    Assert-True ($printed.Contains("$reference@$(Get-FakeDigest $reference)")) "The output must list $repository with its digest."
}

# Mutable tags are refused before any work, matching the AKS runtime profile.
foreach ($tag in @('latest', 'dev', 'main')) {
    $global:publishImageTestState.Requests.Clear()
    Assert-Throws { & $scriptPath -Registry demotest.azurecr.io -Tag $tag 6>$null } 'versioned' "Tag '$tag' must be refused."
    Assert-True ($global:publishImageTestState.Requests.Count -eq 0) "Refusing '$tag' must happen before any docker command."
}

# A failed build stops the run before anything is pushed, so the registry never holds a partial set.
$global:publishImageTestState.Requests.Clear()
$global:publishImageTestState.BuildFailure = 'kognition-tool-gateway'
Assert-Throws { & $scriptPath -Registry demotest.azurecr.io -Tag build-123 6>$null } 'kognition-tool-gateway' 'A failed build must stop the run and name the image.'
Assert-True (@(Get-Requests 'push').Count -eq 0) 'No image is pushed when any build fails.'
$global:publishImageTestState.BuildFailure = ''

# Drift: the catalog must match what the chart renders and what the release publishes.
$chart = Join-Path $repoRoot 'deploy/helm/kognition'
$valuesPath = [IO.Path]::GetTempFileName()
try {
    & (Join-Path $PSScriptRoot '../New-RuntimeValues.ps1') -ImageRegistry demotest.azurecr.io -ImageTag build-123 | Set-Content $valuesPath
    $rendered = (& helm template kognition $chart --namespace kognition-system --kube-version 1.30.3 -f $valuesPath) -join "`n"
    if ($LASTEXITCODE -ne 0) { throw 'Default AKS Helm rendering failed.' }
} finally {
    Remove-Item -LiteralPath $valuesPath
}
$references = [regex]::Matches($rendered, 'demotest\.azurecr\.io/(kognition-[a-z0-9-]+)(?::([A-Za-z0-9_.-]+))?(?:@(sha256:[a-f0-9]{64}))?')
$rendered = @($references | ForEach-Object { $_.Groups[1].Value } | Sort-Object -Unique)
Assert-True (($rendered -join ',') -eq ($required -join ',')) "The required list must equal the images the default AKS profile renders, whatever their tag. Rendered: $($rendered -join ', ')"
# An image that falls back to the chart's appVersion would be pulled at a tag nobody published.
$wrongTag = @($references | Where-Object { $_.Groups[3].Value -eq '' -and $_.Groups[2].Value -ne 'build-123' } | ForEach-Object { $_.Groups[1].Value } | Sort-Object -Unique)
Assert-True ($wrongTag.Count -eq 0) "These first-party images do not use the installation tag, so the installer would pull a tag Publish-Images.ps1 never pushes: $($wrongTag -join ', ')"

$release = Get-Content -Raw (Join-Path $repoRoot '.github/workflows/release.yml')
# Matrix images name their repository; the other jobs spell it in their tags.
$releaseRepositories = @([regex]::Matches($release, '(?m)^\s+repository: (kognition-[a-z0-9-]+)\s*$') | ForEach-Object { $_.Groups[1].Value })
$releaseRepositories += @([regex]::Matches($release, 'IMAGE_NAMESPACE \}\}/(kognition-[a-z0-9-]+)[:@]') | ForEach-Object { $_.Groups[1].Value })
Assert-True (@($releaseRepositories).Count -gt 0) 'No release repositories were found in the workflow.'
$catalogRepositories = @($catalog | ForEach-Object repository | Sort-Object)
Assert-True ((($releaseRepositories | Sort-Object -Unique) -join ',') -eq ($catalogRepositories -join ',')) 'The catalog must list exactly the repositories the release workflow publishes.'
$releaseTargets = @([regex]::Matches($release, '(?m)^\s+target: ([a-z0-9-]+)\s*$') | ForEach-Object { $_.Groups[1].Value } | Sort-Object -Unique)
$catalogTargets = @($catalog | Where-Object { $_.PSObject.Properties['target'] } | ForEach-Object target | Sort-Object -Unique)
Assert-True (($releaseTargets -join ',') -eq ($catalogTargets -join ',')) 'Catalog build targets must equal the release workflow targets.'

$dockerfile = Get-Content -Raw (Join-Path $repoRoot 'Dockerfile')
foreach ($image in $catalog) {
    if ($image.kind -eq 'go') {
        Assert-True ($dockerfile -match "(?m)^FROM .* AS $([regex]::Escape($image.target))\s*$") "Dockerfile has no stage '$($image.target)'."
    } else {
        Assert-True (Test-Path (Join-Path $repoRoot $image.dockerfile)) "Missing Dockerfile $($image.dockerfile)."
    }
}

# The local development builds may not name an image that the catalog does not know.
$makeScript = Get-Content -Raw (Join-Path $repoRoot 'make.ps1')
$localTargets = [regex]::Matches($makeScript, "Target = '([a-z0-9-]+)';") | ForEach-Object { $_.Groups[1].Value }
foreach ($target in $localTargets) {
    Assert-True ($target -in $catalogTargets) "make.ps1 builds target '$target', which is not in deploy/images.json."
}

Write-Host 'Image publication tests passed.'
