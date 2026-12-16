package assistant

import (
	"context"
	"strings"
	"time"
)

// The stall/stuck watch judges an Agent against how long it has been quiet. Two self-service
// corrections keep it from crying wolf:
//
//   - a new work round (the same to-do handed to another Agent, or a resume after review) starts
//     a fresh estimate-sized deadline instead of inheriting the first round's;
//   - the Agent may declare a bounded quiet window (a long build, a test run) inside which the
//     stall signals stay quiet. The horizon is capped so a declaration can never silence
//     supervision indefinitely.
//
// Every rule here is pure and clock-injected so the watch and its tests agree.

// superviseQuietMax is the longest single quiet window an Agent may declare. It is deliberately
// short enough that a genuinely long job renews its declaration from real progress, and long
// enough to cover a typical build/test run.
const superviseQuietMax = 2 * time.Hour

// ParseQuietUntil parses an agent-declared end of a quiet window (RFC 3339) at now. A missing or
// unparseable value, or one already in the past, yields ok=false. A future horizon beyond the
// server cap is truncated to now+superviseQuietMax: the declaration is honored, but never for
// longer than the bound.
func ParseQuietUntil(raw string, now time.Time) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false
	}
	at = at.UTC()
	if !at.After(now) {
		return time.Time{}, false
	}
	if capAt := now.Add(superviseQuietMax); at.After(capAt) {
		at = capAt
	}
	return at, true
}

// quietWindowActive reports whether a declared window still covers now. A nil or expired window
// never suppresses a signal.
func quietWindowActive(until *time.Time, now time.Time) bool {
	return until != nil && until.After(now)
}

// supervisionRoundAnchor is when the current work round began: a reopen, a resume stamp, or the
// link time of the newest active Agent. It is the clock a hub-derived estimate deadline restarts
// from on reassignment or resume. It returns the zero time when the to-do carries no round evidence.
func supervisionRoundAnchor(t Todo) time.Time {
	var anchor time.Time
	consider := func(at time.Time) {
		if at.After(anchor) {
			anchor = at
		}
	}
	if t.ReopenedAt != nil {
		consider(t.ReopenedAt.UTC())
	}
	if v := t.Supervision; v != nil && v.ResumedAt != nil {
		consider(v.ResumedAt.UTC())
	}
	for _, a := range activeTodoAgents(t) {
		consider(a.LinkedAt.UTC())
	}
	return anchor
}

// RoundResetDue is the fresh deadline a hub-derived estimate clock gets for the current round:
// the round anchor plus the same autoDueSpan the first start used. ok is false when no round
// anchor is known (the caller keeps the stored deadline).
func RoundResetDue(t Todo, now time.Time) (time.Time, bool) {
	anchor := supervisionRoundAnchor(t)
	if anchor.IsZero() {
		return time.Time{}, false
	}
	expect := 0
	if t.Supervision != nil {
		expect = t.Supervision.ExpectMinutes
	}
	return anchor.Add(autoDueSpan(expect)).UTC().Truncate(time.Minute), true
}

// deadlineIsHubDerived reports whether the to-do's current deadline is one the hub derived from an
// estimate: some plan task for this to-do recorded it as dueAuto with the very same value. A
// deadline the owner gave (task_plan due, a to-do edit) never matches and stays committed.
func deadlineIsHubDerived(t Todo, plans []*TaskPlan) bool {
	current := todoDueString(t)
	if current == "" {
		return false
	}
	for _, p := range plans {
		if p == nil {
			continue
		}
		for _, pt := range p.Tasks {
			if pt.TodoID == t.ID && pt.DueSource == dueAuto && pt.Due == current {
				return true
			}
		}
	}
	return false
}

// effectiveOverdueDue is the deadline the overdue arm of the stuck watch judges against.
//
// An explicit/committed deadline is honored exactly as stored. A hub-derived estimate deadline is
// restarted from the current round's anchor when that gives a later moment, so a to-do reassigned
// to a new Agent or resumed after review is not judged against the first round's clock. When the
// round anchor cannot move the deadline forward the stored value stands. The plan history is used
// to tell a hub-derived deadline from an owner-committed one; a failed or empty history falls back
// to the stored value unchanged, so an explicit deadline is never moved by mistake.
func effectiveOverdueDue(t Todo, loc *time.Location, plans []*TaskPlan, now time.Time) (time.Time, bool) {
	stored, has := t.dueBy(loc)
	if !has {
		return time.Time{}, false
	}
	if !deadlineIsHubDerived(t, plans) {
		return stored, true
	}
	if reset, ok := RoundResetDue(t, now); ok && reset.After(stored) {
		return reset, true
	}
	return stored, true
}

// overdueDueForTask is effectiveOverdueDue reading the plan history through the shared reads, so
// one supervision sweep reads the plans at most once. A history read error leaves the stored
// deadline in force.
func overdueDueForTask(ctx context.Context, history func(context.Context) ([]*TaskPlan, error), t Todo, loc *time.Location, now time.Time) (time.Time, bool) {
	stored, has := t.dueBy(loc)
	if !has {
		return time.Time{}, false
	}
	reset, ok := RoundResetDue(t, now)
	if !ok || !reset.After(stored) {
		return stored, true // no round anchor, or the round's clock does not move the deadline later
	}
	if history == nil {
		return stored, true // cannot tell a derived deadline from a committed one: keep the stored value
	}
	plans, err := history(ctx)
	if err != nil {
		return stored, true
	}
	return effectiveOverdueDue(t, loc, plans, now)
}

// clearQuietForNewRound drops a quiet declaration when a new Agent round starts. It is a ledger
// change predicate for updateSupervision.
func clearQuietForNewRound(v *Supervision) bool {
	if v == nil || v.QuietUntil == nil {
		return false
	}
	v.QuietUntil = nil
	return true
}
