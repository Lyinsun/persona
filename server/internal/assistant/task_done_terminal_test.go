//go:build !assistant_shard || assistant_task

package assistant

import (
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func endedTaskShell(cause proto.StopCause) proto.Session {
	c := idleAgent(time.Now().Add(-time.Hour))
	c.Status, c.State, c.PaneID = proto.StatusOffline, proto.StateOffline, ""
	c.Capabilities = &proto.SessionCapabilities{Read: true, Terminal: true, StopCause: cause}
	return c
}

func doneTaskShellService(t *testing.T, row proto.Session) (*Service, *fakeHub) {
	t.Helper()
	s, f := newTaskService(t)
	done := time.Now().Add(-time.Hour)
	putTodo(s, Todo{ID: "done-task", Origin: "conv1", DoneAt: &done,
		Agents: []TodoAgent{{MachineID: row.MachineID, SessionID: row.SessionID}}})
	f.setSessions(row.MachineID, row)
	return s, f
}

func endedTerminalCalls(f *fakeHub) []DeviceCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []DeviceCall
	for _, c := range f.calls {
		if c.Method == deviceSessionRetire {
			out = append(out, c)
		}
	}
	return out
}

func TestDoneTaskClosesTerminalLeftBeforeCompletion(t *testing.T) {
	for _, cause := range []proto.StopCause{proto.StopUnknown, proto.StopExit} {
		t.Run(string(cause), func(t *testing.T) {
			row := endedTaskShell(cause)
			s, f := doneTaskShellService(t, row)
			refused, seen := taskCloseRefused{}, doneSeen{}
			s.closeDoneTaskAgents(t.Context(), refused, seen)
			calls := endedTerminalCalls(f)
			if len(calls) != 1 {
				t.Fatalf("session.retire calls = %d, want one: %v", len(calls), retireCalls(f))
			}
			var args map[string]any
			if err := json.Unmarshal(calls[0].Params, &args); err != nil {
				t.Fatal(err)
			}
			if args["close_terminal"] != true || args["after_exit"] != true {
				t.Fatalf("close args = %v", args)
			}
			if _, ok := args["stop_cause"]; ok {
				t.Fatalf("an already-ended stop cause was rewritten: %v", args)
			}

			s.closeDoneTaskAgents(t.Context(), refused, seen)
			if got := len(endedTerminalCalls(f)); got != 1 {
				t.Fatalf("closed the same shell again: %d calls", got)
			}
		})
	}
}

func TestDoneTaskClosesTerminalLeftByItsOwnStop(t *testing.T) {
	s, f, _, _, seen := doneTaskAgentClosed(t)
	row := endedTaskShell(proto.StopTaskCompleted)
	f.setSessions("box", row)
	refused := taskCloseRefused{}
	s.closeDoneTaskAgents(t.Context(), refused, seen)
	if got := len(endedTerminalCalls(f)); got != 1 {
		t.Fatalf("session.retire calls = %d, want one: %v", got, retireCalls(f))
	}
}

func TestDoneTaskShellSurvivesManagerRestartButNotAResumedAgent(t *testing.T) {
	ctx := t.Context()
	database := todoTestDB(t)
	closedAt := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Microsecond)
	_, f := closedTaskForRetirementRestart(t, database, closedAt)
	f.setSessions("box", endedTaskShell(proto.StopUnknown))
	s := restartTaskRetirementManager(t, f, database)
	s.closeDoneTaskAgents(ctx, taskCloseRefused{}, doneSeen{})
	if got := len(endedTerminalCalls(f)); got != 1 {
		t.Fatalf("an old completed task's shell was not closed after restart: %d", got)
	}

	database2 := todoTestDB(t)
	_, f2 := closedTaskForRetirementRestart(t, database2, closedAt)
	f2.setSessions("box", idleAgent(time.Now()))
	s2 := restartTaskRetirementManager(t, f2, database2)
	s2.closeDoneTaskAgents(ctx, taskCloseRefused{}, doneSeen{})
	if got := len(endedTerminalCalls(f2)); got != 0 {
		t.Fatalf("a resumed/running agent was closed after restart: %d", got)
	}
}

