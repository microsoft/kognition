// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	"github.com/kognition-ai/kognition/internal/installretire"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
)

// retireFixture is an installation whose workloads are uninstalled, with its keys still in the cluster.
func retireFixture(t *testing.T, objects ...runtime.Object) (*kubernetesfake.Clientset, *bytes.Buffer) {
	t.Helper()
	core := kubernetesfake.NewSimpleClientset(append([]runtime.Object{
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: installretire.DefaultKeySecret, Namespace: installretire.DefaultControlNamespace, UID: "secret-uid"},
			Data:       map[string][]byte{runtimeapproval.BindingKeysSecretKey: []byte("[]")},
		},
		&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
			Name: runtimeapproval.BindingKeysLeaseName, Namespace: installretire.DefaultControlNamespace, UID: "lease-uid",
			Labels: map[string]string{"app.kubernetes.io/managed-by": "kognition"},
		}},
	}, objects...)...)
	core.PrependReactor("create", "selfsubjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		review := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		review.Status.Allowed = true
		return true, review, nil
	})
	core.PrependReactor("create", "selfsubjectreviews", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &authenticationv1.SelfSubjectReview{Status: authenticationv1.SelfSubjectReviewStatus{UserInfo: authenticationv1.UserInfo{Username: "admin@example.com"}}}, nil
	})
	record := func(kind, name string, finalizers ...string) *unstructured.Unstructured {
		object := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kognition.dev/v1alpha1", "kind": kind, "metadata": map[string]any{"name": name, "namespace": "team-a"},
		}}
		object.SetFinalizers(finalizers)
		return object
	}
	group := func(resource string) schema.GroupVersionResource {
		return schema.GroupVersionResource{Group: "kognition.dev", Version: "v1alpha1", Resource: resource}
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		group("runtimeapprovaltombstones"):   "RuntimeApprovalTombstoneList",
		group("runtimeapprovalquotatickets"): "RuntimeApprovalQuotaTicketList",
		group("runtimeapprovals"):            "RuntimeApprovalList",
	},
		record("RuntimeApprovalTombstone", "ts-1", k8s.RuntimeApprovalRetentionFinalizer),
		record("RuntimeApprovalQuotaTicket", "qt-1", k8s.RuntimeApprovalQuotaTicketRetirementFinalizer),
	)

	previousCore, previousDynamic, previousCluster, previousFormat := k8sCoreClient, k8sDynClient, retireCluster, outputFormat
	k8sCoreClient, k8sDynClient = core, dyn
	retireCluster = func() (installretire.Cluster, error) {
		return installretire.Cluster{Context: "kind-test", Server: "https://example.test"}, nil
	}
	retireControlNamespace, retireKeySecret = installretire.DefaultControlNamespace, installretire.DefaultKeySecret
	retireExecute, retireConfirm, retireAuditFile, retireSettle = false, "", "", 0
	outputFormat = ""
	t.Cleanup(func() {
		k8sCoreClient, k8sDynClient, retireCluster = previousCore, previousDynamic, previousCluster
		outputFormat = previousFormat
		retireExecute, retireConfirm, retireAuditFile, retireSettle = false, "", "", 5*time.Second
	})

	output := &bytes.Buffer{}
	retireRuntimeApprovalsCmd.SetOut(output)
	retireRuntimeApprovalsCmd.SetErr(output)
	t.Cleanup(func() { retireRuntimeApprovalsCmd.SetOut(nil); retireRuntimeApprovalsCmd.SetErr(nil) })
	return core, output
}

func secretStillThere(t *testing.T, core *kubernetesfake.Clientset) bool {
	t.Helper()
	_, err := core.CoreV1().Secrets(installretire.DefaultControlNamespace).Get(context.Background(), installretire.DefaultKeySecret, metav1.GetOptions{})
	return err == nil
}

func TestRetireRuntimeApprovalsDefaultsToAPlan(t *testing.T) {
	flag := retireRuntimeApprovalsCmd.Flags().Lookup("execute")
	if flag == nil || flag.DefValue != "false" {
		t.Fatalf("--execute = %+v, want a flag that defaults to false", flag)
	}
	if retireRuntimeApprovalsCmd.Flags().Lookup("confirm") == nil || retireRuntimeApprovalsCmd.Flags().Lookup("audit-file") == nil {
		t.Fatal("--confirm and --audit-file must exist")
	}
	registered := false
	for _, command := range rootCmd.Commands() {
		registered = registered || command == retireRuntimeApprovalsCmd
	}
	if !registered {
		t.Fatal("the command is not registered on the root command")
	}
}

func TestRetireRuntimeApprovalsPrintsThePlanAndChangesNothing(t *testing.T) {
	core, output := retireFixture(t)

	if err := runRetireRuntimeApprovals(retireRuntimeApprovalsCmd, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"plan: nothing was changed", "will-delete", "1 found", "--execute --confirm kind-test", "admin@example.com"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, output)
		}
	}
	if !secretStillThere(t, core) {
		t.Fatal("a plan deleted the key Secret")
	}
}

