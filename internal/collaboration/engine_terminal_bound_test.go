// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package collaboration

import (
	"errors"
	"strings"
	"testing"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
)

// maxContentBytes is user-defined and a result may be as large as it allows, but the
// ledger has one budget (MaxStateBytes) that must hold for every state the engine
// returns, terminal ones included. The final result is serialized in the task and again
// in the outcome, and aggregated results add up, so a valid reply can push the ledger
// past what the ConfigMap can hold (review of #62). A terminal ledger over budget must
// become a persistable StateTooLarge failure that keeps the usage accounting.
const largeContentLimit = 600 << 10

func largeLimitCollab(strategy api.CollaborationStrategy, members ...string) *api.WorkflowCollaboration {
	c := baseCollab(strategy, members...)
	c.Limits.MaxContentBytes = 614400
	return c
}

func assertPersistable(t *testing.T, st State) State {
	t.Helper()
	raw, err := Encode(st)
	if err != nil {
		t.Fatalf("the terminal ledger cannot be encoded: %v", err)
	}
	if len(raw) > MaxStateBytes {
		t.Fatalf("the terminal ledger is %d bytes, over the %d byte budget", len(raw), MaxStateBytes)
	}
	restored, err := Decode(raw)
	if err != nil {
		t.Fatalf("the terminal ledger cannot be decoded after persistence: %v", err)
	}
	if restored.Phase != st.Phase {
		t.Fatalf("phase changed across persistence: %s -> %s", st.Phase, restored.Phase)
	}
	return restored
}

func TestFinalResultThatOverflowsTheLedgerBecomesAPersistableFailure(t *testing.T) {
	c := largeLimitCollab(api.CollaborationStrategySupervisor, "lead", "a")
	c.Supervisor = &api.CollaborationSupervisor{Coordinator: "lead"}
	allow(c, [2]string{"lead", "a"})
	e := newEngine(t, c)

	// 600 KiB is valid under the configured limit, but it is stored in the task and
	// again in the outcome.
	result := strings.Repeat("r", largeContentLimit)
	st := run(t, e, start(t, e), func(m Message) Event { return report(m, finalize(result)) })

	restored := assertPersistable(t, st)
	wantOutcome(t, restored, PhaseFailed, ReasonStateTooLarge)
	if restored.Outcome.Result != nil {
		t.Fatal("a failure must not publish a result")
	}
	if restored.Result() != nil {
		t.Fatal("a failed activation exposes no result")
	}
	if restored.Counters.TokensUsed != 10 || restored.Counters.TokensReserved != 0 {
		t.Fatalf("usage accounting was lost: %+v, want 10 tokens used and none reserved", restored.Counters)
	}
	for _, task := range restored.Tasks {
		if task.Result != nil && task.Result.Text != "" {
			t.Fatalf("task %s still carries its payload text", task.ID)
		}
	}
}

func TestAggregatedBranchResultsThatOverflowTheLedgerBecomeAPersistableFailure(t *testing.T) {
	c := largeLimitCollab(api.CollaborationStrategyParallel, "a", "b", "s")
	c.Parallel = &api.CollaborationParallel{Synthesizer: "s", Branches: []api.CollaborationBranch{{Member: "a"}, {Member: "b"}}}
	e := newEngine(t, c)

	// Two 400 KiB branch results fit (about 800 KiB). The synthesizer's final result is
	// then stored twice, taking the terminal ledger past the budget.
	branch := strings.Repeat("b", 400<<10)
	synthesis := strings.Repeat("s", 200<<10)
	st := run(t, e, start(t, e), func(m Message) Event {
		if m.Recipient == "s" {
			return report(m, finalize(synthesis))
		}
		return report(m, complete(branch))
	})

	restored := assertPersistable(t, st)
	wantOutcome(t, restored, PhaseFailed, ReasonStateTooLarge)
	if restored.Counters.TokensUsed != 30 || restored.Counters.TokensReserved != 0 {
		t.Fatalf("usage of the three completed calls was lost: %+v", restored.Counters)
	}
}

func TestObservationCannotConsumeExecutionBudget(t *testing.T) {
	c := largeLimitCollab(api.CollaborationStrategySupervisor, "lead", "a")
	c.Supervisor = &api.CollaborationSupervisor{Coordinator: "lead"}
	allow(c, [2]string{"lead", "a"})
	e := newEngine(t, c)
	trial := func(n int, reason string) State {
		return run(t, e, start(t, e), func(m Message) Event {
			r := report(m, finalize(strings.Repeat("r", n)))
			r.CompletionReason = reason
			return r
		})
	}
	// The final text appears in both the task and the outcome.
	n := 1 + (MaxStateBytes-encodedSize(trial(1, "")))/2
	baseline := trial(n, "")
	observed := trial(n, "TokenLimit")
	wantOutcome(t, baseline, PhaseSucceeded, "")
	wantOutcome(t, observed, PhaseSucceeded, "")
	if observed.Result().Text != baseline.Result().Text || observed.Counters != baseline.Counters {
		t.Fatal("observation changed output or accounting")
	}
	assertPersistable(t, observed)
}

