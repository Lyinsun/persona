package directionwake

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeHeldHost struct {
	copies     map[string]DecisionFacts
	dismissed  bool
	dismissErr error
	markOK     bool
	marked     []string
	endWaits   []string
	told       []string
}

func (h *fakeHeldHost) HeldAskCopy(id string) (DecisionFacts, bool) {
	a, ok := h.copies[id]
	return a, ok
}
func (h *fakeHeldHost) DecisionDismissed(context.Context, string) (bool, error) {
	return h.dismissed, h.dismissErr
}
func (h *fakeHeldHost) EndWait(_ context.Context, id string, _ time.Time) bool {
	h.endWaits = append(h.endWaits, id)
	return true
}
func (h *fakeHeldHost) MarkMainTold(_ context.Context, id string) bool {
	if !h.markOK {
		return false
	}
	h.marked = append(h.marked, id)
	return true
}
func (h *fakeHeldHost) TellMainHeld(_ context.Context, id string, _ DecisionFacts) {
	h.told = append(h.told, id)
}

func heldFacts(asked time.Time) DecisionFacts {
	return DecisionFacts{AskedAt: asked, ForBriefing: true}
}

func TestNotifyFallback(t *testing.T) {
	asked := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	due := asked.Add(FallbackAfter + time.Minute)

	t.Run("tells once past threshold", func(t *testing.T) {
		f := heldFacts(asked)
		h := &fakeHeldHost{copies: map[string]DecisionFacts{"t1": f}, markOK: true}
		if !NotifyFallback(context.Background(), h, "t1", f, due, true) {
			t.Fatal("expected tell")
		}
		if len(h.told) != 1 || h.told[0] != "t1" || len(h.marked) != 1 {
			t.Fatalf("told=%v marked=%v", h.told, h.marked)
		}
		// Second sweep: MainToldAt set in the facts the host returns.
		f.MainToldAt = due
		h.copies["t1"] = f
		if NotifyFallback(context.Background(), h, "t1", f, due.Add(time.Hour), true) {
			t.Fatal("told twice")
		}
		if len(h.told) != 1 {
			t.Fatalf("told %d times", len(h.told))
		}
	})

	t.Run("before threshold", func(t *testing.T) {
		f := heldFacts(asked)
		h := &fakeHeldHost{copies: map[string]DecisionFacts{"t1": f}, markOK: true}
		if NotifyFallback(context.Background(), h, "t1", f, asked.Add(FallbackAfter-time.Minute), true) {
			t.Fatal("told early")
		}
		if len(h.told) != 0 {
			t.Fatal("unexpected tell")
		}
	})

	t.Run("not escalatable (main own decision)", func(t *testing.T) {
		f := heldFacts(asked)
		h := &fakeHeldHost{copies: map[string]DecisionFacts{"t1": f}, markOK: true}
		if NotifyFallback(context.Background(), h, "t1", f, due, false) {
			t.Fatal("told for a non-direction decision")
		}
	})

	t.Run("already told", func(t *testing.T) {
		f := heldFacts(asked)
		f.MainToldAt = asked.Add(time.Hour)
		h := &fakeHeldHost{copies: map[string]DecisionFacts{"t1": f}, markOK: true}
		if NotifyFallback(context.Background(), h, "t1", f, due, true) {
			t.Fatal("told again")
		}
	})

	t.Run("dismissed ends the wait without telling", func(t *testing.T) {
		f := heldFacts(asked)
		h := &fakeHeldHost{copies: map[string]DecisionFacts{"t1": f}, dismissed: true, markOK: true}
		if NotifyFallback(context.Background(), h, "t1", f, due, true) {
			t.Fatal("told a dismissed decision")
		}
		if len(h.endWaits) != 1 || len(h.told) != 0 {
			t.Fatalf("endWaits=%v told=%v", h.endWaits, h.told)
		}
	})

	t.Run("dismiss read error retries", func(t *testing.T) {
		f := heldFacts(asked)
		h := &fakeHeldHost{copies: map[string]DecisionFacts{"t1": f}, dismissErr: errors.New("away"), markOK: true}
		if NotifyFallback(context.Background(), h, "t1", f, due, true) {
			t.Fatal("told despite dismiss error")
		}
		if len(h.told) != 0 {
			t.Fatal("unexpected tell")
		}
	})

	t.Run("mark failure does not tell", func(t *testing.T) {
		f := heldFacts(asked)
		h := &fakeHeldHost{copies: map[string]DecisionFacts{"t1": f}, markOK: false}
		if NotifyFallback(context.Background(), h, "t1", f, due, true) {
			t.Fatal("told when mark failed")
		}
		if len(h.told) != 0 {
			t.Fatal("told despite failed mark")
		}
	})
}
