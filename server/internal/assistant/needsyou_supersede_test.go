package assistant

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/fleetlive"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/domainkit/opt"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// TestNeedsYouSupersededRule pins the pure decision the projection uses: a closed
// or cancelled to-do supersedes every linked wait; a released/dismissed link only
// supersedes when another active agent took the open to-do; an active link or a
// detached link without a successor keeps waiting.
func TestNeedsYouSupersededRule(t *testing.T) {
	cases := []struct {
		name      string
		closed    bool
		detached  bool
		successor bool
		want      bool
	}{
		{name: "done todo", closed: true, want: true},
		{name: "cancelled todo", closed: true, want: true},
		{name: "reassigned to a new active agent", detached: true, successor: true, want: true},
		{name: "released without successor stays", detached: true, want: false},
		{name: "active link keeps needs you", want: false},
		{name: "active link with another parallel worker keeps needs you", successor: true, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := needsYouSuperseded(tc.closed, tc.detached, tc.successor); got != tc.want {
				t.Fatalf("needsYouSuperseded(closed=%v detached=%v successor=%v) = %v, want %v",
					tc.closed, tc.detached, tc.successor, got, tc.want)
			}
		})
	}
}

// needsYouFixture builds one fleet manager with a blocked, card-holding session per
// scenario and returns the card/session ids the assertions use.
func needsYouFixture(t *testing.T) *fleetTest {
	t.Helper()
	ft := newFleetTestNoStore(t)
	ft.listed("mac",
		proto.Session{SessionID: "old-reassigned", Status: proto.StatusBlocked},
		proto.Session{SessionID: "old-closed", Status: proto.StatusBlocked},
		proto.Session{SessionID: "old-cancelled", Status: proto.StatusBlocked},
		proto.Session{SessionID: "still-active", Status: proto.StatusBlocked},
	)
	for _, id := range []string{"old-reassigned", "old-closed", "old-cancelled", "still-active"} {
		ft.hold(proto.Interaction{
			ID: "card-" + id, MachineID: "mac", SessionID: id,
			Kind: proto.IxPermission, CreatedAt: time.Now(),
		})
	}
	return ft
}

func assertNeedsYouProjection(t *testing.T, ft *fleetTest, sid string, wantCounted bool) {
	t.Helper()
	cards, _ := ft.s.visiblePendingCards()
	keptCard := false
	for _, ix := range cards {
		if ix.SessionID == sid {
			keptCard = true
		}
	}
	sess := listed(t, ft.s, "mac", sid)
	stateNeedsYou := sess.State == proto.StateNeedsYou || sess.PendingInteractions > 0
	if keptCard != wantCounted {
		t.Fatalf("%s: card visibility = %v, want %v (cards=%d)", sid, keptCard, wantCounted, len(cards))
	}
	if stateNeedsYou != wantCounted {
		t.Fatalf("%s: state=%q pending=%d needsYou=%v, want counted=%v",
			sid, sess.State, sess.PendingInteractions, stateNeedsYou, wantCounted)
	}
	// The same decorated sessions and filtered cards the Agents badge counts with.
	all := []proto.Session{sess}
	counts := countedAgentRows(all, cards)
	if _, counted := counts[[2]string{"mac", sid}]; counted != wantCounted {
		t.Fatalf("%s: badge counted=%v, want %v", sid, counted, wantCounted)
	}
}

func TestNeedsYouSupersededReassignment(t *testing.T) {
	ft := needsYouFixture(t)
	now := time.Now()
	released := now.Add(-time.Hour)
	putTodo(ft.s, Todo{ID: "todo-reassign", Title: "Reassigned task",
		Agents: []TodoAgent{
			{MachineID: "mac", SessionID: "old-reassigned", ReleasedAt: &released},
			{MachineID: "mac", SessionID: "new-agent", LinkedAt: now},
		}})
	keys := ft.s.supersededNeedsYouKeys()
	if _, ok := keys[[2]string{"mac", "old-reassigned"}]; !ok {
		t.Fatalf("reassigned old session missing from superseded keys: %+v", keys)
	}
	assertNeedsYouProjection(t, ft, "old-reassigned", false)
}

func TestNeedsYouSupersededClosedTodo(t *testing.T) {
	ft := needsYouFixture(t)
	done := time.Now()
	putTodo(ft.s, Todo{ID: "todo-done", Title: "Done task", DoneAt: &done, DoneBy: db.DoneByReview,
		Agents: []TodoAgent{{MachineID: "mac", SessionID: "old-closed"}}})
	keys := ft.s.supersededNeedsYouKeys()
	if _, ok := keys[[2]string{"mac", "old-closed"}]; !ok {
		t.Fatalf("closed todo session missing from superseded keys: %+v", keys)
	}
	assertNeedsYouProjection(t, ft, "old-closed", false)
}

func TestNeedsYouSupersededCancelledTodo(t *testing.T) {
	ft := needsYouFixture(t)
	cancelled := time.Now()
	putTodo(ft.s, Todo{ID: "todo-cancel", Title: "Cancelled task", DoneAt: &cancelled,
		DoneBy: db.DoneByCancelled, CancelledAt: &cancelled,
		Agents: []TodoAgent{{MachineID: "mac", SessionID: "old-cancelled"}}})
	keys := ft.s.supersededNeedsYouKeys()
	if _, ok := keys[[2]string{"mac", "old-cancelled"}]; !ok {
		t.Fatalf("cancelled todo session missing from superseded keys: %+v", keys)
	}
	assertNeedsYouProjection(t, ft, "old-cancelled", false)
}

