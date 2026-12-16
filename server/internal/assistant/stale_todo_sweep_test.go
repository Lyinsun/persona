//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
)

func installStaleTestTodo(s *Service, task Todo) {
	s.todos.mu.Lock()
	defer s.todos.mu.Unlock()
	if s.todos.todos == nil {
		s.todos.todos = map[string]*Todo{}
	}
	s.todos.todos[task.ID] = &task
	s.todos.loaded = true
}

func queuedStaleSignal(t *testing.T, s *Service, id string) superviseSignal {
	t.Helper()
	s.supervise.mu.Lock()
	defer s.supervise.mu.Unlock()
	g, ok := s.supervise.pending[id+"|"+sigStaleTodo]
	if !ok {
		t.Fatalf("no queued stale signal for %s: %+v", id, s.supervise.pending)
	}
	return g
}

func TestStaleTodoAfterSettingProfilePut(t *testing.T) {
	s := newTestService(t, newFakeHub().withMachine())
	put := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/assistant", strings.NewReader(body)))
		return rec
	}
	for _, body := range []string{`{"stale_todo_after_minutes":0}`, `{"stale_todo_after_minutes":10081}`, `{"stale_todo_after_minutes":1.5}`} {
		if rec := put(body); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid PUT %s: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	if rec := put(`{"stale_todo_after_minutes":1}`); rec.Code != http.StatusOK {
		t.Fatalf("valid PUT: %d %s", rec.Code, rec.Body.String())
	}
	if got := staleTodoAfterOf(s.settings(context.Background())); got != time.Minute {
		t.Fatalf("persisted threshold = %s, want 1m", got)
	}
}

