package assistant

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/db"
)

// Every supervised task has a deadline. task_plan's due sets it (todo_create's forms); left out, a task on a to-do
// that already has one keeps it, and any other gets one from its estimate when it starts: twice the estimate, within
// [autoDueMin, autoDueMax], counted from the start. Past the deadline and still open, the stuck watch treats the task
// as stuck (overdueStuckOf): it wakes the task's supervisor and, when nobody acts within stuckEscalateAfter, the main
// conversation (stuck_watch.go). A supervisor that moves the deadline (todo_update's due) restarts the clock. A derived
// deadline nobody moved holds back while the task's Agents still visibly move (taskprojection.MovingWithin).

const (
	dueExplicit = "explicit" // task_plan's due
	dueKept     = "kept"     // the reused to-do's own
	dueAuto     = "auto"     // from the estimate
)

var (
	autoDueMin = 2 * time.Hour
	autoDueMax = 48 * time.Hour
)

// autoDueSpan is how long after its start a task with estimate expect (minutes; 0 for the default) is due.
func autoDueSpan(expect int) time.Duration {
	if expect <= 0 {
		expect = defaultTaskEstimateMinutes
	}
	return min(max(2*time.Duration(expect)*time.Minute, autoDueMin), autoDueMax)
}

// normalizePlanDue reads task_plan's due v as todo_create does, in loc: a day stays a day ("2006-01-02"), anything
// else becomes an RFC 3339 moment, so the start reads the same deadline however late it comes. "" stays "". A moment
// already past is refused: a wrong date or time zone, most likely.
func normalizePlanDue(v string, now time.Time, loc *time.Location) (string, error) {
	if strings.TrimSpace(v) == "" {
		return "", nil
	}
	at, day, err := readToolTime(v, now, loc)
	if err != nil {
		return "", fmt.Errorf("due: %w", err)
	}
	if day {
		return at.Format(dayLayout), nil
	}
	if at.Before(now.Add(-time.Minute)) {
		return "", fmt.Errorf("due %q is already past", strings.TrimSpace(v))
	}
	return at.UTC().Format(time.RFC3339), nil
}

// todoDueString is t's deadline as PlanTask.Due keeps it ("" without one).
func todoDueString(t Todo) string {
	if t.DueAt != nil {
		return t.DueAt.UTC().Format(time.RFC3339)
	}
	return t.DueDate
}

// applyPlanTaskDue gives supervised task t's to-do its deadline when it starts at now: an explicit due wins, a to-do
// that has one keeps it, any other gets one from t's estimate. t.Due and t.DueSource say what it became.
func (s *Service) applyPlanTaskDue(ctx context.Context, todo Todo, t *PlanTask, now time.Time) Todo {
	loc := s.location(ctx)
	var e db.TodoEdit
	switch {
	case t.DueSource == dueExplicit && t.Due != "":
		if err := setToolDue(&e, t.Due, now, loc); err != nil {
			s.logf("task %s: due: %v", todo.ID, err)
			return todo
		}
	case todoDueString(todo) != "":
		t.Due, t.DueSource = todoDueString(todo), dueKept
		return todo
	default:
		at := now.Add(autoDueSpan(t.ExpectMinutes)).UTC().Truncate(time.Minute)
		t.Due, t.DueSource = at.Format(time.RFC3339), dueAuto
		e.SetDue, e.DueAt = true, &at
	}
	updated, err := s.editTodo(ctx, todo.ID, e)
	if err != nil {
		s.logf("task %s: due: %v", todo.ID, err)
		return todo
	}
	return updated
}

// planDueText is deadline v (PlanTask.Due) as a receipt says it, in loc.
func planDueText(v string, loc *time.Location) string {
	if at, err := time.Parse(time.RFC3339, v); err == nil {
		return at.In(loc).Format("2006-01-02 15:04 MST")
	}
	return v + " (end of day)"
}

// taskPlanDueNotes tells task_plan's caller each task's deadline: the one its to-do got, or for a task still waiting
// for its start the one it will get.
func taskPlanDueNotes(tasks []PlanTask, loc *time.Location) string {
	var b strings.Builder
	for i, t := range tasks {
		if t.Error != "" {
			continue
		}
		estimate := t.ExpectMinutes
		if estimate <= 0 {
			estimate = defaultTaskEstimateMinutes
		}
		switch {
		case t.DueSource == dueAuto:
			fmt.Fprintf(&b, "\nTask %d due: %s (auto: twice the %d-minute estimate, within %s–%s; move it with todo_update's due).",
				i+1, planDueText(t.Due, loc), estimate, hoursText(autoDueMin), hoursText(autoDueMax))
		case t.DueSource == dueKept:
			fmt.Fprintf(&b, "\nTask %d due: %s (kept from its to-do).", i+1, planDueText(t.Due, loc))
		case t.DueSource == dueExplicit && t.TodoID != "":
			fmt.Fprintf(&b, "\nTask %d due: %s (as given).", i+1, planDueText(t.Due, loc))
		case t.DueSource == dueExplicit:
			fmt.Fprintf(&b, "\nTask %d due: %s (as given, set when it starts).", i+1, planDueText(t.Due, loc))
		default:
			fmt.Fprintf(&b, "\nTask %d due: set when it starts (its to-do's own if it has one, else %s after the start).",
				i+1, hoursText(autoDueSpan(t.ExpectMinutes)))
		}
	}
	return b.String()
}

// overdueStuckOf says whether open supervised to-do t is stuck because its deadline due has passed at now. Waits that
// are someone's on purpose are left alone as in stuckOf: parked, with the owner (needs_user), the owner's check
// (user_check), waiting for review or closing, a recorded wait, a start queued or on its way. The stretch starts at
// the deadline; once its supervisor did something with the task after it, again stuckAfter after that. A deadline
// more than stuckFailedLookback past with nothing done since is not raised. Pure.
func overdueStuckOf(t Todo, due time.Time, starting bool, now time.Time) (stuckCase, bool) {
	v := t.Supervision
	if v == nil || t.Cancelled() || t.DoneAt != nil || now.Before(due) {
		return stuckCase{}, false
	}
	switch v.state(t) {
	case "", reviewRework:
	default:
		return stuckCase{}, false
	}
	if v.Waits != nil || starting {
		return stuckCase{}, false
	}
	if quietWindowActive(v.QuietUntil, now) {
		return stuckCase{}, false // the agent declared a bounded quiet window (a long build or test run)
	}
	since, after := due, time.Duration(0)
	if handled := stuckHandledAt(v); handled.After(due) {
		since, after = handled, stuckAfter
	}
	if now.Sub(since) < after || since.Equal(due) && now.Sub(due) > stuckFailedLookback {
		// Not yet; or a deadline long past nobody touched since, left to the to-do list so the first pass after an
		// upgrade does not wake supervisors for every old to-do (the other stuck causes still watch it).
		return stuckCase{}, false
	}
	return stuckCase{cause: stuckOverdue, since: since, minutes: int(now.Sub(due).Minutes()),
		key: stuckOverdue + "@" + due.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano) + "@" +
			since.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)}, true
}

// hoursText is d in hours, as "2h" or "1.5h".
func hoursText(d time.Duration) string {
	return fmt.Sprintf("%gh", d.Hours())
}
