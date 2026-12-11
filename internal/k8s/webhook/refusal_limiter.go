// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"sync"
	"time"
)

const (
	// refusalRecordWindow is how long an identical refusal is recorded only once.
	refusalRecordWindow = 10 * time.Minute
	// refusalRecordCapacity bounds the limiter's memory.
	refusalRecordCapacity = 4096
)

// refusalLimiter lets the audit log record an identical refusal once per window.
//
// A refusal changes nothing, and someone who is authorized can repeat it as often as they like, so
// without a limit the log (ConfigMaps in etcd) would grow with the number of calls instead of with
// what happened. It limits only refusals: an attempt is recorded before it is known whether it changes
// anything, so it can never be skipped.
//
// It is held in memory, per webhook replica, and is not durable: a restart, or another replica, records
// the refusal once more. That bounds the growth by approvals, callers and time rather than by calls,
// which is what matters; a durable record would mean searching the ledger on every refused call. Its
// own memory is bounded by a capacity, dropping what has expired and then the oldest.
type refusalLimiter struct {
	mu       sync.Mutex
	window   time.Duration
	capacity int
	now      func() time.Time
	last     map[string]time.Time
}

func newRefusalLimiter(window time.Duration, capacity int) *refusalLimiter {
	return &refusalLimiter{window: window, capacity: capacity, now: time.Now, last: map[string]time.Time{}}
}

// allow reports whether the refusal named by key should be recorded now, and remembers that it was.
func (l *refusalLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if at, seen := l.last[key]; seen && now.Sub(at) < l.window {
		return false
	}
	if _, seen := l.last[key]; !seen && len(l.last) >= l.capacity {
		l.makeRoom(now)
	}
	l.last[key] = now
	return true
}

// forget drops a key whose record could not be written, so the next refusal is tried again.
func (l *refusalLimiter) forget(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.last, key)
}

// makeRoom drops the keys that have expired and, if that frees nothing, the oldest one.
func (l *refusalLimiter) makeRoom(now time.Time) {
	for key, at := range l.last {
		if now.Sub(at) >= l.window {
			delete(l.last, key)
		}
	}
	if len(l.last) < l.capacity {
		return
	}
	var oldest string
	var oldestAt time.Time
	for key, at := range l.last {
		if oldest == "" || at.Before(oldestAt) {
			oldest, oldestAt = key, at
		}
	}
	delete(l.last, oldest)
}
