// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/kognition-ai/kognition/api/v1alpha1"
)

func outputContractErrors(path string, contract *v1alpha1.OutputContract) []string {
	if contract == nil {
		return nil
	}
	var errs []string
	if contract.Format != "JSON" {
		errs = append(errs, path+".format must be JSON")
	}
	if len(contract.RequiredFields) > 64 {
		return append(errs, path+".requiredFields allows at most 64 fields")
	}
	seen := make(map[string]bool)
	for i, name := range contract.RequiredFields {
		if strings.TrimSpace(name) == "" || utf8.RuneCountInString(name) > 128 || seen[name] {
			errs = append(errs, fmt.Sprintf("%s.requiredFields[%d] must be unique, nonblank and at most 128 characters", path, i))
		}
		seen[name] = true
	}
	return errs
}
