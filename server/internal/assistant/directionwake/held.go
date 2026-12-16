package directionwake

import "time"

// Held-decision wait policy (#4930, decision_wait.go). These are pure rules over the facts the
// root acceptance ledger holds; the root Service keeps the store and delivery.
const (
	// WaitDeadline: a decision is held only when a briefing is due at least this long before
	// its deadline, so one whose deadline is nearer when raised is always pushed.
	WaitDeadline = 12 * time.Hour
	// WaitNotice: a held decision no briefing brought to the owner is pushed once its deadline is
	// this near (an hour after the latest briefing it could count on, with this long left).
	WaitNotice = 11 * time.Hour
	// WaitFor: a decision is held only when a briefing is due within this long, and one no
	// briefing brought to the owner this long after it was raised is pushed.
	WaitFor = 24 * time.Hour
	// FallbackAfter: with no facts briefing on, a held decision is told to main once after this
	// long (#33596 B), still without a phone push.
	FallbackAfter = 2 * time.Hour
)

// Why a can_wait decision is pushed all the same, in the words task_review answers with.
const (
	NoWaitNeverDefault = "it cannot be undone or other people will see it"
	NoWaitDeadline     = "its deadline is within 12 hours"
	NoWaitBriefingSoon = "no daily briefing is due within 24 hours"
	NoWaitBriefingTime = "no daily briefing is due at least 12 hours before its deadline"
	NotKept            = "it could not be kept as held"
)

// DecisionFacts is the subset of the acceptance ask the wait policy reads.
type DecisionFacts struct {
	Why         string
	Deadline    time.Time
	DueAt       time.Time
	AskedAt     time.Time
	AcceptedAt  time.Time
	MainToldAt  time.Time
	AgentReply  bool
	ForBriefing bool
}

// HeldForBriefing reports whether a decision is still held for a briefing: a decide ask raised with
// can_wait, not yet answered and without an agent reply, since it was asked.
func HeldForBriefing(d DecisionFacts) bool {
	return d.ForBriefing && !d.AskedAt.IsZero() && d.AcceptedAt.IsZero() && !d.AgentReply
}

// CannotUndo reports a decision that cannot be undone or that other people will see: the why-only
// fact (neverDefaultWhy, from the owner-decision wording) or taking its recommendation at the
// deadline could not be undone.
func CannotUndo(deadline time.Time, reversible, neverDefaultWhy bool) bool {
	return neverDefaultWhy || !deadline.IsZero() && !reversible
}

// Waits says whether a can_wait decision is held for the briefing when raised at now. briefingDue
// is when the next facts briefing runs (zero: none). It returns the reason it is not held, in the
// words task_review answers with.
func Waits(deadline time.Time, reversible, neverDefaultWhy bool, briefingDue, now time.Time) (bool, string) {
	switch {
	case CannotUndo(deadline, reversible, neverDefaultWhy):
		return false, NoWaitNeverDefault
	case !deadline.IsZero() && deadline.Sub(now) < WaitDeadline:
		return false, NoWaitDeadline
	}
	switch due := briefingDue; {
	case due.IsZero():
		return true, "" // no briefing at all: Needs you only, never a push
	case due.Sub(now) > WaitFor:
		return false, NoWaitBriefingSoon
	case !deadline.IsZero() && due.After(deadline.Add(-WaitDeadline)):
		return false, NoWaitBriefingTime
	}
	return true, ""
}

// WaitOver says why a decision held for a briefing since it was raised is pushed after all at now
// ("": it still waits). briefed: a daily briefing with facts is on; with none on it stays in Needs
// you unpushed.
func WaitOver(d DecisionFacts, briefed bool, now time.Time) string {
	switch {
	case !briefed:
		return ""
	case now.Sub(d.AskedAt) >= WaitFor:
		return "no briefing brought it to the owner within 24 hours"
	case !d.Deadline.IsZero() && d.DueAt.IsZero() && !now.Before(d.Deadline.Add(-WaitNotice)):
		return "no briefing brought it to the owner and its deadline is within 11 hours"
	}
	return ""
}
