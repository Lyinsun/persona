package tododir

import (
	"errors"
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

// Asking again for the supervisor a ledger already holds moves nothing but lets the pending cards be sent after it.
func TestPlanSupervisionMoveToTheHolderOnlyRepairs(t *testing.T) {
	isMain := func(id string) bool { return id == "conv1" }
	isLeader := func(id string) bool { return id == "lead1" || id == "lead2" }
	describe := func(id string) string { return id }
	refuseTarget := func(string) error { return errors.New("the target is not checked again") }
	label := "lead1"
	held := NewTodoRef("t1", "Release notes", "lead2", "lead1", "", "lead1", true, false)
	for _, self := range []string{"conv1", "lead1"} {
		plan, err := PlanSupervisionMove(self, "conv1", held, &label, isMain, isLeader, describe, refuseTarget)
		if err != nil || plan.Target() != "" || plan.Repair() != "lead1" {
			t.Fatalf("%s: %+v %v", self, plan, err)
		}
	}
	if plan, err := PlanSupervisionMove("lead2", "conv1", held, &label, isMain, isLeader, describe, refuseTarget); err == nil {
		t.Fatalf("a lead that no longer supervises it got a plan: %+v", plan)
	}
	opened := NewTodoRef("t2", "Release notes", "lead1", "lead1", "", "", false, false)
	if plan, err := PlanSupervisionMove("conv1", "conv1", opened, &label, isMain, isLeader, describe, refuseTarget); err != nil || plan != (MovePlan{}) {
		t.Fatalf("no ledger, already the opener's: %+v %v", plan, err)
	}
}
