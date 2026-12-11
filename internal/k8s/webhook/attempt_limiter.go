// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"sync"
	"time"
)

const (
	// attemptWindow is how long an attempt counts against a budget.
	attemptWindow = 10 * time.Minute
	// attemptsPerPerson is how many calls one person may have recorded against one approval, of one
	// kind (a decision, a reconciliation), per window. A person needs one; a few more cover a retry
	// after a transient failure.
	attemptsPerPerson = 5
	// attemptsPerApproval is how many calls may be recorded against one approval, from anyone, per
	// window. An approval has a handful of deciders, so this is generous, and it is what bounds a
	// caller that can name any person it likes (the action server, if compromised).
	attemptsPerApproval = 30
	// attemptPersonCapacity and attemptApprovalCapacity bound the limiter's memory, each for its own
	// kind of counter.
	attemptPersonCapacity   = 4096
	attemptApprovalCapacity = 4096
)

// attemptLimiter implements actionrules.AttemptLimiter: how many calls may be recorded against one
// approval, by one person and by anyone, per window.
//
// Recording a call is the unit of cost: each is a ConfigMap in etcd, written before the change. An
// authorized person can otherwise repeat a call that keeps failing after the prechecks (a store that
// is down, a clock that is not ready, a retired key, a cache that lags) and add one entry each time.
// The bound is over the budget, so it fails closed: nothing is recorded or written, and the answer is
// 429, without tracking whether the earlier calls succeeded. What is bounded is what is recorded, so
// a call that then wrote nothing (the record could not be written, or the sink deduplicated it) is
// refunded, and an audit store that is down does not lock people out once it recovers.
//
// Two budgets, because the caller controls different things: the person's own, which bounds a person
// repeating themselves, and the approval's, which bounds a caller that invents people. The keys come
// from the platform's names (the approval, the username), never from the UID, the version or the
// channel, which the caller picks. A refused call spends nothing and does not extend a window, so the
// budget returns when the window that began at the first call ends, and the refusal says how long
// that is.
//
// It is held in memory, per webhook replica, and is not durable: a restart, or another replica, starts
// the count again. That bounds the growth by approvals, people, replicas and time rather than by calls,
// which is what matters. Its own memory is bounded by a capacity for each kind of counter, dropping
// what has expired and then the oldest. The two are kept apart so that a flood of people can evict
// other people's counters (which only gives them attempts the approval's budget still limits) and can
// never evict an approval's: resetting that takes more distinct approvals than its capacity, each of
// which has to exist, since a call for one that does not is answered before it is counted.
type attemptLimiter struct {
	mu               sync.Mutex
	window           time.Duration
	perPerson        int
	perApproval      int
	personCapacity   int
	approvalCapacity int
	now              func() time.Time
	people           map[string]*attemptCount
	approvals        map[string]*attemptCount
}

type attemptCount struct {
	start time.Time
	n     int
}

func newAttemptLimiter(window time.Duration, perPerson, perApproval, personCapacity, approvalCapacity int) *attemptLimiter {
	return &attemptLimiter{
		window: window, perPerson: perPerson, perApproval: perApproval, personCapacity: personCapacity, approvalCapacity: approvalCapacity,
		now: time.Now, people: map[string]*attemptCount{}, approvals: map[string]*attemptCount{},
	}
}

// Allow takes a place for one more recorded call by the person (person) on the approval (approval),
// if both budgets have one. If not, it says how long until the one that blocked the call frees up (the
// later of the two, if both did).
func (l *attemptLimiter) Allow(approval, person string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	approvals, people := l.live(l.approvals, approval, now), l.live(l.people, person, now)
	approvalFull := approvals != nil && approvals.n >= l.perApproval
	personFull := people != nil && people.n >= l.perPerson
	if approvalFull || personFull {
		var wait time.Duration
		if approvalFull {
			wait = l.remaining(approvals, now)
		}
		if personFull {
			if remaining := l.remaining(people, now); remaining > wait {
				wait = remaining
			}
		}
		return false, wait
	}
	l.count(l.approvals, l.approvalCapacity, approval, approvals, now)
	l.count(l.people, l.personCapacity, person, people, now)
	return true, 0
}

// Refund gives back the place a call took, when it then wrote nothing. A counter that has expired, or
// that was never held, has nothing to give back.
func (l *attemptLimiter) Refund(approval, person string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.release(l.approvals, approval, now)
	l.release(l.people, person, now)
}

func (l *attemptLimiter) release(counts map[string]*attemptCount, key string, now time.Time) {
	count := l.live(counts, key, now)
	if count == nil {
		return
	}
	if count.n--; count.n <= 0 {
		delete(counts, key)
	}
}

// live returns the counter for key if it has not expired, and nil otherwise.
func (l *attemptLimiter) live(counts map[string]*attemptCount, key string, now time.Time) *attemptCount {
	count := counts[key]
	if count == nil || now.Sub(count.start) >= l.window {
		return nil
	}
	return count
}

// remaining is how long until a counter's window ends.
func (l *attemptLimiter) remaining(count *attemptCount, now time.Time) time.Duration {
	return count.start.Add(l.window).Sub(now)
}

// count adds one to a counter, starting it, and making room for it, if it is not live.
func (l *attemptLimiter) count(counts map[string]*attemptCount, capacity int, key string, live *attemptCount, now time.Time) {
	if live != nil {
		live.n++
		return
	}
	if _, held := counts[key]; !held && len(counts) >= capacity {
		l.makeRoom(counts, capacity, now)
	}
	counts[key] = &attemptCount{start: now, n: 1}
}

// makeRoom drops the counters that have expired and, if that frees nothing, the oldest one.
func (l *attemptLimiter) makeRoom(counts map[string]*attemptCount, capacity int, now time.Time) {
	for key, count := range counts {
		if now.Sub(count.start) >= l.window {
			delete(counts, key)
		}
	}
	if len(counts) < capacity {
		return
	}
	var oldest string
	var oldestAt time.Time
	for key, count := range counts {
		if oldest == "" || count.start.Before(oldestAt) {
			oldest, oldestAt = key, count.start
		}
	}
	delete(counts, oldest)
}
