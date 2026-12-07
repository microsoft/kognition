# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

#Requires -Version 7.0
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$script = Join-Path $PSScriptRoot '../Install-SampleKnowledgeDatabase.ps1'
$repoRoot = Resolve-Path (Join-Path $PSScriptRoot '../../..')
$global:dbTest = @{ Requests = [Collections.Generic.List[object]]::new(); Applied = [Collections.Generic.List[object]]::new(); ExistingSecret = $null; ExistingAuth = $null; ExistingClaim = $false; CrdMissing = $false }

function Assert-True([bool]$Condition, [string]$Message) {
    if (-not $Condition) { throw $Message }
}

function kubectl {
    $arguments = @($args)
    $stdin = @($input)
    $state = $global:dbTest
    $state.Requests.Add($arguments)
    $global:LASTEXITCODE = 0
    $line = $arguments -join ' '
    if ($line -match 'get crd certificates') {
        if ($state.CrdMissing) { $global:LASTEXITCODE = 1; return }
        return 'certificates.cert-manager.io'
    }
    if ($line -match 'get secret sample-db ') { return $state.ExistingSecret }
    if ($line -match 'get secret sample-knowledge-db-auth ') { return $state.ExistingAuth }
    if ($line -match 'get pvc') { if ($state.ExistingClaim) { return 'persistentvolumeclaim/data-sample-knowledge-db-0' }; return }
    if ($line -match 'get secret sample-knowledge-db-ca') { return [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes('-----BEGIN CERTIFICATE-----fake-----END CERTIFICATE-----')) }
    if ($arguments -contains 'apply') { $state.Applied.Add((($stdin -join "`n") | ConvertFrom-Json -AsHashtable)); return 'applied' }
    if ($arguments -contains 'wait' -or $arguments -contains 'rollout') { return 'ok' }
    throw "Unexpected kubectl command: $line"
}

function Reset-State {
    $global:dbTest.Requests.Clear(); $global:dbTest.Applied.Clear()
    $global:dbTest.ExistingSecret = $null; $global:dbTest.ExistingAuth = $null; $global:dbTest.ExistingClaim = $false; $global:dbTest.CrdMissing = $false
}

function Get-AllItems {
    return @($global:dbTest.Applied | ForEach-Object { if ($_.kind -eq 'List') { $_.items } else { $_ } })
}

