// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package collaboration

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
)

func retrySupervisor(t *testing.T, retries int32, mutate func(*api.CollaborationLimits)) *Engine {
	t.Helper()
	c := baseCollab(api.CollaborationStrategySupervisor, "lead", "a", "b")
	c.Supervisor = &api.CollaborationSupervisor{Coordinator: "lead"}
	allow(c, [2]string{"lead", "a"}, [2]string{"lead", "b"})
	c.Limits.MaxInvalidPayloadRetries = retries
	if mutate != nil {
		mutate(&c.Limits)
	}
	return newEngine(t, c)
}

func invalidPayload(m Message) TurnReport {
	r := failed(m)
	r.Failure, r.InvalidPayload = "InvalidPayload: trailing data", true
	return r
}

func TestInvalidPayloadRetriesRespectTaskAndGlobalLimits(t *testing.T) {
	for _, tc := range []struct {
		name           string
		retries, turns int32
		reason         string
		mutate         func(*api.CollaborationLimits)
	}{
		{name: "disabled", retries: 0, turns: 1, reason: "MemberFailed: InvalidPayload"},
		{name: "two corrections", retries: 2, turns: 3, reason: ReasonPayloadRetryLimit},
		{name: "turn budget", retries: 2, turns: 1, reason: ReasonTurnLimit, mutate: func(l *api.CollaborationLimits) { l.MaxTurns = 1 }},
		{name: "message budget", retries: 2, turns: 1, reason: ReasonMessageLimit, mutate: func(l *api.CollaborationLimits) { l.MaxMessages = 2 }},
		{name: "token budget", retries: 2, turns: 1, reason: ReasonTokenBudget, mutate: func(l *api.CollaborationLimits) { l.MaxTokens = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := retrySupervisor(t, tc.retries, tc.mutate)
			st := run(t, e, start(t, e), func(m Message) Event {
				r := invalidPayload(m)
				if tc.name == "token budget" {
					r.TokensUsed = m.Allowance
				}
				return r
			})
			if st.Phase != PhaseFailed || !strings.Contains(st.Outcome.Reason, tc.reason) ||
				st.Counters.Turns != tc.turns || st.Counters.Messages != tc.turns*2 || st.Counters.TokensReserved != 0 {
				t.Fatalf("limits or accounting changed: %+v", st)
			}
			wantTokens := int64(tc.turns) * 10
			if tc.name == "token budget" {
				wantTokens = 1
			}
			if st.Counters.TokensUsed != wantTokens || len(st.Tasks) != 1 ||
				st.Tasks[0].PayloadRetries != tc.turns-1 || !strings.Contains(st.Dispatches[0].Reason, "trailing data") {
				t.Fatalf("invalid replies were not recorded and charged exactly: %+v", st)
			}
		})
	}
}

