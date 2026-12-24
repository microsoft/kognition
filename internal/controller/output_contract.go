// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/runtimeapproval"
	"github.com/kognition-ai/kognition/internal/store"
)

// OutputContractContextKey carries the output contract of one call in
// AgentInstance spec.sessionContext, as JSON. The value "null" means no
// contract applies, so the Agent's default is not used.
const OutputContractContextKey = "output_contract"

const noOutputContract = "null"

func outputContractContextValue(contract *v1alpha1.OutputContract) (string, error) {
	if contract == nil {
		return noOutputContract, nil
	}
	raw, err := json.Marshal(contract)
	if err != nil {
		return "", fmt.Errorf("encode output contract: %w", err)
	}
	return string(raw), nil
}

// effectiveOutputContract is the contract given for the call, else the Agent's default.
func (r *AgentInstanceReconciler) effectiveOutputContract(ctx context.Context, instance *v1alpha1.AgentInstance) (*v1alpha1.OutputContract, error) {
	if raw, ok := instance.Spec.SessionContext[OutputContractContextKey]; ok {
		var contract *v1alpha1.OutputContract
		if err := json.Unmarshal([]byte(raw), &contract); err != nil {
			return nil, fmt.Errorf("decode %s session context: %w", OutputContractContextKey, err)
		}
		return contract, checkOutputContract(contract)
	}
	if instance.Spec.SessionContext["input"] == "" {
		return nil, nil
	}
	agent, err := ResolveExecutionAgent(ctx, r.store, instance.ObjectMeta.Namespace, instance)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load agent output contract: %w", err)
	}
	return agent.Spec.OutputContract, checkOutputContract(agent.Spec.OutputContract)
}

// checkOutputContract bounds a contract before it is added to a prompt.
func checkOutputContract(contract *v1alpha1.OutputContract) error {
	if contract == nil {
		return nil
	}
	if contract.Format != "JSON" {
		return errors.New("output contract format must be JSON")
	}
	if len(contract.RequiredFields) > 64 {
		return errors.New("output contract allows at most 64 required fields")
	}
	for _, name := range contract.RequiredFields {
		if strings.TrimSpace(name) == "" || utf8.RuneCountInString(name) > 128 {
			return errors.New("output contract required fields must be nonblank and at most 128 characters")
		}
	}
	return nil
}

// stepOutputContract is the workflow's contract for a step that writes the
// output, which is a step with no outgoing edge, and nil for any other step.
func stepOutputContract(spec v1alpha1.WorkflowSpec, step string) *v1alpha1.OutputContract {
	for _, edge := range spec.Edges {
		if edge.From == step {
			return nil
		}
	}
	return spec.OutputContract
}

func formatRequestOf(validation *v1alpha1.OutputValidation) string {
	if validation == nil {
		return ""
	}
	return validation.FormatRequest
}

func validateOutput(contract *v1alpha1.OutputContract, output string) *v1alpha1.OutputValidation {
	if contract == nil {
		return nil
	}
	result := &v1alpha1.OutputValidation{Status: "Failed"}
	if contract.Format != "JSON" {
		result.Reason = "UnsupportedFormat"
		return result
	}
	// Inspect the published bytes without reformatting the output or exposing parser errors.
	raw := []byte(output)
	if !json.Valid(raw) {
		result.Reason = "InvalidJSON"
		return result
	}
	if !strings.HasPrefix(strings.TrimSpace(output), "{") {
		result.Reason = "ExpectedJSONObject"
		return result
	}
	var fields map[string]json.RawMessage
	if err := runtimeapproval.DecodeStrictJSON(raw, &fields); err != nil {
		result.Reason = "InvalidJSON"
		return result
	}
	for _, name := range contract.RequiredFields {
		if _, present := fields[name]; !present {
			result.MissingFields = append(result.MissingFields, name)
		}
	}
	if len(result.MissingFields) != 0 {
		result.Reason = "MissingRequiredFields"
		return result
	}
	result.Status, result.Reason = "Passed", "ContractSatisfied"
	return result
}
