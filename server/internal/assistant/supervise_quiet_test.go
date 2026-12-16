//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func quietTestNow() time.Time {
	return time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
}

func quietStalledSession(now time.Time) proto.Session {
	// A working Agent whose last visible progress is six hours old: well past the 20m stall floor.
	return proto.Session{SessionID: "s1", MachineID: "box", State: proto.StateWorking,
		Status: proto.StatusWorking, UpdatedAt: now.Add(-6 * time.Hour)}
}

func quietBaseTodo(now time.Time) Todo {
	return Todo{ID: "t_quiet", Supervision: &Supervision{ExpectMinutes: 0}}
}

func TestParseQuietUntilCapAndValidation(t *testing.T) {
	now := quietTestNow()
	// A normal 40-minute declaration is honored as given.
	if got, ok := ParseQuietUntil(now.Add(40*time.Minute).Format(time.RFC3339), now); !ok || !got.Equal(now.Add(40*time.Minute)) {
		t.Fatalf("40m declaration: %v ok=%v", got, ok)
	}
	// A declaration far beyond the cap is truncated to the cap.
	if got, ok := ParseQuietUntil(now.Add(10*time.Hour).Format(time.RFC3339), now); !ok || !got.Equal(now.Add(superviseQuietMax)) {
		t.Fatalf("over-cap declaration: %v ok=%v, want %s", got, ok, now.Add(superviseQuietMax))
	}
	for _, bad := range []string{"", "   ", "not-a-time", now.Add(-time.Minute).Format(time.RFC3339)} {
		if _, ok := ParseQuietUntil(bad, now); ok {
			t.Fatalf("ParseQuietUntil(%q) accepted", bad)
		}
	}
}

func TestQuietWindowSuppressesStalledInsideAndReportsAfter(t *testing.T) {
	now := quietTestNow()
	agents := []proto.Session{quietStalledSession(now)}

	// No declaration: the stale working Agent is flagged stalled as before.
	open := quietBaseTodo(now)
	if got := watchSignals(open, agents, now); !containsKind(got, sigStalled) {
		t.Fatalf("undeclared stale agent: %+v, want sigStalled", got)
	}

	// Inside a declared quiet window: no stall signal.
	future := now.Add(40 * time.Minute)
	quiet := quietBaseTodo(now)
	quiet.Supervision.QuietUntil = &future
	if got := watchSignals(quiet, agents, now); containsKind(got, sigStalled) || containsKind(got, sigForegroundStalled) {
		t.Fatalf("inside quiet window: %+v, want no stall signal", got)
	}
	if c, ok := stuckOf(quiet, agents, false, now.Add(-6*time.Hour), now); ok {
		t.Fatalf("stuckOf inside quiet window = %+v, want none", c)
	}
	if _, ok := overdueStuckOf(quiet, now.Add(-time.Hour), false, now); ok {
		t.Fatal("overdueStuckOf inside quiet window fired")
	}

	// Once the window has passed, the normal stall rule applies again.
	past := now.Add(-time.Minute)
	expired := quietBaseTodo(now)
	expired.Supervision.QuietUntil = &past
	if got := watchSignals(expired, agents, now); !containsKind(got, sigStalled) {
		t.Fatalf("after quiet window: %+v, want sigStalled again", got)
	}
	if c, ok := stuckOf(expired, agents, false, now.Add(-6*time.Hour), now); !ok {
		t.Fatalf("stuckOf after quiet window did not fire: %+v", c)
	}
}

func TestUndeclaredTaskKeepsExistingStallBehavior(t *testing.T) {
	now := quietTestNow()
	agents := []proto.Session{quietStalledSession(now)}
	todo := quietBaseTodo(now)
	if got := watchSignals(todo, agents, now); len(got) != 1 || got[0].Kind != sigStalled {
		t.Fatalf("undeclared signals = %+v, want one sigStalled", got)
	}
	// A stale deadline with no plan provenance is judged exactly as stored (no round move).
	due := now.Add(-2 * time.Hour)
	todo.DueAt = &due
	got, has := effectiveOverdueDue(todo, time.UTC, nil, now)
	if !has || !got.Equal(due) {
		t.Fatalf("effectiveOverdueDue without plans = %v,%v want stored %v", got, has, due)
	}
}

