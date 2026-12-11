// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"fmt"
	"testing"
	"time"
)

type fakeClock struct{ at time.Time }

func (c *fakeClock) now() time.Time { return c.at }

func newTestAttemptLimiter(perPerson, perApproval, personCapacity, approvalCapacity int) (*attemptLimiter, *fakeClock) {
	clock := &fakeClock{at: time.Unix(1_700_000_000, 0)}
	limiter := newAttemptLimiter(10*time.Minute, perPerson, perApproval, personCapacity, approvalCapacity)
	limiter.now = clock.now
	return limiter, clock
}

func carol(approval string) (string, string) { return approval, approval + "\x00decide\x00carol" }

// A person has a few attempts on an approval per window, however the calls differ otherwise; once
// they are spent every further call is refused, and a refused call neither spends anything nor
// extends the window, so the person is let back in when the window that began at their first
// attempt ends.
func TestAttemptLimiterBoundsAPersonOnAnApproval(t *testing.T) {
	limiter, clock := newTestAttemptLimiter(3, 100, 100, 100)
	approval, person := carol("team-a/ra-1")
	for i := 0; i < 3; i++ {
		if ok, _ := limiter.Allow(approval, person); !ok {
			t.Fatalf("attempt %d was refused inside the budget", i+1)
		}
		clock.at = clock.at.Add(time.Minute)
	}
	for i := 0; i < 5; i++ {
		if ok, _ := limiter.Allow(approval, person); ok {
			t.Fatal("an attempt over the budget was allowed")
		}
		clock.at = clock.at.Add(time.Minute)
	}
	// 3 + 5 minutes have passed since the first attempt at t0; the window is 10 minutes.
	clock.at = clock.at.Add(2 * time.Minute)
	if ok, _ := limiter.Allow(approval, person); !ok {
		t.Fatal("the person was not let back in after the window that began at their first attempt")
	}
}

// A refused call says how long until a place frees up: what is left of the window that began at the
// first call, not the whole window, so a client does not wait ten times longer than it has to. If both
// budgets are full it is the later of the two.
func TestAttemptLimiterSaysHowLongToWait(t *testing.T) {
	limiter, clock := newTestAttemptLimiter(1, 100, 100, 100)
	approval, person := carol("team-a/ra-1")
	limiter.Allow(approval, person)
	clock.at = clock.at.Add(9 * time.Minute)
	ok, wait := limiter.Allow(approval, person)
	if ok || wait != time.Minute {
		t.Fatalf("at minute 9 of 10: allowed %v, wait %v, want a refusal that says one minute", ok, wait)
	}

	// The person's budget frees at minute 10; the approval's, begun earlier, frees sooner: wait for both.
	both, clock2 := newTestAttemptLimiter(1, 2, 100, 100)
	both.Allow("a", "a\x00decide\x00dave") // the approval's window begins at t0
	clock2.at = clock2.at.Add(4 * time.Minute)
	both.Allow("a", "a\x00decide\x00erin") // the approval is now full (2), erin's window begins at t0+4
	clock2.at = clock2.at.Add(time.Minute)
	if ok, wait := both.Allow("a", "a\x00decide\x00erin"); ok || wait != 9*time.Minute {
		t.Fatalf("both budgets full: allowed %v, wait %v, want the later of the two, nine minutes (erin's own window began at minute 4)", ok, wait)
	}
	if ok, wait := both.Allow("a", "a\x00decide\x00frank"); ok || wait != 5*time.Minute {
		t.Fatalf("the approval's budget full: allowed %v, wait %v, want the 5 minutes left of its window", ok, wait)
	}
}

// A call that wrote nothing gives its place back, and a place that was not given back stays taken.
// A call that was never admitted has nothing to give back.
func TestAttemptLimiterGivesAPlaceBack(t *testing.T) {
	limiter, _ := newTestAttemptLimiter(2, 100, 100, 100)
	approval, person := carol("team-a/ra-1")
	limiter.Allow(approval, person)
	limiter.Allow(approval, person)
	if ok, _ := limiter.Allow(approval, person); ok {
		t.Fatal("a third attempt on a budget of two was allowed")
	}
	limiter.Refund(approval, person)
	if ok, _ := limiter.Allow(approval, person); !ok {
		t.Fatal("a place given back was not available")
	}
	if ok, _ := limiter.Allow(approval, person); ok {
		t.Fatal("giving one place back freed two")
	}
	// Refunding more than was taken, or something unknown, never makes room it did not have.
	for i := 0; i < 5; i++ {
		limiter.Refund("never/seen", "never/seen\x00decide\x00nobody")
	}
	other, otherPerson := carol("team-a/ra-2")
	limiter.Refund(other, otherPerson)
	for i := 0; i < 2; i++ {
		if ok, _ := limiter.Allow(other, otherPerson); !ok {
			t.Fatalf("attempt %d on a fresh approval was refused", i+1)
		}
	}
	if ok, _ := limiter.Allow(other, otherPerson); ok {
		t.Fatal("refunding what was never taken made extra room")
	}
	// The approval's budget gets its place back too.
	both, _ := newTestAttemptLimiter(5, 1, 100, 100)
	both.Allow("a", "a\x00decide\x00dave")
	if ok, _ := both.Allow("a", "a\x00decide\x00erin"); ok {
		t.Fatal("the approval's budget of one let a second person in")
	}
	both.Refund("a", "a\x00decide\x00dave")
	if ok, _ := both.Allow("a", "a\x00decide\x00erin"); !ok {
		t.Fatal("the approval's place was not given back")
	}
}

