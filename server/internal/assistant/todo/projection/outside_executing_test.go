package projection

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestOralOutsideLeavesNeedsYouWhileBackingStaysOpen(t *testing.T) {
	f := Facts{ID: "todo_od_trip", Title: "Choose hotel", CreatedAt: testNow, UpdatedAt: testNow, Ask: &Ask{Outcome: "decide", AskedAt: testNow, Question: "Choose hotel", Verdict: "Choose hotel", Recommend: "Approve", Options: []assistantwire.OwnerAskOption{{Label: "Approve"}, {Label: "Hold"}}}}
	before := View(f, testNow)
	counts := Counts([]Facts{f}, []assistantwire.TodoSummary{before})
	if counts.NeedsYou != 1 {
		t.Fatalf("pending counts=%+v view=%+v", counts, before)
	}
	f.Ask = nil
	f.OutsideExecuting = true
	f.OutsideOption = "Approve"
	after := View(f, testNow)
	counts = Counts([]Facts{f}, []assistantwire.TodoSummary{after})
	if f.DoneAt != nil || counts.NeedsYou != 0 || counts.InProgress != 1 || after.Phase != assistantwire.TodoPhaseWorking || after.Section != assistantwire.TodoListSectionWorking || after.Line == nil || after.Line.Key != string(assistantwire.TodoLineOutsideDecidedExecuting) || after.Line.Args["option"] != "Approve" {
		t.Fatalf("executing counts=%+v view=%+v", counts, after)
	}
	done := testNow.Add(time.Minute)
	f.DoneAt = &done
	closed := View(f, done)
	counts = Counts([]Facts{f}, []assistantwire.TodoSummary{closed})
	if counts.NeedsYou != 0 || counts.InProgress != 0 || closed.Line != nil && closed.Line.Key == string(assistantwire.TodoLineOutsideDecidedExecuting) {
		t.Fatalf("withdrawn backing still executing: %+v %+v", counts, closed)
	}
}
func TestOutsideExecutingIsScopedToOutsideBacking(t *testing.T) {
	for _, id := range []string{"todo_regular", "todo_ask_question"} {
		f := Facts{ID: id, OutsideExecuting: true, CreatedAt: testNow, UpdatedAt: testNow}
		v := View(f, testNow)
		if v.Line != nil && v.Line.Key == string(assistantwire.TodoLineOutsideDecidedExecuting) {
			t.Fatalf("unrelated row %s gained outside execution", id)
		}
	}
}
