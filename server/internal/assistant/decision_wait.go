package assistant

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/directionwake"
	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistant/schedulebackoff"
)

// Decisions that can wait (#4930, docs/assistant/todos.md "Decisions that can wait"): a supervisor's needs_user review
// may say its decision can wait (task_review can_wait). Such a decision is raised without a push to the owner's phone
// and without a card: it is on its to-do at once (Needs you in the apps, the board), and the next briefing with facts
// lists it under "To verify" with its recommendation, where it is answered. It is the same ask as any decision's
// (acceptAsk, ForBriefing set while it waits for a briefing), so its default, its recheck and the owner's fixed
// answers are unchanged. A decision that cannot be undone or that other people will see, and one a daily briefing
// with facts is on but not due for in time (decisionWaits), is pushed as before. One that the briefing on did not
// bring to the owner is pushed after all (sweepWaitingDecisions), so it is late at worst, never lost. With no daily
// briefing with facts on at all, a decision that can wait is never pushed: it stays in Needs you, where the owner
// answers it, and its reversible default is taken at its deadline as any other's (the supervisor's call that it can
// wait is not overruled by turning briefings off).

const (
	// decisionWaitDeadline: a decision is held only when a briefing is due at least this long before its deadline, so
	// one whose deadline is nearer than this when it is raised is always pushed.
	decisionWaitDeadline = 12 * time.Hour
	// decisionWaitNotice: a held decision that no briefing brought to the owner is pushed once its deadline is this
	// near: an hour after the latest briefing it could count on, and with this long left to answer.
	decisionWaitNotice = 11 * time.Hour
	// decisionWaitFor: a decision is held only when a briefing is due within this long, and one that no briefing
	// brought to the owner this long after it was raised is pushed.
	decisionWaitFor = 24 * time.Hour
)

// Why a decision marked can_wait is pushed all the same, as task_review's answer says it.
const (
	waitNoNeverDefault = "it cannot be undone or other people will see it"
	waitNoDeadline     = "its deadline is within 12 hours"
	waitNoBriefingSoon = "no daily briefing is due within 24 hours"
	waitNoBriefingTime = "no daily briefing is due at least 12 hours before its deadline"
	waitNotKept        = "it could not be kept as held"
)

// decisionWaits says a decision marked can_wait is held for the briefing when raised at now: why only the owner decides
// (why), its deadline (zero: none) and whether taking its recommendation at the deadline can be undone. Else why not,
// in the words task_review answers with. The briefing has to come while the owner still has decisionWaitDeadline to
// answer: the deadline is counted from when the decision is raised, not from when they are told.
func (s *Service) decisionWaits(ctx context.Context, why string, deadline time.Time, reversible bool, now time.Time) (bool, string) {
	switch {
	case cannotUndo(why, deadline, reversible):
		return false, waitNoNeverDefault
	case !deadline.IsZero() && deadline.Sub(now) < decisionWaitDeadline:
		return false, waitNoDeadline
	}
	switch due := s.briefingDue(ctx, now); {
	case due.IsZero():
		return true, "" // no briefing at all: Needs you only, never a push
	case due.Sub(now) > decisionWaitFor:
		return false, waitNoBriefingSoon
	case !deadline.IsZero() && due.After(deadline.Add(-decisionWaitDeadline)):
		return false, waitNoBriefingTime
	}
	return true, ""
}

// cannotUndo: a decision that cannot be undone or that other people will see: why only the owner decides says so
// (neverDefault), or taking it at its deadline could not be undone. Such a decision is never held for a briefing
// (decisionWaits), and answering it is open (askRisk): the owner answers it after a look, never from a row or the lock
// screen.
func cannotUndo(why string, deadline time.Time, reversible bool) bool {
	return neverDefault(why) || !deadline.IsZero() && !reversible
}

// briefingDue is when the next daily routine with facts runs after now, zero when none is on: the routines the
// questions that can wait count on (laterBriefed).
func (s *Service) briefingDue(ctx context.Context, now time.Time) time.Time {
	loc := s.location(ctx)
	sc, err := s.schedule().LockedSchedule(ctx)
	if err != nil {
		return time.Time{}
	}
	defer sc.Mu.Unlock()
	var due time.Time
	for _, t := range sc.Tasks {
		if !t.Enabled || !t.Facts || t.Repeat != schedule.RepeatDaily {
			continue
		}
		if at := schedulebackoff.NextDailyRun(t.Time, t.Weekdays, now, loc); !at.IsZero() && (due.IsZero() || at.Before(due)) {
			due = at
		}
	}
	return due
}

