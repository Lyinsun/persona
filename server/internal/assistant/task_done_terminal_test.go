//go:build !assistant_shard || assistant_task

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
	return doneTaskShellsService(t, []proto.Session{row})
}

func doneTaskShellsService(t *testing.T, rows []proto.Session) (*Service, *fakeHub) {
	t.Helper()
	s, f := newTaskService(t)
	s.logf = func(string, ...any) {}
	done := time.Now().Add(-time.Hour)
	for i, row := range rows {
		id := fmt.Sprintf("done-task-%04d", i)
		if len(rows) == 1 {
			id = "done-task"
		}
		putTodo(s, Todo{ID: id, Origin: "conv1", DoneAt: &done,
			Agents: []TodoAgent{{MachineID: row.MachineID, SessionID: row.SessionID}}})
	}
	f.setSessions("box", rows...)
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
	for _, cause := range []proto.StopCause{proto.StopUnknown, proto.StopExit, proto.StopIdle, proto.StopUser} {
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
		{"interrupted status", func(c *proto.Session) { c.Status = proto.StatusInterrupted }},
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
		{"restart stop", func(c *proto.Session) { c.Capabilities.StopCause = proto.StopRestart }},
		{"no terminal on the row", func(c *proto.Session) {
			c.Capabilities = &proto.SessionCapabilities{Read: true, StopCause: proto.StopUnknown}
		}},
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

	t.Run("confirmation inventory read fails", func(t *testing.T) {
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

func TestDoneTaskTerminalCloseReopenWaitsForRetire(t *testing.T) {
	row := endedTaskShell(proto.StopUnknown)
	s, f := doneTaskShellService(t, row)
	retireStarted := make(chan struct{})
	releaseRetire := make(chan struct{})
	defer func() {
		select {
		case <-releaseRetire:
		default:
			close(releaseRetire)
		}
	}()
	f.beforeNodeCall(deviceSessionRetire, func(context.Context, DeviceCall) error {
		close(retireStarted)
		<-releaseRetire
		return nil
	})
	closeDone := make(chan struct{})
	go func() {
		s.closeDoneTaskAgents(t.Context(), taskCloseRefused{}, doneSeen{})
		close(closeDone)
	}()
	select {
	case <-retireStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("retire RPC did not start")
	}

	atEditWrite := make(chan struct{})
	s.editWriteHook = func(id string) {
		if id == "done-task" {
			close(atEditWrite)
		}
	}
	reopened := make(chan error, 1)
	go func() {
		_, err := s.editTodo(t.Context(), "done-task", todoDoneEdit(false))
		reopened <- err
	}()
	select {
	case <-atEditWrite:
	case <-time.After(5 * time.Second):
		t.Fatal("reopen did not reach its write boundary")
	}
	select {
	case err := <-reopened:
		close(releaseRetire)
		<-closeDone
		t.Fatalf("reopen completed while retire was in flight: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if !s.todos.writing.TryLock() {
		t.Fatal("reopen held the to-do writer while waiting for the close fence")
	}
	s.todos.writing.Unlock()

	close(releaseRetire)
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("terminal close did not finish")
	}
	select {
	case err := <-reopened:
		if err != nil {
			t.Fatalf("reopen after close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reopen remained blocked after the close fence was released")
	}
}

// A session can join a done task after a reopen read that task and before it takes the to-do writer. The reopen must
// wait for the close of that late member too, not only for the members it first read.
func TestDoneTaskTerminalCloseReopenWaitsForLateMember(t *testing.T) {
	for _, name := range []string{"reopen", "retry failed start"} {
		t.Run(name, func(t *testing.T) {
			s, f := doneTaskShellService(t, endedTaskShell(proto.StopUnknown))
			done, ok := s.todoNow("done-task")
			if !ok {
				t.Fatal("done task missing")
			}
			withoutMember := done
			withoutMember.Agents = nil
			putTodo(s, withoutMember) // what the reopen reads first

			retireStarted, releaseRetire, closeDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
			f.beforeNodeCall(deviceSessionRetire, func(context.Context, DeviceCall) error {
				close(retireStarted)
				<-releaseRetire
				return nil
			})
			// The to-do writer is held while the reopen passes its first read, so the late member and the close both
			// land in between.
			s.todos.writing.Lock()
			reopened := make(chan error, 1)
			go func() {
				var err error
				if name == "reopen" {
					_, err = s.editTodo(t.Context(), "done-task", todoDoneEdit(false))
				} else {
					_, _, _, err = s.reopenFailedTodo(t.Context(), "done-task")
				}
				reopened <- err
			}()
			waitFor(t, name+" at the to-do writer", func() bool {
				for _, stack := range goroutineStacks() {
					if strings.Contains(stack, "lockTodoWritingFor") && strings.Contains(stack, "sync.Mutex.Lock") {
						return true
					}
				}
				return false
			})
			putTodo(s, done)
			release, why, ok := s.acquireIdleCloseFenceLocked("box", []string{"s1"})
			if !ok {
				s.todos.writing.Unlock()
				t.Fatalf("close fence refused: %s", why)
			}
			s.todos.writing.Unlock()
			go func() {
				defer close(closeDone)
				defer release()
				_, _ = s.closeEndedTerminal(t.Context(), "box", "s1", proto.StopUnknown)
			}()
			select {
			case <-retireStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("retire RPC did not start")
			}
			select {
			case err := <-reopened:
				close(releaseRetire)
				<-closeDone
				t.Fatalf("%s completed while its late member's terminal was closing: %v", name, err)
			case <-time.After(150 * time.Millisecond):
			}
			close(releaseRetire)
			<-closeDone
			select {
			case err := <-reopened:
				if err != nil {
					t.Fatalf("%s after close: %v", name, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("reopen remained blocked after the close fence was released")
			}
		})
	}
}

func TestDoneTaskTerminalCloseRechecksWritesBeforeRetire(t *testing.T) {
	for _, name := range []string{"reopen", "reassign", "owner message"} {
		t.Run(name, func(t *testing.T) {
			row := endedTaskShell(proto.StopUnknown)
			s, f := doneTaskShellService(t, row)

			// Hold the first activity read at its fleet lock. The mutation therefore lands after the
			// old single ownership/activity check and before any retire request.
			s.fleet.mu.Lock()
			fleetLocked := true
			defer func() {
				if fleetLocked {
					s.fleet.mu.Unlock()
				}
			}()
			closeDone := make(chan struct{})
			go func() {
				s.closeDoneTaskAgents(t.Context(), taskCloseRefused{}, doneSeen{})
				close(closeDone)
			}()
			waitFor(t, "close at its first activity check", func() bool {
				for _, stack := range goroutineStacks() {
					if strings.Contains(stack, "sessionActivitySnapshotReason") && strings.Contains(stack, "sync.Mutex.Lock") {
						return true
					}
				}
				return false
			})

			writeDone := make(chan error, 1)
			switch name {
			case "reopen":
				go func() {
					_, err := s.editTodo(t.Context(), "done-task", todoDoneEdit(false))
					writeDone <- err
				}()
			case "reassign":
				putTodo(s, Todo{ID: "other-task", Origin: "conv1"})
				go func() {
					writeDone <- s.linkTodoAgent(t.Context(), "other-task", "box", "s1", "", "", "")
				}()
			case "owner message":
				go func() {
					s.rememberSessionActivity(t.Context(), "box", "s1")
					writeDone <- nil
				}()
			}
			waitFor(t, name+" mutation", func() bool {
				switch name {
				case "reopen":
					cur, ok := s.todoNow("done-task")
					return ok && cur.DoneAt == nil
				case "reassign":
					s.todos.mu.RLock()
					_, open := s.todos.activeBySession[[2]string{"box", "s1"}]
					s.todos.mu.RUnlock()
					return open
				default:
					at, _ := s.taskUserActivityAt("box", "s1")
					return !at.IsZero()
				}
			})
			s.fleet.mu.Unlock()
			fleetLocked = false

			select {
			case <-closeDone:
			case <-time.After(5 * time.Second):
				t.Fatal("terminal close did not finish")
			}
			select {
			case err := <-writeDone:
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s did not finish", name)
			}
			if got := len(endedTerminalCalls(f)); got != 0 {
				t.Fatalf("%s after the first safety check caused %d retire calls", name, got)
			}
		})
	}
}

func TestDoneTaskTerminalCloseFenceChecksAliases(t *testing.T) {
	row := endedTaskShell(proto.StopUnknown)
	row.SetAliases([]string{"runtime-thread-1"})
	s, f := doneTaskShellService(t, row)
	putTodo(s, Todo{ID: "open-alias-task", Origin: "conv1",
		Agents: []TodoAgent{{MachineID: "box", SessionID: "runtime-thread-1"}}})

	s.closeDoneTaskAgents(t.Context(), taskCloseRefused{}, doneSeen{})
	if got := len(endedTerminalCalls(f)); got != 0 {
		t.Fatalf("an open to-do linked through an alias did not protect the terminal: %d calls", got)
	}
}

func TestDoneTaskTerminalCloseFailureReleasesFence(t *testing.T) {
	row := endedTaskShell(proto.StopUnknown)
	s, f := doneTaskShellService(t, row)
	f.answerNode(deviceSessionRetire, func(string, json.RawMessage) (any, error) {
		return nil, errors.New("node unavailable")
	})
	s.closeDoneTaskAgents(t.Context(), taskCloseRefused{}, doneSeen{})
	if s.idleCloseFenceActive("box", "s1") {
		t.Fatal("failed terminal close left the idle-close fence installed")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := s.editTodo(ctx, "done-task", todoDoneEdit(false)); err != nil {
		t.Fatalf("todo write after failed terminal close: %v", err)
	}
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

func TestDoneTaskAbsentTerminalIsAskedOncePerCompletion(t *testing.T) {
	old := taskCloseRetry
	taskCloseRetry = 0 // even an elapsed retry must not re-ask a confirmed absence
	t.Cleanup(func() { taskCloseRetry = old })

	row := endedTaskShell(proto.StopUnknown)
	s, f := doneTaskShellService(t, row)
	f.answerNode(deviceSessionRetire, func(string, json.RawMessage) (any, error) {
		return map[string]any{"closed": false}, nil
	})
	refused, seen := taskCloseRefused{}, doneSeen{}
	s.closeDoneTaskAgents(t.Context(), refused, seen)
	s.closeDoneTaskAgents(t.Context(), refused, seen)
	if got := len(endedTerminalCalls(f)); got != 1 {
		t.Fatalf("closed=false asked %d times for the same ended completion, want one", got)
	}

	running := idleAgent(time.Now())
	running.MachineID, running.SessionID = row.MachineID, row.SessionID
	f.setSessions(row.MachineID, running)
	s.closeDoneTaskAgents(t.Context(), refused, seen)
	f.setSessions(row.MachineID, row)
	f.answerNode(deviceSessionRetire, func(string, json.RawMessage) (any, error) {
		return map[string]any{"closed": true}, nil
	})
	s.closeDoneTaskAgents(t.Context(), refused, seen)
	if got := len(endedTerminalCalls(f)); got != 2 {
		t.Fatalf("a resumed then ended session was not checked again: %d calls", got)
	}
}

func TestDoneTaskTerminalSweepBoundsEachRoundAndRotatesFailures(t *testing.T) {
	const count = 12
	rows := make([]proto.Session, count)
	for i := range rows {
		rows[i] = endedTaskShell(proto.StopUnknown)
		rows[i].SessionID = fmt.Sprintf("fair-%02d", i)
	}
	s, f := doneTaskShellsService(t, rows)
	old := taskCloseRetry
	taskCloseRetry = 0 // the first five keep failing and are due again immediately
	t.Cleanup(func() { taskCloseRetry = old })
	f.answerNode(deviceSessionRetire, func(_ string, raw json.RawMessage) (any, error) {
		var args struct {
			Session string `json:"session_id"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		if args.Session <= "fair-04" {
			return nil, &rpc.Error{Code: "agent_busy", Message: "still in use"}
		}
		return map[string]any{"closed": true}, nil
	})

	refused, seen := taskCloseRefused{}, doneSeen{}
	before := len(endedTerminalCalls(f))
	s.closeDoneTaskAgents(t.Context(), refused, seen)
	first := len(endedTerminalCalls(f)) - before
	if first != 5 {
		t.Fatalf("first round asked %d sessions, want exactly five", first)
	}
	before = len(endedTerminalCalls(f))
	s.closeDoneTaskAgents(t.Context(), refused, seen)
	second := endedTerminalCalls(f)[len(endedTerminalCalls(f))-before:]
	if len(second) != 5 {
		t.Fatalf("second round asked %d sessions, want five", len(second))
	}
	succeeded := map[string]bool{}
	for _, call := range second {
		var args struct {
			Session string `json:"session_id"`
		}
		if err := json.Unmarshal(call.Params, &args); err != nil {
			t.Fatal(err)
		}
		if args.Session > "fair-04" {
			succeeded[args.Session] = true
		}
	}
	if len(succeeded) != 5 {
		t.Fatalf("persistent first failures starved later sessions: second-round successes %v", succeeded)
	}
}

func TestDoneTaskTerminalSweepWith1500HistoricalRows(t *testing.T) {
	const count = 1500
	rows := make([]proto.Session, count)
	for i := range rows {
		rows[i] = endedTaskShell(proto.StopUnknown)
		rows[i].SessionID = fmt.Sprintf("history-%04d", i)
		if i < count-12 {
			// Transcript history: the row says there is no terminal to inspect.
			rows[i].Capabilities = &proto.SessionCapabilities{Read: true, StopCause: proto.StopUnknown}
		}
	}
	s, f := doneTaskShellsService(t, rows)
	var lists, closes, absent, closed atomic.Int32
	f.answerNode(DeviceSessionsList, func(string, json.RawMessage) (any, error) {
		lists.Add(1)
		return map[string]any{"sessions": rows}, nil
	})
	f.answerNode(deviceSessionRetire, func(_ string, raw json.RawMessage) (any, error) {
		closes.Add(1)
		var args struct {
			Session string `json:"session_id"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		if args.Session >= "history-1497" {
			closed.Add(1)
			return map[string]any{"closed": true}, nil
		}
		absent.Add(1)
		return map[string]any{"closed": false}, nil
	})

	refused, seen := taskCloseRefused{}, doneSeen{}
	s.closeDoneTaskAgents(t.Context(), refused, seen)
	if got := closes.Load(); got > 5 {
		t.Fatalf("one hub-restart round sent %d retire RPCs, want at most five", got)
	}
	if got := lists.Load(); got > 2 {
		t.Fatalf("one round sent %d full session lists, want the row read and at most one confirmation", got)
	}
	for range 3 {
		before := closes.Load()
		s.closeDoneTaskAgents(t.Context(), refused, seen)
		if got := closes.Load() - before; got > 5 {
			t.Fatalf("a later round sent %d retire RPCs, want at most five", got)
		}
	}
	if got := closed.Load(); got != 3 {
		t.Fatalf("closed %d real shells, want three", got)
	}
	if got := absent.Load(); got != 9 {
		t.Fatalf("asked %d absent shells, want exactly nine once each", got)
	}
	beforeCloses, beforeLists := closes.Load(), lists.Load()
	s.closeDoneTaskAgents(t.Context(), refused, seen)
	if got := closes.Load() - beforeCloses; got != 0 {
		t.Fatalf("stable sweep sent %d retire RPCs, want zero", got)
	}
	if got := lists.Load() - beforeLists; got > 1 {
		t.Fatalf("stable sweep sent %d full lists, want no extra terminal-confirmation list", got)
	}
}

func TestUnfinishedTaskDoesNotCloseIdleOrUserStoppedTerminal(t *testing.T) {
	for _, cause := range []proto.StopCause{proto.StopIdle, proto.StopUser} {
		t.Run(string(cause), func(t *testing.T) {
			row := endedTaskShell(cause)
			s, f := newTaskService(t)
			putTodo(s, Todo{ID: "open-task", Origin: "conv1",
				Agents: []TodoAgent{{MachineID: row.MachineID, SessionID: row.SessionID}}})
			f.setSessions(row.MachineID, row)
			s.closeDoneTaskAgents(t.Context(), taskCloseRefused{}, doneSeen{})
			if got := endedTerminalCalls(f); len(got) != 0 {
				t.Fatalf("unfinished task changed behavior for %s: %v", cause, retireCalls(f))
			}
		})
	}
}
