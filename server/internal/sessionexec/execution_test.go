package sessionexec

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestLeaseChangesWhileQueued(t *testing.T) {
	var d Directory
	route := proto.SessionRouteRef{Kind: proto.SessionRouteTerminal, ID: "pane"}
	a, err := d.Routes().Admit("s", route, "a:1")
	if err != nil {
		t.Fatal(err)
	}
	release := d.Writes().Take("s")
	entered := make(chan struct{})
	done := make(chan error)
	go func() {
		finish, err := d.Begin(t.Context(), "s", a, func() error { close(entered); return nil })
		if err == nil {
			finish()
		}
		done <- err
	}()
	<-entered
	if d.Input().Idle("s", 0) {
		t.Fatal("stop overtook waiting input")
	}
	other := d.Writes().Take("other")
	d.Routes().Advance("s", proto.SessionRouteRef{}, "a:2")
	release()
	var e *rpc.Error
	if err := <-done; !errors.As(err, &e) || e.Code != proto.CodeStaleRoute || DeliveredOf(e) != "none" {
		t.Fatalf("stale send: %v", err)
	}
	other()
	if !d.Input().Idle("s", 0) {
		t.Fatal("leaked input reservation")
	}
}

func TestCancellationPreservesOrder(t *testing.T) {
	var q Queue
	release := q.Take("s")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := q.Enter(ctx, "s"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, ok := q.TryTake("s"); ok {
		t.Fatal("cancelled operation released its predecessor")
	}
	release()
	q.Take("s")()
}

func TestWrappedAmbiguousDelivery(t *testing.T) {
	var d Deliveries
	err := errors.Join(errors.New("disconnect"), Uncertain(errors.New("timeout")))
	if got := d.Once("m", func() error { return err }); got != err {
		t.Fatal(got)
	}
	if got := d.Once("m", func() error { t.Fatal("replayed input"); return nil }); got != err {
		t.Fatal(got)
	}
}
func TestSendsToOneSessionTakeTurns(t *testing.T) {
	var l Queue
	unlock := l.Take("s1")
	other := l.Take("s2") // another session does not wait
	other()
	got := make(chan struct{})
	go func() { defer l.Take("s1")(); close(got) }()
	select {
	case <-got:
		t.Fatal("a second send to the session did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("the second send never ran")
	}
}

func TestSentLogOnce(t *testing.T) {
	var l Deliveries
	var typed atomic.Int32
	deliver := func() error { typed.Add(1); return nil }
	if err := l.Once("m1", deliver); err != nil || l.Once("m1", deliver) != nil || typed.Load() != 1 {
		t.Fatalf("a delivered message is typed once, got %d", typed.Load())
	}
	// Refused: nothing typed, so the retry runs.
	refuse := func() error { return &rpc.Error{Code: "input_draft", Data: []byte(`{"delivered":"none"}`)} }
	_ = l.Once("m2", refuse)
	if err := l.Once("m2", deliver); err != nil || typed.Load() != 2 {
		t.Fatalf("retry after a refusal: %v %d", err, typed.Load())
	}
	// Failed while typing: it may be there, the retry reports the same instead of typing again.
	_ = l.Once("m3", func() error { return Uncertain(errors.New("socket closed")) })
	if err := l.Once("m3", deliver); err == nil || typed.Load() != 2 {
		t.Fatalf("retry after an uncertain send: %v %d", err, typed.Load())
	}
	// A retry while the first is still typing waits for it.
	release := make(chan struct{})
	started := make(chan struct{})
	go func() { _ = l.Once("m4", func() error { close(started); <-release; typed.Add(1); return nil }) }()
	<-started
	done := make(chan error)
	go func() { done <- l.Once("m4", deliver) }()
	close(release)
	if err := <-done; err != nil || typed.Load() != 3 {
		t.Fatalf("concurrent retry: %v %d", err, typed.Load())
	}
	// No id: every call sends.
	_ = l.Once("", deliver)
	_ = l.Once("", deliver)
	if typed.Load() != 5 {
		t.Fatal(typed.Load())
	}
}

func TestConnectionReplacementInvalidatesOutstandingOperations(t *testing.T) {
	var ref ConnectionRef[string]
	old := ref.Bind("peer")
	if !old.Current() || ref.Snapshot() != old {
		t.Fatal("transport resume lost binding")
	}
	next := ref.Bind("peer")
	if old.Current() || old.Release() || !next.Current() {
		t.Fatal("stale detach displaced the new peer")
	}
	if !next.Release() || ref.Load() != "" || next.Current() {
		t.Fatal("connection still published")
	}
	if fresh := ref.Bind("new"); fresh.generation <= next.generation {
		t.Fatal("generation reused after disconnect")
	}
}

func TestStopRequiresRetirementBeforeAllowingSupervisorResume(t *testing.T) {
	cause, retire := proto.StopIdle, false
	if _, err := ResolveStop(cause, retire, true, true); err == nil {
		t.Fatal("automatic stop without retirement")
	}
	if cause, err := ResolveStop(cause, retire, true, false); err != nil || cause != proto.StopUser {
		t.Fatalf("ordinary stop: %q %v", cause, err)
	}
	retire = true
	if cause, err := ResolveStop(cause, retire, true, true); err != nil || cause != proto.StopIdle {
		t.Fatalf("idle stop: %q %v", cause, err)
	}
	cause = proto.StopRestart
	if _, err := ResolveStop(cause, retire, true, true); err == nil {
		t.Fatal("restart closed a terminal")
	}
}

func TestReplacementWhileWaitingForStartup(t *testing.T) {
	var d Directory
	old := d.Connect(t.Context())
	lease := Admission{}.On(old)
	release, err := d.Begin(t.Context(), "waiting", lease, func() error {
		// Startup can drive the first prompt itself and replace the manager.
		d.Writes().Take("waiting")()
		d.Connect(t.Context())
		return nil
	})
	if release != nil || !errors.Is(err, context.Canceled) || !d.Input().Idle("waiting", 0) {
		t.Fatalf("replaced startup committed or retained the input slot: %v", err)
	}
}

// A queued send leaves the line only once it owns the input slot.
func TestInputTurnLeavesTheLineOnlyWithTheLock(t *testing.T) {
	var d Directory
	release, err := d.Begin(t.Context(), "session", Admission{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	next := make(chan func(), 1)
	go func() {
		unlock, err := d.Begin(t.Context(), "session", Admission{}, func() error { close(ready); return nil })
		if err != nil {
			t.Error(err)
		}
		next <- unlock
	}()
	<-ready
	tail := d.Waiting("session")
	if tail == nil {
		t.Fatal("second operation left the line before receiving the input slot")
	}
	select {
	case <-tail:
		t.Fatal("queued operation overtook the first input")
	default:
	}
	release()
	unlock := <-next
	defer unlock()
	select {
	case <-tail:
	default:
		t.Fatal("operation did not leave the line when it received the input slot")
	}
}
