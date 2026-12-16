package triagepace

import (
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxcontext"
)

// The wait doubles from least to most and stays there; jitter spreads it by at most a tenth and never past most.
func TestBackoffGrowsAndCaps(t *testing.T) {
	var got []time.Duration
	for fails := 1; fails <= 9; fails++ {
		got = append(got, Backoff(fails, time.Minute, 30*time.Minute, 0.5))
	}
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute,
		30 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	if !slices.Equal(got, want) {
		t.Fatalf("backoff %v, want %v", got, want)
	}
	if Backoff(0, time.Minute, time.Hour, 0.5) != time.Minute || Backoff(1000, time.Minute, time.Hour, 0.5) != time.Hour {
		t.Fatalf("edges: %v, %v", Backoff(0, time.Minute, time.Hour, 0.5), Backoff(1000, time.Minute, time.Hour, 0.5))
	}
	for _, j := range []float64{0, 0.25, 0.75, 0.999} {
		for fails := 1; fails <= 8; fails++ {
			base := Backoff(fails, time.Minute, 30*time.Minute, 0.5)
			w := Backoff(fails, time.Minute, 30*time.Minute, j)
			if w > 30*time.Minute || w < base*9/10 || w > base*11/10 {
				t.Fatalf("jitter %v, %d failure(s): %v around %v", j, fails, w, base)
			}
		}
	}
	if Backoff(2, time.Minute, 30*time.Minute, 0) == Backoff(2, time.Minute, 30*time.Minute, 0.999) {
		t.Fatalf("jitter does not spread the wait")
	}
}

// A held-back new item the model failed on is not asked every round: asked again the next round once, it then waits
// 1, 2, 4… minutes up to the cap, and keeps showing its last failure meanwhile. A held connection or no model is no
// failed call.
func TestAdmissionBackoff(t *testing.T) {
	clock, model := newClock(), &fakeModel{down: true}
	b := &Book{jitter: func() float64 { return 0.5 }}
	asks := func(rounds int, every time.Duration) {
		for range rounds {
			if _, _, held := b.AdmitHeld("plugin:1", clock.Now()); !held {
				if _, ok := model.ask("admit", tierFYI); !ok {
					b.AdmitFailed("plugin:1", inboxcontext.TriageFailed, "the model failed", clock.Now())
				}
			}
			clock.Advance(every)
		}
	}
	// One collection round a minute for 63 minutes of outage: asked at 0, 1, 2, 4, 8, 16, 32 and 62 minutes.
	asks(63, time.Minute)
	if model.calls != 8 {
		t.Fatalf("%d asks in 63 rounds of outage, want 8", model.calls)
	}
	state, why, held := b.AdmitHeld("plugin:1", clock.Now())
	if !held || state != inboxcontext.TriageFailed || why != "the model failed" {
		t.Fatalf("held %v with %q %q", held, state, why)
	}
	// Capped: the next ask is at most AdmitMost after the last.
	b.mu.Lock()
	h := b.held["plugin:1"]
	b.mu.Unlock()
	if h.fails != 8 || h.until.Sub(clock.Now()) > AdmitMost {
		t.Fatalf("after 8 failures: %+v at %v", h, clock.Now())
	}
	// Not failures of a call: nothing is recorded.
	b.AdmitFailed("plugin:2", inboxcontext.TriagePaused, "busy", clock.Now())
	b.AdmitFailed("plugin:2", inboxcontext.TriageUnconfigured, "no model", clock.Now())
	if _, _, held := b.AdmitHeld("plugin:2", clock.Now()); held {
		t.Fatalf("a held connection backs off")
	}
	// The model is back: the item is asked as soon as its wait is over, and admitted.
	model.down = false
	clock.Advance(AdmitMost)
	before := model.calls
	asks(1, time.Minute)
	if model.calls != before+1 {
		t.Fatalf("not asked after the wait")
	}
}

// A failing external routing event is retried 1, 2, 4… minutes later up to the cap, not every minute; a run that
// stopped failing long ago starts again from the least wait.
func TestRouteBackoff(t *testing.T) {
	clock := newClock()
	b := &Book{jitter: func() float64 { return 0.5 }}
	var waits []time.Duration
	for range 8 {
		at := b.RouteRetry("event:1", clock.Now())
		waits = append(waits, at.Sub(clock.Now()))
		clock.now = at
	}
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute,
		RouteMost, RouteMost, RouteMost}
	if !slices.Equal(waits, want) {
		t.Fatalf("waits %v, want %v", waits, want)
	}
	clock.Advance(RouteMost + time.Hour)
	if at := b.RouteRetry("event:1", clock.Now()); at.Sub(clock.Now()) != RouteLeast {
		t.Fatalf("a new run waits %v", at.Sub(clock.Now()))
	}
	if at := b.RouteRetry("event:2", clock.Now()); at.Sub(clock.Now()) != RouteLeast {
		t.Fatalf("another event shares the backoff: %v", at.Sub(clock.Now()))
	}
}

// The rule-tiered retries (moved here from the Inbox unchanged): none before the backoff is over, the wait doubling
// with each pass that got no answer, reset by any answer.
func TestRuledBackoff(t *testing.T) {
	clock, b := newClock(), &Book{}
	ruled := []string{"a", "b"}
	at := func(string) time.Time { return clock.Now() }
	if got := RuledDue(b, ruled, clock.Now(), at); len(got) != 2 {
		t.Fatalf("first pass: %v", got)
	}
	b.DeferRuled(clock.Now())
	if got := RuledDue(b, ruled, clock.Now().Add(time.Minute), at); len(got) != 0 {
		t.Fatalf("during the backoff: %v", got)
	}
	if wait, fails := b.RuledWait(clock.Now()); wait != RuledLeast || fails != 1 {
		t.Fatalf("wait %v, fails %d", wait, fails)
	}
	b.EndRuledWait()
	clock.Advance(time.Minute)
	if got := RuledDue(b, ruled, clock.Now(), at); len(got) != 2 {
		t.Fatalf("after the wait: %v", got)
	}
	if wait, fails := b.RuledWait(clock.Now()); wait != 2*RuledLeast || fails != 2 {
		t.Fatalf("second wait %v, fails %d", wait, fails)
	}
	b.RuledAnswered()
	if wait, fails := b.RuledWait(clock.Now()); wait > 0 || fails != 0 {
		t.Fatalf("after an answer: wait %v, fails %d", wait, fails)
	}
}
