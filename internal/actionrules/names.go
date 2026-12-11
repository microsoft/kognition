// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package actionrules

import (
	"context"
	"unicode"
	"unicode/utf8"
)

// PrintableText reports whether a value is made only of characters that show. It is the one
// validator for every name the platform compares exactly and records: a username, a UID, a group,
// a namespace, an invocation id, the reference a reconciliation cites.
//
// unicode.IsPrint refuses controls, bidirectional and zero-width formatting characters and every
// space but U+0020, which is most of what lets a name look like another while comparing
// differently. It still accepts a few characters that render as nothing: a combining grapheme
// joiner (U+034F), the variation selectors, the Hangul fillers (U+115F, U+1160, U+3164, U+FFA0) and
// the braille blank (U+2800). Those are refused here too, and so is invalid UTF-8, which a range
// over a string reads as the printable replacement character.
//
// A look-alike letter (a Cyrillic "а" for a Latin "a") cannot be told from the real one by any such
// rule, so no claim is made about them. What holds against those is the exact comparison and the
// cluster's own authorization of the exact name.
func PrintableText(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if !unicode.IsPrint(r) || r == '\u2800' ||
			unicode.Is(unicode.Variation_Selector, r) || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) {
			return false
		}
	}
	return true
}

// WithoutClusterAdministrators wraps the Reviewer used for a person the action server relays. Before
// it asks the real question it asks the cluster whether that person could do anything at all: any
// verb on any resource in any API group, with no namespace, which only a cluster-wide wildcard
// grant (cluster-admin, or a group an identity provider maps onto it) allows. If so the answer is no.
//
// The identity a relayed request carries is the server's word, and the server is the component whose
// compromise this covers. A server that can say any name or group could otherwise present an
// administrator, a group the cluster binds to cluster-admin, or an identity the platform never
// authenticated, and be allowed whatever that identity may do, which includes approving. A person
// who holds such a grant decides with their own credential on the bearer-token endpoint, where the
// API server authenticated them. The cost is one extra review per relayed call; a review that
// cannot be answered is an error, never an allow.
//
// The rule is not a limit on what an ordinary role may grant: a grant that is wildcarded in only some
// dimensions, or scoped to a namespace or a name, does not match the question.
func WithoutClusterAdministrators(inner Reviewer) Reviewer {
	if inner == nil {
		return nil
	}
	return clusterAdministratorGuard{inner: inner}
}

type clusterAdministratorGuard struct{ inner Reviewer }

func (g clusterAdministratorGuard) Allowed(ctx context.Context, caller Caller, access Access) (bool, error) {
	administrator, err := g.inner.Allowed(ctx, caller, Access{Group: "*", Resource: "*", Verb: "*"})
	if err != nil {
		return false, err
	}
	if administrator {
		return false, nil
	}
	return g.inner.Allowed(ctx, caller, access)
}
