// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package pgvector_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kognition-ai/kognition/providers/pgvector"
)

// The AKS sample database fixture ships the schema as a reviewed SQL file. It must
// stay identical to what the provider requires, or sample indexing fails at runtime.
func TestSampleDatabaseFixtureSchemaMatchesProviderSchema(t *testing.T) {
	spec := pgvector.BackendSpec{
		Host: "sample-knowledge-db.kognition-sample-db.svc.cluster.local", Port: 5432,
		Database: "sample_knowledge", Table: "sample_chunks", EmbeddingDimensions: 1536,
		CredentialsSecretRef: pgvector.CredentialsReference{Name: "sample-db", UsernameKey: "username", PasswordKey: "password"},
		TLS:                  pgvector.TLSConfig{Mode: "verify-full", CASecretRef: &pgvector.SecretKeyReference{Name: "sample-ca", Key: "ca.crt"}},
	}
	want, err := pgvector.SchemaSQL(spec)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join("..", "..", "deploy", "aks", "fixtures", "sample-knowledge-db", "schema.sql"))
	if err != nil {
		t.Fatal(err)
	}
	normalize := func(text string) string {
		var lines []string
		for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
			if !strings.HasPrefix(line, "--") {
				lines = append(lines, line)
			}
		}
		return strings.TrimSpace(strings.Join(lines, "\n"))
	}
	if normalize(string(got)) != normalize(want) {
		t.Fatalf("deploy/aks/fixtures/sample-knowledge-db/schema.sql differs from pgvector.SchemaSQL.\nwant:\n%s", want)
	}
}
