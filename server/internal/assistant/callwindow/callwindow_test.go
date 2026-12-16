package callwindow_test

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/callwindow"
	"github.com/nwverse/persona/server/internal/assistant/callwindow/callwindowtest"
)

var start = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)

// The first call after a quiet window runs at once; the ones inside it come down to one, the latest's, when the window
// ends; and a key's window is its own.
func TestWindowRunsAtOnceThenCoalesces(t *testing.T) {
	clk := callwindowtest.New(start)
	var w callwindow.Window
	w.SetClock(clk)
	var ran []string
	run := func(key, what string) bool { return w.Run(key, time.Minute, func() { ran = append(ran, what) }) }

	if !run("a", "a1") || len(ran) != 1 {
		t.Fatalf("the first call did not run at once: %q", ran)
	}
	clk.Advance(10 * time.Second)
	if run("a", "a2") || run("a", "a3") || len(ran) != 1 || !w.Waiting("a") {
		t.Fatalf("calls inside the window ran at once: %q", ran)
	}
	if !run("b", "b1") || len(ran) != 2 {
		t.Fatalf("another key waited for a's window: %q", ran)
	}
	clk.Advance(49 * time.Second)
	if len(ran) != 2 {
		t.Fatalf("the waiting call ran before its window ended: %q", ran)
	}
	clk.Advance(time.Second)
	if len(ran) != 3 || ran[2] != "a3" || w.Waiting("a") {
		t.Fatalf("the window's end ran %q, want one call, the latest's (a3)", ran)
	}
	// The call at the window's end starts the next window.
	clk.Advance(30 * time.Second)
	if run("a", "a4") || len(ran) != 3 {
		t.Fatalf("a call 30s after the coalesced one ran at once: %q", ran)
	}
	clk.Advance(30 * time.Second)
	if len(ran) != 4 || ran[3] != "a4" {
		t.Fatalf("ran %q", ran)
	}
	clk.Advance(time.Hour)
	if !run("a", "a5") || len(ran) != 5 {
		t.Fatalf("a call after a quiet window waited: %q", ran)
	}
}

// A window that is not positive never waits; Stop drops what waits and what would wait, and still runs what runs at once.
func TestWindowZeroAndStop(t *testing.T) {
	clk := callwindowtest.New(start)
	var w callwindow.Window
	w.SetClock(clk)
	calls := 0
	for range 3 {
		if !w.Run("k", 0, func() { calls++ }) {
			t.Fatal("a zero window waited")
		}
	}
	if calls != 3 {
		t.Fatalf("%d calls, want 3", calls)
	}
	w.Run("k", time.Minute, func() { calls++ })
	if calls != 3 || clk.Pending() != 1 {
		t.Fatalf("calls %d, timers %d", calls, clk.Pending())
	}
	w.Stop()
	if clk.Pending() != 0 || w.Waiting("k") {
		t.Fatal("Stop left a call waiting")
	}
	w.Run("k", time.Minute, func() { calls++ })
	clk.Advance(time.Hour)
	if calls != 3 {
		t.Fatalf("a call ran after Stop: %d", calls)
	}
	if !w.Run("other", time.Minute, func() { calls++ }) || calls != 4 {
		t.Fatal("after Stop a call due at once did not run")
	}
}
