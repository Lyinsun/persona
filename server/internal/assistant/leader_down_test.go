//go:build !assistant_shard || assistant_models

package assistant

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nwverse/persona/server/internal/assistant/convswitch"
	"github.com/nwverse/persona/server/internal/prompts"
)

// leaderDownSeat makes sid an active direction supervisor in the rig's Postgres (fixture only).
func leaderDownSeat(t *testing.T, r *conversationSwitchTestRig, sid, name string) {
	t.Helper()
	ctx := context.Background()
	if err := r.d.Transaction(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO assistant_supervisors(conversation_id, scope, name)
			VALUES ($1, 'direction', $2)
			ON CONFLICT DO NOTHING`, sid, name)
		return err
	}); err != nil {
		t.Fatalf("insert leader seat: %v", err)
	}
	r.s.directions.seats.Invalidate()
	if !r.s.supervisionRoleOf(ctx, sid).IsLeader() {
		t.Fatalf("fixture seat %q is not a leader", sid)
	}
}

func leaderDownPending(t *testing.T, s *Service) []superviseSignal {
	t.Helper()
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []superviseSignal
	for _, g := range b.pending {
		if g.Kind == sigLeaderDown {
			out = append(out, g)
		}
	}
	return out
}

// leaderDownMarkTold simulates a completed digest delivery: the sent receipt blocks the same stretch, and the
// delivered entry leaves the gather (as the real ack does).
func leaderDownMarkTold(s *Service, g superviseSignal) {
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	b.sent[g.id()] = g.Key
	delete(b.pending, g.id())
}

func leaderDownRender(t *testing.T, s *Service, g superviseSignal) string {
	t.Helper()
	ctx := context.Background()
	e, ok := s.digestEntry(ctx, g, "")
	if !ok {
		t.Fatalf("leader_down entry dropped: %+v", g)
	}
	cfg := s.settings(ctx)
	return s.renderQueuedDigest(ctx, cfg.Main, []prompts.SuperviseEntry{e})
}

// TestLeaderDownOffTellsMainOnce: a direction lead's quota turn with fallbacks off produces exactly one down signal
// for the main conversation; repeating the settled turn does not repeat it; after it is told, the same stretch is dead.
func TestLeaderDownOffTellsMainOnce(t *testing.T) {
	r, _ := newLimitFallbackRig(t)
	r.f.hello.Locale = "en"
	ctx := context.Background()
	leaderDownSeat(t, r, "lead-chat", "Synthetic direction")
	setSettings(t, r.s, func(cfg *Settings) {
		cfg.LimitFallbacks = nil
		cfg.LimitFallbacksOff = true
	})
	reset := time.Now().Add(2 * time.Hour)
	limitRow(r, "lead-chat", usageLimitTurn(reset))

	r.s.limitFallbackTurnSettled(ctx, "server", "lead-chat")
	got := leaderDownPending(t, r.s)
	if len(got) != 1 {
		t.Fatalf("want exactly one leader_down pending, got %d: %+v", len(got), got)
	}
	g := got[0]
	if g.Report != "down" || g.To != "main-chat" || g.RaisedBy != "lead-chat" || g.Machine != "server" {
		t.Fatalf("unexpected signal routing: %+v", g)
	}
	if !strings.HasPrefix(g.Key, "leader_down@lead-chat@") {
		t.Fatalf("dedup key must name leader and stretch: %q", g.Key)
	}
	if target := r.s.digestTarget(ctx, r.s.settings(ctx), g); target != "main-chat" {
		t.Fatalf("routed to %q, want main-chat", target)
	}
	if g.immediate() || g.userLevel() {
		t.Fatal("leader_down must be a routine notice, not an immediate/user-level push")
	}
	digest := leaderDownRender(t, r.s, g)
	for _, want := range []string{"signal=leader_down", "leader_down", "lead-chat", "turned off"} {
		if !strings.Contains(digest, want) {
			t.Fatalf("digest missing %q:\n%s", want, digest)
		}
	}

	// Same failed turn settled again: still one pending stretch.
	r.s.limitFallbackTurnSettled(ctx, "server", "lead-chat")
	if got := leaderDownPending(t, r.s); len(got) != 1 || got[0].Key != g.Key {
		t.Fatalf("same stretch duplicated: %+v", got)
	}

	// Once told, another settle of the identical stretch is suppressed by the sent receipt.
	leaderDownMarkTold(r.s, g)
	r.s.limitFallbackTurnSettled(ctx, "server", "lead-chat")
	for _, g2 := range leaderDownPending(t, r.s) {
		if g2.Key == g.Key {
			t.Fatalf("told stretch was re-queued: %+v", g2)
		}
	}
}

// TestLeaderDownNoTargetNamesSkipped: the configured chain has no healthy launcher, so a down signal carries the
// skipped reasons and fires once.
func TestLeaderDownNoTargetNamesSkipped(t *testing.T) {
	r, _ := newLimitFallbackRig(t)
	r.f.hello.Locale = "en"
	ctx := context.Background()
	leaderDownSeat(t, r, "lead-chat", "Synthetic direction")
	setSettings(t, r.s, func(cfg *Settings) { cfg.LimitFallbacks = []string{"sub", "unusable", "limited"} })
	setGatewayHealth(r.s, "server", "unusable")
	setLimitHealth(r.s, "limited", time.Now().Add(3*time.Hour))
	limitRow(r, "lead-chat", usageLimitTurn(time.Now().Add(2*time.Hour)))

	r.s.limitFallbackTurnSettled(ctx, "server", "lead-chat")
	got := leaderDownPending(t, r.s)
	if len(got) != 1 || got[0].Report != "down" {
		t.Fatalf("want one no-target down signal, got %+v", got)
	}
	if !strings.Contains(got[0].Detail, "unusable") || !strings.Contains(got[0].Detail, "limited") {
		t.Fatalf("detail must name skipped launchers: %q", got[0].Detail)
	}
	digest := leaderDownRender(t, r.s, got[0])
	if !strings.Contains(digest, "no backup launcher") {
		t.Fatalf("rendered digest lacks the no-target line:\n%s", digest)
	}
	fallbacks, _ := limitFallbackBatches(limitFallbackState(t, r.s))
	if len(fallbacks) != 0 {
		t.Fatalf("no fallback batch should start: %+v", fallbacks)
	}
}

// TestLeaderDownShortResetSilent: a reset under the minimum wait is waited out as before and says nothing.
func TestLeaderDownShortResetSilent(t *testing.T) {
	r, _ := newLimitFallbackRig(t)
	ctx := context.Background()
	leaderDownSeat(t, r, "lead-chat", "Synthetic direction")
	setSettings(t, r.s, func(cfg *Settings) {
		cfg.LimitFallbacks = nil
		cfg.LimitFallbacksOff = true
	})
	limitRow(r, "lead-chat", usageLimitTurn(time.Now().Add(5*time.Minute)))
	r.s.limitFallbackTurnSettled(ctx, "server", "lead-chat")
	if got := leaderDownPending(t, r.s); len(got) != 0 {
		t.Fatalf("short reset must stay silent, got %+v", got)
	}
}

// TestLeaderDownSwitchStartsNoDown: a healthy backup takes the conversation: no down signal, only the switched line.
func TestLeaderDownSwitchStartsNoDown(t *testing.T) {
	r, _ := newLimitFallbackRig(t)
	ctx := context.Background()
	leaderDownSeat(t, r, "lead-chat", "Synthetic direction")
	limitRow(r, "lead-chat", usageLimitTurn(time.Now().Add(2*time.Hour)))

	r.s.limitFallbackTurnSettled(ctx, "server", "lead-chat")
	got := leaderDownPending(t, r.s)
	if len(got) != 1 {
		t.Fatalf("want exactly one switched notice, got %+v", got)
	}
	if got[0].Report != "switched" || !strings.HasPrefix(got[0].Key, "switched@") {
		t.Fatalf("expected switched notice, got %+v", got[0])
	}
	if strings.Contains(got[0].Detail, "is down") {
		t.Fatalf("switch must not render a down line: %q", got[0].Detail)
	}
	fallbacks, _ := limitFallbackBatches(limitFallbackState(t, r.s))
	if len(fallbacks) != 1 || fallbacks[0].Items[0].Target.Launcher != "backup" {
		t.Fatalf("expected one backup batch to backup: %+v", fallbacks)
	}
}

// TestLeaderDownRearmsForNewStretch: after one stretch was told, a later failure with a new reset stamps a new key and
// is told again.
func TestLeaderDownRearmsForNewStretch(t *testing.T) {
	r, _ := newLimitFallbackRig(t)
	ctx := context.Background()
	leaderDownSeat(t, r, "lead-chat", "Synthetic direction")
	setSettings(t, r.s, func(cfg *Settings) {
		cfg.LimitFallbacks = nil
		cfg.LimitFallbacksOff = true
	})

	firstReset := time.Now().Add(2 * time.Hour)
	limitRow(r, "lead-chat", usageLimitTurn(firstReset))
	r.s.limitFallbackTurnSettled(ctx, "server", "lead-chat")
	first := leaderDownPending(t, r.s)
	if len(first) != 1 {
		t.Fatalf("first stretch: %+v", first)
	}
	leaderDownMarkTold(r.s, first[0])

	// The reset passed and the launcher fails again with a fresh reset window.
	secondReset := time.Now().Add(26 * time.Hour)
	limitRow(r, "lead-chat", usageLimitTurn(secondReset))
	r.s.limitFallbackTurnSettled(ctx, "server", "lead-chat")
	second := leaderDownPending(t, r.s)
	var newest superviseSignal
	for _, g := range second {
		if g.Key != first[0].Key {
			newest = g
		}
	}
	if newest.Key == "" {
		t.Fatalf("new stretch was not queued after the old one was told: %+v", second)
	}
	if newest.Key == first[0].Key {
		t.Fatal("new stretch reused the old key")
	}
	if !strings.Contains(newest.Key, secondReset.UTC().Format(time.RFC3339Nano)[:19]) {
		t.Fatalf("new key %q must name the new reset %s", newest.Key, secondReset.UTC().Format(time.RFC3339Nano))
	}
}

// TestLeaderDownSkipsNonLeaders: the main conversation and an unknown conversation are never reported as leaders.
func TestLeaderDownSkipsNonLeaders(t *testing.T) {
	r, _ := newLimitFallbackRig(t)
	ctx := context.Background()
	setSettings(t, r.s, func(cfg *Settings) {
		cfg.LimitFallbacks = nil
		cfg.LimitFallbacksOff = true
	})

	limitRow(r, "main-chat", usageLimitTurn(time.Now().Add(2*time.Hour)))
	r.s.limitFallbackTurnSettled(ctx, "server", "main-chat")
	if got := leaderDownPending(t, r.s); len(got) != 0 {
		t.Fatalf("main conversation must not raise leader_down: %+v", got)
	}

	// Direct hook on a conversation with no leader seat is a no-op even for a qualifying row.
	limitRow(r, "unknown-lead", usageLimitTurn(time.Now().Add(2*time.Hour)))
	row, _ := r.s.session(ctx, "server", "unknown-lead")
	r.s.limitFallbackNotStarted(ctx, "server", "unknown-lead", row,
		convswitch.ConversationSwitchFallback{ResetsAt: time.Now().Add(2 * time.Hour).UTC()}, leaderDownOff, "")
	if got := leaderDownPending(t, r.s); len(got) != 0 {
		t.Fatalf("non-leader conversation must not raise leader_down: %+v", got)
	}
}

// TestLeaderDownPrivateSpaceGivesKindOnly: a private space leader's rendered entry carries only the kind, no detail.
func TestLeaderDownPrivateSpaceGivesKindOnly(t *testing.T) {
	r, _ := newLimitFallbackRig(t)
	ctx := context.Background()
	g := superviseSignal{Kind: sigLeaderDown, Report: "down", To: "main-chat", RaisedBy: "space-lead",
		SpaceSlug: "synthetic-private-space", Detail: "Direction “Secret” lead is down: launcher x hit a usage limit"}
	e := r.s.leaderDownDigestEntry(ctx, g)
	if e.Detail != sigLeaderDown {
		t.Fatalf("private detail must be kind only, got %q", e.Detail)
	}
	if e.Title == "Secret" || strings.Contains(e.Title, "Secret") {
		t.Fatalf("private title must not reveal the direction name: %q", e.Title)
	}
}

// TestLeaderDownDigestDeliveredToMain proves the full synchronous digest path sends the line to the main chat.
func TestLeaderDownDigestDeliveredToMain(t *testing.T) {
	r, _ := newLimitFallbackRig(t)
	r.f.hello.Locale = "en"
	ctx := context.Background()
	leaderDownSeat(t, r, "lead-chat", "Synthetic direction")
	setSettings(t, r.s, func(cfg *Settings) {
		cfg.LimitFallbacks = nil
		cfg.LimitFallbacksOff = true
	})
	r.s.superviseTimes = superviseTimings{gather: time.Millisecond, every: time.Millisecond, urgent: time.Millisecond}
	limitRow(r, "lead-chat", usageLimitTurn(time.Now().Add(2*time.Hour)))
	r.s.limitFallbackTurnSettled(ctx, "server", "lead-chat")
	waitFor(t, "the main chat receives the leader-down digest", func() bool {
		return strings.Contains(strings.Join(sentTextsTo(r.f, "main-chat"), "\n"), "signal=leader_down")
	})
}
