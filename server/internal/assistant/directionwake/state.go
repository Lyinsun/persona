// Package directionwake classifies what will wake a direction conversation: running or queued work,
// scheduled follow-ups, watches, future parks and open user decisions.
//
// It is pure: the assistant root gathers plain snapshots from its stores and the predicates decide
// from them, so the same classification is unit-tested with fabricated facts and reused by the
// direction state checks (#33595, #33596).
//
//persona:layer library
package directionwake

import "time"

// State is the read-only answer to "what will wake this direction now?". Zero values mean the
// direction has nothing scheduled; a held can_wait decision is a blocker rather than a wake.
type State struct {
	// Active is open work the direction is pushing: running or queued supervised tasks.
	Active int
	// Followups is enabled schedule tasks sourced from the leader conversation with a next run.
	Followups int
	// Watches is active park watches, external watches and agent waits on the direction's todos.
	Watches int
	// Parked is parks whose Until is still in the future.
	Parked int
	// HeldAsks are todo ids whose can_wait decision is held for a briefing and not pushed.
	HeldAsks []string
	// OwnerAsks is open decisions or cards already pushed and waiting on the owner.
	OwnerAsks int
	// LastTurnEnd is when the direction conversation's last turn ended; zero when unknown.
	LastTurnEnd time.Time
}

// Todo is one direction todo's wake-relevant facts, gathered by the root from its ledger.
type Todo struct {
	ID string
	// Active is running or queued work (a live plan-approval card, an active linked agent or a queued plan).
	Active bool
	// Watch is an active park watch, external watch or agent wait.
	Watch bool
	// ParkedUntil is the park's end; zero or in the past means no future park.
	ParkedUntil time.Time
	// HeldAsk marks a can_wait decision held for a briefing on this todo.
	HeldAsk bool
	// OwnerAsk marks an open, already-pushed owner decision or card on this todo.
	OwnerAsk bool
}

// Inputs are the facts Count classifies. Now is injected so tests are deterministic.
type Inputs struct {
	Now time.Time
	// Todos are the direction's open todos with their wake facts.
	Todos []Todo
	// Followups is the number of matching enabled schedule tasks with a next run.
	Followups int
	// ExcludeTodo drops one todo from the scheduled counters (the decision being reviewed): its
	// held/owner asks are still recorded. This is the "remove this task, then ask what remains" check.
	ExcludeTodo string
}

// Count builds the wake state from plain facts. It never reads state and never errors: callers that
// cannot gather the facts must not call it and instead report the read as failed (fail closed).
func Count(in Inputs) State {
	w := State{Followups: in.Followups}
	for _, t := range in.Todos {
		excluded := t.ID != "" && t.ID == in.ExcludeTodo
		if !excluded {
			if t.Active {
				w.Active++
			}
			if t.Watch {
				w.Watches++
			}
			if !t.ParkedUntil.IsZero() && in.Now.Before(t.ParkedUntil) {
				w.Parked++
			}
		}
		if t.HeldAsk {
			w.HeldAsks = append(w.HeldAsks, t.ID)
		}
		if t.OwnerAsk {
			w.OwnerAsks++
		}
	}
	return w
}

// NothingScheduled reports no running or queued work, follow-up, watch or future park: nothing the
// hub will wake the direction with on its own. Held and owner decisions are blockers, not wakes.
func (w State) NothingScheduled() bool {
	return w.Active == 0 && w.Followups == 0 && w.Watches == 0 && w.Parked == 0
}

// OnlyHeldDecisionLeft reports the state #33596 acts on: after the reviewed task is removed from the
// scheduled counters, nothing remains except at least one held can_wait decision.
func (w State) OnlyHeldDecisionLeft() bool {
	return w.NothingScheduled() && len(w.HeldAsks) > 0
}

// HeldFallbackDue says a decision kept for a briefing has waited long enough without being told to
// main that the no-briefing fallback (#33596 B) should tell main once. toldAt non-zero means it was
// already told (the callers persist it), so it never repeats.
func HeldFallbackDue(askedAt, toldAt, now time.Time, after time.Duration) bool {
	return toldAt.IsZero() && !askedAt.IsZero() && after > 0 && !now.Before(askedAt.Add(after))
}