func TestInvalidPayloadRetryRetainsDeliveredInputsAcrossRestart(t *testing.T) {
	e := retrySupervisor(t, 2, nil)
	st := start(t, e)
	nextMessage := func() Message {
		d := st.Pending()[0]
		st = apply(t, e, st, CommitDispatch{d.ID})
		st = apply(t, e, st, AckDispatch{d.ID})
		m, err := e.Message(st, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	lead := nextMessage()
	st = apply(t, e, st, report(lead, del("facts", "a", "find facts")))
	analyst := nextMessage()
	st = apply(t, e, st, report(analyst, complete("analyst findings")))
	continued := nextMessage()
	rejected := invalidPayload(continued)
	st = apply(t, e, st, rejected)
	m, err := e.Message(st, st.Pending()[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var restored State
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	restarted := retrySupervisor(t, 2, nil)
	replayed, err := restarted.Message(restored, m.DispatchID)
	if err != nil || !reflect.DeepEqual(replayed, m) {
		t.Fatalf("retry intent did not survive restart: %+v %v", replayed, err)
	}
	if m.Kind != DispatchContinue || m.Goal.Text != "investigate" || len(m.Results) != 1 ||
		m.Results[0].Result.Text != "analyst findings" || !strings.Contains(m.PayloadError, "trailing data") {
		t.Fatalf("retry lost original input or diagnostic: %+v", m)
	}
	if _, err := restarted.Apply(restored, rejected); !errors.Is(err, ErrStaleTurn) {
		t.Fatalf("stale failure was not rejected: %v", err)
	}
	st = apply(t, restarted, restored, CommitDispatch{m.DispatchID})
	st = apply(t, restarted, st, AckDispatch{m.DispatchID})
	st = apply(t, restarted, st, report(m, finalize("article")))
	if st.Phase != PhaseSucceeded || st.Result().Text != "article" || st.Tasks[0].PayloadRetries != 1 ||
		st.Counters.TokensUsed != 40 || st.Counters.TokensReserved != 0 {
		t.Fatalf("correction did not complete with exact accounting: %+v", st)
	}
}

func TestInvalidPayloadRetryAllowanceDoesNotResetAfterDelegation(t *testing.T) {
	e := retrySupervisor(t, 1, nil)
	st := run(t, e, start(t, e), func(m Message) Event {
		if m.Recipient == "a" {
			return report(m, complete("findings"))
		}
		if m.Turn == 2 {
			return report(m, del("facts", "a", "find facts"))
		}
		return invalidPayload(m)
	})
	if st.Phase != PhaseFailed || !strings.Contains(st.Outcome.Reason, ReasonPayloadRetryLimit) ||
		st.Tasks[0].PayloadRetries != 1 || st.Tasks[0].Turns != 3 || st.Counters.Turns != 4 {
		t.Fatalf("retry allowance reset on a later turn: %+v", st)
	}
}

func TestInvalidPayloadRetriesDoNotRetryExecutionOrPolicyFailures(t *testing.T) {
	for name, behave := range map[string]func(Message) Event{
		"execution failed":           func(m Message) Event { return failed(m) },
		"unauthorized recipient":     func(m Message) Event { return report(m, del("bad", "unknown", "g")) },
		"invalid strategy operation": func(m Message) Event { return report(m, complete("not final")) },
	} {
		t.Run(name, func(t *testing.T) {
			e := retrySupervisor(t, 2, nil)
			st := run(t, e, start(t, e), behave)
			if st.Phase != PhaseFailed || st.Tasks[0].Turns != 1 || st.Tasks[0].PayloadRetries != 0 {
				t.Fatalf("non-payload failure retried: %+v", st)
			}
		})
	}
}

func TestInvalidPayloadReplyDuringStopDoesNotRetry(t *testing.T) {
	e := retrySupervisor(t, 2, nil)
	st := start(t, e)
	d := st.Pending()[0]
	st = apply(t, e, st, CommitDispatch{d.ID})
	st = apply(t, e, st, AckDispatch{d.ID})
	msg, err := e.Message(st, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	st = apply(t, e, st, Stop{Phase: PhaseCancelled, Reason: ReasonCancelled})
	st = apply(t, e, st, invalidPayload(msg))
	if st.Phase != PhaseCancelled || st.Tasks[0].PayloadRetries != 0 || st.Counters.Turns != 1 {
		t.Fatalf("stopped activation dispatched correction: %+v", st)
	}
}

func TestInvalidPayloadRetriesArePerParallelTask(t *testing.T) {
	c := baseCollab(api.CollaborationStrategyParallel, "a", "b", "s")
	c.Parallel = &api.CollaborationParallel{
		Branches: []api.CollaborationBranch{{Member: "a"}, {Member: "b"}}, Synthesizer: "s",
	}
	c.Limits.MaxInvalidPayloadRetries = 1
	e := newEngine(t, c)
	st := run(t, e, start(t, e), func(m Message) Event {
		if m.Recipient == "s" {
			return report(m, finalize("article"))
		}
		if m.Turn == 1 {
			return invalidPayload(m)
		}
		return report(m, complete("findings"))
	})
	if st.Phase != PhaseSucceeded || st.Tasks[0].PayloadRetries != 1 || st.Tasks[1].PayloadRetries != 1 ||
		st.Counters.Turns != 5 || st.Counters.TokensUsed != 50 {
		t.Fatalf("parallel tasks did not receive independent bounded corrections: %+v", st)
	}
}

func TestDefinitionRejectsNegativeInvalidPayloadRetries(t *testing.T) {
	c := baseCollab(api.CollaborationStrategySupervisor, "lead", "a")
	c.Supervisor = &api.CollaborationSupervisor{Coordinator: "lead"}
	allow(c, [2]string{"lead", "a"})
	c.Limits.MaxInvalidPayloadRetries = -1
	if _, err := NewDefinition(c); err == nil || !strings.Contains(err.Error(), "maxInvalidPayloadRetries") {
		t.Fatalf("invalid stored retry configuration accepted: %v", err)
	}
}
