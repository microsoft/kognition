// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package studiohosted

import (
	"fmt"
	"log/slog"
)

const redacted = "[REDACTED]"

// Credential is a person's bearer token. It prints as redacted in every format a
// log line, error or JSON body might use, so it only leaves this process through
// Bearer, in the Authorization header of a Kubernetes request.
type Credential struct{ token string }

// Bearer returns the token. Call it only to build the Authorization header.
func (c Credential) Bearer() string { return c.token }

// String implements fmt.Stringer.
func (Credential) String() string { return redacted }

// Format covers every fmt verb, including %#v and %x.
func (Credential) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redacted)) }

// MarshalJSON keeps the token out of a serialized value.
func (Credential) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

// MarshalText keeps the token out of text encodings.
func (Credential) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// LogValue keeps the token out of structured logs.
func (Credential) LogValue() slog.Value { return slog.StringValue(redacted) }