func TestLedgerWithinTheBudgetStillSucceeds(t *testing.T) {
	c := largeLimitCollab(api.CollaborationStrategySupervisor, "lead", "a")
	c.Supervisor = &api.CollaborationSupervisor{Coordinator: "lead"}
	allow(c, [2]string{"lead", "a"})
	e := newEngine(t, c)

	// A 200 KiB result, stored twice, is well inside the budget and must be kept whole.
	result := strings.Repeat("r", 200<<10)
	st := run(t, e, start(t, e), func(m Message) Event { return report(m, finalize(result)) })
	wantOutcome(t, st, PhaseSucceeded, "")
	if got := st.Result(); got == nil || got.Text != result {
		t.Fatal("a result inside the ledger budget was altered or dropped")
	}
	assertPersistable(t, st)
}

func TestBranchResultsThatOverflowBeforeTheEndStillEndPersistable(t *testing.T) {
	c := largeLimitCollab(api.CollaborationStrategyParallel, "a", "b", "s")
	c.Parallel = &api.CollaborationParallel{Synthesizer: "s", Branches: []api.CollaborationBranch{{Member: "a"}, {Member: "b"}}}
	e := newEngine(t, c)

	// 500 KiB twice does not fit as a running ledger; the engine fails the step instead.
	big := strings.Repeat("b", 500<<10)
	st := run(t, e, start(t, e), func(m Message) Event { return report(m, complete(big)) })
	wantOutcome(t, st, PhaseFailed, ReasonStateTooLarge)
	assertPersistable(t, st)

	// The call whose reply overflowed the ledger really used 10 tokens. It must be
	// charged that, not its whole 20,000 token allowance, and it must not be sent a
	// cancel for a reply that was already received.
	if st.Counters.TokensUsed != 20 || st.Counters.TokensReserved != 0 {
		t.Fatalf("usage = %+v, want the 10 + 10 reported tokens and none reserved", st.Counters)
	}
	for _, d := range st.Dispatches {
		if d.Kind == DispatchCancel {
			t.Fatalf("a cancel %s was issued for a call whose reply had already arrived", d.ID)
		}
	}
	for _, task := range st.Tasks {
		if !task.State.Terminal() {
			t.Fatalf("task %s is still %s", task.ID, task.State)
		}
	}
}

// compactTerminal is the last line: it must hold for a terminal ledger of any
// origin, keep the root-cause outcome and the accounting, and always fit.
func TestOverBudgetTerminalLedgersAreCompactedWithoutLosingTheCause(t *testing.T) {
	e := supervisor(t)
	huge := strings.Repeat("x", MaxStateBytes)

	t.Run("a cancelled run keeps its cause and its accounting", func(t *testing.T) {
		prev := start(t, e)
		next := prev.clone()
		next.Phase = PhaseCancelled
		next.Outcome = &Outcome{Phase: PhaseCancelled, Reason: ReasonCancelled}
		next.Counters = Counters{Turns: 3, Messages: 5, Delegations: 1, TokensUsed: 4242}
		next.Tasks[0].State = TaskCancelled
		next.Tasks[0].Result = &Content{Text: huge, Origins: []string{"lead"}}
		next.Input.Text = huge

		got, err := e.bound(prev, next, nil)
		if err != nil {
			t.Fatal(err)
		}
		restored := assertPersistable(t, got)
		if restored.Phase != PhaseCancelled || restored.Outcome.Reason != ReasonCancelled {
			t.Fatalf("the root cause was replaced: %+v", restored.Outcome)
		}
		if restored.Counters != next.Counters {
			t.Fatalf("accounting changed: %+v, want %+v", restored.Counters, next.Counters)
		}
		if restored.Input.Text != "" {
			t.Fatal("payload text must be dropped from a compacted ledger")
		}
	})

	t.Run("a ledger that is large without any content collapses to its outcome and counters", func(t *testing.T) {
		prev := start(t, e)
		next := prev.clone()
		next.Phase = PhaseFailed
		next.Outcome = &Outcome{Phase: PhaseFailed, Reason: ReasonRequiredTask}
		next.Counters = Counters{Turns: 9, Messages: 40, TokensUsed: 777}
		note := strings.Repeat("n", 256)
		for i := 0; i < 5000; i++ {
			next.Dispatches = append(next.Dispatches, Dispatch{ID: "t1." + strings.Repeat("0", 1) + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26)) + string(rune('a'+(i/676)%26)), Kind: DispatchContinue, TaskID: "t1", Recipient: "lead", Note: note, Status: DispatchReported})
		}

		got, err := e.bound(prev, next, nil)
		if err != nil {
			t.Fatal(err)
		}
		restored := assertPersistable(t, got)
		if restored.Outcome.Reason != ReasonRequiredTask || restored.Counters != next.Counters {
			t.Fatalf("outcome or accounting lost: %+v %+v", restored.Outcome, restored.Counters)
		}
	})
}

func TestEncodeNeverProducesALedgerThatDecodeRejects(t *testing.T) {
	e := supervisor(t)
	for _, phase := range []Phase{PhaseRunning, PhaseSucceeded, PhaseFailed, PhaseCancelled} {
		st := start(t, e)
		st.Phase = phase
		if phase.Terminal() {
			st.Outcome = &Outcome{Phase: phase}
		}
		st.Input.Text = strings.Repeat("x", 1<<20+1)
		if _, err := Encode(st); !errors.Is(err, ErrStateTooLarge) {
			t.Fatalf("%s: a ledger over 1 MiB was encoded (err=%v), but Decode rejects it", phase, err)
		}
	}
}