func TestDoneTaskEndedTerminalKeepsUnsafeSessions(t *testing.T) {
	cases := []struct {
		name string
		edit func(*proto.Session)
	}{
		{"running", func(c *proto.Session) { *c = idleAgent(time.Now()) }},
		{"working", func(c *proto.Session) { c.Status = proto.StatusWorking }},
		{"starting", func(c *proto.Session) { c.Starting = true }},
		{"unknown status", func(c *proto.Session) { c.Status = proto.StatusUnknown }},
		{"waiting for an answer", func(c *proto.Session) { c.PendingInteractions = 1; c.State = proto.StateNeedsYou }},
		{"awaits reply", func(c *proto.Session) { c.AwaitsReply = true }},
		{"queued message", func(c *proto.Session) { c.Queued = []string{"next"} }},
		{"background task", func(c *proto.Session) { c.Background = []proto.BackgroundTask{{}} }},
		{"running subagent", func(c *proto.Session) { c.Subagents = []proto.Subagent{{Running: true}} }},
		{"loop", func(c *proto.Session) { c.Loop = &proto.LoopInfo{} }},
		{"server port", func(c *proto.Session) { c.Ports = []proto.Port{{}} }},
		{"not Persona started", func(c *proto.Session) { c.StartedByPersona = false }},
		{"assistant", func(c *proto.Session) { c.Assistant = true }},
		{"external source", func(c *proto.Session) { c.SourceKind = "runtime" }},
		{"capabilities unreadable", func(c *proto.Session) { c.Capabilities = nil }},
		{"stop cause unreadable", func(c *proto.Session) {
			c.Capabilities = &proto.SessionCapabilities{Terminal: true, StopCause: proto.StopCause("future")}
		}},
		{"user stop", func(c *proto.Session) { c.Capabilities.StopCause = proto.StopUser }},
		{"idle stop", func(c *proto.Session) { c.Capabilities.StopCause = proto.StopIdle }},
		{"restart stop", func(c *proto.Session) { c.Capabilities.StopCause = proto.StopRestart }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := endedTaskShell(proto.StopUnknown)
			tc.edit(&row)
			s, f := doneTaskShellService(t, row)
			s.closeDoneTaskAgents(t.Context(), taskCloseRefused{}, doneSeen{})
			if got := endedTerminalCalls(f); len(got) != 0 {
				t.Fatalf("unsafe session was closed: %v", retireCalls(f))
			}
		})
	}
}

func TestDoneTaskEndedTerminalKeepsOwnerAndReusedSessions(t *testing.T) {
	for _, name := range []string{"viewing", "recent owner input", "open task"} {
		t.Run(name, func(t *testing.T) {
			row := endedTaskShell(proto.StopUnknown)
			s, f := doneTaskShellService(t, row)
			switch name {
			case "viewing":
				setTaskViewer(t, s, "box", "s1", true)
			case "recent owner input":
				s.rememberSessionActivity(t.Context(), "box", "s1")
			case "open task":
				putTodo(s, Todo{ID: "open-task", Origin: "conv1", Agents: []TodoAgent{{MachineID: "box", SessionID: "s1"}}})
			}
			s.closeDoneTaskAgents(t.Context(), taskCloseRefused{}, doneSeen{})
			if got := endedTerminalCalls(f); len(got) != 0 {
				t.Fatalf("%s: closed: %v", name, retireCalls(f))
			}
		})
	}
}

func TestDoneTaskEndedTerminalRequiresReachableMachineAndCompleteList(t *testing.T) {
	t.Run("unreachable", func(t *testing.T) {
		row := endedTaskShell(proto.StopUnknown)
		s, f := doneTaskShellService(t, row)
		f.down = map[string]bool{"box": true}
		s.closeDoneTaskAgents(t.Context(), taskCloseRefused{}, doneSeen{})
		if got := endedTerminalCalls(f); len(got) != 0 {
			t.Fatalf("asked an unreachable node: %v", retireCalls(f))
		}
	})

	t.Run("second read fails", func(t *testing.T) {
		row := endedTaskShell(proto.StopUnknown)
		s, f := doneTaskShellService(t, row)
		var lists atomic.Int32
		f.answerNode(DeviceSessionsList, func(string, json.RawMessage) (any, error) {
			if lists.Add(1) == 2 {
				return nil, errors.New("incomplete inventory")
			}
			return map[string]any{"sessions": []proto.Session{row}}, nil
		})
		s.closeDoneTaskAgents(t.Context(), taskCloseRefused{}, doneSeen{})
		if got := endedTerminalCalls(f); len(got) != 0 {
			t.Fatalf("closed with an unconfirmed inventory: %v", retireCalls(f))
		}
	})
}

func TestDoneTaskEndedTerminalRefusalWaitsForRetry(t *testing.T) {
	row := endedTaskShell(proto.StopUnknown)
	s, f := doneTaskShellService(t, row)
	f.answerNode(deviceSessionRetire, func(string, json.RawMessage) (any, error) {
		return nil, &rpc.Error{Code: "agent_busy", Message: "terminal changed or in use"}
	})
	refused, seen := taskCloseRefused{}, doneSeen{}
	s.closeDoneTaskAgents(t.Context(), refused, seen)
	s.closeDoneTaskAgents(t.Context(), refused, seen)
	if got := len(endedTerminalCalls(f)); got != 1 {
		t.Fatalf("refused close called %d times, want one", got)
	}
	old := taskCloseRetry
	taskCloseRetry = 0
	t.Cleanup(func() { taskCloseRetry = old })
	s.closeDoneTaskAgents(t.Context(), refused, seen)
	if got := len(endedTerminalCalls(f)); got != 2 {
		t.Fatalf("refused close not retried after the interval: %d", got)
	}
}