try {
    $arguments = @{ Context = 'disposable'; ImageRegistry = 'demotest.azurecr.io'; AdapterNamespace = 'demo-system'; AdapterService = 'demo-knowledge-pgvector'; WorkloadNamespace = 'team-a' }
    $result = & $script @arguments 6>$null
    $items = Get-AllItems
    function Find-Item([string]$Kind, [string]$Name) {
        $found = @($items | Where-Object { $_.kind -eq $Kind -and $_.metadata.name -eq $Name })
        Assert-True ($found.Count -eq 1) "Expected exactly one $Kind/$Name, found $($found.Count)."
        return $found[0]
    }

    $namespace = Find-Item 'Namespace' 'kognition-sample-db'
    Assert-True ($namespace.metadata.labels.'kognition.dev/sample-fixture' -eq 'true') 'The fixture namespace is labelled as a sample fixture'
    Assert-True ($namespace.metadata.annotations.'kognition.dev/note' -match 'Not for production') 'The fixture namespace says it is not for production data'
    Assert-True ($namespace.metadata.labels.'pod-security.kubernetes.io/enforce' -eq 'restricted') 'The fixture namespace enforces the restricted Pod Security level'

    $statefulSet = Find-Item 'StatefulSet' 'sample-knowledge-db'
    $container = $statefulSet.spec.template.spec.containers[0]
    $chartValues = Get-Content -Raw (Join-Path $repoRoot 'deploy/helm/kognition/values.yaml')
    $chartDigest = [regex]::Match($chartValues, '(?m)^\s+mirrorRepository: third-party/pgvector\s*\r?\n\s+tag: \S+\s*\r?\n\s+digest: (sha256:[a-f0-9]{64})').Groups[1].Value
    Assert-True ($chartDigest -ne '') 'The chart pgvector digest must be readable'
    Assert-True ($container.image -eq "demotest.azurecr.io/third-party/pgvector@$chartDigest") 'The database uses the digest-pinned private mirror the chart uses'
    Assert-True (($container.args -join ' ') -match 'ssl=on' -and ($container.args -join ' ') -match 'ssl_min_protocol_version=TLSv1\.2') 'The database requires TLS 1.2 or newer'
    $podSecurity = $statefulSet.spec.template.spec.securityContext
    Assert-True ($podSecurity.runAsNonRoot -eq $true -and $podSecurity.seccompProfile.type -eq 'RuntimeDefault') 'The database runs unprivileged'
    Assert-True ($container.securityContext.allowPrivilegeEscalation -eq $false -and ($container.securityContext.capabilities.drop -contains 'ALL')) 'The database container drops all capabilities'
    $keyVolume = @($statefulSet.spec.template.spec.volumes | Where-Object { $_.name -eq 'tls' })[0]
    Assert-True ($keyVolume.secret.secretName -eq 'sample-knowledge-db-tls') 'The database serves the fixture certificate'

    $initScript = (Find-Item 'ConfigMap' 'sample-knowledge-db-init').data
    Assert-True ($initScript.ContainsKey('10-sample.sh') -and $initScript.ContainsKey('schema.sql')) 'The init script and schema ship in one ConfigMap'
    Assert-True ($initScript['schema.sql'].TrimEnd() -eq (Get-Content -Raw (Join-Path $repoRoot 'deploy/aks/fixtures/sample-knowledge-db/schema.sql')).TrimEnd()) 'The shipped schema is the reviewed schema file'
    $sh = $initScript['10-sample.sh']
    Assert-True ($sh -match 'CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public') 'The vector extension is created by the administrator in public'
    Assert-True ($sh -match 'REVOKE ALL ON SCHEMA public FROM PUBLIC') 'The public schema is administrator-controlled'
    Assert-True ($sh -match 'GRANT SELECT, INSERT, UPDATE, DELETE ON public\.sample_chunks, public\.kognition_knowledge_operations TO sample_app') 'The application role gets data access only'
    Assert-True ($sh -notmatch 'GRANT .*ALL PRIVILEGES|(?<!NO)SUPERUSER|(?<!NO)CREATEDB|(?<!NO)CREATEROLE') 'The application role is never privileged'
    Assert-True ($sh -match 'hostssl') 'Remote connections must use TLS'
    Assert-True ($sh -match '\\i /sample-schema/schema\.sql') 'The schema is loaded from outside the image init directory, which would run it against the wrong database'
    $initVolume = @($statefulSet.spec.template.spec.volumes | Where-Object { $_.name -eq 'init' })[0]
    Assert-True (@($initVolume.configMap.items).Count -eq 1 -and $initVolume.configMap.items[0].key -eq '10-sample.sh') 'Only the init script is mounted in the image init directory'
    Assert-True ($sh -notmatch 'PASSWORD ''') 'No password is embedded in the init script'

    $policy = Find-Item 'NetworkPolicy' 'sample-knowledge-db'
    $from = $policy.spec.ingress[0].from[0]
    Assert-True ($from.namespaceSelector.matchLabels.'kubernetes.io/metadata.name' -eq 'demo-system' -and $from.podSelector.matchLabels.'app.kubernetes.io/name' -eq 'demo-knowledge-pgvector') 'Only the adapter reaches the database'
    Assert-True (@($policy.spec.ingress).Count -eq 1 -and @($policy.spec.ingress[0].from).Count -eq 1) 'No other caller is allowed'

    $dbCertificate = Find-Item 'Certificate' 'sample-knowledge-db-tls'
    Assert-True ($dbCertificate.spec.dnsNames -contains 'sample-knowledge-db.kognition-sample-db.svc.cluster.local') 'The server certificate covers the host the backend verifies'
    Assert-True ($dbCertificate.spec.issuerRef.name -eq 'sample-knowledge-db-ca') 'The database CA is private to the fixture'

    $secrets = @($items | Where-Object { $_.kind -eq 'Secret' })
    $credentials = @($secrets | Where-Object { $_.metadata.name -eq 'sample-db' })[0]
    Assert-True ($credentials.metadata.namespace -eq 'team-a' -and $credentials.stringData.username -eq 'sample_app') 'sample-db is created in the workload namespace for the application role'
    Assert-True ($credentials.stringData.password -match '^[A-Za-z0-9]{32}$') 'The password is generated, 32 URL-safe characters'
    $ca = @($secrets | Where-Object { $_.metadata.name -eq 'sample-ca' })[0]
    Assert-True ($ca.metadata.namespace -eq 'team-a' -and $ca.stringData.'ca.crt' -match 'BEGIN CERTIFICATE') 'sample-ca carries the fixture CA certificate'
    Assert-True ($ca.stringData.Keys.Count -eq 1) 'sample-ca carries only the public certificate'
    $serialized = ($items | ConvertTo-Json -Depth 20)
    Assert-True ($serialized -notmatch 'BEGIN (EC |RSA )?PRIVATE KEY') 'No private key material is rendered'
    Assert-True ($result.Host -eq 'sample-knowledge-db.kognition-sample-db.svc.cluster.local' -and $result.Port -eq 5432 -and $result.Database -eq 'sample_knowledge' -and $result.Table -eq 'sample_chunks') 'The result names the backend settings for the sample profile'
    Assert-True ($null -eq $result.PSObject.Properties['Password']) 'The result never prints the password'

    # An existing sample-db is reused, not regenerated.
    Reset-State
    $existing = @{ data = @{ username = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes('sample_app')); password = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes('ExistingPassword0123456789abcdefgh')) } } | ConvertTo-Json -Depth 5
    $global:dbTest.ExistingSecret = $existing
    $null = & $script @arguments 6>$null
    $reused = Get-AllItems | Where-Object { $_.kind -eq 'Secret' -and $_.metadata.name -eq 'sample-db' }
    Assert-True ($reused.stringData.password -eq 'ExistingPassword0123456789abcdefgh') 'An existing credential is reused'

    # The administrator password is only applied when the database initialises, so a rerun must keep the stored one.
    Reset-State
    $global:dbTest.ExistingSecret = $existing
    $global:dbTest.ExistingClaim = $true
    $global:dbTest.ExistingAuth = @{ data = @{ 'admin-password' = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes('AdminKeptFromTheFirstRun0123456789')); 'app-password' = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes('ExistingPassword0123456789abcdefgh')) } } | ConvertTo-Json -Depth 5
    $null = & $script @arguments 6>$null
    $auth = Get-AllItems | Where-Object { $_.kind -eq 'Secret' -and $_.metadata.name -eq 'sample-knowledge-db-auth' }
    Assert-True ($auth.stringData['admin-password'] -eq 'AdminKeptFromTheFirstRun0123456789') 'A rerun keeps the administrator password the database was initialised with'
    Assert-True ($auth.stringData['app-password'] -eq 'ExistingPassword0123456789abcdefgh') 'A rerun keeps the application password'

    # Initialised storage whose administrator credential is gone cannot be reconciled.
    Reset-State
    $global:dbTest.ExistingSecret = $existing
    $global:dbTest.ExistingClaim = $true
    $failed = $false
    try { & $script @arguments 6>$null } catch { $failed = $_.Exception.Message -match 'administrator' }
    Assert-True $failed 'Initialised storage without its administrator credential must be refused'
    Assert-True ($global:dbTest.Applied.Count -eq 0) 'Nothing is applied when the administrator credential is missing'

    # Storage without its credential cannot be reinitialised safely.
    Reset-State
    $global:dbTest.ExistingClaim = $true
    $failed = $false
    try { & $script @arguments 6>$null } catch { $failed = $_.Exception.Message -match 'credentials are missing' }
    Assert-True $failed 'Existing database storage without sample-db must be refused'
    Assert-True ($global:dbTest.Applied.Count -eq 0) 'Nothing is applied when credentials would diverge from the data'

    Reset-State
    $global:dbTest.CrdMissing = $true
    $failed = $false
    try { & $script @arguments 6>$null } catch { $failed = $_.Exception.Message -match 'cert-manager' }
    Assert-True $failed 'A missing cert-manager must be named'
    Write-Output 'PASS: the sample knowledge database is a labelled, TLS-only, least-privilege fixture with generated credentials.'
} finally {
    Remove-Variable dbTest -Scope Global
    Remove-Item -LiteralPath Function:kubectl
}
