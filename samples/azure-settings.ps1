# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

function Resolve-AzureSamplePython {
    param(
        [string]$RepositoryRoot,
        [PlatformID]$Platform = [Environment]::OSVersion.Platform
    )

    $windowsHost = $Platform -eq [PlatformID]::Win32NT
    $relative = if ($windowsHost) { 'Scripts\python.exe' } else { 'bin\python' }
    if ($env:VIRTUAL_ENV) {
        $python = Join-Path $env:VIRTUAL_ENV $relative
        if (-not (Test-Path -LiteralPath $python -PathType Leaf)) {
            throw "VIRTUAL_ENV must contain $relative. Reactivate a Python environment created for this host."
        }
        return $python
    }
    if ($RepositoryRoot) {
        $python = Join-Path (Join-Path $RepositoryRoot '.venv') $relative
        if (Test-Path -LiteralPath $python -PathType Leaf) { return $python }
    }
    $names = if ($windowsHost) { @('python', 'python3') } else { @('python3', 'python') }
    foreach ($name in $names) {
        $command = Get-Command $name -ErrorAction SilentlyContinue | Select-Object -First 1
        if ($command) {
            if ($command.Source) { return $command.Source }
            return $command.Name
        }
    }
    throw 'Python is required. Activate a host-native virtual environment or install python3/python on PATH.'
}

function Get-AzureSampleProcessOptions {
    param([PlatformID]$Platform = [Environment]::OSVersion.Platform)

    if ($Platform -eq [PlatformID]::Win32NT) { return @{ WindowStyle = 'Hidden' } }
    return @{}
}

function Get-AzureSampleProfile {
    param([string]$Path = $env:KOGNITION_SAMPLE_PROFILE_PATH)

    if (-not $Path) { return $null }
    if (-not (Test-Path -LiteralPath $Path -PathType Leaf)) { throw 'SAMPLE_PROFILE must identify an existing private JSON file.' }
    try {
        $json = Get-Content -LiteralPath $Path -Raw
        $null = ConvertFrom-Json -InputObject $json -ErrorAction Stop
        Import-Module powershell-yaml -ErrorAction Stop
        $profile = ConvertFrom-Yaml -Yaml $json
    } catch { throw 'SAMPLE_PROFILE must contain valid JSON (powershell-yaml is required).' }
    if ($profile -isnot [System.Collections.IDictionary] -or
        ($profile['schemaVersion'] -isnot [int] -and $profile['schemaVersion'] -isnot [long]) -or $profile['schemaVersion'] -ne 1) {
        throw 'SAMPLE_PROFILE requires schemaVersion 1.'
    }
    $readinessTimeout = $profile['readinessTimeoutSeconds']
    if (($readinessTimeout -isnot [int] -and $readinessTimeout -isnot [long]) -or
        $readinessTimeout -lt 60 -or $readinessTimeout -gt 3600) {
        throw 'SAMPLE_PROFILE readinessTimeoutSeconds must be an explicit integer between 60 and 3600.'
    }
    $map = $profile['namespaceMap']
    $workloads = @('default', 'kognition-demo', 'samples-governance', 'samples-multi-agent', 'samples-azure-blob', 'production', 'development')
    $fixtures = @('samples-azure-blob-services', 'samples-s3-blob-services', 'samples-kognition-docs-services', 'samples-tool-sandbox')
    if ($map -isnot [System.Collections.IDictionary]) { throw 'SAMPLE_PROFILE requires namespaceMap.' }
    foreach ($name in @($workloads + $fixtures)) {
        if (-not $map[$name]) { throw "SAMPLE_PROFILE namespaceMap requires '$name'." }
    }
    foreach ($name in $map.Keys) {
        if ($name -cnotmatch '^[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?$' -or
            $map[$name] -isnot [string] -or $map[$name] -cnotmatch '^[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?$' -or
            $map[$name] -in @('default', 'kube-system', 'kube-public', 'kube-node-lease') -or
            ($map.Contains($map[$name]) -and $map[$name] -cne $name)) {
            throw 'SAMPLE_PROFILE namespaceMap requires valid, non-system, idempotent namespace mappings.'
        }
    }
    $targets = @($workloads | ForEach-Object { $map[$_] })
    if (@($targets | Select-Object -Unique).Count -ne $workloads.Count -or
        @($fixtures | Where-Object { $targets -contains $map[$_] }).Count -gt 0) {
        throw 'SAMPLE_PROFILE must isolate workload namespaces from each other and from fixtures.'
    }
    $backend = $profile['knowledgeBackend']
    if ($backend -isnot [System.Collections.IDictionary]) { throw 'SAMPLE_PROFILE requires knowledgeBackend.' }
    if (@($backend.Keys | Where-Object { $_ -notin @('name', 'host', 'port', 'database', 'table', 'embeddingDimensions', 'credentialsSecretRef', 'tls') }).Count -gt 0) {
        throw 'SAMPLE_PROFILE knowledgeBackend accepts only connection coordinates, dimensions, and scoped Secret/TLS references.'
    }
    foreach ($name in @('name', 'host', 'database', 'table')) {
        if ($backend[$name] -isnot [string] -or -not $backend[$name].Trim()) { throw "SAMPLE_PROFILE knowledgeBackend requires '$name'." }
    }
    if ($backend['name'] -cnotmatch '^[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?$' -or
        $backend['host'] -cnotmatch '^[a-zA-Z0-9][a-zA-Z0-9.-]*$' -or
        $backend['database'] -cnotmatch '^[a-zA-Z_][a-zA-Z0-9_]*$' -or
        $backend['table'] -cnotmatch '^[a-zA-Z_][a-zA-Z0-9_]*$' -or
        ($backend['port'] -isnot [int] -and $backend['port'] -isnot [long]) -or $backend['port'] -lt 1 -or $backend['port'] -gt 65535 -or
        ($backend['embeddingDimensions'] -isnot [int] -and $backend['embeddingDimensions'] -isnot [long]) -or $backend['embeddingDimensions'] -ne 1536) {
        throw 'SAMPLE_PROFILE requires valid backend identifiers, integer port and embeddingDimensions=1536.'
    }
    if ($backend['tls'] -isnot [System.Collections.IDictionary]) { throw 'SAMPLE_PROFILE requires tls.' }
    foreach ($entry in @(
        @{ value = $backend['credentialsSecretRef']; keys = @('name', 'usernameKey', 'passwordKey') },
        @{ value = $backend['tls']['caSecretRef']; keys = @('name', 'key') }
    )) {
        if ($entry.value -isnot [System.Collections.IDictionary]) { throw 'SAMPLE_PROFILE requires credentialsSecretRef and tls.caSecretRef.' }
        foreach ($key in $entry.keys) {
            if ($entry.value[$key] -isnot [string] -or $entry.value[$key] -cnotmatch '^[a-zA-Z0-9._-]+$') {
                throw "SAMPLE_PROFILE requires valid Secret reference '$key'."
            }
            if ($entry.value['name'].Length -gt 253 -or @($entry.value['name'].Split('.') | Where-Object {
                $_.Length -gt 63 -or $_ -cnotmatch '^[a-z0-9](?:[-a-z0-9]*[a-z0-9])?$'
            }).Count -gt 0) { throw 'SAMPLE_PROFILE requires valid Kubernetes Secret names.' }
        }
    }
    if ($backend['tls']['mode'] -cne 'verify-full') { throw 'SAMPLE_PROFILE requires tls.mode=verify-full.' }
    if ($profile['fixtures'] -isnot [System.Collections.IDictionary]) { throw 'SAMPLE_PROFILE requires fixtures.' }
    foreach ($image in @('azuriteImage', 's3Image', 'docsImage')) {
        if ($profile['fixtures'][$image] -isnot [string] -or
            $profile['fixtures'][$image] -cnotmatch '^[a-z0-9][a-z0-9./:_-]*@sha256:[a-f0-9]{64}$' -or
            $profile['fixtures'][$image] -match ':latest@') {
            throw "SAMPLE_PROFILE fixtures.$image must be an explicit digest-pinned reviewed image."
        }
    }
    if ($profile['budgets'] -isnot [System.Collections.IDictionary]) { throw 'SAMPLE_PROFILE requires explicit bounded budgets.' }
    foreach ($limit in @(
        @{ key = 'agents'; min = 48; max = 512 }, @{ key = 'tools'; min = 32; max = 256 },
        @{ key = 'workflows'; min = 32; max = 256 }, @{ key = 'maxInputTokens'; min = 100000; max = 10000000 },
        @{ key = 'maxOutputTokens'; min = 32768; max = 2000000 }
    )) {
        $value = $profile['budgets'][$limit.key]
        if (($value -isnot [int] -and $value -isnot [long]) -or $value -lt $limit.min -or $value -gt $limit.max) {
            throw "SAMPLE_PROFILE budgets.$($limit.key) must be an integer between $($limit.min) and $($limit.max)."
        }
    }
    return $profile
}