// waitOver says why decision a, held for a briefing since it was raised, is pushed after all at now ("": it still
// waits). briefed: a daily briefing with facts is on. With none on, nothing will bring it to the owner but Needs you,
// and it stays there unpushed (decisionWaits).
func waitOver(a *acceptAsk, briefed bool, now time.Time) string {
	switch {
	case !briefed:
		return ""
	case now.Sub(a.AskedAt) >= decisionWaitFor:
		return "no briefing brought it to the owner within 24 hours"
	case !a.Deadline.IsZero() && a.DueAt.IsZero() && !now.Before(a.Deadline.Add(-decisionWaitNotice)):
		return "no briefing brought it to the owner and its deadline is within 11 hours"
	}
	return ""
}

// sweepWaitingDecisions pushes each decision held for a briefing that none brought to the owner in time (waitOver).
// The hold ends once the hub took the push (or none is due: a muted or health conversation's); a push the hub did not
// take leaves it held, and the next sweep tries again. Its card is then due as when a decision is raised
// (retryAcceptance, counted from the push), and a leader's is told to the main conversation now, not when it was
// raised. One the owner hid has been seen: its wait ends without a push.
func (s *Service) sweepWaitingDecisions(now time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	b := &s.accept
	b.mu.Lock()
	if !s.loadAcceptLocked(ctx) {
		b.mu.Unlock()
		return
	}
	held := map[string]acceptAsk{}
	for id, a := range b.asks {
		if heldForBriefing(a) {
			held[id] = *a
		}
	}
	b.mu.Unlock()
	if len(held) == 0 {
		return // nothing is held: the schedule is not even read
	}
	briefed := s.laterBriefed(ctx)
	ids := make([]string, 0, len(held))
	for id := range held {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		a := held[id]
		t, ok := s.todoNow(id)
		if !ok || acceptAskEnded(&a, t) || acceptAskStale(&a, t) || !a.RecheckAt.IsZero() {
			continue // it is over, or is back with its supervisor for fresh facts
		}
		if !briefed {
			// No briefing on: the decision stays in Needs you and is never pushed, but after a
			// long enough hold main is told once (#33596 B), still without a phone push.
			s.heldMainFallbackNotify(ctx, id, &a, t, now)
			continue
		}
		why := waitOver(&a, briefed, now)
		if why == "" {
			continue // it still waits
		}
		dismissed, err := s.decisionDismissed(ctx, t)
		if err != nil {
			continue // not known: the next sweep asks again
		}
		if dismissed {
			s.endWait(ctx, id, a.AskedAt, time.Time{})
			continue
		}
		if cur, ok := s.askCopy(id); !ok || !heldForBriefing(&cur) || !cur.AskedAt.Equal(a.AskedAt) {
			continue // answered, or a briefing brought it to the owner, while the others were pushed
		}
		if _, err := s.pushDecisionErr(ctx, id); err != nil {
			s.logf("task %s: its decision could wait, but %s: its push did not go out (tried again on the next sweep)", id, why)
			continue
		}
		if !s.endWait(ctx, id, a.AskedAt, now) {
			continue
		}
		s.logf("task %s: its decision could wait, but %s: pushed", id, why)
		if s.heldEscalates(ctx, t, &a) && a.MainToldAt.IsZero() { // held back when it was raised (supervise_review.go); told once already skips
			s.escalateToMain(ctx, cmp.Or(a.RaisedBy, t.Supervision.Supervisor), t, t.Supervision.Round, a.Reason, a.Recommend, false)
		}
	}
}

// heldEscalates: the main conversation is told of task t's held decision a now that it is pushed: a leader conversation
// or the background supervisor raised it (RaisedBy; the background supervisor's tasks name the main conversation in
// their ledgers, so the ledger alone does not say). One kept by a manager from before RaisedBy is told when its task
// is a leader's, as it was then.
func (s *Service) heldEscalates(ctx context.Context, t Todo, a *acceptAsk) bool {
	if t.Supervision == nil {
		return false
	}
	role := s.supervisionRoleOf(ctx, cmp.Or(a.RaisedBy, t.Supervision.Supervisor))
	return role.IsLeader() || role.IsBackground()
}

