// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package pgtest

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestIsDownloadErrorRecognizesOnlyBinaryFetchFailures(t *testing.T) {
	retryable := []string{
		// The library reports any non-200 answer from the binary repository this way,
		// a rate limit or a 5xx as much as a version that does not exist.
		"no version found matching 16.9.0",
		"unable to connect to https://repo1.maven.org/maven2",
		"download sha256 from https://repo1.maven.org/x.sha256 failed: EOF",
		"downloaded checksums do not match",
		"unable to extract postgres archive: unexpected EOF",
		"error fetching postgres: connection reset by peer",
	}
	for _, message := range retryable {
		if !IsDownloadError(errors.New(message)) {
			t.Errorf("%q is a download failure and should be retried", message)
		}
		if !IsDownloadError(fmt.Errorf("start: %w", errors.New(message))) {
			t.Errorf("a wrapped %q should be recognized too", message)
		}
	}
	notRetryable := []string{
		"process already listening on port 15432",
		"unable to init database using 'initdb': exit status 1",
		"unable to create runtime directory /x with error: permission denied",
		"server has already been started",
	}
	for _, message := range notRetryable {
		if IsDownloadError(errors.New(message)) {
			t.Errorf("%q is a real start failure; retrying it would hide it", message)
		}
	}
	if IsDownloadError(nil) {
		t.Error("no error is not a download failure")
	}
}

func TestStartWithRetryRetriesADownloadFailureUntilItSucceeds(t *testing.T) {
	calls := 0
	var waits []time.Duration
	err := StartWithRetry(func() error {
		calls++
		if calls < 3 {
			return errors.New("no version found matching 16.9.0")
		}
		return nil
	}, 4, func(d time.Duration) { waits = append(waits, d) })
	if err != nil || calls != 3 {
		t.Fatalf("calls = %d, err = %v; want 3 calls and success", calls, err)
	}
	if len(waits) != 2 || waits[0] >= waits[1] {
		t.Fatalf("waits = %v, want two waits that grow", waits)
	}
}

func TestStartWithRetryGivesUpAfterTheAttemptsAndReportsTheLastError(t *testing.T) {
	calls := 0
	err := StartWithRetry(func() error {
		calls++
		return fmt.Errorf("attempt %d: no version found matching 16.9.0", calls)
	}, 3, func(time.Duration) {})
	if calls != 3 || err == nil || err.Error() != "attempt 3: no version found matching 16.9.0" {
		t.Fatalf("calls = %d, err = %v; want 3 calls and the last error", calls, err)
	}
}

func TestStartWithRetryDoesNotRetryARealStartFailure(t *testing.T) {
	calls := 0
	boom := errors.New("process already listening on port 15432")
	err := StartWithRetry(func() error { calls++; return boom }, 4, func(time.Duration) { t.Error("must not wait for a failure that will not change") })
	if calls != 1 || !errors.Is(err, boom) {
		t.Fatalf("calls = %d, err = %v; want one call and the original error", calls, err)
	}
}

func TestStartWithRetryRunsOnceForASuccessfulStart(t *testing.T) {
	calls := 0
	if err := StartWithRetry(func() error { calls++; return nil }, 4, func(time.Duration) { t.Error("no wait on success") }); err != nil || calls != 1 {
		t.Fatalf("calls = %d, err = %v", calls, err)
	}
}
