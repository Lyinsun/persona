package directionwake

import (
	"context"
	"time"
)

// HeldHost is the root-manager surface the held-decision fallback policy calls back into. The root
// *Service implements it; the component owns the timing/dedup decision and the sequence, the root
// keeps the acceptance ledger, delivery and escalation.
type HeldHost interface {
	// HeldAskCopy returns the current held ask facts for a todo.
	HeldAskCopy(id string) (DecisionFacts, bool)
	// DecisionDismissed reports whether the owner hid/dismissed the decision.
	DecisionDismissed(ctx context.Context, todoID string) (bool, error)
	// EndWait clears the held-for-briefing state for a dismissed decision.
	EndWait(ctx context.Context, id string, askedAt time.Time) bool
	// MarkMainTold persists MainToldAt; false when already told or unwritable.
	MarkMainTold(ctx context.Context, id string) bool
	// TellMainHeld delivers the held escalation to the main conversation.
	TellMainHeld(ctx context.Context, id string, facts DecisionFacts)
}

// NotifyFallback is the no-briefing fallback (#33596 B): a held leader/background decision that no
// briefing will bring to the owner is told to main once after FallbackAfter, still without a phone
// push. It returns true when main was told. The root sweep calls it only when no facts briefing is
// on and the decision qualifies for escalation (heldEscalates).
func NotifyFallback(ctx context.Context, h HeldHost, id string, a DecisionFacts, now time.Time, escalates bool) bool {
	if !escalates || !HeldFallbackDue(a.AskedAt, a.MainToldAt, now, FallbackAfter) {
		return false
	}
	cur, ok := h.HeldAskCopy(id)
	if !ok || !HeldForBriefing(cur) || !cur.AskedAt.Equal(a.AskedAt) || !cur.MainToldAt.IsZero() {
		return false
	}
	dismissed, err := h.DecisionDismissed(ctx, id)
	if err != nil {
		return false // not known: the next sweep asks again
	}
	if dismissed {
		h.EndWait(ctx, id, cur.AskedAt)
		return false
	}
	if !h.MarkMainTold(ctx, id) {
		return false
	}
	h.TellMainHeld(ctx, id, cur)
	return true
}