func TestReassignResetsDerivedDeadlineForNewAgent(t *testing.T) {
	now := quietTestNow()
	oldDue := now.Add(-2 * time.Hour).Truncate(time.Minute)
	newLink := now.Add(-time.Minute).Truncate(time.Minute)

	todo := quietBaseTodo(now)
	todo.ID = "t_reassign"
	todo.Supervision.ExpectMinutes = 30 // autoDueSpan floors at 2h
	todo.DueAt = &oldDue
	// The old Agent's link is released; the replacement is the active one.
	todo.Agents = []TodoAgent{
		{MachineID: "box", SessionID: "old", LinkedAt: now.Add(-5 * time.Hour), ReleasedAt: &now},
		{MachineID: "box", SessionID: "new", LinkedAt: newLink},
	}
	// The first round's plan recorded this exact deadline as hub-derived.
	plans := []*TaskPlan{{ID: "plan1", Tasks: []PlanTask{{TodoID: todo.ID, DueSource: dueAuto, Due: oldDue.Format(time.RFC3339)}}}}

	reset, ok := RoundResetDue(todo, now)
	if !ok {
		t.Fatal("RoundResetDue gave no anchor")
	}
	if !reset.After(now) {
		t.Fatalf("reset deadline %s is not in the future at %s", reset, now)
	}
	effective, has := effectiveOverdueDue(todo, time.UTC, plans, now)
	if !has || !effective.Equal(reset) {
		t.Fatalf("effective due = %v,%v want reset %v", effective, has, reset)
	}
	// The new Agent must not be judged overdue on the first watch of its round.
	if _, fired := overdueStuckOf(todo, effective, false, now); fired {
		t.Fatalf("new Agent flagged overdue against reset deadline %s", effective)
	}
	// Without derived provenance the stored (owner-committed) deadline is preserved.
	committed := []*TaskPlan{{ID: "plan2", Tasks: []PlanTask{{TodoID: todo.ID, DueSource: dueExplicit, Due: oldDue.Format(time.RFC3339)}}}}
	if got, _ := effectiveOverdueDue(todo, time.UTC, committed, now); !got.Equal(oldDue) {
		t.Fatalf("explicit deadline moved to %v, want %v", got, oldDue)
	}
}

func TestResumeResetsDerivedDeadline(t *testing.T) {
	now := quietTestNow()
	oldDue := now.Add(-30 * time.Minute).Truncate(time.Minute)
	resumed := now.Add(-time.Minute).Truncate(time.Minute)

	todo := quietBaseTodo(now)
	todo.Supervision.ExpectMinutes = 180 // 3h estimate -> 6h auto span
	todo.Supervision.ResumedAt = &resumed
	todo.DueAt = &oldDue
	plans := []*TaskPlan{{ID: "plan1", Tasks: []PlanTask{{TodoID: todo.ID, DueSource: dueAuto, Due: oldDue.Format(time.RFC3339)}}}}

	effective, has := effectiveOverdueDue(todo, time.UTC, plans, now)
	if !has || !effective.After(now) {
		t.Fatalf("resume effective due = %v,%v want a future reset", effective, has)
	}
	if _, fired := overdueStuckOf(todo, effective, false, now); fired {
		t.Fatal("resumed round flagged overdue immediately")
	}
}

func TestOverdueDueForTaskFallsBackWithoutHistory(t *testing.T) {
	now := quietTestNow()
	due := now.Add(-time.Hour)
	todo := quietBaseTodo(now)
	todo.DueAt = &due
	// A nil history must keep the stored deadline rather than guessing provenance.
	got, has := overdueDueForTask(context.Background(), nil, todo, time.UTC, now)
	if !has || !got.Equal(due) {
		t.Fatalf("overdueDueForTask nil history = %v,%v want %v", got, has, due)
	}
}