function Get-AzureSampleReadinessTimeoutSeconds {
    param([object]$Profile = (Get-AzureSampleProfile))
    if ($Profile) { return $Profile['readinessTimeoutSeconds'] }
    return 300
}

function Get-AzureSampleNamespace {
    param([string]$Namespace = 'default', [object]$Profile = (Get-AzureSampleProfile))
    if ($Profile -and $Profile['namespaceMap'].Contains($Namespace)) { return $Profile['namespaceMap'][$Namespace] }
    return $Namespace
}

function Set-AzureSampleNamespaceReferences {
    param([object]$Value, [System.Collections.IDictionary]$Map)

    if ($Value -is [System.Collections.IDictionary]) {
        foreach ($key in @($Value.Keys)) {
            if ($key -in @('namespace', 'kubernetes.io/metadata.name') -and $Map.Contains([string]$Value[$key])) {
                $Value[$key] = $Map[[string]$Value[$key]]
            } elseif ($Value[$key] -is [string]) {
                foreach ($source in $Map.Keys) {
                    $Value[$key] = $Value[$key] -creplace ("\." + [regex]::Escape($source) + '\.svc(?=[.:/]|$)'), ".$($Map[$source]).svc"
                }
            } else {
                Set-AzureSampleNamespaceReferences -Value $Value[$key] -Map $Map
            }
        }
    } elseif ($Value -is [System.Collections.IList]) {
        for ($index = 0; $index -lt $Value.Count; $index++) {
            if ($Value[$index] -is [string]) {
                foreach ($source in $Map.Keys) {
                    $Value[$index] = $Value[$index] -creplace ("\." + [regex]::Escape($source) + '\.svc(?=[.:/]|$)'), ".$($Map[$source]).svc"
                }
            } else {
                Set-AzureSampleNamespaceReferences -Value $Value[$index] -Map $Map
            }
        }
    }
}

function ConvertTo-GovernedSampleDocuments {
    param([object[]]$Documents, [System.Collections.IDictionary]$Profile)

    $backendNamespaces = @{}
    $redundantProviderRuns = @{
        'azure-docs-reindex-now' = 'azure-docs-kb'
        's3-docs-reindex-now' = 's3-docs-kb'
        'kognition-docs-reindex-now' = 'kognition-docs-kb'
    }
    $providerNamespace = Get-AzureSampleNamespace -Profile $Profile
    $clusterKinds = @('Namespace', 'ClusterRole', 'ClusterRoleBinding', 'ValidatingAdmissionPolicy',
        'ValidatingAdmissionPolicyBinding', 'AutonomyClass', 'KnowledgeBaseClass', 'MemoryClass', 'ModelClass', 'ToolClass')
    foreach ($document in $Documents) {
        if (-not $document) { continue }
        if ($document['kind'] -eq 'SecretRef' -and $document['metadata']['name'] -in @('foundry-creds', 'kognition-kb-pgvector')) { continue }
        Set-AzureSampleNamespaceReferences -Value $document -Map $Profile['namespaceMap']
        if ($document['kind'] -eq 'Namespace') {
            $document['metadata']['name'] = Get-AzureSampleNamespace -Namespace $document['metadata']['name'] -Profile $Profile
        } elseif ($document['kind'] -notin $clusterKinds -and -not $document['metadata']['namespace']) {
            $document['metadata']['namespace'] = Get-AzureSampleNamespace -Profile $Profile
        }
        if ($document['kind'] -eq 'CrossNamespaceGrant') {
            foreach ($key in @('from', 'to')) {
                $document['spec'][$key] = Get-AzureSampleNamespace -Namespace $document['spec'][$key] -Profile $Profile
            }
        }
        $spec = $document['spec']
        # Initial provider indexing already owns the immutable generation.
        # These bundled demos would request a second operation for that generation.
        if ($document['kind'] -eq 'KnowledgeBaseIndexRun' -and
            $document['metadata']['namespace'] -eq $providerNamespace -and
            $redundantProviderRuns.ContainsKey($document['metadata']['name']) -and
            $spec['knowledgeBaseName'] -eq $redundantProviderRuns[$document['metadata']['name']]) { continue }
        if ($document['kind'] -in @('KnowledgeBaseClass', 'KnowledgeBase') -and
            ($spec['provisioner'] -eq 'pgvector' -or ($spec['vectorStore'] -and $spec['vectorStore']['type'] -eq 'pgvector'))) {
            $spec.Remove('vectorStore')
            $spec['backendRef'] = @{ apiGroup = 'pgvector.knowledge.kognition.dev'; kind = 'PgvectorBackend'; name = $Profile['knowledgeBackend']['name'] }
            $ns = if ($document['metadata']['namespace']) { $document['metadata']['namespace'] } else { Get-AzureSampleNamespace -Profile $Profile }
            $backendNamespaces[$ns] = $true
        }
        if ($document['kind'] -eq 'KnowledgeBase') { $spec['refreshPolicy'] = @{ mode = 'onDemand' } }
        if ($document['kind'] -eq 'KnowledgeBaseIndexSchedule') { $spec['suspend'] = $true }
        if ($document['kind'] -eq 'Agent' -and $spec['probes']) {
            $spec['probes'].Remove('reasoningProbe')
        }
        if ($document['kind'] -eq 'CognitiveQuota') {
            foreach ($key in @('agents', 'tools', 'workflows')) { $spec['hard'][$key] = $Profile['budgets'][$key] }
            $spec['tokenBudget'] = @{ maxInputTokens = $Profile['budgets']['maxInputTokens']; maxOutputTokens = $Profile['budgets']['maxOutputTokens'] }
            $spec['resetInterval'] = '24h'
        }
        if ($document['kind'] -eq 'AgentInstance') {
            if (-not $document['metadata']['labels']) { $document['metadata']['labels'] = @{} }
            $document['metadata']['labels']['kognition.dev/sample-bundle'] = 'compatible'
        }
        if ($document['kind'] -eq 'Deployment') {
            $images = @{ azurite = 'azuriteImage'; minio = 's3Image'; 'kognition-docs' = 'docsImage'; 'tool-sandbox' = 'docsImage' }
            $name = $document['metadata']['name']
            if ($images.ContainsKey($name)) {
                $spec['template']['spec']['containers'][0]['image'] = $Profile['fixtures'][$images[$name]]
            }
        }
        $document
    }
    foreach ($ns in ($backendNamespaces.Keys | Sort-Object)) {
        $spec = @{}
        foreach ($key in $Profile['knowledgeBackend'].Keys) {
            if ($key -ne 'name') { $spec[$key] = $Profile['knowledgeBackend'][$key] }
        }
        @{ apiVersion = 'pgvector.knowledge.kognition.dev/v1alpha1'; kind = 'PgvectorBackend'
            metadata = @{ name = $Profile['knowledgeBackend']['name']; namespace = $ns }; spec = $spec }
    }
}

