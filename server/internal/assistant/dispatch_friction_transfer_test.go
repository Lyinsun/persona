//go:build !assistant_shard || assistant_todo

package assistant

import (
	"testing"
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
