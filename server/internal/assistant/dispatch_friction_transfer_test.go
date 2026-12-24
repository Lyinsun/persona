//go:build !assistant_shard || assistant_todo

package assistant

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestTodoUpdateTransferSupervisionCreatesMissingLedger(t *testing.T) {
	s, _ := transferEnv(t)
	todo := mustTodoFrom(t, s, "Sketch the release notes", "lead0002")
	out := mustUpdateTodo(t, s, "server", "conv1", map[string]any{
		"id": todo.ID, "direction_id": "lead0001", "transfer_supervision": true,
	})
	cur := todoNow(s, todo.ID)
	if cur.Supervision == nil || cur.Supervision.Supervisor != "lead0001" {
		t.Fatalf("transfer without a ledger did not reach lead0001: %+v; output=%q", cur.Supervision, out)
	}
	if cur.DirectionID != "lead0001" || taskCardWake(s, "lead0001", todo.ID) != wakeActive {
		t.Fatalf("transferred task was not routed: direction=%q wake=%q", cur.DirectionID, taskCardWake(s, "lead0001", todo.ID))
	}
}

// relayWriteFails is a store whose relay checkpoint can be made to fail, leaving a transfer half done.
type relayWriteFails struct {
	*memStore
	fail atomic.Bool
}

func (d *relayWriteFails) PutSetting(ctx context.Context, key string, value any) error {
	if key == relayKey && d.fail.Load() {
		return errors.New("synthetic relay checkpoint failure")
	}
	return d.memStore.PutSetting(ctx, key, value)
}

// questionQueuedAtMain is an open task the main conversation supervises, with its Agent's question queued there.
func questionQueuedAtMain(t *testing.T, st Store) *routeEnv {
	t.Helper()
	e := newRouteEnv(t, st, true)
	if _, _, err := e.s.updateSupervision(t.Context(), e.todo.ID, func(v *Supervision) bool { v.Supervisor = "conv1"; return true }); err != nil {
		t.Fatal(err)
	}
	e.supervisorState(proto.StatusWorking, proto.StatusIdle)
	e.raise(askQuestion("held-question", "worker-1"))
	waitFor(t, "queued question", func() bool { return e.s.queuedFor("conv1") == 1 })
	return e
}

func TestTransferSupervisionReportsACloseThatBeatsTheWrite(t *testing.T) {
	e := questionQueuedAtMain(t, nil)
	e.s.transferWriteHook = func(id string) {
		done := true
		if _, err := e.s.editTodo(context.Background(), id, db.TodoEdit{Done: &done}); err != nil {
			t.Errorf("close before the write: %v", err)
		}
	}
	out, err := e.s.toolTodoUpdate(t.Context(), "server", "conv1", todoUpdateArgs(t, map[string]any{
		"id": e.todo.ID, "direction_id": "lead1", "transfer_supervision": true,
	}))
	if err == nil || out != "" || !strings.Contains(err.Error(), "supervision was not transferred") || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("a transfer refused by a close reported %q, %v", out, err)
	}
	if got := supervisorOf(todoNow(e.s, e.todo.ID)); got != "conv1" {
		t.Fatalf("closed task moved to %q", got)
	}
	e.settle()
	if e.s.queuedFor("lead1") != 0 || len(e.f.noticesTo("lead1")) != 0 || taskCardWake(e.s, "lead1", e.todo.ID) == wakeActive {
		t.Fatalf("the refused target was still handed the task: queued=%d notices=%q", e.s.queuedFor("lead1"), e.f.noticesTo("lead1"))
	}
}

func TestTransferSupervisionFinishesPendingCardsOnRetry(t *testing.T) {
	st := &relayWriteFails{memStore: &memStore{}}
	e := questionQueuedAtMain(t, st)
	args := map[string]any{"id": e.todo.ID, "direction_id": "lead1", "transfer_supervision": true}
	st.fail.Store(true)
	out, err := e.s.toolTodoUpdate(t.Context(), "server", "conv1", todoUpdateArgs(t, args))
	st.fail.Store(false)
	if err == nil || out != "" || !strings.Contains(err.Error(), "supervisor was saved") || strings.Contains(err.Error(), "supervision was not transferred") {
		t.Fatalf("a half-done transfer reported %q, %v", out, err)
	}
	if got := supervisorOf(todoNow(e.s, e.todo.ID)); got != "lead1" {
		t.Fatalf("supervisor after the half-done transfer: %q", got)
	}
	if n := e.s.queuedFor("conv1"); n != 1 {
		t.Fatalf("the failed move changed the old queue: %d", n)
	}
	mustUpdateTodo(t, e.s, "server", "conv1", args)
	e.noticeWith("lead1", "interaction_id=held-question")
	if n := e.s.queuedFor("conv1"); n != 0 {
		t.Fatalf("the repeated transfer left the question at the old supervisor: %d", n)
	}
}
