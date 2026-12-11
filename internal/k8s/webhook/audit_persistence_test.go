// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"syscall"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Only an answer that proves nothing was written lets a call give its place back in the attempt
// limit. The API server may have committed an immutable ConfigMap before the answer was lost, so a
// cancelled context, a timeout or a reset connection leaves the outcome unknown, and an unknown
// outcome keeps its place: giving it back would let a record that exists go uncounted.
func TestOnlyAnAnswerThatProvesNothingWasWrittenIsDefinite(t *testing.T) {
	resource := schema.GroupResource{Resource: "configmaps"}
	dialRefused := &url.Error{Op: "Post", URL: "https://kubernetes.default.svc/api/v1/namespaces/x/configmaps",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
	reset := &url.Error{Op: "Post", URL: "https://kubernetes.default.svc/api/v1/namespaces/x/configmaps",
		Err: &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}}
	wrap := func(err error) error { return fmt.Errorf("persist Kubernetes audit batch: %w", err) }

	for name, err := range map[string]error{
		"the request was unauthorized":                    apierrors.NewUnauthorized("no"),
		"the request was forbidden":                       apierrors.NewForbidden(resource, "audit", errors.New("rbac")),
		"the request was malformed":                       apierrors.NewBadRequest("bad"),
		"the object was invalid":                          apierrors.NewInvalid(schema.GroupKind{Kind: "ConfigMap"}, "audit", nil),
		"the request was too large":                       apierrors.NewRequestEntityTooLargeError("big"),
		"the server said too many requests":               apierrors.NewTooManyRequests("slow", 1),
		"the server was unavailable":                      apierrors.NewServiceUnavailable("etcd"),
		"the connection was refused while dialing":        dialRefused,
		"a refused connection, wrapped as the store does": wrap(dialRefused),
		"a forbidden answer, wrapped as the store does":   wrap(apierrors.NewForbidden(resource, "audit", errors.New("rbac"))),
	} {
		if !definitelyNotPersisted(err) {
			t.Errorf("%s: %v was not treated as certain", name, err)
		}
	}
	for name, err := range map[string]error{
		"a cancelled context":                  context.Canceled,
		"an expired deadline":                  context.DeadlineExceeded,
		"a cancelled context, wrapped":         wrap(context.Canceled),
		"an expired deadline, wrapped":         wrap(context.DeadlineExceeded),
		"a timeout from the server":            apierrors.NewTimeoutError("slow", 1),
		"a server timeout":                     apierrors.NewServerTimeout(schema.GroupResource{Resource: "configmaps"}, "create", 1),
		"an internal server error":             apierrors.NewInternalError(errors.New("etcd")),
		"a conflict":                           apierrors.NewConflict(resource, "audit", errors.New("conflict")),
		"a connection reset after the request": reset,
		"a reset, wrapped as the store does":   wrap(reset),
		"an unexpected end of the response":    io.ErrUnexpectedEOF,
		"an error nobody can classify":         errors.New("audit store down"),
		"a cancelled context inside a refusal": fmt.Errorf("%w: %w", context.Canceled, apierrors.NewServiceUnavailable("etcd")),
		"nothing":                              nil,
	} {
		if definitelyNotPersisted(err) {
			t.Errorf("%s: %v was treated as certain, but the write may have landed", name, err)
		}
	}
}
