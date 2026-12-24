package tododir

import (
	"slices"
	"testing"
)

func TestPlanSupervisionMoveWithoutLedgerTransfers(t *testing.T) {
	isMain := func(id string) bool { return id == "conv1" }
	isLeader := func(id string) bool { return slices.Contains([]string{"lead1"}, id) }
	describe := func(id string) string { return id }
	todo := NewTodoRef("todo_backlog", "Release notes", "lead2", "lead1", "", "", false, false)
	plan, err := PlanSupervisionMove("conv1", "conv1", todo, nil, isMain, isLeader, describe, func(string) error { return nil })
	if err != nil {
		t.Fatalf("plan a real transfer without a ledger: %v", err)
	}
	if plan.Target() != "lead1" {
		t.Fatalf("transfer target = %q, want lead1 (an empty plan would falsely report success)", plan.Target())
	}
}