func TestNeedsYouKeptForActiveOpenTodo(t *testing.T) {
	ft := needsYouFixture(t)
	putTodo(ft.s, Todo{ID: "todo-active", Title: "Active task",
		Agents: []TodoAgent{{MachineID: "mac", SessionID: "still-active"}}})
	keys := ft.s.supersededNeedsYouKeys()
	if _, ok := keys[[2]string{"mac", "still-active"}]; ok {
		t.Fatalf("active open todo session must not be superseded: %+v", keys)
	}
	assertNeedsYouProjection(t, ft, "still-active", true)
}

// TestNeedsYouSupersededDetachedWithoutSuccessorStays is the second counterexample:
// a released link with no agent taking over is an orphan, not a reassignment, and
// its wait is left to the existing orphan/cleanup paths.
func TestNeedsYouDetachedWithoutSuccessorKept(t *testing.T) {
	ft := needsYouFixture(t)
	released := time.Now().Add(-time.Hour)
	putTodo(ft.s, Todo{ID: "todo-orphan", Title: "Orphaned task",
		Agents: []TodoAgent{{MachineID: "mac", SessionID: "old-reassigned", ReleasedAt: &released}}})
	keys := ft.s.supersededNeedsYouKeys()
	if _, ok := keys[[2]string{"mac", "old-reassigned"}]; ok {
		t.Fatalf("detached link without a successor must not be marked superseded: %+v", keys)
	}
	assertNeedsYouProjection(t, ft, "old-reassigned", true)
}

// TestNeedsYouReusedSessionOnAnotherOpenTodoStays guards the cross-to-do edge:
// the same session has a closed history row and an active link on a current open
// task, so its live wait must not be suppressed by the old task's closure.
func TestNeedsYouReusedSessionOnAnotherOpenTodoStays(t *testing.T) {
	ft := needsYouFixture(t)
	done := time.Now().Add(-time.Hour)
	putTodo(ft.s, Todo{ID: "todo-old-closed", DoneAt: &done, DoneBy: db.DoneByReview,
		Agents: []TodoAgent{{MachineID: "mac", SessionID: "still-active", ReleasedAt: &done}}})
	putTodo(ft.s, Todo{ID: "todo-current-open",
		Agents: []TodoAgent{{MachineID: "mac", SessionID: "still-active"}}})
	keys := ft.s.supersededNeedsYouKeys()
	if _, ok := keys[[2]string{"mac", "still-active"}]; ok {
		t.Fatalf("session actively owning another open todo must stay: %+v", keys)
	}
	assertNeedsYouProjection(t, ft, "still-active", true)
}

// agentsNeedsYouCount runs the same fleet round the live loop runs and reads the
// counts view's agents_needs_you number: the "Needs you: N" the clients draw.
func agentsNeedsYouCount(t *testing.T, ft *fleetTest) int {
	t.Helper()
	agents, ixs, told := ft.s.fleetLive().FleetInputsForRound(nil, nil)
	var round fleetlive.FleetRound
	_, view := round.LinkAndCounts(i18n.Default, agents, ixs, told, nil, opt.None[assistantwire.TodoCounts]())
	if view.Counts.AgentsNeedsYou == nil {
		return 0
	}
	return view.Counts.AgentsNeedsYou.N
}

func TestNeedsYouCountsViewDropsSuperseded(t *testing.T) {
	now := time.Now()
	released := now.Add(-time.Hour)
	cancelled := now
	done := now.Add(-30 * time.Minute)

	t.Run("reassigned", func(t *testing.T) {
		ft := needsYouFixture(t)
		putTodo(ft.s, Todo{ID: "todo-reassign", Agents: []TodoAgent{
			{MachineID: "mac", SessionID: "old-reassigned", ReleasedAt: &released},
			{MachineID: "mac", SessionID: "new-agent", LinkedAt: now},
		}})
		if n := agentsNeedsYouCount(t, ft); n != 3 {
			t.Fatalf("agents_needs_you = %d, want 3 (only the reassigned session dropped)", n)
		}
	})

	t.Run("closed", func(t *testing.T) {
		ft := needsYouFixture(t)
		putTodo(ft.s, Todo{ID: "todo-done", DoneAt: &done, DoneBy: db.DoneByReview,
			Agents: []TodoAgent{{MachineID: "mac", SessionID: "old-closed"}}})
		if n := agentsNeedsYouCount(t, ft); n != 3 {
			t.Fatalf("agents_needs_you = %d, want 3 (only the closed-todo session dropped)", n)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		ft := needsYouFixture(t)
		putTodo(ft.s, Todo{ID: "todo-cancel", DoneAt: &cancelled,
			DoneBy: db.DoneByCancelled, CancelledAt: &cancelled,
			Agents: []TodoAgent{{MachineID: "mac", SessionID: "old-cancelled"}}})
		if n := agentsNeedsYouCount(t, ft); n != 3 {
			t.Fatalf("agents_needs_you = %d, want 3 (only the cancelled-todo session dropped)", n)
		}
	})

	t.Run("active keeps all", func(t *testing.T) {
		ft := needsYouFixture(t)
		putTodo(ft.s, Todo{ID: "todo-active",
			Agents: []TodoAgent{{MachineID: "mac", SessionID: "still-active"}}})
		if n := agentsNeedsYouCount(t, ft); n != 4 {
			t.Fatalf("agents_needs_you = %d, want 4", n)
		}
	})
}
