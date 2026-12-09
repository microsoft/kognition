// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"reflect"
	"testing"
)

func TestControllerUsernamesFromEnv(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		account   string
		want      []string
	}{
		{name: "the controller service account", namespace: "kognition-system", account: "kognition-controller", want: []string{"system:serviceaccount:kognition-system:kognition-controller"}},
		{name: "unset exempts nobody", namespace: "ns"},
		{name: "no namespace exempts nobody", account: "kognition-controller"},
		{name: "a qualified username is not accepted", namespace: "ns", account: "system:serviceaccount:other:x"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("KOGNITION_CONTROLLER_NAMESPACE", test.namespace)
			t.Setenv("KOGNITION_CONTROLLER_SERVICE_ACCOUNT", test.account)
			got := controllerUsernamesFromEnv()
			if len(got) != len(test.want) || (len(got) > 0 && !reflect.DeepEqual(got, test.want)) {
				t.Fatalf("usernames = %v, want %v", got, test.want)
			}
		})
	}
}

func TestActionServerTokenAudienceFromEnv(t *testing.T) {
	for name, test := range map[string]struct{ value, want string }{
		"the audience":              {"kognition-action-server.kognition-system", "kognition-action-server.kognition-system"},
		"unset":                     {"", ""},
		"padding is not accepted":   {" kognition-action-server", ""},
		"a space inside is refused": {"a b", ""},
		"a URL is refused (the API server's default is one)": {"https://kubernetes.default.svc.cluster.local", ""},
	} {
		t.Setenv("KOGNITION_ACTION_SERVER_TOKEN_AUDIENCE", test.value)
		if got := actionServerTokenAudienceFromEnv(); got != test.want {
			t.Errorf("%s: audience = %q, want %q", name, got, test.want)
		}
	}
}

func TestActionServerUsernameFromEnv(t *testing.T) {
	tests := []struct {
		name, namespace, account, want string
	}{
		{name: "the action server's account", namespace: "kognition-system", account: "kognition-action-server", want: "system:serviceaccount:kognition-system:kognition-action-server"},
		{name: "unset names no account, so nobody may set an owner", namespace: "ns"},
		{name: "no namespace names no account", account: "kognition-action-server"},
		{name: "a qualified username is not accepted", namespace: "ns", account: "system:serviceaccount:other:x"},
		{name: "a path is not accepted", namespace: "ns", account: "a/b"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("KOGNITION_CONTROLLER_NAMESPACE", test.namespace)
			t.Setenv("KOGNITION_ACTION_SERVER_SERVICE_ACCOUNT", test.account)
			if got := actionServerUsernameFromEnv(); got != test.want {
				t.Fatalf("username = %q, want %q", got, test.want)
			}
		})
	}
}

func TestSolutionTargetExemptUsernamesFromEnv(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		accounts  string
		want      []string
	}{
		{name: "intent gateway", namespace: "kognition-system", accounts: "kognition-intent-gateway", want: []string{"system:serviceaccount:kognition-system:kognition-intent-gateway"}},
		{name: "several with blanks", namespace: "ns", accounts: " a, ,b ", want: []string{"system:serviceaccount:ns:a", "system:serviceaccount:ns:b"}},
		{name: "unset exempts nobody", namespace: "ns", accounts: ""},
		{name: "no namespace exempts nobody", accounts: "a"},
		{name: "a qualified username is not accepted", namespace: "ns", accounts: "system:serviceaccount:other:a", want: nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("KOGNITION_CONTROLLER_NAMESPACE", test.namespace)
			t.Setenv("KOGNITION_SOLUTION_TARGET_EXEMPT_SERVICE_ACCOUNTS", test.accounts)
			got := solutionTargetExemptUsernamesFromEnv()
			if len(got) != len(test.want) || (len(got) > 0 && !reflect.DeepEqual(got, test.want)) {
				t.Fatalf("usernames = %v, want %v", got, test.want)
			}
		})
	}
}