// heldForBriefing: a is a decision that waits for a briefing to bring it to the owner.
func heldForBriefing(a *acceptAsk) bool {
	return a != nil && decideAsk(a) && a.ForBriefing && !a.AskedAt.IsZero() && a.AcceptedAt.IsZero() && a.AgentReply == nil
}

// waitsForBriefing: task id's decision is kept and held for a briefing.
func (s *Service) waitsForBriefing(id string) bool {
	a, ok := s.askCopy(id)
	return ok && heldForBriefing(&a)
}

// endWait marks task id's decision asked at as no longer held for a briefing; false when it is not held (answered,
// brought to the owner by a briefing meanwhile, or another round asks). pushed (zero: it was not) is when it was
// pushed after all: its card is due from then. A write that fails is logged and the hold stays ended in memory: the
// push went, and it is not sent every minute while the store is away (after a restart it goes once more).
func (s *Service) endWait(ctx context.Context, id string, asked, pushed time.Time) bool {
	b := &s.accept
	b.mu.Lock()
	defer b.mu.Unlock()
	cur := b.asks[id]
	if !heldForBriefing(cur) || !cur.AskedAt.Equal(asked) {
		return false
	}
	cur.ForBriefing, cur.RaisedBy = false, ""
	if !pushed.IsZero() {
		cur.PushedAt, cur.NoCard = pushed.UTC(), false
	}
	s.saveAcceptLocked(ctx)
	return true
}

// briefListed: a briefing with the rows of f reached the owner: its run ended and its finished push says its counts,
// and the run's `brief` item lists every row (briefPush). The decisions among them that were held for a briefing have
// now been put to the owner: they are not pushed later (sweepWaitingDecisions). Only the round the row was made for
// counts. The rows a briefing's Lark card shows end their hold the same way (briefAsked).
func (s *Service) briefListed(f *briefFacts) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b := &s.accept
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.loadAcceptLocked(ctx) {
		return
	}
	changed := false
	for _, r := range f.Accept {
		if a := b.asks[r.ID]; a != nil && a.ForBriefing && a.AskedAt.Equal(r.Asked) {
			a.ForBriefing, changed = false, true
		}
	}
	if changed {
		s.saveAcceptLocked(ctx)
	}
}

// heldMainFallbackAfter is how long a held decision with no briefing on waits before the main
// conversation is told once (#33596 B). The supervisor's can_wait call still governs the phone:
// nothing is pushed, only main is informed.
const heldMainFallbackAfter = 2 * time.Hour

