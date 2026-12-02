// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package convert

import (
	"testing"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	api "github.com/kognition-ai/kognition/api/v1alpha1"
)

func TestApprovalGateIndependentApproverSurvivesConversionBothWays(t *testing.T) {
	gates := []api.WorkflowApprovalGate{
		{From: "draft", To: "publish", RequiredApprovers: 2, Timeout: "2h", RequireIndependentApprover: true},
		{From: "publish", To: "done"},
	}
	native := workflowApprovalGatesToK8s(gates)
	if len(native) != 2 || !native[0].RequireIndependentApprover || native[1].RequireIndependentApprover {
		t.Fatalf("native gates = %#v", native)
	}
	back := workflowApprovalGatesFromK8s(native)
	if len(back) != 2 || back[0] != gates[0] || back[1] != gates[1] {
		t.Fatalf("round trip = %#v, want %#v", back, gates)
	}
	// A field the converter forgets would be silently dropped on every Workflow write.
	var _ = k8s.WorkflowApprovalGate{RequireIndependentApprover: true}
}
