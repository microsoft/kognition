# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

#Requires -Version 7.0
# Names shared by the AKS runtime values, the provider adapter values and the
# provider certificate script, so the three cannot disagree.

function Get-KnowledgeProviderNames {
    param(
        [ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$Namespace = 'kognition-system',
        # The core release fullname (values fullnameOverride).
        [ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$Release = 'kognition',
        # The kognition-knowledge-pgvector chart release name.
        [ValidatePattern('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')][string]$ProviderRelease = 'kognition-knowledge'
    )
    $adapter = "$ProviderRelease-pgvector"
    $gateway = "$Release-knowledge-gateway"
    return @{
        Namespace = $Namespace
        Release = $Release
        ChartName = 'kognition'
        ProviderRelease = $ProviderRelease
        ProviderName = 'pgvector'
        AdapterService = $adapter
        AdapterHost = "$adapter.$Namespace.svc.cluster.local"
        AdapterPort = 9443
        AdapterTlsSecret = "$adapter-tls"
        GatewayService = $gateway
        GatewayHost = "$gateway.$Namespace.svc.cluster.local"
        ClientTlsSecret = "$Release-knowledge-client-tls"
        RuntimeTlsSecret = "$Release-knowledge-runtime-tls"
        CaSecret = "$Release-knowledge-ca"
        CaIssuer = "$Release-knowledge-ca"
        SelfSignedIssuer = "$Release-knowledge-selfsigned"
        ProviderPeerUri = 'spiffe://kognition.dev/knowledge-provider/pgvector'
        ClientPeerUri = 'spiffe://kognition.dev/core/knowledge'
    }
}
