// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package driver

import (
	"strings"
	"testing"

	api "github.com/kognition-ai/kognition/api/v1alpha1"
	"github.com/kognition-ai/kognition/internal/collaboration"
)

// A valid reply at the configured content limit can make the terminal ledger too large
// to persist (the final result is stored in the task and in the outcome). The step must
// end as a failure that the ledger can save and load again, with usage retained
// (review of #62).
func TestOverBudgetFinalResultEndsAsAPersistedStateTooLargeFailure(t *testing.T) {
	c := collab(api.CollaborationStrategySupervisor, "lead", "a")
	c.Supervisor = &api.CollaborationSupervisor{Coordinator: "lead"}
	c.Limits.MaxContentBytes = 614400
	allow(c, [2]string{"lead", "a"})
	d, led := build(t, c, newScripted(func(m collaboration.Message) Observation {
		return done(m, collaboration.Operation{Kind: collaboration.OpFinalize, Result: strings.Repeat("r", 600<<10)})
	}))
	if err := d.Begin(bg, "go"); err != nil {
		t.Fatal(err)
	}

	st := finish(t, d)
	if st.Phase != collaboration.PhaseFailed || st.Outcome == nil || st.Outcome.Reason != collaboration.ReasonStateTooLarge {
		t.Fatalf("outcome = %s %+v, want a StateTooLarge failure", st.Phase, st.Outcome)
	}

	loaded, _, err := led.Load(bg)
	if err != nil {
		t.Fatalf("the persisted terminal ledger cannot be loaded: %v", err)
	}
	if loaded.Phase != collaboration.PhaseFailed || loaded.Counters.TokensUsed != 10 || loaded.Counters.TokensReserved != 0 {
		t.Fatalf("persisted ledger = %s %+v, want a failure that kept the 10 reported tokens", loaded.Phase, loaded.Counters)
	}
}