function Get-AzureSampleReadinessPhases {
    @{
        agents                 = @('Running', 'Ready')
        agentinstances         = @('Running', 'Ready')
        agentjobs              = @('Running', 'Ready')
        models                 = @('Ready')
        knowledgebases         = @('Ready')
        knowledgebaseclaims    = @('Bound')
        knowledgebaseindexruns = @('Succeeded')
        memoryclaims           = @('Bound')
        # samples/memory/memoryvolume.yaml declares a volume with no claim on purpose;
        # the controller reports that as Released ("volume has no active claim").
        memoryvolumes          = @('Ready', 'Bound', 'Released')
        agentidentities        = @('Ready')
        workflowruns           = @('Running', 'Ready')
    }
}

function Get-AzureSampleBundleNotReady {
    param(
        [Parameter(Mandatory)][string[]]$Namespaces,
        [Parameter(Mandatory)][string]$LabelKey,
        [Parameter(Mandatory)][string]$LabelValue,
        [hashtable]$Readiness = (Get-AzureSampleReadinessPhases)
    )
    # Throws on a failed resource and returns the resources that are not ready yet. Kinds without a readiness phase
    # (Evaluations) are only checked for failure.
    $notReady = @()
    foreach ($kind in @('agents', 'agentinstances', 'agentjobs', 'models', 'knowledgebases', 'knowledgebaseclaims', 'knowledgebaseindexruns', 'memoryclaims', 'memoryvolumes', 'workflows', 'workflowruns', 'agentidentities', 'evaluations', 'evaluationruns')) {
        $selector = "$LabelKey=$LabelValue"
        if ($kind -eq 'workflowruns') {
            $selector += ',kognition.dev/sample-qualification!=collaboration'
        }
        $resourceJSON = (& kubectl get $kind -A -l $selector -o json 2>$null | Out-String)
        if ($LASTEXITCODE -ne 0) { throw "Cannot inspect sample bundle readiness for $kind." }
        $resources = @((($resourceJSON | ConvertFrom-Json).items) | Where-Object { $_.metadata.namespace -in $Namespaces })
        $failedResources = @($resources | Where-Object { $_.status.phase -in @('Failed', 'Error') })
        if ($failedResources.Count -gt 0) {
            $names = $failedResources | ForEach-Object { "$($_.metadata.namespace)/$($_.metadata.name)=$($_.status.phase)" }
            throw "Sample bundle has unhealthy $kind resources: $($names -join ', ')"
        }
        if ($Readiness.ContainsKey($kind)) {
            if ((Get-AzureSampleProfile) -and $kind -in @('agents', 'models', 'knowledgebases', 'knowledgebaseclaims', 'knowledgebaseindexruns') -and $resources.Count -eq 0) {
                throw "Governed sample bundle is missing required $kind resources."
            }
            $pending = @($resources | Where-Object { $_.status.phase -notin $Readiness[$kind] })
            $notReady += @($pending | ForEach-Object { "$kind/$($_.metadata.namespace)/$($_.metadata.name)=$($_.status.phase)" })
        }
    }
    return $notReady
}

function Assert-AzureSampleBackendPrerequisites {
    param([string[]]$Namespaces, [object]$Profile = (Get-AzureSampleProfile))
    if (-not $Profile) { return }
    & kubectl get crd pgvectorbackends.pgvector.knowledge.kognition.dev -o name 2>$null | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw 'The PgvectorBackend CRD is not installed, so the governed knowledge backend cannot be applied. Install the knowledge provider chart first: helm upgrade --install kognition-knowledge deploy/helm/kognition-knowledge-pgvector --namespace <installation namespace> (see docs/knowledge-providers.md).'
    }
    $backend = $Profile['knowledgeBackend']
    $gaps = [System.Collections.Generic.List[string]]::new()
    foreach ($component in @(
        @{ Label = 'component=knowledge-gateway'; Name = 'Knowledge Gateway'; Missing = 'is not installed. Install the runtime with -EnableKnowledgeGateway (deploy/aks/Install-RuntimeBase.ps1).' }
        @{ Label = 'component=knowledge-pgvector'; Name = 'pgvector adapter'; Missing = 'is not installed. Render its values with deploy/aks/New-KnowledgeProviderValues.ps1 and install the kognition-knowledge-pgvector chart with them.' }
    )) {
        $json = (& kubectl get pods -A -l "app.kubernetes.io/$($component.Label)" -o json 2>$null | Out-String)
        $items = @()
        if ($LASTEXITCODE -eq 0 -and $json.Trim()) { $items = @(($json | ConvertFrom-Json).items) }
        $isReady = { param($pod) $pod.PSObject.Properties['status'] -and $pod.status.PSObject.Properties['conditions'] -and @($pod.status.conditions | Where-Object { $_.type -eq 'Ready' -and $_.status -eq 'True' }).Count -gt 0 }
        if ($items.Count -eq 0) {
            $gaps.Add("The $($component.Name) $($component.Missing)")
        } elseif (@($items | Where-Object { & $isReady $_ }).Count -eq 0) {
            $gaps.Add("The $($component.Name) is not ready. Inspect it with: kubectl get pods -A -l app.kubernetes.io/$($component.Label)")
        }
    }
    foreach ($ns in ($Namespaces | Select-Object -Unique)) {
        foreach ($reference in @(
            @{ name = $backend['credentialsSecretRef']['name']; keys = @($backend['credentialsSecretRef']['usernameKey'], $backend['credentialsSecretRef']['passwordKey']) },
            @{ name = $backend['tls']['caSecretRef']['name']; keys = @($backend['tls']['caSecretRef']['key']) }
        )) {
            $secretJSON = (& kubectl get secret $reference.name -n $ns -o json 2>$null | Out-String)
            if ($LASTEXITCODE -ne 0) {
                $gaps.Add("Secret '$($reference.name)' is missing in '$ns'. Create the sample database and both Secrets with deploy/aks/Install-SampleKnowledgeDatabase.ps1, or provision your own TLS PostgreSQL with the vector extension and these Secrets.")
                continue
            }
            $secret = $secretJSON | ConvertFrom-Json
            foreach ($key in $reference.keys) {
                if (-not $secret.data -or -not $secret.data.PSObject.Properties[$key] -or -not $secret.data.$key) {
                    $gaps.Add("Governed backend Secret '$($reference.name)' in '$ns' requires key '$key'.")
                }
            }
        }
    }
    if ($gaps.Count -gt 0) {
        throw ("Governed sample prerequisites are not met:`n - " + ($gaps -join "`n - ") + "`nSee docs/sample-matrix.md#prerequisites-and-safety-contract.")
    }
}

# Workflow samples the platform rejects at admission unless the operator enabled the capability at install time.
$script:AzureSampleCapabilityManifests = @{
    'workflows/collaboration.yaml' = @{ Capability = 'collaboration'; Enable = 'k8sController.workflowExecutor.collaboration.enabled=true' }
    'workflows/external-agent.yaml' = @{ Capability = 'externalAgents'; Enable = 'k8sController.workflowExecutor.collaboration.externalAgents.enabled=true with an egressAllowList' }
}

function Get-AzureSampleCapabilities {
    param([object]$ControllerDeployment)

    $environment = @()
    if ($ControllerDeployment) {
        $environment = @($ControllerDeployment.spec.template.spec.containers | ForEach-Object {
            if ($_.PSObject.Properties['env']) { $_.env }
        } | Where-Object { $_ })
    }
    $enabled = { param([string]$Name) @($environment | Where-Object { $_.name -ceq $Name -and $_.value -ceq 'true' }).Count -gt 0 }
    $executorPrincipals = @($environment | Where-Object { $_.name -ceq 'KOGNITION_WORKFLOW_EXECUTOR_PRINCIPALS' -and $_.value } |
        ForEach-Object { ConvertFrom-Json -InputObject $_.value })
    @{
        executor       = $executorPrincipals.Count -gt 0
        collaboration  = [bool](& $enabled 'KOGNITION_WORKFLOW_COLLABORATION_ENABLED')
        externalAgents = [bool](& $enabled 'KOGNITION_EXTERNAL_AGENTS_ENABLED')
    }
}

