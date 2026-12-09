// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

package webhook

import (
	"context"
	"net/http"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
)

// The delegated endpoints rest on three behaviours of a real kube-apiserver that a fake cannot
// show: TokenReview, asked for an audience, refuses a token minted for another one; it reports the
// audience it matched; and a token bound to a pod carries the pod's name and UID, where one bound
// to nothing or to a Secret does not. This mints real tokens and asks a real API server.
func TestDelegatedApprovalAuthenticationAgainstARealAPIServer(t *testing.T) {
	ctx := context.Background()
	kube := envState.kube
	const namespace = "default"
	audience := "kognition.dev/envtest-action-server"

	account := func(name string) *corev1.ServiceAccount {
		t.Helper()
		created, err := kube.CoreV1().ServiceAccounts(namespace).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = kube.CoreV1().ServiceAccounts(namespace).Delete(context.Background(), name, metav1.DeleteOptions{})
		})
		return created
	}
	server, other := account("delegated-action-server"), account("delegated-other")
	pod, err := kube.CoreV1().Pods(namespace).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "delegated-action-server-0"},
		Spec:       corev1.PodSpec{ServiceAccountName: server.Name, Containers: []corev1.Container{{Name: "server", Image: "registry.k8s.io/pause:3.9"}}},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = kube.CoreV1().Pods(namespace).Delete(context.Background(), pod.Name, metav1.DeleteOptions{})
	})
	secret, err := kube.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "delegated-bound-secret"}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = kube.CoreV1().Secrets(namespace).Delete(context.Background(), secret.Name, metav1.DeleteOptions{})
	})

	expiration := int64(600)
	mint := func(serviceAccount string, audiences []string, bound *authenticationv1.BoundObjectReference) string {
		t.Helper()
		response, err := kube.CoreV1().ServiceAccounts(namespace).CreateToken(ctx, serviceAccount, &authenticationv1.TokenRequest{
			Spec: authenticationv1.TokenRequestSpec{Audiences: audiences, ExpirationSeconds: &expiration, BoundObjectRef: bound},
		}, metav1.CreateOptions{})
		if err != nil || response.Status.Token == "" {
			t.Fatalf("mint a token for %s: %v", serviceAccount, err)
		}
		return response.Status.Token
	}
	boundToPod := &authenticationv1.BoundObjectReference{APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID}
	boundToSecret := &authenticationv1.BoundObjectReference{APIVersion: "v1", Kind: "Secret", Name: secret.Name, UID: secret.UID}

	config := DelegatedApprovalConfig{Username: "system:serviceaccount:" + namespace + ":" + server.Name, Audience: audience}
	decisions := &recordingRuntimeApprovalDecisionStore{result: api.RuntimeApproval{Status: api.RuntimeApprovalStatus{DecisionState: api.RuntimeApprovalDecisionApproved}}}
	handler := NewDelegatedRuntimeApprovalDecisionHandler(config, kube.AuthenticationV1().TokenReviews(),
		&recordingSubjectAccessReviewer{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}}, decisions)

	for name, test := range map[string]struct {
		token string
		want  int
	}{
		"the server's token: its own audience, bound to its pod": {mint(server.Name, []string{audience}, boundToPod), http.StatusOK},
		"the default audience, bound to its pod":                 {mint(server.Name, nil, boundToPod), http.StatusUnauthorized},
		"another audience, bound to its pod":                     {mint(server.Name, []string{"https://other.example"}, boundToPod), http.StatusUnauthorized},
		"its own audience, bound to nothing":                     {mint(server.Name, []string{audience}, nil), http.StatusUnauthorized},
		"its own audience, bound to a Secret":                    {mint(server.Name, []string{audience}, boundToSecret), http.StatusUnauthorized},
		"another account, its own audience":                      {mint(other.Name, []string{audience}, nil), http.StatusForbidden},
		"not a token":                                            {"not-a-token", http.StatusUnauthorized},
	} {
		decisions.calls = 0
		response := serveDelegated(t, handler, DelegatedRuntimeApprovalDecisionPath, "", "Bearer "+test.token, delegatedDecisionBody(attestedPerson("alice"), "inv-1", 7))
		if response.Code != test.want {
			t.Errorf("%s: status = %d, want %d: %s", name, response.Code, test.want, response.Body.String())
		}
		if test.want != http.StatusOK && decisions.calls != 0 {
			t.Errorf("%s: a refused caller reached the store", name)
		}
	}

	// The API server's own audience is an ordinary name here (it is whatever the cluster configured),
	// so a configuration that used it as the server's audience would pass any name check. The token
	// then is the account's ordinary API credential, correct in every other way (right account, bound
	// to its pod, right audience), and must still be refused, because the API server accepts it too.
	const apiAudience = "kognition.dev/envtest-api"
	overlapping := NewDelegatedRuntimeApprovalDecisionHandler(DelegatedApprovalConfig{Username: config.Username, Audience: apiAudience}, kube.AuthenticationV1().TokenReviews(),
		&recordingSubjectAccessReviewer{response: &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}}, decisions)
	decisions.calls = 0
	response := serveDelegated(t, overlapping, DelegatedRuntimeApprovalDecisionPath, "", "Bearer "+mint(server.Name, []string{apiAudience}, boundToPod), delegatedDecisionBody(attestedPerson("alice"), "inv-1", 7))
	if response.Code != http.StatusUnauthorized || decisions.calls != 0 {
		t.Errorf("a token that is also an API credential: status = %d, store calls = %d, want 401 and none: %s", response.Code, decisions.calls, response.Body.String())
	}
}