func TestStaleTodoSettingSwitchAndLadderValidation(t *testing.T) {
	s := newTestService(t, newFakeHub().withMachine())
	put := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/assistant", strings.NewReader(body)))
		return rec
	}
	for _, body := range []string{
		`{"stale_todo_after_minutes":0}`,
		`{"stale_todo_brief_after_minutes":10081}`,
		`{"stale_todo_owner_after_minutes":1.5}`,
	} {
		if rec := put(body); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid PUT %s: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	if rec := put(`{"stale_todo_after_minutes":1440,"stale_todo_brief_after_minutes":4320,"stale_todo_owner_after_minutes":10080}`); rec.Code != http.StatusOK {
		t.Fatalf("default ladder PUT: %d %s", rec.Code, rec.Body.String())
	}
	for _, body := range []string{
		`{"stale_todo_brief_after_minutes":1000}`,
		`{"stale_todo_owner_after_minutes":4000}`,
		`{"stale_todo_after_minutes":5000}`,
	} {
		if rec := put(body); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "ordered") {
			t.Fatalf("unordered PUT %s: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	if rec := put(`{"stale_todo_enabled":false,"stale_todo_after_minutes":2,"stale_todo_brief_after_minutes":3,"stale_todo_owner_after_minutes":4}`); rec.Code != http.StatusOK {
		t.Fatalf("valid custom ladder PUT: %d %s", rec.Code, rec.Body.String())
	}
	cfg := s.settings(context.Background())
	if staleTodoEnabled(cfg) {
		t.Fatal("explicit false did not disable stale todo")
	}
	got := staleTodoThresholdsOf(cfg)
	if got.Supervisor != 2*time.Minute || got.Brief != 3*time.Minute || got.Owner != 4*time.Minute {
		t.Fatalf("custom ladder = %+v", got)
	}
}

func TestStaleTodoDisabledSkipsSweepAndQueuedDelivery(t *testing.T) {
	ctx := context.Background()
	s, _ := newQuietServiceOn(t, &memStore{})
	now := time.Now().UTC()
	old := now.Add(-30 * time.Hour)
	task := Todo{ID: "todo_stale_disabled", Title: "Disabled", CreatedAt: old, UpdatedAt: old}
	installStaleTestTodo(s, task)
	off := false
	setSettings(t, s, func(v *Settings) { v.StaleTodoEnabled = &off })
	s.sweepStaleTodos(ctx, now)
	if _, ok := s.supervise.pending[task.ID+"|"+sigStaleTodo]; ok {
		t.Fatal("disabled stale sweep queued a signal")
	}

	on := true
	setSettings(t, s, func(v *Settings) { v.StaleTodoEnabled = &on })
	s.supervise.staleTodoMu.Lock()
	s.supervise.lastStaleSweep = time.Time{}
	s.supervise.staleTodoMu.Unlock()
	s.sweepStaleTodos(ctx, now)
	g := queuedStaleSignal(t, s, task.ID)
	setSettings(t, s, func(v *Settings) { v.StaleTodoEnabled = &off })
	if current, err := s.staleTodoSignalCurrent(ctx, g, now); err != nil || current {
		t.Fatalf("disabled queued signal remained current: %v, %v", current, err)
	}
	if _, ok := s.digestEntry(ctx, g, testWeb); ok {
		t.Fatal("disabled stale signal produced a digest entry")
	}
}

func TestStaleTodoConfiguredThresholdCanBeShortened(t *testing.T) {
	ctx := context.Background()
	s, _ := newQuietServiceOn(t, &memStore{})
	one := 1
	setSettings(t, s, func(v *Settings) { v.StaleTodoAfterMinutes = &one })
	now := time.Now().UTC()
	task := Todo{ID: "todo_short_threshold", Title: "Short threshold", CreatedAt: now.Add(-2 * time.Minute), UpdatedAt: now.Add(-2 * time.Minute)}
	installStaleTestTodo(s, task)
	s.sweepStaleTodos(ctx, now)
	if g := queuedStaleSignal(t, s, task.ID); g.Minutes < 2 {
		t.Fatalf("stale signal minutes = %d, want at least 2", g.Minutes)
	}
}

func TestStaleScheduledFollowupSuppression(t *testing.T) {
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	loc := time.UTC
	tests := []struct {
		name string
		task schedule.Task
		want bool
	}{
		{name: "unbound", task: schedule.Task{Enabled: true, Repeat: schedule.RepeatOnce, At: now.Add(time.Hour)}},
		{name: "disabled", task: schedule.Task{TodoID: "todo_x", Enabled: false, Repeat: schedule.RepeatOnce, At: now.Add(time.Hour)}},
		{name: "completed once", task: schedule.Task{TodoID: "todo_x", Enabled: false, Repeat: schedule.RepeatOnce, LastRun: now.Add(-time.Hour)}},
		{name: "future once", task: schedule.Task{TodoID: "todo_x", Enabled: true, Repeat: schedule.RepeatOnce, At: now.Add(time.Hour)}, want: true},
		{name: "overdue enabled still owned by scheduler", task: schedule.Task{TodoID: "todo_x", Enabled: true, Repeat: schedule.RepeatOnce, At: now.Add(-time.Hour)}, want: true},
		{name: "daily", task: schedule.Task{TodoID: "todo_x", Enabled: true, Repeat: schedule.RepeatDaily, Time: "10:00"}, want: true},
		{name: "until passed", task: schedule.Task{TodoID: "todo_x", Enabled: true, Repeat: schedule.RepeatInterval, At: now.Add(time.Hour), Until: now.Add(-time.Hour)}},
		{name: "next at until", task: schedule.Task{TodoID: "todo_x", Enabled: true, Repeat: schedule.RepeatInterval, At: now.Add(time.Hour), Until: now.Add(time.Hour)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.task.NextRunActive(now, loc, true); got != tc.want {
				t.Fatalf("NextRunActive = %v, want %v", got, tc.want)
			}
		})
	}

	ctx := context.Background()
	st := &memStore{}
	if err := st.PutSetting(ctx, schedule.TasksKey, []schedule.Task{{ID: "followup_linked", TodoID: "todo_stale_schedule", Enabled: true, Repeat: schedule.RepeatOnce, At: now.Add(time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	s, _ := newQuietServiceOn(t, st)
	old := now.Add(-30 * time.Hour)
	installStaleTestTodo(s, Todo{ID: "todo_stale_schedule", Title: "Linked follow-up", CreatedAt: old, UpdatedAt: old})
	s.sweepStaleTodos(ctx, now)
	if _, ok := s.supervise.pending["todo_stale_schedule|"+sigStaleTodo]; ok {
		t.Fatal("to-do with a linked scheduled follow-up was reported stale")
	}

	tasks, _, _, err := s.schedule().PeekSchedule(ctx)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("peek schedule: %d, %v", len(tasks), err)
	}
	tasks[0].Enabled = false
	if err := st.PutSetting(ctx, schedule.TasksKey, tasks); err != nil {
		t.Fatal(err)
	}
	// A loaded component owns its in-memory state; seed the disabled task through it rather than assuming the store
	// write mutates the snapshot returned by PeekSchedule.
	if sc, err := s.schedule().LockedSchedule(ctx); err == nil {
		sc.Tasks[0].Enabled = false
		sc.Mu.Unlock()
	}
	s.supervise.staleTodoMu.Lock()
	s.supervise.lastStaleSweep = time.Time{}
	s.supervise.staleTodoMu.Unlock()
	s.sweepStaleTodos(ctx, now.Add(6*time.Minute))
	queuedStaleSignal(t, s, "todo_stale_schedule")
}

func TestStaleTodoOwnerEscalationAtConfiguredThreshold(t *testing.T) {
	ctx := context.Background()
	st := &memStore{}
	s, _ := newQuietServiceOn(t, st)
	now := time.Now().UTC()
	supervisor := "conv1"
	one, two := 1, 2
	setSettings(t, s, func(v *Settings) {
		v.Main = supervisor
		v.StaleTodoAfterMinutes = &one
		v.StaleTodoBriefAfterMinutes = &one
		v.StaleTodoOwnerAfterMinutes = &two
	})
	old := now.Add(-3 * time.Minute)
	task := Todo{ID: "todo_stale_owner", Title: "Owner escalation", Origin: supervisor, CreatedAt: old, UpdatedAt: old}
	installStaleTestTodo(s, task)
	s.sweepStaleTodos(ctx, now)
	current, _ := s.todoNow(task.ID)
	if current.DoneAt != nil || current.Cancelled() || len(current.Agents) != 0 {
		t.Fatalf("stale escalation dispatched or closed the to-do: %+v", current)
	}
	var seen map[string]string
	if _, err := st.Setting(ctx, staleOwnerEscalationsKey, &seen); err != nil || seen[task.ID] == "" {
		t.Fatalf("owner escalation receipt missing: %v, %+v", err, seen)
	}
	if len(s.notifs.items) == 0 {
		t.Fatal("owner escalation recorded no notification")
	}

	// A repeated scan must not change the acknowledged phase or add another notice.
	before := len(s.notifs.items)
	s.sweepStaleTodos(ctx, now.Add(6*time.Minute))
	var again map[string]string
	_, _ = st.Setting(ctx, staleOwnerEscalationsKey, &again)
	if again[task.ID] != seen[task.ID] {
		t.Fatalf("repeat scan changed owner phase: %q -> %q", seen[task.ID], again[task.ID])
	}
	if after := len(s.notifs.items); after != before {
		t.Fatalf("repeat scan added notifications: %d -> %d", before, after)
	}

	// The receipt is durable: a replacement Service must not notify the same phase again.
	restarted, _ := newQuietServiceOn(t, st)
	installStaleTestTodo(restarted, task)
	restarted.sweepStaleTodos(ctx, now.Add(12*time.Minute))
	if len(restarted.notifs.items) != 0 {
		t.Fatalf("replacement Service repeated an acknowledged owner phase: %d", len(restarted.notifs.items))
	}

	// Switching the feature off suppresses an old item even past the owner threshold.
	off := false
	setSettings(t, restarted, func(v *Settings) { v.StaleTodoEnabled = &off })
	restarted.supervise.staleTodoMu.Lock()
	restarted.supervise.lastStaleSweep = time.Time{}
	restarted.supervise.staleTodoMu.Unlock()
	restarted.sweepStaleTodos(ctx, now.Add(18*time.Minute))
	if len(restarted.notifs.items) != 0 {
		t.Fatal("disabled owner escalation sent a notification")
	}
}

func TestStaleTodoPersonaSettingsValidationAndLadder(t *testing.T) {
	ctx := context.Background()
	s, _ := newQuietServiceOn(t, &memStore{})
	byKey := map[string]staleTodoSettingSpec{}
	for _, spec := range staleTodoSettingSpecs {
		byKey[spec.key] = spec
	}
	change, err := s.setStaleTodoSetting(ctx, byKey["assistant.stale_todo_enabled"], json.RawMessage(`null`))
	if err == nil || change != nil {
		t.Fatalf("null bool accepted: %+v, %v", change, err)
	}
	change, err = s.setStaleTodoSetting(ctx, byKey["assistant.stale_todo_brief_after_minutes"], json.RawMessage(`1000`))
	if err != nil || change == nil || change.apply == nil {
		t.Fatalf("valid setter preparation failed: %+v, %v", change, err)
	}
	if _, err := change.apply(ctx); err == nil || !strings.Contains(err.Error(), "ordered") {
		t.Fatalf("persona_settings apply bypassed ladder: %v", err)
	}
	if got := s.settings(ctx).StaleTodoBriefAfterMinutes; got != nil {
		t.Fatalf("rejected ladder changed stored setting to %v", *got)
	}
	change, err = s.setStaleTodoSetting(ctx, byKey["assistant.stale_todo_brief_after_minutes"], json.RawMessage(`5000`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := change.apply(ctx); err != nil {
		t.Fatalf("ordered persona setting failed: %v", err)
	}
}

func TestStaleTodoDedupSurvivesDigestWindowAndChangesWithPhase(t *testing.T) {
	ctx := context.Background()
	s, _ := newQuietServiceOn(t, &memStore{})
	on := true
	window := 5
	setSettings(t, s, func(v *Settings) {
		v.SupervisionDigestEnabled = &on
		v.SupervisionDedupWindowMinutes = &window
	})
	now := time.Now().UTC()
	entry := prompts.SuperviseEntry{ID: "todo_stale", Kind: sigStaleTodo}
	first := superviseSignal{Todo: "todo_stale", Kind: sigStaleTodo, Key: "phase-a"}
	out, kept, _, err := s.reserveSupervision(ctx, []prompts.SuperviseEntry{entry}, []superviseSignal{first}, now)
	if err != nil || len(out) != 1 {
		t.Fatalf("first stale reservation = %d, %v", len(out), err)
	}
	s.supervise.dedupMu.Lock()
	s.ackSupervisionDedupLocked(ctx, kept)
	s.supervise.dedupMu.Unlock()
	out, _, _, err = s.reserveSupervision(ctx, []prompts.SuperviseEntry{entry}, []superviseSignal{first}, now.Add(time.Hour))
	if err != nil || len(out) != 0 {
		t.Fatalf("same stagnation phase repeated after digest window: %d, %v", len(out), err)
	}
	next := first
	next.Key = "phase-b"
	out, _, _, err = s.reserveSupervision(ctx, []prompts.SuperviseEntry{entry}, []superviseSignal{next}, now.Add(2*time.Hour))
	if err != nil || len(out) != 1 {
		t.Fatalf("new phase was suppressed by old key: %d, %v", len(out), err)
	}
}

func TestStaleTodoSweepDedupRestartAndNewPhase(t *testing.T) {
	ctx := context.Background()
	st := &memStore{}
	now := time.Now().UTC()
	old := now.Add(-48 * time.Hour)
	task := Todo{ID: "todo_never_started", Title: "Never started", CreatedAt: old, UpdatedAt: old}
	s, _ := newQuietServiceOn(t, st)
	installStaleTestTodo(s, task)

	s.sweepStaleTodos(ctx, now)
	first := queuedStaleSignal(t, s, task.ID)
	s.supervise.staleTodoMu.Lock()
	s.supervise.lastStaleSweep = time.Time{}
	s.supervise.staleTodoMu.Unlock()
	s.sweepStaleTodos(ctx, now.Add(time.Minute))
	if again := queuedStaleSignal(t, s, task.ID); again.Key != first.Key {
		t.Fatalf("repeat scan changed key %q -> %q", first.Key, again.Key)
	}

	entry := prompts.SuperviseEntry{ID: task.ID, Kind: sigStaleTodo}
	out, kept, _, err := s.reserveSupervision(ctx, []prompts.SuperviseEntry{entry}, []superviseSignal{first}, now)
	if err != nil || len(out) != 1 || len(kept) != 1 {
		t.Fatalf("reserve stale = %d/%d, %v", len(out), len(kept), err)
	}
	s.supervise.dedupMu.Lock()
	s.ackSupervisionDedupLocked(ctx, kept)
	s.supervise.dedupMu.Unlock()

	// A replacement manager shares the durable settings and must not repeat an acknowledged phase, even after the
	// ordinary 30-minute dedup window. Production also fences concurrent writers with the manager writer lease.
	restarted, _ := newQuietServiceOn(t, st)
	installStaleTestTodo(restarted, task)
	restarted.sweepStaleTodos(ctx, now.Add(2*time.Hour))
	rescanned := queuedStaleSignal(t, restarted, task.ID)
	if rescanned.Key != first.Key {
		t.Fatalf("restart changed stagnation key %q -> %q", first.Key, rescanned.Key)
	}
	out, _, _, err = restarted.reserveSupervision(ctx, []prompts.SuperviseEntry{entry}, []superviseSignal{rescanned}, now.Add(2*time.Hour))
	if err != nil || len(out) != 0 {
		t.Fatalf("restart repeated acknowledged stale phase: %d, %v", len(out), err)
	}

	// A current owner decision makes an already queued wake moot.
	s.todos.mu.Lock()
	current := s.todos.todos[task.ID]
	current.Supervision = &Supervision{State: reviewNeedsUser, UpdatedAt: now, Reviews: []TaskReview{{At: now, Verdict: reviewNeedsUser}}}
	s.todos.mu.Unlock()
	if _, ok := s.digestEntry(ctx, first, testWeb); ok {
		t.Fatal("stale signal survived a newer needs_user review")
	}

	// The wait ends with a real edit at changedAt. Once that new phase crosses the threshold, one new key is allowed.
	changedAt := now.Add(time.Hour)
	s.todos.mu.Lock()
	current.WaitingKind = db.WaitingKindExternal
	current.Supervision = nil
	current.UpdatedAt = changedAt
	s.todos.mu.Unlock()
	s.sweepStaleTodos(ctx, changedAt.Add(25*time.Hour))
	s.supervise.mu.Lock()
	delete(s.supervise.pending, first.id())
	s.supervise.mu.Unlock()
	s.sweepStaleTodos(ctx, changedAt.Add(25*time.Hour+6*time.Minute))
	if _, ok := s.supervise.pending[first.id()]; ok {
		t.Fatal("structured wait must suppress stale sweep")
	}

	s.todos.mu.Lock()
	current.WaitingKind = ""
	s.todos.mu.Unlock()
	later := changedAt.Add(26 * time.Hour)
	s.sweepStaleTodos(ctx, later)
	second := queuedStaleSignal(t, s, task.ID)
	if second.Key == first.Key {
		t.Fatal("real state change did not start a new stagnation key")
	}
}