function Assert-AzureSampleCollaborationCapabilities {
    param([Parameter(Mandatory)][hashtable]$Capabilities)

    if (-not $Capabilities.executor -or -not $Capabilities.collaboration) {
        throw 'Full sample qualification requires k8sController.workflowExecutor.enabled=true and k8sController.workflowExecutor.collaboration.enabled=true, with reviewed executor principals and bindingAdminGroups. Complete the supported installation/activation procedure before running samples.'
    }
}

# Match internal/collaboration/names.go, including its NUL-separated name components.
function Get-AzureSampleCollaborationHash {
    param([string[]]$Parts, [int]$Bytes = 12)
    $sha = [Security.Cryptography.SHA256]::Create()
    try {
        $digest = $sha.ComputeHash([Text.Encoding]::UTF8.GetBytes(($Parts -join "`0")))
        return [BitConverter]::ToString($digest, 0, $Bytes).Replace('-', '').ToLowerInvariant()
    } finally { $sha.Dispose() }
}

function Get-AzureSampleTeamLedger {
    param($Run, $Step)
    $ns = $Run.metadata.namespace
    $uid = $Run.metadata.uid
    $key = Get-AzureSampleCollaborationHash -Parts @($ns, $uid, $Run.metadata.name, $Step.name, $Step.attempts)
    $raw = & kubectl get configmap "wfc-$key" -n $ns -o json --request-timeout=30s
    if ($LASTEXITCODE -ne 0) { throw "Could not read collaboration ledger for $ns/$($Run.metadata.name)." }
    $cm = ($raw | Out-String) | ConvertFrom-Json -AsHashtable
    if (-not ($cm.metadata.ownerReferences | Where-Object { $_.kind -ceq 'WorkflowRun' -and $_.uid -ceq $uid })) {
        throw 'Collaboration ledger does not belong to this WorkflowRun.'
    }
    return ($cm.data.state | ConvertFrom-Json -AsHashtable)
}

function Test-AzureSampleMemberSucceeded {
    param($Jobs, [string]$Member, [string]$Uid)
    return [bool]($Jobs | Where-Object {
        $_.spec.agentRef.name -ceq $Member -and $_.status.phase -eq 'Ready' -and
        @($_.metadata.ownerReferences | Where-Object { $_.kind -ceq 'WorkflowRun' -and $_.uid -ceq $Uid }).Count -gt 0
    })
}

function Get-AzureSampleTeamJobs {
    param($Run, $Step, $Ledger)
    $ns = $Run.metadata.namespace
    $uid = $Run.metadata.uid
    $label = Get-AzureSampleCollaborationHash -Parts $uid -Bytes 8
    $selector = "app.kubernetes.io/component=workflow-collaboration,kognition.dev/collaboration-run=$label"
    $raw = & kubectl get agentjobs -n $ns -l $selector -o json --request-timeout=30s
    if ($LASTEXITCODE -ne 0) { throw "Could not read member AgentJobs for $ns/$($Run.metadata.name)." }
    $jobs = @((($raw | Out-String) | ConvertFrom-Json -AsHashtable).items)

    # Jobs created by an older controller lack the run label. Read the rest by name from the ledger; never scan the namespace.
    $listed = @($jobs | ForEach-Object { $_.metadata.name })
    foreach ($dispatch in $Ledger.dispatches) {
        if ($dispatch.kind -notin 'Start', 'Continue' -or $dispatch.status -cne 'Reported') { continue }
        $hash = Get-AzureSampleCollaborationHash -Parts @($ns, $uid, $Step.name, $Step.attempts, $dispatch.id)
        if ($listed -ccontains "wfcj-$hash") { continue }
        $job = & kubectl get agentjob "wfcj-$hash" -n $ns -o json --ignore-not-found --request-timeout=30s
        if ($LASTEXITCODE -ne 0) { throw "Could not read member AgentJob wfcj-$hash." }
        # A deleted job leaves no evidence; the member and dispatch checks report it.
        $text = ($job | Out-String).Trim()
        if ($text) { $jobs += $text | ConvertFrom-Json -AsHashtable }
    }
    return $jobs
}