// Somebody else, another approval and another kind of call each have their own budget.
func TestAttemptLimiterKeepsBudgetsApart(t *testing.T) {
	limiter, _ := newTestAttemptLimiter(1, 100, 100, 100)
	for name, call := range map[string][2]string{
		"carol on ra-1":             {"team-a/ra-1", "team-a/ra-1\x00decide\x00carol"},
		"dave on ra-1":              {"team-a/ra-1", "team-a/ra-1\x00decide\x00dave"},
		"carol on ra-2":             {"team-a/ra-2", "team-a/ra-2\x00decide\x00carol"},
		"carol reconciling on ra-1": {"team-a/ra-1", "team-a/ra-1\x00reconcile\x00carol"},
	} {
		if ok, _ := limiter.Allow(call[0], call[1]); !ok {
			t.Errorf("%s was refused its first attempt", name)
		}
		if ok, _ := limiter.Allow(call[0], call[1]); ok {
			t.Errorf("%s was allowed a second attempt with a budget of one", name)
		}
	}
}

// An approval has a bound of its own across everyone. A compromised action server can name any
// username, so a bound per person alone would be one new budget per invented name; the bound on the
// approval is what stops that, and a refused call spends nothing of the person's.
func TestAttemptLimiterBoundsAnApprovalAcrossPeople(t *testing.T) {
	limiter, _ := newTestAttemptLimiter(5, 4, 100, 100)
	for i := 0; i < 4; i++ {
		if ok, _ := limiter.Allow("team-a/ra-1", fmt.Sprintf("team-a/ra-1\x00decide\x00person-%d", i)); !ok {
			t.Fatalf("person %d was refused inside the approval's budget", i)
		}
	}
	if ok, _ := limiter.Allow("team-a/ra-1", "team-a/ra-1\x00decide\x00person-new"); ok {
		t.Fatal("a fifth person was allowed on an approval whose budget is four")
	}
	if ok, _ := limiter.Allow("team-a/ra-2", "team-a/ra-2\x00decide\x00person-new"); !ok {
		t.Fatal("another approval shares the first one's budget")
	}
	// The refused fifth call spent nothing of that person's own budget: after the window, they have all of it.
	limiter2, clock := newTestAttemptLimiter(2, 1, 100, 100)
	limiter2.Allow("a", "a\x00p")
	if ok, _ := limiter2.Allow("a", "a\x00q"); ok {
		t.Fatal("over the approval's budget")
	}
	clock.at = clock.at.Add(11 * time.Minute)
	if ok, _ := limiter2.Allow("a", "a\x00q"); !ok {
		t.Fatal("the person was not let in after the window")
	}
}

// Its memory is bounded however many names are tried, and what has expired is dropped first.
func TestAttemptLimiterIsBounded(t *testing.T) {
	limiter, clock := newTestAttemptLimiter(5, 5, 50, 50)
	for i := 0; i < 500; i++ {
		limiter.Allow(fmt.Sprintf("ns/ra-%d", i), fmt.Sprintf("ns/ra-%d\x00decide\x00carol", i))
		if len(limiter.people) > 50 || len(limiter.approvals) > 50 {
			t.Fatalf("after %d approvals the limiter holds %d person and %d approval counters, over its capacity of 50", i+1, len(limiter.people), len(limiter.approvals))
		}
	}
	clock.at = clock.at.Add(11 * time.Minute)
	limiter.Allow("ns/fresh", "ns/fresh\x00decide\x00carol")
	if len(limiter.people) > 1 || len(limiter.approvals) > 1 {
		t.Errorf("expired counters were kept: %d person and %d approval counters", len(limiter.people), len(limiter.approvals))
	}
}

// What is held for a person can be evicted by a flood of other people, but the approval's own bound
// cannot be: a caller that can name any person (a compromised action server) must not be able to
// reset an approval's budget of everyone by making the limiter forget it. Approval counters live
// apart from the person counters, so a flood of people never evicts one, and it takes more approvals
// than the approval capacity, each of which has to exist, to reset any.
func TestAFloodOfPeopleCannotResetAnApprovalsBudget(t *testing.T) {
	limiter, _ := newTestAttemptLimiter(5, 3, 20, 200)
	for i := 0; i < 3; i++ {
		if ok, _ := limiter.Allow("team-a/target", fmt.Sprintf("team-a/target\x00decide\x00p-%d", i)); !ok {
			t.Fatalf("person %d was refused inside the budget", i)
		}
	}
	if ok, _ := limiter.Allow("team-a/target", "team-a/target\x00decide\x00p-new"); ok {
		t.Fatal("the target approval's budget was not full")
	}
	// A flood: many other approvals, three people each, far more person counters than the 20 held.
	for a := 0; a < 40; a++ {
		for p := 0; p < 3; p++ {
			limiter.Allow(fmt.Sprintf("team-a/other-%d", a), fmt.Sprintf("team-a/other-%d\x00decide\x00flood-%d", a, p))
		}
	}
	if len(limiter.people) > 20 {
		t.Fatalf("the flood grew the person counters to %d, over their capacity of 20", len(limiter.people))
	}
	if ok, _ := limiter.Allow("team-a/target", "team-a/target\x00decide\x00p-another"); ok {
		t.Fatal("a flood of other people reset the target approval's budget")
	}
}
