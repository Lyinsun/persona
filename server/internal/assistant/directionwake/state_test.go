package directionwake

import (
	"testing"
	"time"
)

// All fixtures are fabricated placeholders.

func TestCountStates(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	future := now.Add(2 * time.Hour)

	cases := []struct {
		name string
		in   Inputs
		want State
	}{
		{
			name: "a running task",
			in:   Inputs{Now: now, Todos: []Todo{{ID: "t1", Active: true}}},
			want: State{Active: 1},
		},
		{
			name: "a follow-up",
			in:   Inputs{Now: now, Followups: 1},
			want: State{Followups: 1},
		},
		{
			name: "a watch",
			in:   Inputs{Now: now, Todos: []Todo{{ID: "t1", Watch: true}}},
			want: State{Watches: 1},
		},
		{
			name: "a future park",
			in:   Inputs{Now: now, Todos: []Todo{{ID: "t1", ParkedUntil: future}}},
			want: State{Parked: 1},
		},
		{
			name: "nothing at all",
			in:   Inputs{Now: now},
			want: State{},
		},
		{
			name: "only a held can_wait decision blocks",
			in:   Inputs{Now: now, Todos: []Todo{{ID: "t1", HeldAsk: true}}},
			want: State{HeldAsks: []string{"t1"}},
		},
		{
			name: "a past park does not count",
			in:   Inputs{Now: now, Todos: []Todo{{ID: "t1", ParkedUntil: now.Add(-time.Minute)}}},
			want: State{},
		},
		{
			name: "an already pushed owner ask is not a scheduled wake",
			in:   Inputs{Now: now, Todos: []Todo{{ID: "t1", OwnerAsk: true}}},
			want: State{OwnerAsks: 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Count(tc.in)
			if got.Active != tc.want.Active || got.Followups != tc.want.Followups ||
				got.Watches != tc.want.Watches || got.Parked != tc.want.Parked ||
				got.OwnerAsks != tc.want.OwnerAsks {
				t.Fatalf("counts = %+v, want counts %+v", got, tc.want)
			}
			if len(got.HeldAsks) != len(tc.want.HeldAsks) {
				t.Fatalf("held asks = %v, want %v", got.HeldAsks, tc.want.HeldAsks)
			}
		})
	}
}

func TestNothingScheduledAndOnlyHeld(t *testing.T) {
	now := time.Now()
	heldOnly := Count(Inputs{Now: now, Todos: []Todo{{ID: "t1", HeldAsk: true}}})
	if !heldOnly.NothingScheduled() || !heldOnly.OnlyHeldDecisionLeft() {
		t.Fatalf("held-only state should be nothing-scheduled and only-held: %+v", heldOnly)
	}
	if heldOnly.OnlyHeldDecisionLeft() == false {
		t.Fatal("expected true")
	}

	running := Count(Inputs{Now: now, Todos: []Todo{{ID: "t1", Active: true, HeldAsk: true}}})
	if running.NothingScheduled() || running.OnlyHeldDecisionLeft() {
		t.Fatalf("a running task means work remains: %+v", running)
	}

	followup := Count(Inputs{Now: now, Followups: 1, Todos: []Todo{{ID: "t1", HeldAsk: true}}})
	if followup.NothingScheduled() || followup.OnlyHeldDecisionLeft() {
		t.Fatalf("a follow-up means the leader left work scheduled: %+v", followup)
	}

	watch := Count(Inputs{Now: now, Todos: []Todo{{ID: "t1", Watch: true, HeldAsk: true}}})
	if watch.NothingScheduled() || watch.OnlyHeldDecisionLeft() {
		t.Fatalf("a watch means a wake remains: %+v", watch)
	}

	park := Count(Inputs{Now: now, Todos: []Todo{{ID: "t1", ParkedUntil: now.Add(time.Hour), HeldAsk: true}}})
	if park.NothingScheduled() || park.OnlyHeldDecisionLeft() {
		t.Fatalf("a future park means a wake remains: %+v", park)
	}

	noAsk := Count(Inputs{Now: now})
	if !noAsk.NothingScheduled() || noAsk.OnlyHeldDecisionLeft() {
		t.Fatalf("empty state is nothing-scheduled but has no held decision: %+v", noAsk)
	}
}

func TestExcludeTodoRemovesItsScheduledCountersButKeepsHeldAsk(t *testing.T) {
	now := time.Now()
	// The reviewed task itself is in needs_user, so the root already marks it inactive; the
	// explicit exclusion is the defense-in-depth "remove this task" the design asks for.
	w := Count(Inputs{
		Now:         now,
		ExcludeTodo: "t1",
		Todos: []Todo{
			{ID: "t1", Active: true, Watch: true, ParkedUntil: now.Add(time.Hour), HeldAsk: true},
			{ID: "t2", Active: true},
		},
	})
	if w.Active != 1 || w.Watches != 0 || w.Parked != 0 {
		t.Fatalf("excluded task counters not removed: %+v", w)
	}
	if len(w.HeldAsks) != 1 || w.HeldAsks[0] != "t1" {
		t.Fatalf("the held ask must still be recorded: %v", w.HeldAsks)
	}
	if w.OnlyHeldDecisionLeft() {
		t.Fatalf("the other running task means it is not held-only: %+v", w)
	}
}

func TestHeldFallbackDue(t *testing.T) {
	asked := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name          string
		asked, told   time.Time
		now           time.Time
		want          bool
	}{
		{"not yet two hours", asked, time.Time{}, asked.Add(2*time.Hour - time.Minute), false},
		{"two hours one minute", asked, time.Time{}, asked.Add(2*time.Hour + time.Minute), true},
		{"exactly two hours", asked, time.Time{}, asked.Add(2 * time.Hour), true},
		{"already told", asked, asked.Add(time.Hour), asked.Add(5 * time.Hour), false},
		{"no asked time", time.Time{}, time.Time{}, asked.Add(3 * time.Hour), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := HeldFallbackDue(c.asked, c.told, c.now, 2*time.Hour); got != c.want {
				t.Fatalf("due = %v, want %v", got, c.want)
			}
		})
	}
}