function Assert-AzureSampleTeamFlow {
    param($Run, $Step, $Ledger, $Jobs, [string]$Strategy)

    $goal = $Run.spec.input
    if ($Ledger.version -ne 1 -or $Ledger.strategy -cne $Strategy -or $Ledger.phase -cne 'Succeeded' -or
        $Ledger.input.text -cne $goal -or $Ledger.outcome.phase -cne 'Succeeded' -or
        $Ledger.outcome.result.text -cne $Step.output -or $Step.output -cne $Run.status.output) {
        throw "$Strategy ledger does not match the completed sample run."
    }
    $tasks = @{}
    foreach ($role in 'analyst','reviewer','writer') {
        $matchesForRole = @($Ledger.tasks | Where-Object { $_.recipient -ceq $role })
        if ($matchesForRole.Count -ne 1 -or $matchesForRole[0].state -cne 'Succeeded' -or
            [string]::IsNullOrWhiteSpace($matchesForRole[0].result.text)) {
            throw "$Strategy requires one successful $role task with a result."
        }
        $tasks[$role] = $matchesForRole[0]
    }
    $writer = $tasks.writer
    if (-not $writer.final -or $writer.goal.text -cne $goal -or $writer.result.text -cne $Step.output) {
        throw "$Strategy writer must receive the original goal and publish the final answer."
    }
    $turns = @($Ledger.dispatches)
    if ($turns.Count -lt 3 -or $turns[-1].taskId -cne $writer.id) { throw "$Strategy must finish with the writer." }
    $positions = @{}
    for ($i = 0; $i -lt $turns.Count; $i++) {
        $turn = $turns[$i]
        $task = $tasks[$turn.recipient]
        if (-not $task -or $task.id -cne $turn.taskId -or $turn.status -cne 'Reported' -or $turn.kind -cnotin 'Start','Continue') {
            throw "$Strategy has an unexpected dispatch at position $i."
        }
        $positions[$turn.recipient] = $i
        $hash = Get-AzureSampleCollaborationHash -Parts @($Run.metadata.namespace, $Run.metadata.uid, $Step.name, $Step.attempts, $turn.id)
        $job = @($Jobs | Where-Object { $_.metadata.name -ceq "wfcj-$hash" -and
            $_.metadata.annotations.'kognition.dev/collaboration-dispatch' -ceq $turn.id -and
            $_.spec.agentRef.name -ceq "wfteam-$($turn.recipient)" -and $_.status.phase -ceq 'Ready' -and
            ($_.metadata.ownerReferences | Where-Object { $_.kind -ceq 'WorkflowRun' -and $_.uid -ceq $Run.metadata.uid }) })
        if ($job.Count -ne 1) { throw "$Strategy dispatch $($turn.id) lacks a matching Ready job." }
        $prompt = [string]$job[0].spec.input
        if (-not $prompt.Contains("`nGoal:`n$($task.goal.text)`n")) { throw "$Strategy dispatch $($turn.id) lost its goal." }
        if ($turn.recipient -cne 'writer') {
            # Match both headings so a controller upgrade cannot silently disable this check.
            if ($turn.inputs.Count -or $prompt -cmatch '\nResults( received)? from other members') { throw 'Specialist dispatches must be independent of sibling results.' }
            continue
        }
        foreach ($source in $turn.inputs) {
            $child = @($tasks.analyst, $tasks.reviewer) | Where-Object { $_.id -ceq $source }
            if (-not $child -or -not $positions.ContainsKey($child.recipient) -or
                -not $prompt.Contains("[task $source, member `"$($child.recipient)`", state Succeeded, required=$(([bool]$child.required).ToString().ToLowerInvariant())]`n$($child.result.text)`n")) {
                throw "$Strategy writer dispatch $($turn.id) has a missing result or invalid source."
            }
        }
    }
    if ($positions.Count -ne 3) { throw "$Strategy lacks dispatch evidence for all three members." }
    $a = $tasks.analyst
    $r = $tasks.reviewer
    if ($Strategy -ceq 'Parallel') {
        if ($a.goal.text -cne $goal -or $r.goal.text -cne $goal -or $a.parentId -or $r.parentId) { throw 'Parallel branches must receive the original goal independently.' }
        if ($turns[-1].inputs.Count -ne 2 -or $a.id -cnotin $turns[-1].inputs -or $r.id -cnotin $turns[-1].inputs) {
            throw 'Parallel writer must receive both specialist results.'
        }
        return
    }
    # A correction can repeat a continuation. Check the turn that actually requested review.
    $beforeReview = $turns[$positions.reviewer - 1]
    if ($turns[0].taskId -cne $writer.id -or $a.parentId -cne $writer.id -or $r.parentId -cne $writer.id -or
        $a.requester -cne 'writer' -or $r.requester -cne 'writer' -or $positions.analyst -ge $positions.reviewer - 1 -or
        $beforeReview.recipient -cne 'writer' -or $beforeReview.kind -cne 'Continue' -or $a.id -cnotin $beforeReview.inputs -or
        $turns[-1].kind -cne 'Continue' -or $r.id -cnotin $turns[-1].inputs) {
        throw 'Supervisor must perform an ordered review before finalizing.'
    }
    $normalize = { param($text) ($text -replace '\s+', ' ').Trim() }
    if (-not (& $normalize $r.goal.text).Contains((& $normalize $a.result.text))) {
        throw 'Supervisor reviewer goal must contain the analyst findings.'
    }
}

function Invoke-AzureSampleCollaborationQualification {
    param(
        [Parameter(Mandatory)][ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$Namespace,
        [ValidateRange(1,3600)][int]$TimeoutSeconds = 660
    )

    foreach ($demo in @(
        @{ workflow = 'wfdemo-team-parallel'; step = 'review-request'; strategy = 'Parallel' },
        @{ workflow = 'wfdemo-team-supervisor'; step = 'prepare-answer'; strategy = 'Supervisor' }
    )) {
        $name = "$($demo.workflow)-$([guid]::NewGuid().ToString('N').Substring(0, 10))"
        $manifest = @{
            apiVersion = 'kognition.dev/v1alpha1'; kind = 'WorkflowRun'
            metadata = @{
                name = $name; namespace = $Namespace
                labels = @{ 'kognition.dev/sample-qualification' = 'collaboration' }
            }
            spec = @{
                workflowRef = @{ name = $demo.workflow }
                input = 'Assess a fictional billing service migration to a new database. Identify two risks and two mitigations. Use only synthetic examples and keep the final answer under 150 words.'
            }
        }
        $createdJSON = $manifest | ConvertTo-Json -Depth 10 | & kubectl create -f - -o json --request-timeout=30s
        if ($LASTEXITCODE -ne 0) { throw "Could not create team qualification WorkflowRun $Namespace/$name." }
        $created = ($createdJSON | Out-String) | ConvertFrom-Json -AsHashtable
        $uid = $created.metadata.uid
        if (-not $uid) { throw "Team qualification WorkflowRun $Namespace/$name has no UID." }
        Write-Host "Qualifying $($demo.workflow): $Namespace/$name (retained for inspection)."
        $deadline = [DateTime]::UtcNow.AddSeconds($TimeoutSeconds)
        do {
            $runJSON = & kubectl get workflowrun $name -n $Namespace -o json --request-timeout=30s
            if ($LASTEXITCODE -ne 0) { throw "Could not read team qualification WorkflowRun $Namespace/$name." }
            $run = ($runJSON | Out-String) | ConvertFrom-Json -AsHashtable
            if ($run.metadata.uid -cne $uid) { throw "Team qualification WorkflowRun $Namespace/$name was replaced." }
            $phase = $run.status.phase
            if ($phase -eq 'Ready') { break }
            if ($phase -in @('Failed', 'Error', 'Cancelled', 'Canceled', 'Rejected', 'Abandoned')) {
                throw "Team qualification WorkflowRun $Namespace/$name ended $phase. Inspect its step statuses and member AgentJobs."
            }
            if ([DateTime]::UtcNow -ge $deadline) { throw "Team qualification WorkflowRun $Namespace/$name did not complete within ${TimeoutSeconds}s." }
            Start-Sleep -Seconds 1
        } while ($true)
        $steps = @($run.status.stepStatuses | Where-Object { $_.name -ceq $demo.step -and $_.phase -eq 'Ready' })
        if ($steps.Count -ne 1 -or [string]::IsNullOrWhiteSpace($steps[0].output) -or [string]::IsNullOrWhiteSpace($run.status.output)) {
            throw "Team qualification WorkflowRun $Namespace/$name lacks a successful team step with nonempty output."
        }
        $ledger = Get-AzureSampleTeamLedger -Run $run -Step $steps[0]
        if ($ledger.dispatches.Count -gt 32) { throw 'Too many dispatches for a sample team.' }
        $jobs = @(Get-AzureSampleTeamJobs -Run $run -Step $steps[0] -Ledger $ledger)
        foreach ($member in @('wfteam-analyst', 'wfteam-reviewer', 'wfteam-writer')) {
            if (-not (Test-AzureSampleMemberSucceeded -Jobs $jobs -Member $member -Uid $uid)) {
                throw "Team qualification WorkflowRun $Namespace/$name has no successful member AgentJob for $member."
            }
        }
        Assert-AzureSampleTeamFlow -Run $run -Step $steps[0] -Ledger $ledger -Jobs $jobs -Strategy $demo.strategy
        Write-Host "Qualified $($demo.workflow): member jobs, information flow and final output verified." -ForegroundColor Green
    }
}

# Returns why a sample manifest must be skipped on this installation, or $null when it can be applied.
function Get-AzureSampleCapabilitySkipReason {
    param([Parameter(Mandatory)][string]$Path, [Parameter(Mandatory)][hashtable]$Capabilities)

    $key = '{0}/{1}' -f (Split-Path (Split-Path $Path -Parent) -Leaf), (Split-Path $Path -Leaf)
    $requirement = $script:AzureSampleCapabilityManifests[$key]
    if (-not $requirement -or $Capabilities[$requirement.Capability]) { return $null }
    "needs $($requirement.Capability), which this installation has not enabled (set $($requirement.Enable) and upgrade the release)"
}

$script:AzuriteAccountName = 'devstoreaccount1'
$script:AzuriteAccountSecret = 'azurite-account'

# Azurite is configured with a per-installation random account key held in a Secret,
# so no storage key is ever committed or shared between installations.
function Initialize-AzuriteAccount {
    param([Parameter(Mandatory)][string]$Namespace)

    & kubectl get namespace $Namespace *> $null
    if ($LASTEXITCODE -ne 0) {
        & kubectl create namespace $Namespace | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "Could not create the Azurite fixture namespace $Namespace." }
    }
    $existing = (& kubectl get secret $script:AzuriteAccountSecret -n $Namespace -o json --ignore-not-found | Out-String).Trim()
    if ($LASTEXITCODE -ne 0) { throw "Could not inspect the Azurite account Secret in $Namespace." }
    if ($existing) {
        $secret = $existing | ConvertFrom-Json
        $data = $secret.PSObject.Properties['data']
        $stored = if ($data -and $data.Value.PSObject.Properties['accountKey']) { $data.Value.accountKey } else { $null }
        if ($stored) { return [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($stored)) }
    }
    $bytes = New-Object byte[] 64
    $generator = [Security.Cryptography.RandomNumberGenerator]::Create()
    try { $generator.GetBytes($bytes) } finally { $generator.Dispose() }
    $key = [Convert]::ToBase64String($bytes)
    ConvertTo-AzureSampleYaml -Data @{
        apiVersion = 'v1'; kind = 'Secret'; type = 'Opaque'
        metadata = @{ name = $script:AzuriteAccountSecret; namespace = $Namespace
            labels = @{ 'app.kubernetes.io/name' = 'azurite' } }
        stringData = @{ accounts = "$($script:AzuriteAccountName):$key"; accountKey = $key }
    } | & kubectl apply -f - | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "Could not store the Azurite account Secret in $Namespace." }
    return $key
}

function New-AzuriteConnectionString {
    param([Parameter(Mandatory)][string]$AccountKey, [Parameter(Mandatory)][string]$BlobEndpoint)

    return "DefaultEndpointsProtocol=http;AccountName=$($script:AzuriteAccountName);AccountKey=$AccountKey;BlobEndpoint=$BlobEndpoint/$($script:AzuriteAccountName);"
}

function Get-AzureSampleDescendantProcessIds {
    param([Parameter(Mandatory)][int]$ProcessId, [PlatformID]$Platform = [Environment]::OSVersion.Platform)

    $children = if ($Platform -eq [PlatformID]::Win32NT) {
        @(Get-CimInstance -ClassName Win32_Process -Filter "ParentProcessId=$ProcessId" -ErrorAction SilentlyContinue | ForEach-Object { [int]$_.ProcessId })
    } else {
        @(& pgrep -P $ProcessId 2>$null | ForEach-Object { [int]$_ })
    }
    foreach ($child in $children) {
        $child
        Get-AzureSampleDescendantProcessIds -ProcessId $child -Platform $Platform
    }
}

# Stops a process and everything it started. A kubectl version shim spawns the real client,
# so stopping only the shim would leave the port-forward running with its log files open.
function Stop-AzureSampleProcessTree {
    param([Parameter(Mandatory)][int]$ProcessId)

    # Collect before stopping: once the parent exits its children can no longer be found by it.
    $ids = @(Get-AzureSampleDescendantProcessIds -ProcessId $ProcessId)
    [array]::Reverse($ids)
    foreach ($id in $ids + $ProcessId) {
        Stop-Process -Id $id -Force -ErrorAction SilentlyContinue
        Wait-Process -Id $id -Timeout 5 -ErrorAction SilentlyContinue
    }
}

function Invoke-AzureSampleFixtureUpload {
    param([ValidateSet('azure', 's3')][string]$Provider, [string]$Namespace, [string]$Python, [string]$AccountKey)

    if ($Provider -eq 'azure' -and [string]::IsNullOrWhiteSpace($AccountKey)) {
        throw 'The Azure fixture upload requires the installation-specific Azurite account key.'
    }

    $listener = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0)
    try { $listener.Start(); $port = $listener.LocalEndpoint.Port } finally { $listener.Stop() }
    $logBase = Join-Path (Split-Path $PSScriptRoot -Parent) ".sample-upload-$([guid]::NewGuid().ToString('N'))"
    $environment = @{}
    $values = @{
        KOGNITION_DOCS_DIR = (Join-Path $PSScriptRoot 'docs')
        KOGNITION_BLOB_CONTAINER = 'product-docs'; KOGNITION_BLOB_PREFIX = 'mark7'
        KOGNITION_S3_BUCKET = 'product-docs'; KOGNITION_S3_PREFIX = 'mark7'; KOGNITION_S3_REGION = 'us-east-1'
    }
    $service = if ($Provider -eq 'azure') { 'azurite' } else { 'minio' }
    $remotePort = if ($Provider -eq 'azure') { 10000 } else { 9000 }
    if ($Provider -eq 'azure') {
        $values['KOGNITION_BLOB_CONNECTION_STRING'] = New-AzuriteConnectionString -AccountKey $AccountKey -BlobEndpoint "http://127.0.0.1:$port"
    } else {
        $values['KOGNITION_S3_ENDPOINT'] = "http://127.0.0.1:$port"
        $values['KOGNITION_S3_ACCESS_KEY'] = 'minioadmin'
        $values['KOGNITION_S3_SECRET_KEY'] = 'minioadmin'
    }
    foreach ($name in $values.Keys) {
        $environment[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
        [Environment]::SetEnvironmentVariable($name, $values[$name], 'Process')
    }
    $pf = $null
    try {
        $processOptions = Get-AzureSampleProcessOptions
        $pf = Start-Process kubectl -ArgumentList @('port-forward', '--address=127.0.0.1', '-n', $Namespace, "svc/$service", "${port}:$remotePort") `
            -PassThru @processOptions -RedirectStandardOutput "$logBase.out" -RedirectStandardError "$logBase.err"
        $deadline = [DateTime]::UtcNow.AddSeconds(30)
        do {
            if ($pf.HasExited) { throw 'The owned sample upload port-forward exited before binding.' }
            if ((Get-Content -LiteralPath "$logBase.out" -Raw) -match "Forwarding from 127\.0\.0\.1:$port") { break }
            if ([DateTime]::UtcNow -ge $deadline) { throw 'The owned sample upload port-forward did not bind before its deadline.' }
            Start-Sleep -Milliseconds 200
        } while ($true)
        $directory = if ($Provider -eq 'azure') { 'knowledge-base-blob-azure' } else { 'knowledge-base-blob-s3' }
        & $Python (Join-Path $PSScriptRoot "$directory\upload_docs.py")
        if ($LASTEXITCODE -ne 0) { throw "Verified $Provider fixture upload failed; no KnowledgeBase was applied." }
    } finally {
        if ($pf -and -not $pf.HasExited) { Stop-AzureSampleProcessTree -ProcessId $pf.Id }
        foreach ($name in $environment.Keys) { [Environment]::SetEnvironmentVariable($name, $environment[$name], 'Process') }
        Remove-Item -LiteralPath "$logBase.out", "$logBase.err" -Force -ErrorAction SilentlyContinue
    }
}

function Invoke-AzureSampleKnowledgeInstall {
    param([ValidateSet('azure', 's3', 'docs')][string]$Source, [string]$SampleDirectory)

    $profile = Get-AzureSampleProfile
    if (-not $profile) { throw 'This installation path requires SAMPLE_PROFILE.' }
    $targetNamespace = Get-AzureSampleNamespace -Profile $profile
    Assert-AzureSampleBackendPrerequisites -Namespaces @($targetNamespace) -Profile $profile
    $fixture = switch ($Source) {
        'azure' { @{ file = 'azurite.yaml'; namespace = 'samples-azure-blob-services'; deployment = 'azurite' } }
        's3' { @{ file = 's3-store.yaml'; namespace = 'samples-s3-blob-services'; deployment = 'minio' } }
        'docs' { @{ file = 'docs-server.yaml'; namespace = 'samples-kognition-docs-services'; deployment = 'kognition-docs' } }
    }
    $serviceNamespace = Get-AzureSampleNamespace -Namespace $fixture.namespace -Profile $profile
    if ($Source -eq 'docs') {
        $root = Split-Path $PSScriptRoot -Parent
        $files = @('README.md', 'PROJECT.md', 'BACKLOG.md', 'docs\kognition-manifest.md') | ForEach-Object { Join-Path $root $_ }
        foreach ($file in $files) { if (-not (Test-Path -LiteralPath $file)) { throw "Missing source document: $file" } }
        & kubectl create namespace $serviceNamespace --dry-run=client -o yaml | & kubectl apply -f -
        if ($LASTEXITCODE -ne 0) { throw 'Docs fixture namespace setup failed.' }
        $arguments = @('create', 'configmap', 'kognition-docs', '-n', $serviceNamespace)
        $arguments += @($files | ForEach-Object { "--from-file=$_" })
        $arguments += @('--dry-run=client', '-o', 'yaml')
        $configMap = (& kubectl @arguments | Out-String)
        if ($LASTEXITCODE -ne 0) { throw 'Docs fixture ConfigMap rendering failed.' }
        $configMap | & kubectl apply --server-side -f -
        if ($LASTEXITCODE -ne 0) { throw 'Docs fixture ConfigMap setup failed.' }
    } else {
        $python = Resolve-AzureSamplePython
        $dependency = if ($Source -eq 'azure') { 'azure.storage.blob' } else { 'boto3' }
        & $python -c "import $dependency"
        if ($LASTEXITCODE -ne 0) { throw "Install the $dependency upload SDK in the selected Python environment before sample installation." }
    }
    $azuriteKey = if ($Source -eq 'azure') { Initialize-AzuriteAccount -Namespace $serviceNamespace } else { $null }
    Invoke-AzureSampleApply -Path (Join-Path $SampleDirectory $fixture.file)
    & kubectl rollout status "deployment/$($fixture.deployment)" -n $serviceNamespace --timeout=300s
    if ($LASTEXITCODE -ne 0) { throw "$Source fixture did not become ready; no KnowledgeBase was applied." }
    if ($Source -ne 'docs') {
        Invoke-AzureSampleFixtureUpload -Provider $Source -Namespace $serviceNamespace -Python $python -AccountKey $azuriteKey
        $payload = if ($Source -eq 'azure') {
            @{ connectionString = New-AzuriteConnectionString -AccountKey $azuriteKey -BlobEndpoint "http://azurite.$serviceNamespace.svc.cluster.local:10000" }
        } else { @{ accessKeyId = 'minioadmin'; secretAccessKey = 'minioadmin' } }
        $name = if ($Source -eq 'azure') { 'azurite-blob-creds' } else { 's3-blob-creds' }
        $key = if ($Source -eq 'azure') { 'connectionString' } else { 'accessKeyId' }
        ConvertTo-AzureSampleYaml -Data @{
            apiVersion = 'kognition.dev/v1alpha1'; kind = 'SecretRef'
            metadata = @{ name = $name; namespace = $targetNamespace
                annotations = @{ 'kognition.dev/internal-secret-data' = ($payload | ConvertTo-Json -Compress) } }
            spec = @{ backendType = 'internal'; backendRef = $name; key = $key }
        } | & kubectl apply -f -
        if ($LASTEXITCODE -ne 0) { throw "$Source fixture source credential setup failed; no KnowledgeBase was applied." }
    }
    $order = if ($Source -eq 'docs') {
        @('model-class.yaml', 'model.yaml', 'kb-class.yaml', 'kb.yaml', 'agent.yaml')
    } else { @('manifests.yaml') }
    foreach ($file in $order) {
        Invoke-AzureSampleApply -Path (Join-Path $SampleDirectory $file)
        if ($file -eq 'model-class.yaml') {
            & kubectl wait --for=condition=Ready=True modelclass/foundry --timeout=120s
            if ($LASTEXITCODE -ne 0) { throw 'Foundry ModelClass did not become ready.' }
        }
    }
}

function Get-AzureSampleSettings {
    param([string]$Path = (Join-Path $PSScriptRoot '..\.env'))

    $settings = @{}
    if (Test-Path -LiteralPath $Path) {
        foreach ($line in Get-Content -LiteralPath $Path) {
            if ($line -match '^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$') {
                $value = $Matches[2].Trim()
                if ($value.Length -ge 2 -and (
                    ($value.StartsWith('"') -and $value.EndsWith('"')) -or
                    ($value.StartsWith("'") -and $value.EndsWith("'")))) {
                    $value = $value.Substring(1, $value.Length - 2)
                }
                $settings[$Matches[1]] = $value
            }
        }
    }
    $modelKeys = @('MS_FOUNDRY_PROJECT_ENDPOINT', 'MS_FOUNDRY_MODEL', 'MS_FOUNDRY_EMBEDDING_MODEL')
    $configured = @($modelKeys | Where-Object { $settings[$_] })
    if ($configured.Count -gt 0 -and $configured.Count -ne $modelKeys.Count) {
        throw "Azure sample settings require all of: $($modelKeys -join ', ')."
    }
    return $settings
}

function Read-AzureSampleManifest {
    param(
        [Parameter(Mandatory)][string]$Path,
        [hashtable]$Settings = (Get-AzureSampleSettings)
    )

    $content = Get-Content -LiteralPath $Path -Raw
    $sampleProfile = Get-AzureSampleProfile
    if (-not $Settings['MS_FOUNDRY_PROJECT_ENDPOINT'] -and -not $sampleProfile) { return $content }
    Import-Module powershell-yaml -ErrorAction Stop
    $chatModelName = if ($Settings['MS_FOUNDRY_PROJECT_ENDPOINT']) { Get-AzureSampleChatModelName -Settings $Settings } else { 'gpt-6-luna' }
    $documents = @(ConvertFrom-Yaml -Yaml $content -AllDocuments)
    if ($sampleProfile) {
        $documents = @(ConvertTo-GovernedSampleDocuments -Documents $documents -Profile $sampleProfile)
        $documents = @($documents | Where-Object { $_['kind'] -eq 'PgvectorBackend' }) +
            @($documents | Where-Object { $_['kind'] -ne 'PgvectorBackend' })
    }
    $profiles = @{}
    foreach ($document in $documents) {
        if (-not $document) { continue }
        Set-AzureSampleChatModelReferences -Value $document -ModelName $chatModelName
        if ($document['kind'] -eq 'ModelGrant') {
            $document['metadata']['name'] = $document['metadata']['name'].Replace('gpt-6-luna', $chatModelName)
        }
        if (-not $Settings['MS_FOUNDRY_PROJECT_ENDPOINT'] -or -not $document -or $document['kind'] -ne 'Model' -or
            $document['spec']['provider'] -ne 'foundry') { continue }

        $spec = $document['spec']
        $embedding = $spec['modelID'] -like 'text-embedding-*'
        if (-not $embedding -and @($spec['capabilities']) -notcontains 'chat') {
            throw "Cannot select the Azure deployment for Model '$($document['metadata']['name'])' in $Path."
        }
        if (-not $embedding -and $document['metadata']['name'] -eq 'gpt-6-luna') {
            $document['metadata']['name'] = $chatModelName
        }
        $spec['modelID'] = if ($embedding) { $Settings['MS_FOUNDRY_EMBEDDING_MODEL'] } else { $Settings['MS_FOUNDRY_MODEL'] }
        if (-not $embedding -and -not $Settings['MS_FOUNDRY_INVOCATION_CONTRACT']) {
            throw 'Set MS_FOUNDRY_INVOCATION_CONTRACT explicitly; deployment aliases do not identify invocation requirements.'
        }
        $namespace = if ($document['metadata']['namespace']) { $document['metadata']['namespace'] } else { 'default' }
        $profile = New-AzureSampleInvocationProfile -Namespace $namespace -Embedding:$embedding
        $profiles["$namespace/$($profile.metadata.name)"] = $profile
        $spec['invocationProfileRef'] = @{ name = $profile.metadata.name; specDigest = (Get-AzureSampleInvocationProfileDigest -Spec $profile.spec) }
        $spec['invocationContract'] = if ($embedding) { 'openai-embedding-v1' } else { $Settings['MS_FOUNDRY_INVOCATION_CONTRACT'] }
        $spec['endpoint'] = if ($Settings['MS_FOUNDRY_INFERENCE_ENDPOINT']) {
            $Settings['MS_FOUNDRY_INFERENCE_ENDPOINT']
        } else {
            $Settings['MS_FOUNDRY_PROJECT_ENDPOINT']
        }
        $version = if ($embedding) { $Settings['MS_FOUNDRY_EMBEDDING_API_VERSION'] } else { $Settings['MS_FOUNDRY_API_VERSION'] }
        if ($version) {
            if (-not $spec['parameters']) { $spec['parameters'] = @{} }
            $spec['parameters']['apiVersion'] = $version
            $spec['parameters'].Remove('api-version')
        }
    }
    $rendered = @($profiles.Keys | Sort-Object | ForEach-Object { ConvertTo-AzureSampleYaml -Data $profiles[$_] })
    $rendered += @($documents | Where-Object { $_ } | ForEach-Object { ConvertTo-AzureSampleYaml -Data $_ })
    return $rendered -join "`n"
}

function Get-AzureSampleChatModelName {
    param([hashtable]$Settings = (Get-AzureSampleSettings))

    $name = $Settings['MS_FOUNDRY_MODEL']
    if (-not $name -or $name.Length -gt 253 -or @($name.Split('.') | Where-Object {
        $_.Length -gt 63 -or $_ -cnotmatch '^[a-z0-9](?:[-a-z0-9]*[a-z0-9])?$'
    }).Count -gt 0) {
        throw 'MS_FOUNDRY_MODEL must be a valid Kubernetes resource name so the sample Model and deployment names agree.'
    }
    return $name
}

function Set-AzureSampleChatModelReferences {
    param([object]$Value, [string]$ModelName)

    if ($Value -is [System.Collections.IDictionary]) {
        if ($Value['modelRef'] -is [System.Collections.IDictionary] -and $Value['modelRef']['name'] -eq 'gpt-6-luna') {
            $Value['modelRef']['name'] = $ModelName
        }
        if ($Value['kind'] -eq 'Model' -and $Value['name'] -eq 'gpt-6-luna') {
            $Value['name'] = $ModelName
        }
        foreach ($key in @($Value.Keys)) {
            Set-AzureSampleChatModelReferences -Value $Value[$key] -ModelName $ModelName
        }
    } elseif ($Value -is [System.Collections.IEnumerable] -and $Value -isnot [string]) {
        foreach ($item in $Value) {
            Set-AzureSampleChatModelReferences -Value $item -ModelName $ModelName
        }
    }
}

function New-AzureSampleInvocationProfile {
    param([string]$Namespace = 'default', [switch]$Embedding)

    $spec = if ($Embedding) {
        @{ operation = 'embedding' }
    } else {
        @{
            operation = 'chat'
            defaults = @{ maxCompletionTokens = 4096; reasoning = 'disabled' }
            limits = @{ maxCompletionTokens = 16384 }
            requirements = @{ toolCalling = 'required'; reasoning = 'disabled' }
            parameterHandling = @{ unknown = 'Reject'; unsupported = 'Reject' }
        }
    }
    @{
        apiVersion = 'kognition.dev/v1alpha1'
        kind = 'ModelInvocationProfile'
        metadata = @{ name = $(if ($Embedding) { 'sample-embedding-v1' } else { 'sample-chat-tools-v1' }); namespace = $Namespace }
        spec = $spec
    }
}

function Get-AzureSampleInvocationProfileDigest {
    param([Parameter(Mandatory)][System.Collections.IDictionary]$Spec)

    function ConvertTo-SortedSampleSpec($Value) {
        if ($Value -is [System.Collections.IDictionary]) {
            $result = [ordered]@{}
            foreach ($key in ($Value.Keys | Sort-Object -CaseSensitive)) {
                if ($Value[$key] -is [System.Collections.IDictionary] -and $Value[$key].Count -eq 0) { continue }
                $result[$key] = ConvertTo-SortedSampleSpec $Value[$key]
            }
            return $result
        }
        return $Value
    }
    $canonical = ConvertTo-SortedSampleSpec $Spec | ConvertTo-Json -Depth 20 -Compress
    $bytes = [Text.Encoding]::UTF8.GetBytes("kognition.model-invocation/v1`n$canonical")
    $algorithm = [Security.Cryptography.SHA256]::Create()
    try {
        return 'sha256:' + (($algorithm.ComputeHash($bytes) | ForEach-Object { $_.ToString('x2') }) -join '')
    } finally {
        $algorithm.Dispose()
    }
}

function ConvertTo-AzureSampleYaml {
    param([Parameter(Mandatory)][object]$Data)

    # JSON-compatible YAML preserves date-like strings. The document marker
    # keeps Kubernetes' decoder in YAML mode for multi-document streams.
    return "---`n" + (ConvertTo-Json -InputObject $Data -Depth 100)
}

function Wait-AzureSampleToolFixture {
    param([Parameter(Mandatory)][string]$Path)

    if ((Split-Path -Leaf $Path) -ne 'tool-sandbox.yaml') { return }
    $profile = Get-AzureSampleProfile
    if (-not $profile) { return }
    $namespace = Get-AzureSampleNamespace -Namespace 'samples-tool-sandbox' -Profile $profile
    $timeout = Get-AzureSampleReadinessTimeoutSeconds -Profile $profile
    & kubectl rollout status deployment/tool-sandbox -n $namespace "--timeout=${timeout}s"
    if ($LASTEXITCODE -ne 0) { throw 'Tool fixture did not become ready; refusing to proceed with governed samples.' }
}

function Invoke-AzureSampleApply {
    param([Parameter(Mandatory)][string]$Path)

    $manifest = Read-AzureSampleManifest -Path $Path
    if ([string]::IsNullOrWhiteSpace($manifest)) {
        $global:LASTEXITCODE = 0
        return
    }
    $manifest | & kubectl apply -f -
    if ($LASTEXITCODE -ne 0) { throw "Sample manifest apply failed: $Path" }
    Wait-AzureSampleToolFixture -Path $Path
}

function Invoke-AzureSampleDelete {
    param([Parameter(Mandatory)][string]$Path)

    $files = if (Test-Path -LiteralPath $Path -PathType Container) {
        Get-ChildItem -LiteralPath $Path -File -Filter '*.yaml' | Where-Object {
            $_.Name -notlike '*.template.yaml' -and (Select-String -LiteralPath $_.FullName -Pattern '^\s*kind\s*:' -Quiet)
        }
    } else {
        Get-Item -LiteralPath $Path
    }
    foreach ($file in $files) {
        $manifest = Read-AzureSampleManifest -Path $file.FullName
        if ([string]::IsNullOrWhiteSpace($manifest)) {
            $global:LASTEXITCODE = 0
            continue
        }
        $manifest | & kubectl delete -f - --ignore-not-found --wait=false
        if ($LASTEXITCODE -ne 0) { throw "Sample manifest deletion failed: $($file.FullName)" }
    }
}

function Get-AzureSampleQuotaHelmArguments {
    $profile = Get-AzureSampleProfile
    if (-not $profile) { return }
    foreach ($key in @('agents', 'tools', 'workflows')) { @('--set', "quota.hard.$key=$($profile['budgets'][$key])") }
    foreach ($key in @('maxInputTokens', 'maxOutputTokens')) { @('--set', "quota.tokenBudget.$key=$($profile['budgets'][$key])") }
    @('--set-string', 'quota.resetInterval=24h')
}

function Get-AzureSampleHelmArguments {
    param([hashtable]$Settings = (Get-AzureSampleSettings))

    if (-not $Settings['MS_FOUNDRY_PROJECT_ENDPOINT']) { return }
    if (-not $Settings['MS_FOUNDRY_INVOCATION_CONTRACT']) {
        throw 'Set MS_FOUNDRY_INVOCATION_CONTRACT before installing the Azure Helm sample.'
    }

    $endpoint = if ($Settings['MS_FOUNDRY_INFERENCE_ENDPOINT']) {
        $Settings['MS_FOUNDRY_INFERENCE_ENDPOINT']
    } else {
        $Settings['MS_FOUNDRY_PROJECT_ENDPOINT']
    }
    @('--set-string', "model.name=$(Get-AzureSampleChatModelName -Settings $Settings)",
        '--set-string', "model.modelID=$($Settings['MS_FOUNDRY_MODEL'])",
        '--set-string', "model.endpoint=$endpoint",
        '--set-string', "model.invocationContract=$($Settings['MS_FOUNDRY_INVOCATION_CONTRACT'])",
        '--set', 'invocationProfile.create=true',
        '--set-string', 'invocationProfile.name=sample-chat-tools-v1',
        '--set-string', "invocationProfile.specDigest=$(Get-AzureSampleInvocationProfileDigest -Spec (New-AzureSampleInvocationProfile).spec)",
        '--set-json', "invocationProfile.spec=$((New-AzureSampleInvocationProfile).spec | ConvertTo-Json -Depth 10 -Compress)")
    if ($Settings['MS_FOUNDRY_API_VERSION']) {
        @('--set-string', "model.apiVersion=$($Settings['MS_FOUNDRY_API_VERSION'])")
    }
}