func TestOverdueDueForTaskUsesHistoryToResetReassign(t *testing.T) {
	now := quietTestNow()
	oldDue := now.Add(-2 * time.Hour).Truncate(time.Minute)
	newLink := now.Add(-time.Minute).Truncate(time.Minute)
	todo := quietBaseTodo(now)
	todo.Supervision.ExpectMinutes = 30
	todo.DueAt = &oldDue
	todo.Agents = []TodoAgent{{MachineID: "box", SessionID: "new", LinkedAt: newLink}}
	plans := []*TaskPlan{{ID: "plan1", Tasks: []PlanTask{{TodoID: todo.ID, DueSource: dueAuto, Due: oldDue.Format(time.RFC3339)}}}}
	history := func(context.Context) ([]*TaskPlan, error) { return plans, nil }
	got, has := overdueDueForTask(context.Background(), history, todo, time.UTC, now)
	if !has || !got.After(now) {
		t.Fatalf("history-backed reset = %v,%v want a future deadline", got, has)
	}
	if _, fired := overdueStuckOf(todo, got, false, now); fired {
		t.Fatal("stuck watch overdue fired after a reassignment reset")
	}
	// A history read failure must fail safe to the stored deadline.
	fail := func(context.Context) ([]*TaskPlan, error) { return nil, context.DeadlineExceeded }
	if got, _ := overdueDueForTask(context.Background(), fail, todo, time.UTC, now); !got.Equal(oldDue) {
		t.Fatalf("history error deadline = %v, want stored %v", got, oldDue)
	}
}

func TestReportQuietUntilIsStoredCappedAndClearedByNewRound(t *testing.T) {
	s, f := newQuietService(t)
	ctx := context.Background()
	f.setSessions("box", proto.Session{SessionID: "q1abcdef", MachineID: "box", Cwd: "/code/app", Agent: "claude",
		Status: proto.StatusWorking, State: proto.StateWorking, UpdatedAt: time.Now()})
	if _, err := runJSON(t, s, "conv1", "agent_supervise", map[string]any{"machine": "box", "session_id": "q1abcdef", "expect_minutes": 30}); err != nil {
		t.Fatal(err)
	}
	id := onlyTodo(s).ID
	far := time.Now().Add(10 * time.Hour).Format(time.RFC3339)
	res := s.agentTool(ctx, "box", "q1abcdef", "report_to_supervisor",
		json.RawMessage(`{"kind":"progress","text":"long build","quiet_until":"`+far+`"}`))
	if res.IsError {
		t.Fatalf("quiet report rejected: %+v", res)
	}
	v := todoNow(s, id).Supervision
	if v.QuietUntil == nil {
		t.Fatal("quiet_until was not stored")
	}
	if d := time.Until(*v.QuietUntil); d > superviseQuietMax+time.Minute || d < superviseQuietMax-time.Minute {
		t.Fatalf("stored quiet window %s not capped at %s", d, superviseQuietMax)
	}
	// A malformed declaration is refused and does not clobber the standing window.
	bad := s.agentTool(ctx, "box", "q1abcdef", "report_to_supervisor",
		json.RawMessage(`{"kind":"progress","text":"again","quiet_until":"nope"}`))
	if !bad.IsError {
		t.Fatal("malformed quiet_until accepted")
	}
	// A new Agent round clears the declaration.
	s.startSupervisionRound(ctx, id)
	if got := todoNow(s, id).Supervision.QuietUntil; got != nil {
		t.Fatalf("quiet window survived a new round: %v", *got)
	}
}

func containsKind(sigs []superviseSignal, kind string) bool {
	for _, g := range sigs {
		if g.Kind == kind {
			return true
		}
	}
	return false
}