// directionWakeCheck reads, without writing, what would wake leader's direction now: running or
// queued tasks, follow-up schedules sourced from the leader conversation, watches, future parks and
// open decisions. excludeTodoID removes the decision under review from the scheduled counters (the
// "remove this task, what remains" check). ok is false when the schedule or the todo ledger cannot
// be read; callers then fail closed and do not notify (#33595/#33596).
func (s *Service) directionWakeCheck(ctx context.Context, leader, excludeTodoID string, now time.Time) (directionwake.State, bool) {
	tasks, _, _, err := s.schedule().PeekSchedule(ctx)
	if err != nil {
		return directionwake.State{}, false
	}
	loc := s.location(ctx)
	followups := 0
	for _, t := range tasks {
		if strings.TrimSpace(t.SessionID) == leader && directionFollowupActive(t, now, loc) {
			followups++
		}
	}
	if err := s.ensureTodosLoaded(ctx); err != nil {
		return directionwake.State{}, false
	}
	b := &s.accept
	b.mu.Lock()
	acceptOK := s.loadAcceptLocked(ctx)
	asks := make(map[string]acceptAsk, len(b.asks))
	if acceptOK {
		for id, a := range b.asks {
			if a != nil {
				asks[id] = *a
			}
		}
	}
	b.mu.Unlock()
	leaders := s.settings(ctx).Leaders
	items := make([]directionwake.Todo, 0)
	s.todos.mu.RLock()
	for _, t := range s.todos.todos {
		if t == nil || t.DoneAt != nil || t.Cancelled() || !todoMatchesSupervisorDirection(*t, leader, leader, leaders) {
			continue
		}
		opts := make([]directionwake.TodoOption, 0, 4)
		if t.planPending || !directionIdle(t) && todoHasActiveAgent(*t) {
			opts = append(opts, directionwake.Active())
		}
		if v := t.Supervision; v != nil {
			if p := v.parking(); p != nil && !p.WatchStopped {
				if !p.Until.IsZero() {
					opts = append(opts, directionwake.ParkedUntil(p.Until))
				}
				if p.Evidence != nil && (p.Evidence.Watch != nil || p.Evidence.Kind == "watch") || p.AgentWait != nil {
					opts = append(opts, directionwake.Watch())
				}
			}
		}
		if pendingAgentWaitReview(*t, now) != nil || undispatchedExternalWait(*t) {
			opts = append(opts, directionwake.Watch())
		}
		if a, ok := asks[t.ID]; ok {
			switch {
			case heldForBriefing(&a):
				opts = append(opts, directionwake.HeldAsk())
			case decideAsk(&a) && a.AcceptedAt.IsZero() && a.AgentReply == nil:
				opts = append(opts, directionwake.OwnerAsk())
			}
		}
		items = append(items, directionwake.NewTodo(t.ID, opts...))
	}
	s.todos.mu.RUnlock()
	if !acceptOK {
		return directionwake.State{}, false
	}
	w := directionwake.Count(directionwake.NewInputs(now, followups, excludeTodoID, items...))
	s.admission.mu.Lock()
	w = w.WithActive(s.admission.directionClaims[leader])
	s.admission.mu.Unlock()
	return w, true
}

// directionFollowupActive reports an enabled schedule task with a next run, like staleScheduleHasNext
// but without the required todo_id: an independent schedule_followup has none. An overdue enabled
// task still counts because the scheduler owns its deferred run.
func directionFollowupActive(t schedule.Task, now time.Time, loc *time.Location) bool {
	if !t.Enabled || t.Done() {
		return false
	}
	next := schedulebackoff.ClampNext(t.Enabled, t.Next(now, loc), t.FailureBackoffUntil, now)
	if next.IsZero() {
		return false
	}
	if t.Repeat != schedule.RepeatOnce && !t.Until.IsZero() && (!now.Before(t.Until) || !next.Before(t.Until)) {
		return false
	}
	return true
}

// markAskMainTold records that id's held decision was told to main; false when it was already told,
// is not held, or the ledger cannot be written.
func (s *Service) markAskMainTold(ctx context.Context, id string) bool {
	b := &s.accept
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.loadAcceptLocked(ctx) {
		return false
	}
	a := b.asks[id]
	if a == nil || !a.MainToldAt.IsZero() {
		return false
	}
	a.MainToldAt = time.Now().UTC()
	s.saveAcceptLocked(ctx)
	return true
}

// heldMainFallbackNotify is the no-briefing fallback (#33596 B): a held leader/background decision
// that no briefing will bring to the owner is told to main once after heldMainFallbackAfter, still
// without a phone push. The held semantics and the owner's Needs-you answer are unchanged.
func (s *Service) heldMainFallbackNotify(ctx context.Context, id string, a *acceptAsk, t Todo, now time.Time) {
	if !s.heldEscalates(ctx, t, a) {
		return
	}
	if !directionwake.HeldFallbackDue(a.AskedAt, a.MainToldAt, now, heldMainFallbackAfter) {
		return
	}
	cur, ok := s.askCopy(id)
	if !ok || !heldForBriefing(&cur) || !cur.AskedAt.Equal(a.AskedAt) || !cur.MainToldAt.IsZero() {
		return
	}
	dismissed, err := s.decisionDismissed(ctx, t)
	if err != nil {
		return // not known: the next sweep asks again
	}
	if dismissed {
		s.endWait(ctx, id, cur.AskedAt, time.Time{})
		return
	}
	if !s.markAskMainTold(ctx, id) {
		return
	}
	s.escalateToMain(ctx, cmp.Or(cur.RaisedBy, t.Supervision.Supervisor), t, t.Supervision.Round, cur.Reason, cur.Recommend, true)
}
