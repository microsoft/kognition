// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

//go:build integration

package accesscontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const platformBindingLabel = "kognition.dev/platform-binding"

func addUserInGroups(t *testing.T, name string, groups ...string) *principal {
	t.Helper()
	user, err := h.env.AddUser(envtest.User{Name: name, Groups: groups}, h.admin)
	if err != nil {
		t.Fatal(err)
	}
	cfg := rest.CopyConfig(user.Config())
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	p := &principal{name: name, kube: kube, dyn: dyn}
	h.users[name] = p
	return p
}

// installBindingProtection renders the policy exactly as an operator's helm install
// would and installs it, removing it when the test ends.
func installBindingProtection(t *testing.T, extra ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	args := append([]string{"template", "protect-test", chartPath, "--namespace", "control", "--kube-version", "1.30.3",
		"--set", "mode=kubernetes", "--set", "networkPolicy.kubeletProbeIngressCIDRs[0]=172.16.0.0/12",
		"--set", "rbac.humanRoles.protectPlatformBindings.enabled=true", "--show-only", "templates/protect-platform-bindings.yaml"}, extra...)
	output, err := exec.CommandContext(ctx, "helm", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("render the policy: %v: %s", err, output)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(output), 4096)
	installed := 0
	for {
		var document runtime.RawExtension
		if err := decoder.Decode(&document); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if len(document.Raw) == 0 {
			continue
		}
		var meta struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(document.Raw, &meta); err != nil {
			t.Fatal(err)
		}
		admission := h.kube.AdmissionregistrationV1()
		switch meta.Kind {
		case "ValidatingAdmissionPolicy":
			var policy admissionregistrationv1.ValidatingAdmissionPolicy
			if err := json.Unmarshal(document.Raw, &policy); err != nil {
				t.Fatal(err)
			}
			if _, err := admission.ValidatingAdmissionPolicies().Create(ctx, &policy, metav1.CreateOptions{}); err != nil {
				t.Fatalf("install the policy: %v", err)
			}
			t.Cleanup(func() {
				_ = admission.ValidatingAdmissionPolicies().Delete(context.Background(), policy.Name, metav1.DeleteOptions{})
			})
			installed++
		case "ValidatingAdmissionPolicyBinding":
			var binding admissionregistrationv1.ValidatingAdmissionPolicyBinding
			if err := json.Unmarshal(document.Raw, &binding); err != nil {
				t.Fatal(err)
			}
			if _, err := admission.ValidatingAdmissionPolicyBindings().Create(ctx, &binding, metav1.CreateOptions{}); err != nil {
				t.Fatalf("install the policy binding: %v", err)
			}
			t.Cleanup(func() {
				_ = admission.ValidatingAdmissionPolicyBindings().Delete(context.Background(), binding.Name, metav1.DeleteOptions{})
			})
			installed++
		}
	}
	if installed != 2 {
		t.Fatalf("the chart rendered %d policy objects, want a policy and a binding", installed)
	}
}

func viewerBinding(name string, labeled bool) *rbacv1.RoleBinding {
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: nsA},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "kognition-viewer"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: "someone"}},
	}
	if labeled {
		binding.Labels = map[string]string{platformBindingLabel: "true"}
	}
	return binding
}

