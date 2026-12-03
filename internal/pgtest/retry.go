// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Package pgtest helps tests that start an embedded PostgreSQL.
package pgtest

import (
	"fmt"
	"os"
	"strings"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
)

// downloadFailures are the messages the embedded-postgres library gives when it cannot
// fetch or unpack the PostgreSQL binaries. The library downloads them from Maven
// Central on first use and reports any non-200 answer, a rate limit or a 5xx as much as
// a missing version, as "no version found matching".
var downloadFailures = []string{
	"no version found matching",
	"unable to connect to https://",
	"download sha256 from",
	"downloaded checksums do not match",
	"unable to extract postgres archive",
	"error fetching postgres",
}

// IsDownloadError reports whether err is a failure to obtain the PostgreSQL binaries,
// which is transient, as opposed to a failure to start the server, which is not.
func IsDownloadError(err error) bool {
	if err == nil {
		return false
	}
	for _, marker := range downloadFailures {
		if strings.Contains(err.Error(), marker) {
			return true
		}
	}
	return false
}

// StartWithRetry calls start and, when it fails while downloading the binaries, tries
// again with a growing wait, up to attempts calls. Any other failure is returned at
// once: retrying a real start failure would only delay and hide it. The library fails
// during the download before it starts a process, so a retry begins from a clean state.
func StartWithRetry(start func() error, attempts int, sleep func(time.Duration)) error {
	var err error
	wait := 2 * time.Second
	for attempt := 1; attempt <= attempts; attempt++ {
		if err = start(); err == nil || !IsDownloadError(err) {
			return err
		}
		if attempt < attempts {
			fmt.Fprintf(os.Stderr, "embedded postgres download failed (attempt %d of %d), retrying in %s: %v\n", attempt, attempts, wait, err)
			sleep(wait)
			wait *= 2
		}
	}
	return err
}

// Start starts db, retrying a failed binary download a few times.
func Start(db *embeddedpostgres.EmbeddedPostgres) error {
	return StartWithRetry(db.Start, 4, time.Sleep)
}
