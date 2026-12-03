// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// errNoKubeClient is returned when a request has no Kubernetes client to use. In a
// hosted Studio that means the request carried no signed-in person's credential, and
// it must fail rather than use any other identity (ADR-0032, decision 4).
var errNoKubeClient = errors.New("kube client not initialized")

// kubeClients are the Kubernetes clients one request uses. A local CLI or Studio uses
// the process's own, built from the caller's kubeconfig. A hosted Studio builds a set
// per request from the signed-in person's token and never builds the process's own.
type kubeClients struct {
	dyn  dynamic.Interface
	core kubernetes.Interface
	rest *rest.Config
}

type kubeClientsKey struct{}

// hostedStudio is set once, before the server starts, when this process serves a
// hosted Studio. From then on a request without its own clients cannot fall back to
// the process's.
var hostedStudio bool

func withKubeClients(ctx context.Context, clients *kubeClients) context.Context {
	return context.WithValue(ctx, kubeClientsKey{}, clients)
}

func requestKubeClients(ctx context.Context) (*kubeClients, bool) {
	clients, ok := ctx.Value(kubeClientsKey{}).(*kubeClients)
	return clients, ok && clients != nil
}

func kubeDyn(ctx context.Context) dynamic.Interface {
	if clients, ok := requestKubeClients(ctx); ok {
		return clients.dyn
	}
	if hostedStudio {
		return nil
	}
	return k8sDynClient
}

func kubeCore(ctx context.Context) kubernetes.Interface {
	if clients, ok := requestKubeClients(ctx); ok {
		return clients.core
	}
	if hostedStudio {
		return nil
	}
	return k8sCoreClient
}

func kubeREST(ctx context.Context) *rest.Config {
	if clients, ok := requestKubeClients(ctx); ok {
		return clients.rest
	}
	if hostedStudio {
		return nil
	}
	return k8sRESTConfig
}

// hostedDiscovery caches which Kognition resources the cluster serves, for hosted
// requests. The answer describes the cluster, not a person, so it is shared. Only a
// success is cached: one person's failed discovery must not become everyone's.
var hostedDiscovery struct {
	sync.Mutex
	at     time.Time
	plural map[string]bool
	scope  map[string]bool
}

const hostedDiscoveryTTL = 5 * time.Minute

func resetHostedDiscovery() {
	hostedDiscovery.Lock()
	defer hostedDiscovery.Unlock()
	hostedDiscovery.at, hostedDiscovery.plural, hostedDiscovery.scope = time.Time{}, nil, nil
}

func hostedAvailableKognitionResources(ctx context.Context, now time.Time) (map[string]bool, map[string]bool, error) {
	hostedDiscovery.Lock()
	defer hostedDiscovery.Unlock()
	if hostedDiscovery.plural != nil && now.Sub(hostedDiscovery.at) < hostedDiscoveryTTL {
		return hostedDiscovery.plural, hostedDiscovery.scope, nil
	}
	config := kubeREST(ctx)
	if config == nil {
		return nil, nil, errNoKubeClient
	}
	client, err := discovery.NewDiscoveryClientForConfig(config)
	if err != nil {
		return nil, nil, err
	}
	list, err := client.ServerResourcesForGroupVersion(kognitionGV.String())
	if err != nil {
		return nil, nil, err
	}
	plural, scope := map[string]bool{}, map[string]bool{}
	for _, resource := range list.APIResources {
		if strings.Contains(resource.Name, "/") {
			continue
		}
		plural[resource.Name] = true
		scope[resource.Name] = resource.Namespaced
	}
	hostedDiscovery.at, hostedDiscovery.plural, hostedDiscovery.scope = now, plural, scope
	return plural, scope, nil
}
