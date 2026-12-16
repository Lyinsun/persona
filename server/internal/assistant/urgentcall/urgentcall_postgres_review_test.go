package urgentcall

// Review of #33495 (adversarial, real Postgres): gates and persisted state of the oncall trigger and auto-tightening.
// Copy into server/internal/assistant/urgentcall and run with PERSONA_TEST_DATABASE_URL set:
//   go test -count=1 -run 'TestReview33495' -v ./internal/assistant/urgentcall
// "restart" = a new Component (and host) on the same database, as after a manager restart.

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
)

func TestMain(m *testing.M) { os.Exit(dbtest.Main(m)) }

type review33495Host struct {
	*proactiveTestHost
	database *db.DB
}

func (h *review33495Host) Store() platform.Store { return h.database }

func review33495DB(t *testing.T) *db.DB {
	t.Helper()
	dsn := os.Getenv(dbtest.Env)
	if dsn == "" {
		t.Skip(dbtest.Env + " not set: skipping Postgres urgentcall regression tests")
	}
	database, err := db.Open(t.Context(), dsn, db.ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	if err := database.TruncateForTest(t.Context()); err != nil {
		t.Fatal(err)
	}
	return database
}

// review33495Boot is one manager process on database: a fresh Component and host.
func review33495Boot(t *testing.T, database *db.DB, loc *time.Location) (*Component, *review33495Host) {
	t.Helper()
	_, inner := newProactiveTestEnv(t)
	inner.FakeBase.SetLocation(loc)
	h := &review33495Host{proactiveTestHost: inner, database: database}
	return New(h), h
}

func review33495Settings(t *testing.T, database *db.DB, mut func(*CallSettings)) {
	t.Helper()
	set := defaultSettings()
	set.Enabled = true
	set.Triggers[assistantwire.UrgentTriggerOncall] = assistantwire.UrgentCallTriggerConfig{
		Enabled: true, PushWindowMinutes: 3, MinSeverity: connectorwire.OncallSeverityP1,
		TrustedSenders: []string{"cli_example_oncall"},
	}
	if mut != nil {
		mut(&set)
	}
	if err := set.Check(); err != nil {
		t.Fatal(err)
	}
	if err := database.PutSetting(t.Context(), SettingsKey, set); err != nil {
		t.Fatal(err)
	}
}

func equalTrigger(a, b assistantwire.UrgentCallTriggerConfig) bool {
	return a.Enabled == b.Enabled && a.PushWindowMinutes == b.PushWindowMinutes && a.MinSeverity == b.MinSeverity &&
		slices.Equal(a.TrustedSenders, b.TrustedSenders) && slices.Equal(a.TrustedChats, b.TrustedChats)
}

func review33495Input(key string, sev connectorwire.OncallSeverity) assistantwire.UrgentCallOncallInput {
	return assistantwire.UrgentCallOncallInput{ItemKey: key, Source: "larkcli", Title: "Example alert", Summary: "Example service errors",
		SenderApp: "cli_example_oncall", Chat: "oc_oncall", ChatName: "Example Oncall", Severity: sev, Assigned: true}
}

// P1 must never break quiet hours, even with "oncall P0 may ring during quiet hours" on; P0 may.
func TestReview33495QuietHoursP1NeverRings(t *testing.T) {
	ctx := context.Background()
	loc := time.FixedZone("UTC+8", 8*3600)
	database := review33495DB(t)
	review33495Settings(t, database, func(s *CallSettings) {
		s.Quiet = &Quiet{Start: "23:00", End: "07:00"}
		s.OncallP0BreakQuiet = true
	})
	c, h := review33495Boot(t, database, loc)
	night := time.Date(2026, 12, 16, 23, 30, 0, 0, loc)
	c.ObserveOncallInbox(ctx, []assistantwire.UrgentCallOncallInput{review33495Input("lark:p1", connectorwire.OncallSeverityP1)}, night)
	c.processPendingEscalations(ctx, night.Add(3*time.Minute))
	if len(h.ringer.rings) != 0 {
		t.Fatalf("P1 rang during quiet hours: rings=%d", len(h.ringer.rings))
	}
	// Edge: the window ends exactly at quiet start (22:57 + 3m = 23:00).
	edge := time.Date(2026, 12, 17, 22, 57, 0, 0, loc)
	c.ObserveOncallInbox(ctx, []assistantwire.UrgentCallOncallInput{review33495Input("lark:p1-edge", connectorwire.OncallSeverityP1)}, edge)
	c.processPendingEscalations(ctx, edge.Add(3*time.Minute))
	if len(h.ringer.rings) != 0 {
		t.Fatalf("P1 escalation due exactly at quiet start rang: rings=%d", len(h.ringer.rings))
	}
	c.ObserveOncallInbox(ctx, []assistantwire.UrgentCallOncallInput{review33495Input("lark:p0", connectorwire.OncallSeverityP0)}, night)
	c.processPendingEscalations(ctx, night.Add(3*time.Minute))
	if len(h.ringer.rings) != 1 {
		t.Fatalf("P0 with the quiet-hours override did not ring: rings=%d", len(h.ringer.rings))
	}
}

// The daily cap counts calls in Postgres: a restart does not reset it.
func TestReview33495DailyCapSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	loc := time.UTC
	database := review33495DB(t)
	review33495Settings(t, database, func(s *CallSettings) { s.DailyCap = 2 })
	day := time.Date(2026, 12, 16, 15, 0, 0, 0, loc)
	for i, id := range []string{"call_review_a", "call_review_b"} {
		if err := database.InsertUrgentCall(ctx, db.UrgentCall{ID: id, MachineID: "hub-box", Conversation: "main_conv",
			Matter: "oncall:old" + id, Title: "t", Why: WhyRule, RuleID: "oncall", State: CallEnded, Attempt: 1,
			CreatedAt: day.Add(time.Duration(-3+i) * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	c, h := review33495Boot(t, database, loc) // a fresh process
	c.ObserveOncallInbox(ctx, []assistantwire.UrgentCallOncallInput{review33495Input("lark:cap", connectorwire.OncallSeverityP0)}, day)
	c.processPendingEscalations(ctx, day.Add(3*time.Minute))
	if len(h.ringer.rings) != 0 {
		t.Fatalf("cap of 2 with 2 calls already today (in Postgres) still rang after restart: rings=%d", len(h.ringer.rings))
	}
	if len(h.pushes) < 2 {
		t.Fatalf("capped escalation did not fall back to a push: pushes=%d", len(h.pushes))
	}
}

// A push-first escalation queued before a restart still escalates after it, exactly once.
func TestReview33495PendingEscalationSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	database := review33495DB(t)
	review33495Settings(t, database, nil)
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	c1, h1 := review33495Boot(t, database, time.UTC)
	c1.ObserveOncallInbox(ctx, []assistantwire.UrgentCallOncallInput{review33495Input("lark:restart", connectorwire.OncallSeverityP1)}, t0)
	if len(h1.pushes) != 1 || len(h1.ringer.rings) != 0 {
		t.Fatalf("push first: pushes=%d rings=%d", len(h1.pushes), len(h1.ringer.rings))
	}
	c2, h2 := review33495Boot(t, database, time.UTC)
	if next := c2.processPendingEscalations(ctx, t0.Add(2*time.Minute)); !next.Equal(t0.Add(3 * time.Minute)) {
		t.Fatalf("restart lost the escalation deadline: next=%v", next)
	}
	c2.processPendingEscalations(ctx, t0.Add(3*time.Minute))
	if len(h2.ringer.rings) != 1 {
		t.Fatalf("pending escalation after restart: rings=%d, want 1", len(h2.ringer.rings))
	}
	// The same alert collected again (a replayed or edited card with the same item key) does not ring again.
	c3, h3 := review33495Boot(t, database, time.UTC)
	c3.ObserveOncallInbox(ctx, []assistantwire.UrgentCallOncallInput{review33495Input("lark:restart", connectorwire.OncallSeverityP1)}, t0.Add(10*time.Minute))
	c3.processPendingEscalations(ctx, t0.Add(30*time.Minute))
	if len(h3.ringer.rings) != 0 {
		t.Fatalf("replayed alert rang again: rings=%d", len(h3.ringer.rings))
	}
	// Replayed alert 50h later must NOT ring again (7-day CalledKeys retention, S2).
	c4, h4 := review33495Boot(t, database, time.UTC)
	later := t0.Add(50 * time.Hour)
	c4.ObserveOncallInbox(ctx, []assistantwire.UrgentCallOncallInput{review33495Input("lark:restart", connectorwire.OncallSeverityP1)}, later)
	c4.processPendingEscalations(ctx, later.Add(3*time.Minute))
	if len(h4.ringer.rings) != 0 {
		t.Fatalf("same item key 50h later rang again: rings=%d, want 0", len(h4.ringer.rings))
	}
}

// Two consecutive "push would have been enough" for the same rule tighten it across a restart; undo restores exactly.
func TestReview33495AutoTightenRestartAndUndo(t *testing.T) {
	ctx := context.Background()
	database := review33495DB(t)
	review33495Settings(t, database, func(s *CallSettings) { s.OncallP0BreakQuiet = true; s.DailyCap = 5 })
	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	for _, id := range []string{"call_t1", "call_t2", "call_t3", "call_t4", "call_missed"} {
		state := CallEnded
		if id == "call_missed" {
			state = CallMissed
		}
		if err := database.InsertUrgentCall(ctx, db.UrgentCall{ID: id, MachineID: "hub-box", Conversation: "main_conv", Matter: "oncall:" + id,
			Title: "t", Why: WhyRule, RuleID: string(assistantwire.UrgentTriggerOncall), State: state, Attempt: 1, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	c1, _ := review33495Boot(t, database, time.UTC)
	before, err := c1.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := c1.RecordCallFeedback(ctx, "call_t1", assistantwire.CallFeedbackPushEnough, now); err != nil || r.AutoTightened != nil {
		t.Fatalf("first answer tightened: %+v %v", r, err)
	}
	// Answering the same call twice does not count twice.
	if r, err := c1.RecordCallFeedback(ctx, "call_t1", assistantwire.CallFeedbackPushEnough, now); err != nil || r.AutoTightened != nil {
		t.Fatalf("repeat answer on the same call tightened: %+v %v", r, err)
	}
	c2, _ := review33495Boot(t, database, time.UTC) // restart between the two answers
	r, err := c2.RecordCallFeedback(ctx, "call_t2", assistantwire.CallFeedbackPushEnough, now)
	if err != nil || r.AutoTightened == nil || r.AutoTightened.Action != assistantwire.UrgentTightenSeverityP0Only {
		t.Fatalf("streak did not survive restart: %+v %v", r, err)
	}
	c3, _ := review33495Boot(t, database, time.UTC)
	tight, _ := c3.Settings(ctx)
	if tight.OncallTrigger().MinSeverity != connectorwire.OncallSeverityP0 || !tight.OncallP0BreakQuiet || !tight.Enabled ||
		tight.DailyCap != before.DailyCap || tight.OncallTrigger().PushWindowMinutes != before.OncallTrigger().PushWindowMinutes {
		t.Fatalf("tightening changed more than one step or loosened something: %+v", tight)
	}
	undone, ok, err := c3.UndoAutoTighten(ctx, "oncall")
	if err != nil || !ok {
		t.Fatalf("undo: ok=%v err=%v", ok, err)
	}
	if !equalTrigger(undone.OncallTrigger(), before.OncallTrigger()) || undone.OncallP0BreakQuiet != before.OncallP0BreakQuiet ||
		undone.DailyCap != before.DailyCap || len(undone.AutoTightenings) != 0 {
		t.Fatalf("undo did not restore exactly: before=%+v after=%+v", before.OncallTrigger(), undone.OncallTrigger())
	}
	c4, _ := review33495Boot(t, database, time.UTC)
	persisted, _ := c4.Settings(ctx)
	if !equalTrigger(persisted.OncallTrigger(), before.OncallTrigger()) {
		t.Fatalf("undo not persisted: %+v", persisted.OncallTrigger())
	}
	// Missed (unanswered) calls must be refused for feedback (S7).
	if _, err := c4.RecordCallFeedback(ctx, "call_missed", assistantwire.CallFeedbackPushEnough, now); err == nil {
		t.Fatalf("feedback on a missed (never answered) call must be refused")
	}
}

// review33495FlakyStore fails the next read of the runtime blob once (a transient database error).
type review33495FlakyStore struct {
	*db.DB
	failNext bool
}

func (f *review33495FlakyStore) Setting(ctx context.Context, key string, out any) (bool, error) {
	if key == runtimeSettingsKey && f.failNext {
		f.failNext = false
		return false, context.DeadlineExceeded
	}
	return f.DB.Setting(ctx, key, out)
}

type review33495FlakyHost struct {
	*proactiveTestHost
	store *review33495FlakyStore
}

func (h *review33495FlakyHost) Store() platform.Store { return h.store }

// One failed read of the runtime blob must not erase the pending escalations, streaks and packets already saved.
func TestReview33495RuntimeReadErrorKeepsPendingEscalations(t *testing.T) {
	ctx := context.Background()
	database := review33495DB(t)
	review33495Settings(t, database, nil)
	_, inner := newProactiveTestEnv(t)
	h := &review33495FlakyHost{proactiveTestHost: inner, store: &review33495FlakyStore{DB: database}}
	c := New(h)
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	c.ObserveOncallInbox(ctx, []assistantwire.UrgentCallOncallInput{review33495Input("lark:first", connectorwire.OncallSeverityP0)}, t0)
	h.store.failNext = true
	c.ObserveOncallInbox(ctx, []assistantwire.UrgentCallOncallInput{review33495Input("lark:second", connectorwire.OncallSeverityP0)}, t0.Add(time.Minute))
	rt, err := c.loadRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{}
	for _, p := range rt.Pending {
		keys = append(keys, p.Key)
	}
	if len(rt.Pending) != 2 {
		t.Fatalf("after one failed runtime read the pending escalations are %v, want both lark:first and lark:second", keys)
	}
}
