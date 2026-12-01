// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package kindaccess

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

const chartNamespace = "kognition-system"

// controllerUsername is the identity the chart tells the webhook to treat as the
// controller: the webhook Deployment's own settings, not a name the test assumes.
func controllerUsername(t *testing.T) string {
	t.Helper()
	ctx := testContext(t)
	deployments, err := s.kube.AppsV1().Deployments(chartNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=resource-webhooks"})
	if err != nil {
		t.Fatal(err)
	}
	if len(deployments.Items) != 1 {
		t.Fatalf("found %d resource-webhooks Deployments in %s, want 1", len(deployments.Items), chartNamespace)
	}
	var namespace, account string
	for _, container := range deployments.Items[0].Spec.Template.Spec.Containers {
		for _, variable := range container.Env {
			switch variable.Name {
			case "KOGNITION_CONTROLLER_NAMESPACE":
				namespace = variable.Value
			case "KOGNITION_CONTROLLER_SERVICE_ACCOUNT":
				account = variable.Value
			}
		}
	}
	if namespace == "" || account == "" {
		t.Fatalf("the webhook Deployment does not set the controller identity (namespace %q, service account %q)", namespace, account)
	}
	return fmt.Sprintf("system:serviceaccount:%s:%s", namespace, account)
}

// asUsername returns a client the API server authenticates as the given username,
// so the webhook sees exactly that identity. The system:masters group only bypasses
// RBAC, which the controller's ClusterRole does not grant until the controller is
// activated; what is under test here is the admission decision.
func asUsername(t *testing.T, username string) dynamic.Interface {
	t.Helper()
	cfg := rest.CopyConfig(s.admin)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: username, Groups: []string{"system:masters"}}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// The review's expiry and its TTL denial are the platform's own record, so the
// deployed webhook accepts them from the controller's identity alone. The real
// controller is not running in this tier (the chart scales it to zero until it is
// activated), so the test speaks as the identity the chart configures; the real API
// server and the real deployed webhook decide. Everyone else, a person or any other
// ServiceAccount, is refused.
func TestAutonomyReviewExpiryAndTTLDenialAreControllerOnlyOnTheDeployedWebhook(t *testing.T) {
	withWebhook(t)
	controllerName := controllerUsername(t)
	controller := asUsername(t, controllerName)
	others := map[string]dynamic.Interface{
		"another ServiceAccount": asUsername(t, "system:serviceaccount:"+identityNS+":e2e-not-the-controller"),
		"a ServiceAccount named like the controller in another namespace": asUsername(t, "system:serviceaccount:"+identityNS+":"+controllerName[strings.LastIndex(controllerName, ":")+1:]),
		"a person": asUsername(t, "e2e-person"),
	}

	timestamp := time.Now().UTC().Format(time.RFC3339)
	expiry := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	newReview := func(t *testing.T, name string) {
		t.Helper()
		reviews := s.dyn.Resource(kognitionResource("autonomyreviews")).Namespace(nsA)
		if err := retryThroughWebhookOutage(func(ctx context.Context) error {
			_, err := reviews.Create(ctx, newObject("AutonomyReview", name, map[string]any{
				"agentRef": map[string]any{"name": "agent"}, "actionDescription": "who may write platform-owned status",
			}), metav1.CreateOptions{})
			return err
		}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reviews.Delete(context.Background(), name, metav1.DeleteOptions{}) })
	}
	// writeStatus reads the review and writes the status fields as the given client.
	writeStatus := func(client dynamic.Interface, name string, fields map[string]string) error {
		reviews := client.Resource(kognitionResource("autonomyreviews")).Namespace(nsA)
		return retryThroughWebhookOutage(func(ctx context.Context) error {
			review, err := reviews.Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			for key, value := range fields {
				if err := unstructured.SetNestedField(review.Object, value, "status", key); err != nil {
					return err
				}
			}
			_, err = reviews.UpdateStatus(ctx, review, metav1.UpdateOptions{})
			return err
		})
	}
	stored := func(t *testing.T, name, field string) string {
		t.Helper()
		ctx := testContext(t)
		review, err := s.dyn.Resource(kognitionResource("autonomyreviews")).Namespace(nsA).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		value, _, _ := unstructured.NestedString(review.Object, "status", field)
		return value
	}
	initialize := map[string]string{"decision": "Pending", "expiresAt": expiry}
	ttlDenial := map[string]string{"decision": "Denied", "decidedBy": "system/ttl", "reason": "TTL expired", "decidedAt": timestamp}

	t.Run("the expiry", func(t *testing.T) {
		const name = "e2e-expiry-owner"
		newReview(t, name)
		for who, client := range others {
			expectWebhookDenial(t, "an expiry set by "+who, writeStatus(client, name, initialize), "only the controller may initialize status.expiresAt")
		}
		if got := stored(t, name, "expiresAt"); got != "" {
			t.Fatalf("a refused write left status.expiresAt = %q", got)
		}
		expectAdmitted(t, "an expiry set by the controller", writeStatus(controller, name, initialize))
		if got := stored(t, name, "expiresAt"); got != expiry {
			t.Fatalf("status.expiresAt = %q, want %q", got, expiry)
		}
		expectWebhookDenial(t, "an expiry moved by the controller", writeStatus(controller, name, map[string]string{"expiresAt": time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339)}), "immutable after initialization")
	})

	t.Run("the TTL denial", func(t *testing.T) {
		const name = "e2e-ttl-owner"
		newReview(t, name)
		expectAdmitted(t, "an expiry set by the controller", writeStatus(controller, name, initialize))
		for who, client := range others {
			expectWebhookDenial(t, "a TTL denial from "+who, writeStatus(client, name, ttlDenial), "only the controller may apply a TTL denial")
		}
		if got := stored(t, name, "decision"); got != "Pending" {
			t.Fatalf("a refused write left status.decision = %q", got)
		}
		expectAdmitted(t, "a TTL denial from the controller", writeStatus(controller, name, ttlDenial))
		if decision, by, reason := stored(t, name, "decision"), stored(t, name, "decidedBy"), stored(t, name, "reason"); decision != "Denied" || by != "system/ttl" || reason != "TTL expired" {
			t.Fatalf("stored decision = %q by %q (%q), want Denied by system/ttl (TTL expired)", decision, by, reason)
		}
		expectWebhookDenial(t, "a decision after the TTL denial", writeStatus(others["a person"], name, map[string]string{"decision": "Approved", "decidedBy": "e2e-person", "decidedAt": timestamp}), "cannot transition again")
	})
}