func TestRetireRuntimeApprovalsHintRepeatsNonDefaultFlags(t *testing.T) {
	retireFixture(t)
	retireControlNamespace, retireKeySecret = "elsewhere", "my-keys"

	if got := retireFlagsHint(); got != " --control-namespace elsewhere --key-secret my-keys" {
		t.Fatalf("the printed command would not run the same plan: %q", got)
	}
	retireControlNamespace, retireKeySecret = "kognition-system", "kognition-runtime-auth"
	if got := retireFlagsHint(); got != "" {
		t.Fatalf("defaults are repeated in the hint: %q", got)
	}
}

func TestRetireRuntimeApprovalsExecuteNeedsTheConfirmation(t *testing.T) {
	core, output := retireFixture(t)
	retireExecute, retireConfirm = true, "something-else"
	retireAuditFile = filepath.Join(t.TempDir(), "audit.json")

	err := runRetireRuntimeApprovals(retireRuntimeApprovalsCmd, nil)
	if !errors.Is(err, installretire.ErrNotConfirmed) {
		t.Fatalf("error = %v, want ErrNotConfirmed", err)
	}
	if strings.Contains(output.String(), "found") {
		t.Fatalf("a refused confirmation printed a report of what was never inspected:\n%s", output)
	}
	if _, statErr := os.Stat(retireAuditFile); statErr == nil {
		t.Fatal("a refused confirmation wrote an audit record")
	}
	if !secretStillThere(t, core) {
		t.Fatal("the key Secret was deleted without the confirmation")
	}
}

func TestRetireRuntimeApprovalsExecuteRetiresAndRecordsIt(t *testing.T) {
	core, output := retireFixture(t)
	retireExecute, retireConfirm = true, "kind-test"
	retireAuditFile = filepath.Join(t.TempDir(), "audit.json")

	if err := runRetireRuntimeApprovals(retireRuntimeApprovalsCmd, nil); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	if secretStillThere(t, core) {
		t.Fatal("the key Secret is still there")
	}
	raw, err := os.ReadFile(retireAuditFile)
	if err != nil {
		t.Fatal(err)
	}
	var record installretire.Report
	if err := json.Unmarshal(raw, &record); err != nil || record.Phase != installretire.PhaseCompleted || len(record.Tombstones.Released) != 1 {
		t.Fatalf("audit file = %s, %v", raw, err)
	}
	if !strings.Contains(output.String(), "executed") || !strings.Contains(output.String(), "1 released") {
		t.Fatalf("output:\n%s", output)
	}
}

func TestRetireRuntimeApprovalsPrintsWhatBlocksItAndFails(t *testing.T) {
	core, output := retireFixture(t, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "controller-0", Namespace: installretire.DefaultControlNamespace},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Env: []corev1.EnvVar{{Name: "K", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: installretire.DefaultKeySecret}, Key: runtimeapproval.BindingKeysSecretKey},
		}}}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	})
	retireExecute, retireConfirm = true, "kind-test"
	retireAuditFile = filepath.Join(t.TempDir(), "audit.json")

	err := runRetireRuntimeApprovals(retireRuntimeApprovalsCmd, nil)
	if !errors.Is(err, installretire.ErrBlocked) {
		t.Fatalf("error = %v, want ErrBlocked", err)
	}
	if strings.Contains(err.Error(), "controller-0") {
		t.Fatalf("the error repeats what the report already lists: %v", err)
	}
	if !strings.Contains(output.String(), "BLOCKED: pod kognition-system/controller-0") {
		t.Fatalf("output does not say what blocks it:\n%s", output)
	}
	if !secretStillThere(t, core) {
		t.Fatal("the key Secret was deleted although a pod still uses it")
	}
}

func TestRetireReportSaysWhatLiveApprovalsWillBlock(t *testing.T) {
	var out bytes.Buffer
	printRetireReport(&out, &installretire.Report{ApprovalsHeld: 2, Executed: true, Phase: installretire.PhaseCompleted}, nil)
	if !strings.Contains(out.String(), "keep their namespace") || !strings.Contains(out.String(), "owner decision") {
		t.Fatalf("the report does not say that live approvals still block the removal:\n%s", out.String())
	}
	out.Reset()
	printRetireReport(&out, &installretire.Report{Executed: true, Phase: installretire.PhaseCompleted}, nil)
	if strings.Contains(out.String(), "keep their namespace") {
		t.Fatalf("the warning was printed with no live approvals:\n%s", out.String())
	}
}

func TestRetireRuntimeApprovalsCanPrintJSON(t *testing.T) {
	_, output := retireFixture(t)
	outputFormat = "json"

	if err := runRetireRuntimeApprovals(retireRuntimeApprovalsCmd, nil); err != nil {
		t.Fatal(err)
	}
	var report installretire.Report
	if err := json.Unmarshal(output.Bytes(), &report); err != nil || report.Phase != installretire.PhasePlan || report.Tombstones.Found != 1 {
		t.Fatalf("output = %s, %v", output, err)
	}
}
