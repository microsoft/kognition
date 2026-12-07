// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package aggregation

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

var resourceForKind = map[string]schema.GroupVersionResource{
	"APIService":         {Group: "apiregistration.k8s.io", Version: "v1", Resource: "apiservices"},
	"RoleBinding":        {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
	"ClusterRoleBinding": {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"},
}

type kubeCluster struct {
	core    kubernetes.Interface
	dynamic dynamic.Interface
}

// NewCluster returns a Cluster backed by a real API server. The caller supplies the
// connection, so the preflight never relies on a global kubeconfig or context.
func NewCluster(config *rest.Config) (Cluster, error) {
	core, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	return newKubeCluster(core, dyn), nil
}

func newKubeCluster(core kubernetes.Interface, dyn dynamic.Interface) *kubeCluster {
	return &kubeCluster{core: core, dynamic: dyn}
}

func (c *kubeCluster) ServerVersion(context.Context) (string, error) {
	version, err := c.core.Discovery().ServerVersion()
	if err != nil {
		return "", err
	}
	return version.GitVersion, nil
}

func (c *kubeCluster) AuthenticationConfigMap(ctx context.Context) (map[string]string, error) {
	configMap, err := c.core.CoreV1().ConfigMaps("kube-system").Get(ctx, "extension-apiserver-authentication", metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return configMap.Data, nil
}

// DryRunCreate is the only write the preflight can issue, and it is always a server-side dry-run.
func (c *kubeCluster) DryRunCreate(ctx context.Context, object *unstructured.Unstructured) error {
	resource, known := resourceForKind[object.GetKind()]
	if !known {
		return nil
	}
	options := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	if namespace := object.GetNamespace(); namespace != "" {
		_, err := c.dynamic.Resource(resource).Namespace(namespace).Create(ctx, object, options)
		return err
	}
	_, err := c.dynamic.Resource(resource).Create(ctx, object, options)
	return err
}

func (c *kubeCluster) NodeProviderIDs(ctx context.Context) ([]string, error) {
	nodes, err := c.core.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: 20})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(nodes.Items))
	for _, node := range nodes.Items {
		ids = append(ids, node.Spec.ProviderID)
	}
	return ids, nil
}
