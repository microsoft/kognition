// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"fmt"
	"testing"
	"time"
)

// Refusals change nothing and can be repeated at will by someone who is authorized, so the audit log
// records each distinct one once per window instead of every time.
func TestRefusalLimiterAllowsEachKeyOncePerWindow(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	limiter := newRefusalLimiter(10*time.Minute, 100)
	limiter.now = func() time.Time { return now }

	if !limiter.allow("a") {
		t.Fatal("the first refusal was not recorded")
	}
	if limiter.allow("a") {
		t.Fatal("an identical refusal was recorded again inside the window")
	}
	if !limiter.allow("b") {
		t.Fatal("a different refusal was suppressed by another's")
	}
	now = now.Add(9*time.Minute + 59*time.Second)
	if limiter.allow("a") {
		t.Fatal("a refusal was recorded again just inside the window")
	}
	now = now.Add(2 * time.Second)
	if !limiter.allow("a") {
		t.Fatal("a refusal was not recorded again after the window")
	}

	// A record that could not be written is not remembered, so the next refusal is tried again.
	if !limiter.allow("c") {
		t.Fatal("the first refusal of c was not recorded")
	}
	limiter.forget("c")
	if !limiter.allow("c") {
		t.Fatal("a refusal whose record failed was suppressed afterwards")
	}
}

// The limiter's memory is bounded: when it is full it drops what has expired, then the oldest, and a
// key it still holds is still suppressed.
func TestRefusalLimiterIsBounded(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	limiter := newRefusalLimiter(10*time.Minute, 50)
	limiter.now = func() time.Time { return now }
	for i := 0; i < 500; i++ {
		now = now.Add(time.Second)
		if !limiter.allow(fmt.Sprintf("key-%d", i)) {
			t.Fatalf("key-%d was suppressed", i)
		}
		if len(limiter.last) > 50 {
			t.Fatalf("the limiter holds %d keys, want at most 50", len(limiter.last))
		}
	}
	if limiter.allow("key-499") {
		t.Fatal("the newest key was forgotten")
	}
	if !limiter.allow("key-0") {
		t.Fatal("the oldest key was kept past the capacity")
	}
}
