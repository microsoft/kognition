# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

<#
.SYNOPSIS
Installs a SAMPLE PostgreSQL + pgvector database for the governed sample profile.

.DESCRIPTION
SAMPLE FIXTURE, NOT FOR PRODUCTION DATA. It is a single-replica database with a
small volume, a private fixture CA and generated credentials, so the pgvector-backed
sample KnowledgeBases can run without an external database. Kognition does not ship
a production database; use a managed PostgreSQL with the `vector` extension for real
data.

It creates, with TLS required and a least-privilege application role:
  * namespace kognition-sample-db (restricted Pod Security) running the database;
  * the reviewed schema for table sample_chunks (deploy/aks/fixtures/sample-knowledge-db/schema.sql);
  * Secret sample-db (username, password) and Secret sample-ca (ca.crt) in the
    workload namespace, matching the governed sample profile's knowledgeBackend.

Only the pgvector adapter can reach the database. Re-running keeps an existing
sample-db credential. The password is never printed.
#>
#Requires -Version 7.0
[CmdletBinding()]
param(
    [Parameter(Mandatory)][ValidateNotNullOrEmpty()][string]$Context,
    # Registry that holds the digest-pinned third-party mirrors (Sync-ThirdPartyImages.ps1).
    [Parameter(Mandatory)][ValidatePattern('^[a-z0-9.-]+(:\d+)?(/[a-z0-9._-]+)*$')][string]$ImageRegistry,
    [string]$Kubeconfig = '',
    [ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$AdapterNamespace = 'kognition-system',
    [ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$AdapterService = 'kognition-knowledge-pgvector',
    # The namespace whose pgvector-backed KnowledgeBases use the database.
    [ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$WorkloadNamespace = 'kognition-work',
    [ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$FixtureNamespace = 'kognition-sample-db',
    [string]$StorageClass = 'managed-csi',
    [ValidateRange(60, 1800)][int]$TimeoutSeconds = 300
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false

$name = 'sample-knowledge-db'
$database = 'sample_knowledge'
$table = 'sample_chunks'
$appRole = 'sample_app'
$image = "$ImageRegistry/third-party/pgvector@sha256:ccc6e83d6e35e931dc7c5def2022729d5a6c370318d099181995567ff1fb4d6b"
$serviceHost = "$name.$FixtureNamespace.svc.cluster.local"
$kubeArguments = @('--context', $Context)
if ($Kubeconfig) { $kubeArguments = @('--kubeconfig', $Kubeconfig) + $kubeArguments }
$labels = @{ 'app.kubernetes.io/name' = $name; 'app.kubernetes.io/part-of' = 'kognition-sample'; 'kognition.dev/sample-fixture' = 'true' }

$null = & kubectl @kubeArguments get crd certificates.cert-manager.io -o name 2>$null
if ($LASTEXITCODE -ne 0) { throw 'cert-manager is not installed in the selected cluster (certificates.cert-manager.io is missing). Install and verify it first.' }

$existing = & kubectl @kubeArguments --namespace $WorkloadNamespace get secret sample-db --ignore-not-found -o json 2>$null
if ($LASTEXITCODE -ne 0) { throw 'Cannot read Secret sample-db in the workload namespace.' }
$claim = & kubectl @kubeArguments --namespace $FixtureNamespace get pvc "data-$name-0" --ignore-not-found -o name 2>$null
if ($LASTEXITCODE -ne 0) { throw 'Cannot inspect the database storage; refusing to generate credentials.' }
$existingAuth = & kubectl @kubeArguments --namespace $FixtureNamespace get secret "$name-auth" --ignore-not-found -o json 2>$null
if ($LASTEXITCODE -ne 0) { throw "Cannot read Secret $name-auth in the fixture namespace." }

function Read-SecretValue($Json, [string]$Key, [string]$Failure) {
    try {
        $value = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String((($Json -join "`n") | ConvertFrom-Json -AsHashtable).data[$Key]))
        if ([string]::IsNullOrWhiteSpace($value)) { throw 'empty' }
        return $value
    } catch { throw $Failure }
}
function New-RandomPassword { -join (1..32 | ForEach-Object { ([char[]]'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789')[[Security.Cryptography.RandomNumberGenerator]::GetInt32(62)] }) }

$password = ''
$adminPassword = ''
if ($existing) {
    $password = Read-SecretValue $existing 'password' 'Existing sample-db has no usable password; refusing to replace it.'
} elseif ($claim) {
    throw "The database storage already exists but its credentials are missing. Restore Secret sample-db in $WorkloadNamespace or delete the fixture namespace $FixtureNamespace first."
} else {
    $password = New-RandomPassword
}
if ($claim) {
    # PostgreSQL applies POSTGRES_PASSWORD only when it first initialises the volume, so the stored value must be kept.
    if (-not $existingAuth) { throw "The database storage is initialised but its administrator credential (Secret $name-auth in $FixtureNamespace) is missing. Restore it or delete the fixture namespace $FixtureNamespace first." }
    $adminPassword = Read-SecretValue $existingAuth 'admin-password' "Secret $name-auth has no usable administrator password; refusing to replace it."
} else {
    $adminPassword = New-RandomPassword
}

$schema = Get-Content -Raw (Join-Path $PSScriptRoot 'fixtures/sample-knowledge-db/schema.sql')
$initScript = @'
#!/bin/sh
# Runs once, on first initialisation. The application password arrives in the
# environment, never in this file.
set -eu
psql -v ON_ERROR_STOP=1 -v app_password="$APP_PASSWORD" --username "$POSTGRES_USER" --dbname postgres <<'SQL'
CREATE ROLE sample_app LOGIN PASSWORD :'app_password' NOSUPERUSER NOCREATEDB NOCREATEROLE;
CREATE DATABASE sample_knowledge OWNER postgres;
REVOKE ALL ON DATABASE sample_knowledge FROM PUBLIC;
GRANT CONNECT ON DATABASE sample_knowledge TO sample_app;
SQL
psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname sample_knowledge <<'SQL'
CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public;
REVOKE ALL ON SCHEMA public FROM PUBLIC;
GRANT USAGE ON SCHEMA public TO sample_app;
\i /sample-schema/schema.sql
GRANT SELECT, INSERT, UPDATE, DELETE ON public.sample_chunks, public.kognition_knowledge_operations TO sample_app;
SQL
# Remote connections must use TLS; the loopback probe keeps working.
sed -i -E 's/^host[[:space:]]+all[[:space:]]+all[[:space:]]+all[[:space:]]+scram-sha-256$/hostssl all all all scram-sha-256/' "$PGDATA/pg_hba.conf"
grep -q '^hostssl' "$PGDATA/pg_hba.conf"
'@

function New-Meta([string]$ResourceName, [string]$ResourceNamespace, [hashtable]$Extra = @{}) {
    $meta = [ordered]@{ name = $ResourceName; namespace = $ResourceNamespace; labels = $labels }
    foreach ($key in $Extra.Keys) { $meta[$key] = $Extra[$key] }
    return $meta
}
function New-Issuer([string]$IssuerName, $Spec) {
    return [ordered]@{ apiVersion = 'cert-manager.io/v1'; kind = 'Issuer'; metadata = (New-Meta $IssuerName $FixtureNamespace); spec = $Spec }
}
$caIssuerRef = [ordered]@{ name = "$name-ca"; kind = 'Issuer'; group = 'cert-manager.io' }
$podSecurity = [ordered]@{ runAsNonRoot = $true; runAsUser = 999; runAsGroup = 999; fsGroup = 999; seccompProfile = [ordered]@{ type = 'RuntimeDefault' } }

$fixture = @(
    [ordered]@{
        apiVersion = 'v1'; kind = 'Namespace'
        metadata = [ordered]@{
            name = $FixtureNamespace
            labels = ($labels + @{ 'pod-security.kubernetes.io/enforce' = 'restricted' })
            annotations = @{ 'kognition.dev/note' = 'Sample database fixture. Not for production data.' }
        }
    }
    (New-Issuer "$name-selfsigned" ([ordered]@{ selfSigned = [ordered]@{} }))
    [ordered]@{
        apiVersion = 'cert-manager.io/v1'; kind = 'Certificate'; metadata = (New-Meta "$name-ca" $FixtureNamespace)
        spec = [ordered]@{
            isCA = $true; commonName = 'Kognition sample database CA'; secretName = "$name-ca"; duration = '8760h'; renewBefore = '720h'
            privateKey = [ordered]@{ algorithm = 'ECDSA'; size = 256 }
            issuerRef = [ordered]@{ name = "$name-selfsigned"; kind = 'Issuer'; group = 'cert-manager.io' }
        }
    }
    (New-Issuer "$name-ca" ([ordered]@{ ca = [ordered]@{ secretName = "$name-ca" } }))
    [ordered]@{
        apiVersion = 'cert-manager.io/v1'; kind = 'Certificate'; metadata = (New-Meta "$name-tls" $FixtureNamespace)
        spec = [ordered]@{
            secretName = "$name-tls"; duration = '2160h'; renewBefore = '360h'
            dnsNames = @($name, "$name.$FixtureNamespace.svc", $serviceHost)
            usages = @('server auth', 'digital signature')
            privateKey = [ordered]@{ algorithm = 'ECDSA'; size = 256; rotationPolicy = 'Always' }
            issuerRef = $caIssuerRef
        }
    }
    [ordered]@{
        apiVersion = 'v1'; kind = 'Secret'; type = 'Opaque'; metadata = (New-Meta "$name-auth" $FixtureNamespace)
        stringData = [ordered]@{ 'admin-password' = $adminPassword; 'app-password' = $password }
    }
    [ordered]@{
        apiVersion = 'v1'; kind = 'ConfigMap'; metadata = (New-Meta "$name-init" $FixtureNamespace)
        data = [ordered]@{ '10-sample.sh' = ($initScript -replace "`r", ''); 'schema.sql' = ($schema -replace "`r", '') }
    }
    [ordered]@{
        apiVersion = 'apps/v1'; kind = 'StatefulSet'; metadata = (New-Meta $name $FixtureNamespace)
        spec = [ordered]@{
            serviceName = $name; replicas = 1
            selector = [ordered]@{ matchLabels = [ordered]@{ 'app.kubernetes.io/name' = $name } }
            template = [ordered]@{
                metadata = [ordered]@{ labels = $labels }
                spec = [ordered]@{
                    automountServiceAccountToken = $false
                    securityContext = $podSecurity
                    containers = @([ordered]@{
                        name = 'postgres'; image = $image; imagePullPolicy = 'IfNotPresent'
                        args = @('-c', 'ssl=on', '-c', 'ssl_cert_file=/var/run/tls/tls.crt', '-c', 'ssl_key_file=/var/run/tls/tls.key', '-c', 'ssl_min_protocol_version=TLSv1.2')
                        env = @(
                            [ordered]@{ name = 'POSTGRES_USER'; value = 'postgres' }
                            [ordered]@{ name = 'PGDATA'; value = '/var/lib/postgresql/data/pgdata' }
                            [ordered]@{ name = 'POSTGRES_PASSWORD'; valueFrom = [ordered]@{ secretKeyRef = [ordered]@{ name = "$name-auth"; key = 'admin-password' } } }
                            [ordered]@{ name = 'APP_PASSWORD'; valueFrom = [ordered]@{ secretKeyRef = [ordered]@{ name = "$name-auth"; key = 'app-password' } } }
                        )
                        ports = @([ordered]@{ name = 'postgres'; containerPort = 5432 })
                        readinessProbe = [ordered]@{ exec = [ordered]@{ command = @('pg_isready', '-h', '127.0.0.1', '-U', 'postgres') }; periodSeconds = 5 }
                        securityContext = [ordered]@{ allowPrivilegeEscalation = $false; capabilities = [ordered]@{ drop = @('ALL') } }
                        resources = [ordered]@{ requests = [ordered]@{ cpu = '100m'; memory = '256Mi' }; limits = [ordered]@{ cpu = '1'; memory = '1Gi' } }
                        volumeMounts = @(
                            [ordered]@{ name = 'data'; mountPath = '/var/lib/postgresql/data' }
                            [ordered]@{ name = 'tls'; mountPath = '/var/run/tls'; readOnly = $true }
                            [ordered]@{ name = 'init'; mountPath = '/docker-entrypoint-initdb.d'; readOnly = $true }
                            [ordered]@{ name = 'schema'; mountPath = '/sample-schema'; readOnly = $true }
                        )
                    })
                    volumes = @(
                        [ordered]@{ name = 'tls'; secret = [ordered]@{ secretName = "$name-tls"; defaultMode = 416 } }
                        # The image runs every file in /docker-entrypoint-initdb.d, so the schema lives elsewhere.
                        [ordered]@{ name = 'init'; configMap = [ordered]@{ name = "$name-init"; defaultMode = 365; items = @([ordered]@{ key = '10-sample.sh'; path = '10-sample.sh' }) } }
                        [ordered]@{ name = 'schema'; configMap = [ordered]@{ name = "$name-init"; defaultMode = 292; items = @([ordered]@{ key = 'schema.sql'; path = 'schema.sql' }) } }
                    )
                }
            }
            volumeClaimTemplates = @([ordered]@{
                metadata = [ordered]@{ name = 'data' }
                spec = [ordered]@{ accessModes = @('ReadWriteOnce'); storageClassName = $StorageClass; resources = [ordered]@{ requests = [ordered]@{ storage = '2Gi' } } }
            })
        }
    }
    [ordered]@{
        apiVersion = 'v1'; kind = 'Service'; metadata = (New-Meta $name $FixtureNamespace)
        spec = [ordered]@{ selector = [ordered]@{ 'app.kubernetes.io/name' = $name }; ports = @([ordered]@{ name = 'postgres'; port = 5432; targetPort = 'postgres' }) }
    }
    [ordered]@{
        apiVersion = 'networking.k8s.io/v1'; kind = 'NetworkPolicy'; metadata = (New-Meta $name $FixtureNamespace)
        spec = [ordered]@{
            podSelector = [ordered]@{ matchLabels = [ordered]@{ 'app.kubernetes.io/name' = $name } }
            policyTypes = @('Ingress')
            ingress = @([ordered]@{
                from = @([ordered]@{
                    namespaceSelector = [ordered]@{ matchLabels = [ordered]@{ 'kubernetes.io/metadata.name' = $AdapterNamespace } }
                    podSelector = [ordered]@{ matchLabels = [ordered]@{ 'app.kubernetes.io/name' = $AdapterService } }
                })
                ports = @([ordered]@{ protocol = 'TCP'; port = 5432 })
            })
        }
    }
)

function Invoke-Apply($Items) {
    $manifest = [ordered]@{ apiVersion = 'v1'; kind = 'List'; items = @($Items) } | ConvertTo-Json -Depth 20
    $null = $manifest | & kubectl @kubeArguments apply -f - -o name
    if ($LASTEXITCODE -ne 0) { throw 'Applying the sample database resources failed.' }
}

Write-Host 'Installing the SAMPLE knowledge database (not for production data).'
Invoke-Apply $fixture
foreach ($certificate in @("$name-ca", "$name-tls")) {
    $null = & kubectl @kubeArguments --namespace $FixtureNamespace wait --for=condition=Ready "certificate/$certificate" "--timeout=${TimeoutSeconds}s"
    if ($LASTEXITCODE -ne 0) { throw "Certificate $certificate did not become ready within ${TimeoutSeconds}s." }
}
$null = & kubectl @kubeArguments --namespace $FixtureNamespace rollout status "statefulset/$name" "--timeout=${TimeoutSeconds}s"
if ($LASTEXITCODE -ne 0) { throw "The sample database did not become ready within ${TimeoutSeconds}s. Inspect: kubectl --namespace $FixtureNamespace describe pod ${name}-0" }

$encodedCa = & kubectl @kubeArguments --namespace $FixtureNamespace get secret "$name-ca" -o 'jsonpath={.data.ca\.crt}'
if ($LASTEXITCODE -ne 0 -or -not $encodedCa) { throw 'Cannot read the fixture CA certificate.' }
$caCertificate = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String(($encodedCa -join '')))
$secretMeta = { param($secretName) [ordered]@{ name = $secretName; namespace = $WorkloadNamespace; labels = $labels } }
Invoke-Apply @(
    [ordered]@{ apiVersion = 'v1'; kind = 'Secret'; type = 'Opaque'; metadata = (& $secretMeta 'sample-db'); stringData = [ordered]@{ username = $appRole; password = $password } }
    [ordered]@{ apiVersion = 'v1'; kind = 'Secret'; type = 'Opaque'; metadata = (& $secretMeta 'sample-ca'); stringData = [ordered]@{ 'ca.crt' = $caCertificate } }
)
Write-Host "Sample database ready at ${serviceHost}:5432. Secrets sample-db and sample-ca are in namespace $WorkloadNamespace."

[pscustomobject]@{
    Host = $serviceHost
    Port = 5432
    Database = $database
    Table = $table
    Namespace = $FixtureNamespace
    DatabasePodSelector = @{ 'app.kubernetes.io/name' = $name }
    CredentialsSecret = 'sample-db'
    CaSecret = 'sample-ca'
}
