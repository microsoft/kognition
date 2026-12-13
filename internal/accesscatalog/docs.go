// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package accesscatalog

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
)

// classOrder is the order classes appear in the documentation. It follows the
// declaration order, from authored definitions to internal state.
var classOrder = []Class{
	ClassConfig, ClassKnowledge, ClassSubmit, ClassRuntime, ClassData, ClassGrant,
	ClassCredential, ClassGovernance, ClassDecision, ClassPlatform, ClassClass, ClassSystem, ClassEvidence, ClassAction,
}

// classSummaries explains what granting access to each class means. A class that
// the catalog uses must have a summary; the tests enforce it.
var classSummaries = map[Class]string{
	ClassConfig:     "Definitions that authors manage, such as agents, workflows, prompts, models and tools.",
	ClassKnowledge:  "Curated knowledge bases and their indexing.",
	ClassSubmit:     "Requests that start work. Creating one runs an agent or workflow.",
	ClassRuntime:    "Execution records that controllers own, which can contain prompts and results.",
	ClassData:       "Stored memory content.",
	ClassGrant:      "Delegation of capability. A grant lets one workload use another resource.",
	ClassCredential: "Credential bindings. With the `internal` backend a secret reference carries the credential value itself, so reading one discloses the credential; other backends reveal where it is held.",
	ClassGovernance: "Policy, quota, limit and trust configuration that bounds what agents may do.",
	ClassDecision:   "Human decisions and their records, such as approvals and autonomy reviews.",
	ClassPlatform:   "Platform-owned resources in a namespace, such as workspaces and external agents.",
	ClassClass:      "Cluster-scoped classes that definitions refer to.",
	ClassSystem:     "Internal controller state. No role grants humans write access to it.",
	ClassEvidence:   "Sealed audit evidence the controller projects from the audit ledger. It holds user names and reviewer justifications, so only the auditor and platform administrator read it, and no human role writes it.",
	ClassAction:     "Commands and results that the aggregated action API serves in the `" + ActionAPIGroup + "` group, not CRDs in `" + APIGroup + "`. The server stores nothing; it still checks the right on the underlying Kognition resource, so these rights add a path and never replace that check.",
}

// RenderReferenceMarkdown renders the role and class reference for the
// documentation. The output is deterministic, uses LF line endings and ends with
// a newline.
func (c Catalog) RenderReferenceMarkdown() []byte {
	var out bytes.Buffer
	out.WriteString("### Roles\n\n")
	out.WriteString("Access shows what each role grants. `read` is `get`, `list` and `watch`. " +
		"`manage` is `read` plus `create`, `update`, `patch` and `delete`. " +
		"Any other verb is listed by name. Names in backticks are resource classes or kinds; " +
		"see [Resource classes](#resource-classes).\n\n")
	out.WriteString("| Role | Bind with | Purpose | Access |\n| --- | --- | --- | --- |\n")
	for _, role := range c.Roles {
		fmt.Fprintf(&out, "| `%s` | %s | %s | %s |\n", role.Name, role.Binding, role.Summary, describeGrants(role.Grants))
	}
	out.WriteString("\n### Resource classes\n\n")
	out.WriteString("| Class | Meaning | Kinds |\n| --- | --- | --- |\n")
	for _, class := range classOrder {
		var kinds []string
		for _, kind := range c.Kinds {
			if kind.Class == class {
				kinds = append(kinds, "`"+kind.Name+"`")
			}
		}
		if class == ClassAction {
			for _, action := range c.Actions {
				kinds = append(kinds, "`"+action.Name+"`")
			}
		}
		if len(kinds) == 0 {
			continue
		}
		fmt.Fprintf(&out, "| `%s` | %s | %s |\n", class, classSummaries[class], strings.Join(kinds, ", "))
	}
	return out.Bytes()
}

func describeGrants(grants []Grant) string {
	parts := make([]string, 0, len(grants))
	for _, grant := range grants {
		parts = append(parts, describeGrant(grant))
	}
	return strings.Join(parts, "; ")
}

func describeGrant(grant Grant) string {
	var subjects []string
	for _, class := range grant.Classes {
		subjects = append(subjects, "`"+string(class)+"`")
	}
	for _, kind := range grant.Kinds {
		name := kind
		if grant.Subresource != "" {
			name += "/" + grant.Subresource
		}
		subjects = append(subjects, "`"+name+"`")
	}
	for _, action := range grant.Actions {
		subjects = append(subjects, "`"+action+"`")
	}
	for _, resource := range grant.Resources {
		subjects = append(subjects, "`"+grant.APIGroup+" "+resource+"`")
	}
	text := strings.Join(subjects, ", ") + ": " + describeVerbs(grant.Verbs)
	if len(grant.ResourceNames) > 0 {
		text += fmt.Sprintf(" (limited to %d named resources)", len(grant.ResourceNames))
	}
	if grant.OnlyWithoutActionAPI {
		text += " (only where the action API is not enabled)"
	}
	return text
}

func describeVerbs(verbs []string) string {
	sorted := slices.Sorted(slices.Values(verbs))
	switch {
	case slices.Equal(sorted, slices.Sorted(slices.Values(verbsRead))):
		return "read"
	case slices.Equal(sorted, slices.Sorted(slices.Values(verbsWrite))):
		return "manage"
	}
	return strings.Join(verbs, ", ")
}
