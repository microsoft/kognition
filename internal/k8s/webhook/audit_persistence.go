// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"
	"errors"
	"net"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// definitelyNotPersisted reports whether an error from the audit store proves that nothing was
// written. Most errors do not: a write that failed with a cancelled context, a timeout, a reset
// connection or a server error may have been committed by the API server before the answer was lost,
// and an immutable ConfigMap that exists is a record that exists. Only these are certain:
//   - the API server rejected the request outright (unauthorized, forbidden, malformed, invalid, too
//     large) or did not take it (429, 503), which is its answer to the request itself;
//   - the connection was refused while dialing, so the request never left.
//
// Everything else is unknown, and an unknown outcome keeps its place in the attempt limit.
func definitelyNotPersisted(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) || apierrors.IsBadRequest(err) || apierrors.IsInvalid(err) ||
		apierrors.IsRequestEntityTooLargeError(err) || apierrors.IsTooManyRequests(err) || apierrors.IsServiceUnavailable(err) {
		return true
	}
	var operation *net.OpError
	return errors.As(err, &operation) && operation.Op == "dial"
}
