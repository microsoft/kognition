// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package convert

import (
	"slices"

	k8s "github.com/kognition-ai/kognition/api/k8s/v1alpha1"
	api "github.com/kognition-ai/kognition/api/v1alpha1"
)

func outputContractToK8s(in *api.OutputContract) *k8s.OutputContract {
	if in == nil {
		return nil
	}
	return &k8s.OutputContract{Format: in.Format, RequiredFields: slices.Clone(in.RequiredFields), ValidateOnly: in.ValidateOnly}
}

func outputContractFromK8s(in *k8s.OutputContract) *api.OutputContract {
	if in == nil {
		return nil
	}
	return &api.OutputContract{Format: in.Format, RequiredFields: slices.Clone(in.RequiredFields), ValidateOnly: in.ValidateOnly}
}

func outputValidationToK8s(in *api.OutputValidation) *k8s.OutputValidation {
	if in == nil {
		return nil
	}
	return &k8s.OutputValidation{Status: in.Status, Reason: in.Reason, MissingFields: slices.Clone(in.MissingFields), FormatRequest: in.FormatRequest}
}

func outputValidationFromK8s(in *k8s.OutputValidation) *api.OutputValidation {
	if in == nil {
		return nil
	}
	return &api.OutputValidation{Status: in.Status, Reason: in.Reason, MissingFields: slices.Clone(in.MissingFields), FormatRequest: in.FormatRequest}
}
