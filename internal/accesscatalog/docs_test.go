// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package accesscatalog

import (
	"strings"
	"testing"
)

func TestReferenceMarkdownDescribesEveryRoleAndClass(t *testing.T) {
	catalog := Default()
	out := string(catalog.RenderReferenceMarkdown())
	for _, role := range catalog.Roles {
		if !strings.Contains(out, "`"+role.Name+"`") {
			t.Errorf("reference is missing role %s", role.Name)
		}
		if !strings.Contains(out, role.Summary) {
			t.Errorf("reference is missing the summary of %s", role.Name)
		}
	}
	for _, kind := range catalog.Kinds {
		if !strings.Contains(out, "`"+kind.Name+"`") {
			t.Errorf("reference is missing kind %s", kind.Name)
		}
	}
	for _, class := range allClasses(catalog) {
		if !strings.Contains(out, "`"+string(class)+"`") {
			t.Errorf("reference is missing class %s", class)
		}
	}
}

func TestEveryClassInTheCatalogHasASummary(t *testing.T) {
	for _, class := range allClasses(Default()) {
		if strings.TrimSpace(classSummaries[class]) == "" {
			t.Errorf("class %s has no documentation summary", class)
		}
	}
}

func TestReferenceMarkdownIsDeterministicAndWellFormed(t *testing.T) {
	catalog := Default()
	first, second := catalog.RenderReferenceMarkdown(), catalog.RenderReferenceMarkdown()
	if string(first) != string(second) {
		t.Fatal("render is not deterministic")
	}
	if strings.Contains(string(first), "\r") {
		t.Fatal("render must use LF line endings")
	}
	for _, line := range strings.Split(string(first), "\n") {
		if strings.HasPrefix(line, "|") && !strings.HasSuffix(line, "|") {
			t.Errorf("table row is not closed: %q", line)
		}
	}
}

func TestReferenceMarkdownStatesTheSensitiveAccess(t *testing.T) {
	out := string(Default().RenderReferenceMarkdown())
	for name, row := range roleRows(out) {
		switch name {
		case "kognition-access-admin":
			if !strings.Contains(row, "bind") {
				t.Errorf("access-admin row must state the bind verb: %s", row)
			}
		case "kognition-operator":
			if !strings.Contains(row, "reconcile") {
				t.Errorf("operator row must state the reconcile verb: %s", row)
			}
		case "kognition-approver":
			if !strings.Contains(row, "approve") || !strings.Contains(row, "reject") {
				t.Errorf("approver row must state the approve and reject verbs: %s", row)
			}
		case "kognition-consumer":
			if !strings.Contains(row, "invoke") || !strings.Contains(row, "use") {
				t.Errorf("consumer row must state the invoke and use verbs: %s", row)
			}
		case "kognition-grant-admin":
			if !strings.Contains(row, "credential") {
				t.Errorf("grant-admin row must state that it reaches the credential class: %s", row)
			}
		case "kognition-auditor":
			if strings.Contains(row, "`data`") {
				t.Errorf("auditor row must not list the data class: %s", row)
			}
		}
	}
}

// With the `internal` backend the credential value lives in an annotation of the
// SecretRef itself, so reading one discloses the credential, not just its location.
func TestCredentialClassIsDescribedAsDisclosingTheCredentialItself(t *testing.T) {
	description := classSummaries[ClassCredential]
	for _, want := range []string{"internal", "value"} {
		if !strings.Contains(description, want) {
			t.Errorf("the credential class description must warn that an internal-backend SecretRef carries the credential value (missing %q): %s", want, description)
		}
	}
	if strings.Contains(description, "can reveal how a credential is reached") {
		t.Errorf("the credential class must not be described as metadata-only: %s", description)
	}
}

func TestReferenceMarkdownNamesTheBindingKindOfEachRole(t *testing.T) {
	out := string(Default().RenderReferenceMarkdown())
	rows := roleRows(out)
	if !strings.Contains(rows["kognition-platform-admin"], "ClusterRoleBinding") {
		t.Errorf("platform-admin must be shown as cluster-bound: %s", rows["kognition-platform-admin"])
	}
	if !strings.Contains(rows["kognition-viewer"], "RoleBinding") || strings.Contains(rows["kognition-viewer"], "ClusterRoleBinding") {
		t.Errorf("viewer must be shown as namespace-bound: %s", rows["kognition-viewer"])
	}
}

func allClasses(c Catalog) []Class {
	seen := map[Class]bool{}
	var out []Class
	for _, kind := range c.Kinds {
		if !seen[kind.Class] {
			seen[kind.Class] = true
			out = append(out, kind.Class)
		}
	}
	if len(c.Actions) > 0 && !seen[ClassAction] {
		out = append(out, ClassAction)
	}
	return out
}

func roleRows(markdown string) map[string]string {
	rows := map[string]string{}
	for _, line := range strings.Split(markdown, "\n") {
		if !strings.HasPrefix(line, "| `kognition-") {
			continue
		}
		name := strings.TrimPrefix(line, "| `")
		name = name[:strings.Index(name, "`")]
		rows[name] = line
	}
	return rows
}