// waitForProtection blocks until the API server enforces the installed policy,
// which it compiles asynchronously (and, when a test replaces a policy of the same
// name, may still be the previous one): an unlisted identity must be denied and the
// listed identity must be allowed, on a labeled sentinel.
func waitForProtection(t *testing.T, unlisted, listed *principal) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(45 * time.Second)
	for {
		if _, err := h.kube.RbacV1().RoleBindings(nsA).Create(ctx, viewerBinding("sentinel", true), metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		denied := unlisted.kube.RbacV1().RoleBindings(nsA).Delete(ctx, "sentinel", metav1.DeleteOptions{})
		if isProtected(denied) {
			if err := listed.kube.RbacV1().RoleBindings(nsA).Delete(ctx, "sentinel", metav1.DeleteOptions{}); err == nil {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the policy was never enforced as installed, last answer for the unlisted identity: %v", denied)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func isProtected(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "platform binding")
}

// allowRoleBindingChanges gives a user plain RBAC rights over RoleBindings in team-a,
// so that only the policy can decide the outcome of their requests.
func allowRoleBindingChanges(t *testing.T, user string) {
	t.Helper()
	ctx := context.Background()
	role, err := h.kube.RbacV1().Roles(nsA).Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "rb-" + user},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"rolebindings"}, Verbs: []string{"get", "update", "patch", "delete"}},
			// Kubernetes checks escalation when a binding changes, so the user needs bind too.
			{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterroles"}, Verbs: []string{"bind"}, ResourceNames: []string{"kognition-viewer"}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.kube.RbacV1().RoleBindings(nsA).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "rb-" + user},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: user}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitForAuthorization(t, user, authorizationv1.ResourceAttributes{Namespace: nsA, Group: rbacv1.GroupName, Resource: "rolebindings", Verb: "delete", Name: "x"}, true)
}

func TestPlatformBindingProtectionOnARealAPIServer(t *testing.T) {
	ctx := context.Background()
	accessAdmin := h.users[userFor("kognition-access-admin")]
	platformAdmin := addUserInGroups(t, "user-platform-admin", "platform-admins")
	allowRoleBindingChanges(t, platformAdmin.name)
	installBindingProtection(t, "--set-json", `rbac.humanRoles.protectPlatformBindings.allowedGroups=["platform-admins"]`)
	waitForProtection(t, accessAdmin, platformAdmin)

	remove := func(client kubernetes.Interface, name string) error {
		return client.RbacV1().RoleBindings(nsA).Delete(ctx, name, metav1.DeleteOptions{})
	}
	annotate := func(client kubernetes.Interface, name string) error {
		patch := []byte(`{"metadata":{"annotations":{"example.com/note":"edited"}}}`)
		_, err := client.RbacV1().RoleBindings(nsA).Patch(ctx, name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
		return err
	}
	retarget := func(client kubernetes.Interface, name string) error {
		patch := []byte(`{"subjects":[{"apiGroup":"rbac.authorization.k8s.io","kind":"User","name":"intruder"}]}`)
		_, err := client.RbacV1().RoleBindings(nsA).Patch(ctx, name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
		return err
	}
	unlabel := func(client kubernetes.Interface, name string) error {
		patch := []byte(`{"metadata":{"labels":{"` + platformBindingLabel + `":null}}}`)
		_, err := client.RbacV1().RoleBindings(nsA).Patch(ctx, name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
		return err
	}
	create := func(t *testing.T, name string, labeled bool) {
		t.Helper()
		if _, err := h.kube.RbacV1().RoleBindings(nsA).Create(ctx, viewerBinding(name, labeled), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("access-admin cannot delete, edit or unlabel a protected binding", func(t *testing.T) {
		create(t, "protected-1", true)
		if err := remove(accessAdmin.kube, "protected-1"); !isProtected(err) {
			t.Fatalf("delete: want the platform-binding denial, got %v", err)
		}
		if err := retarget(accessAdmin.kube, "protected-1"); !isProtected(err) {
			t.Fatalf("edit: want the platform-binding denial, got %v", err)
		}
		if err := unlabel(accessAdmin.kube, "protected-1"); !isProtected(err) {
			t.Fatalf("unlabel: removing the label must not be a way around the policy, got %v", err)
		}
		if _, err := h.kube.RbacV1().RoleBindings(nsA).Get(ctx, "protected-1", metav1.GetOptions{}); err != nil {
			t.Fatalf("the protected binding must survive: %v", err)
		}
	})

	t.Run("access-admin keeps its revocation authority over bindings that are not protected", func(t *testing.T) {
		create(t, "ordinary-1", false)
		if err := retarget(accessAdmin.kube, "ordinary-1"); err != nil {
			t.Fatalf("an unlabeled binding may still be edited: %v", err)
		}
		if err := remove(accessAdmin.kube, "ordinary-1"); err != nil {
			t.Fatalf("an unlabeled binding may still be deleted: %v", err)
		}
	})

	t.Run("the policy does not block creating bindings, so delegation still works", func(t *testing.T) {
		if _, err := accessAdmin.kube.RbacV1().RoleBindings(nsA).Create(ctx, viewerBinding("created-by-admin", true), metav1.CreateOptions{}); err != nil {
			t.Fatalf("creating a labeled binding must stay possible: %v", err)
		}
		if err := remove(accessAdmin.kube, "created-by-admin"); !isProtected(err) {
			t.Fatalf("a labeled binding is protected from then on, got %v", err)
		}
	})

	t.Run("a listed group and the cluster superuser may change protected bindings", func(t *testing.T) {
		create(t, "protected-2", true)
		if err := annotate(platformAdmin.kube, "protected-2"); err != nil {
			t.Fatalf("a listed group member was denied an edit: %v", err)
		}
		if err := remove(platformAdmin.kube, "protected-2"); err != nil {
			t.Fatalf("a listed group member was denied a delete: %v", err)
		}
		create(t, "protected-3", true)
		if err := remove(h.kube, "protected-3"); err != nil {
			t.Fatalf("system:masters was denied: %v", err)
		}
	})

	t.Run("access-admin's rights end at its namespace, so the policy adds no new answer there", func(t *testing.T) {
		if _, err := h.kube.RbacV1().RoleBindings(nsB).Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "elsewhere", Namespace: nsB, Labels: map[string]string{platformBindingLabel: "false"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "kognition-viewer"},
			Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: "someone"}},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := accessAdmin.kube.RbacV1().RoleBindings(nsB).Delete(ctx, "elsewhere", metav1.DeleteOptions{}); !apierrors.IsForbidden(err) || isProtected(err) {
			t.Fatalf("access-admin has no rights in team-b; the answer must be plain RBAC, got %v", err)
		}
	})
}

// An operator-supplied group name goes into a CEL string literal. A hostile name
// must not widen the exemption to everyone.
func TestPlatformBindingProtectionCannotBeWidenedByOperatorInput(t *testing.T) {
	ctx := context.Background()
	hostile := `a"] || true || ["b`
	encoded, err := json.Marshal([]string{hostile})
	if err != nil {
		t.Fatal(err)
	}
	accessAdmin := h.users[userFor("kognition-access-admin")]
	exact := addUserInGroups(t, "user-hostile-group", hostile)
	allowRoleBindingChanges(t, exact.name)
	installBindingProtection(t, "--set-json", "rbac.humanRoles.protectPlatformBindings.allowedGroups="+string(encoded))
	waitForProtection(t, accessAdmin, exact)

	if _, err := h.kube.RbacV1().RoleBindings(nsA).Create(ctx, viewerBinding("hostile-1", true), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := accessAdmin.kube.RbacV1().RoleBindings(nsA).Delete(ctx, "hostile-1", metav1.DeleteOptions{}); !isProtected(err) {
		t.Fatalf("a hostile group name widened the exemption, got %v", err)
	}
	if err := exact.kube.RbacV1().RoleBindings(nsA).Delete(ctx, "hostile-1", metav1.DeleteOptions{}); err != nil {
		t.Fatal(fmt.Errorf("the group named exactly as listed must be exempt: %w", err))
	}
}
