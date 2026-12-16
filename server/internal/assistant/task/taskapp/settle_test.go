package taskapp

import (
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

func TestProvenStoppedRow(t *testing.T) {
	now := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		row  proto.Session
		want bool
	}{
		{
			name: "codex_history read-only offline subagent",
			row: proto.Session{
				SessionID: "child1", Agent: "codex", SourceKind: "codex_history",
				Status: proto.StatusOffline, State: proto.StateOffline,
				IsSubagent: true, Capabilities: &proto.SessionCapabilities{Read: true},
				ReadOnlyReason: "Agent stopped",
			},
			want: true,
		},
		{
			name: "archived offline session",
			row: proto.Session{
				SessionID: "arch1", Status: proto.StatusOffline, State: proto.StateOffline,
				Archived: true,
			},
			want: true,
		},
		{
			name: "node stopped terminal agent",
			row: proto.Session{
				SessionID: "stop1", Status: proto.StatusOffline, State: proto.StateOffline,
				Capabilities:   &proto.SessionCapabilities{Read: true, Terminal: true, StopCause: proto.StopExit},
				ReadOnlyReason: "Agent stopped",
			},
			want: true,
		},
		{
			name: "bare offline without stop evidence",
			row: proto.Session{
				SessionID: "bare1", Status: proto.StatusOffline, State: proto.StateOffline,
			},
			want: false,
		},
		{
			name: "unknown status",
			row: proto.Session{
				SessionID: "unk1", SourceKind: "codex_history", Status: proto.StatusUnknown,
				Capabilities: &proto.SessionCapabilities{Read: true},
			},
			want: false,
		},
		{
			name: "working codex_history",
			row: proto.Session{
				SessionID: "wrk1", SourceKind: "codex_history", Status: proto.StatusWorking,
				Capabilities: &proto.SessionCapabilities{Read: true},
			},
			want: false,
		},
		{
			name: "sendable codex_history desktop thread",
			row: proto.Session{
				SessionID: "desk1", SourceKind: "codex_history", Status: proto.StatusOffline,
				Capabilities: &proto.SessionCapabilities{Read: true, Send: true},
			},
			want: false,
		},
		{
			name: "pane still attached",
			row: proto.Session{
				SessionID: "pane1", SourceKind: "codex_history", Status: proto.StatusOffline,
				PaneID: "pane-1", Capabilities: &proto.SessionCapabilities{Read: true},
			},
			want: false,
		},
		{
			name: "compaction running",
			row: proto.Session{
				SessionID: "cmp1", SourceKind: "codex_history", Status: proto.StatusOffline,
				Compaction:   &proto.Compaction{State: proto.CompactionRunning},
				Capabilities: &proto.SessionCapabilities{Read: true},
			},
			want: false,
		},
		{
			name: "pending interaction",
			row: proto.Session{
				SessionID: "ask1", SourceKind: "codex_history", Status: proto.StatusOffline,
				PendingInteractions: 1, Capabilities: &proto.SessionCapabilities{Read: true},
			},
			want: false,
		},
		{
			name: "background task running",
			row: proto.Session{
				SessionID: "bg1", SourceKind: "codex_history", Status: proto.StatusOffline,
				Background:   []proto.BackgroundTask{{ID: "sh1", Kind: proto.BackgroundTaskKindShell}},
				Capabilities: &proto.SessionCapabilities{Read: true},
			},
			want: false,
		},
		{
			name: "transient wait wake pending",
			row: proto.Session{
				SessionID: "tw1", SourceKind: "codex_history", Status: proto.StatusOffline,
				Work:         &proto.WorkState{Phase: proto.WorkBlocked, On: proto.WaitTransient, WakeAt: now.Add(time.Minute)},
				Capabilities: &proto.SessionCapabilities{Read: true},
			},
			want: false,
		},
		{
			name: "usage limit stop cause is not proven terminal stop",
			row: proto.Session{
				SessionID: "ul1", Status: proto.StatusOffline, State: proto.StateOffline,
				Capabilities: &proto.SessionCapabilities{Read: true, StopCause: proto.StopUsageLimit},
			},
			want: false,
		},
		{
			name: "codex multiple owners conflict is not proven stopped",
			row: proto.Session{
				SessionID: "mo1", SourceKind: "codex_history", Status: proto.StatusOffline,
				Capabilities:   &proto.SessionCapabilities{Read: true},
				ReadOnlyReason: "仅查看：多个 app-server 声称运行这个会话，不能确定发送目标", // i18n-ignore: matches errCodexMultipleOwners
			},
			want: false,
		},
		{
			name: "identity conflict is not proven stopped",
			row: proto.Session{
				SessionID: "ic1", SourceKind: "identity_conflict", Status: proto.StatusOffline,
				Capabilities: &proto.SessionCapabilities{Read: true},
			},
			want: false,
		},
		{
			name: "awaits reply is not proven stopped",
			row: proto.Session{
				SessionID: "ar1", SourceKind: "codex_history", Status: proto.StatusOffline,
				AwaitsReply:  true,
				Capabilities: &proto.SessionCapabilities{Read: true},
			},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ProvenStoppedRow(tc.row); got != tc.want {
				t.Fatalf("ProvenStoppedRow() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFormatSettleHoldersAndResumedAcceptWait(t *testing.T) {
	type item struct {
		machine, sid, title              string
		listed, unreachable, settled, aw bool
		row                              proto.Session
	}
	items := []item{
		{
			machine: "box-a", sid: "parent-01", title: "Parent worker", listed: true, settled: true,
			row: proto.Session{MachineID: "box-a", SessionID: "parent-01", Title: "Parent worker", Status: proto.StatusDone, State: proto.StateIdle},
		},
		{
			machine: "box-a", sid: "child-02", title: "Codex helper", listed: true, settled: false,
			row: proto.Session{MachineID: "box-a", SessionID: "child-02", Title: "Codex helper", SourceKind: "codex_history", Status: proto.StatusOffline, State: proto.StateOffline},
		},
		{
			machine: "box-b", sid: "remote-03", title: "Remote worker", listed: false, unreachable: true, settled: false,
		},
	}
	holders := FormatSettleHolders(len(items), func(i int) (string, string, string, bool, bool, bool, proto.Session) {
		it := items[i]
		return it.machine, it.sid, it.title, it.listed, it.unreachable, it.settled, it.row
	})
	for _, want := range []string{
		"box-a / Codex helper (offline (codex_history))",
		"box-b / Remote worker (machine unreachable)",
	} {
		if !strings.Contains(holders, want) {
			t.Fatalf("holders = %q, want substring %q", holders, want)
		}
	}
	if strings.Contains(holders, "Parent worker") {
		t.Fatalf("settled parent should not be listed as settle holder: %q", holders)
	}

	// All agents stopped with an unreachable machine: refusal must NOT claim all agents stopped.
	wait := FormatResumedAcceptWait(len(items), func(i int) (string, string, string, bool, bool, bool, bool, proto.Session) {
		it := items[i]
		return it.machine, it.sid, it.title, it.listed, it.unreachable, it.settled, it.aw, it.row
	})
	err := StaleAcceptRefusalWithDetail("todo_1", "accepted", true, true, new(time.Now()), wait)
	if err == nil || !strings.Contains(err.Error(), "waiting to confirm agent status") || strings.Contains(err.Error(), "all agents have stopped") || !strings.Contains(err.Error(), "box-a / Codex helper") {
		t.Fatalf("unexpected refusal with unreachable machine: %v", err)
	}

	// All agents listed and stopped with a settle holder: accept refusal says all agents stopped and names holder.
	listedItems := items[:2]
	waitListed := FormatResumedAcceptWait(len(listedItems), func(i int) (string, string, string, bool, bool, bool, bool, proto.Session) {
		it := listedItems[i]
		return it.machine, it.sid, it.title, it.listed, it.unreachable, it.settled, it.aw, it.row
	})
	errListed := StaleAcceptRefusalWithDetail("todo_1", "accepted", true, true, new(time.Now()), waitListed)
	if errListed == nil || !strings.Contains(errListed.Error(), "all agents have stopped") || !strings.Contains(errListed.Error(), "box-a / Codex helper") {
		t.Fatalf("unexpected refusal for listed stopped agents: %v", errListed)
	}

	// All agents stopped and settled: accept refusal explains it awaits completion judgment.
	settledOnly := items[:1]
	waitSettled := FormatResumedAcceptWait(len(settledOnly), func(i int) (string, string, string, bool, bool, bool, bool, proto.Session) {
		it := settledOnly[i]
		return it.machine, it.sid, it.title, it.listed, it.unreachable, it.settled, it.aw, it.row
	})
	errSettled := StaleAcceptRefusalWithDetail("todo_1", "accepted", true, true, new(time.Now()), waitSettled)
	if errSettled == nil || !strings.Contains(errSettled.Error(), "completion judgment") {
		t.Fatalf("unexpected settled refusal: %v", errSettled)
	}

	// Active working agent: falls back to standard in-progress refusal.
	items[1].aw = true
	waitActive := FormatResumedAcceptWait(len(items), func(i int) (string, string, string, bool, bool, bool, bool, proto.Session) {
		it := items[i]
		return it.machine, it.sid, it.title, it.listed, it.unreachable, it.settled, it.aw, it.row
	})
	if waitActive != "" {
		t.Fatalf("active worker should yield empty wait detail, got %q", waitActive)
	}
}

func TestSelectRepresentativeSessionPrefersLiveOverProvenStopped(t *testing.T) {
	base := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
	parent := proto.Session{SessionID: "parent", Status: proto.StatusDone, UpdatedAt: base}
	child := proto.Session{
		SessionID: "child", SourceKind: "codex_history", Status: proto.StatusOffline,
		Capabilities: &proto.SessionCapabilities{Read: true}, UpdatedAt: base.Add(5 * time.Minute),
	}
	got, ok := SelectRepresentativeSession([]proto.Session{child, parent}, func(c proto.Session) bool {
		return !ProvenStoppedRow(c)
	})
	if !ok || got.SessionID != "parent" {
		t.Fatalf("got = %q (ok=%v), want parent", got.SessionID, ok)
	}
	// When all sessions are proven stopped, pick the most recently updated one.
	older := child
	older.SessionID = "older"
	older.UpdatedAt = base
	got, ok = SelectRepresentativeSession([]proto.Session{older, child}, func(c proto.Session) bool {
		return !ProvenStoppedRow(c)
	})
	if !ok || got.SessionID != "child" {
		t.Fatalf("got = %q (ok=%v), want child", got.SessionID, ok)
	}
}

func TestAllStoppedSinceProvenStopped(t *testing.T) {
	now := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
	old := now.Add(-40 * time.Minute)
	bareOffline := proto.Session{SessionID: "s1", Status: proto.StatusOffline, State: proto.StateOffline, UpdatedAt: old}
	if _, ok := AllStoppedSince(bareOffline, now); ok {
		t.Fatal("bare offline must not count as all_stopped")
	}
	codexStopped := proto.Session{
		SessionID: "s2", SourceKind: "codex_history", Status: proto.StatusOffline, State: proto.StateOffline,
		Capabilities: &proto.SessionCapabilities{Read: true}, ReadOnlyReason: "Agent stopped", UpdatedAt: old,
	}
	// Unproven history row must NOT trigger all_stopped (prevents suppressing orphanSignal).
	if _, ok := AllStoppedSince(codexStopped, now); ok {
		t.Fatal("unproven codex_history must not count as all_stopped")
	}
	if _, ok := AllStoppedSinceProven(codexStopped, now, false); ok {
		t.Fatal("unproven codex_history with provenClosed=false must not count as all_stopped")
	}
	if since, ok := AllStoppedSinceProven(codexStopped, now, true); !ok || !since.Equal(old) {
		t.Fatalf("proven codex_history stopped = (%v, %v), want (%v, true)", since, ok, old)
	}
}

func TestTurnEndInterruptedAndSettleVeto(t *testing.T) {
	now := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
	if !TurnEndInterrupted([]proto.Item{
		{Kind: proto.KindText, Role: "assistant", Text: "halfway"},
		{ID: "n1", Kind: proto.KindNotice, Role: "system", Text: "已中断", TS: now},
	}) {
		t.Fatal("expected InterruptedNotice to be classified as interrupted")
	}
	if TurnEndInterrupted([]proto.Item{
		{Kind: proto.KindText, Role: "assistant", Text: "done"},
		{ID: "d1", Kind: "turn_duration", TS: now},
	}) {
		t.Fatal("turn_duration must not be classified as interrupted")
	}
	if !SessionPendingWorkVeto(proto.Session{Status: proto.StatusIdle, Starting: true}) {
		t.Fatal("Starting session must be vetoed")
	}
	if !SessionPendingWorkVeto(proto.Session{Status: proto.StatusDone, Queued: []string{"next"}}) {
		t.Fatal("queued input must be vetoed")
	}
	if !SessionSettleVeto(proto.Session{Status: proto.StatusDone, Work: &proto.WorkState{Phase: proto.WorkBlocked, On: proto.WaitAgent, WakeAt: now.Add(time.Hour)}}, now) {
		t.Fatal("future WakeAt must be vetoed")
	}
	if ProvenStoppedRow(proto.Session{Status: proto.StatusOffline, SourceKind: "codex_history", Capabilities: &proto.SessionCapabilities{Read: true, StopCause: proto.StopUsageLimit}}) {
		t.Fatal("codex_history with StopUsageLimit must not be proven stopped")
	}
	if ProvenStoppedRow(proto.Session{Status: proto.StatusOffline, Capabilities: &proto.SessionCapabilities{Read: true, Terminal: true, StopCause: proto.StopUsageLimit}}) {
		t.Fatal("terminal read-only with StopUsageLimit must not be proven stopped")
	}
	if ProvenStoppedRow(proto.Session{Status: proto.StatusOffline, Archived: true, Capabilities: &proto.SessionCapabilities{Read: true, StopCause: proto.StopTransientError}}) {
		t.Fatal("archived with StopTransientError must not be proven stopped")
	}
	if !NonRunnableStoppedChild(proto.Session{Status: proto.StatusOffline, SourceKind: "codex_history", Capabilities: &proto.SessionCapabilities{Read: true}}) {
		t.Fatal("read-only codex_history should satisfy NonRunnableStoppedChild")
	}
	if NonRunnableStoppedChild(proto.Session{Status: proto.StatusOffline, Archived: true, Capabilities: &proto.SessionCapabilities{Read: true, Send: true}}) {
		t.Fatal("sendable archived row must not satisfy NonRunnableStoppedChild")
	}
	if got := ReconnectBackoff(0, 30*time.Second, 10*time.Minute); got != 30*time.Second {
		t.Fatalf("backoff(0) = %v, want 30s", got)
	}
	if got := ReconnectBackoff(3, 30*time.Second, 10*time.Minute); got != 4*time.Minute {
		t.Fatalf("backoff(3) = %v, want 4m", got)
	}
	if got := ReconnectBackoff(10, 30*time.Second, 10*time.Minute); got != 10*time.Minute {
		t.Fatalf("backoff(10) = %v, want 10m cap", got)
	}
	if got := FormatResumedAcceptWaitForRound(1, func(int) (string, string, string, bool, bool, bool, bool, string, proto.Session) {
		return "box", "s1", "Worker", true, false, true, false, "", proto.Session{Status: proto.StatusDone, State: proto.StateIdle}
	}, true); !strings.Contains(got, "interrupted") || strings.Contains(got, "waiting for completion judgment") {
		t.Fatalf("interrupted round refusal = %q", got)
	}
	if got := AnnotateAbortedSubagentReply("partial"); !strings.Contains(got, "interrupted/aborted") || !strings.Contains(got, "partial") {
		t.Fatalf("AnnotateAbortedSubagentReply = %q", got)
	}
	if got := AnnotateAbortedSubagentReceipt("Parent done", []string{"box / Aborted child"}); !strings.Contains(got, "Aborted child") {
		t.Fatalf("AnnotateAbortedSubagentReceipt = %q", got)
	}
	if v, key, sentinel, ok := TaskDoneWithoutModel(1, func(int) string { return "API Error: 529" }, func(string) bool { return true }, false, true, false); !ok || v != "not_done" || key != "assistant-tasks.interrupted" || sentinel {
		t.Fatalf("TaskDoneWithoutModel(cutoff) = (%q, %q, %v, %v)", v, key, sentinel, ok)
	}
	if v, key, sentinel, ok := TaskDoneWithoutModel(1, func(int) string { return "No response requested." }, func(string) bool { return false }, false, true, false); !ok || v != "not_done" || key != "assistant-tasks.interrupted" || !sentinel {
		t.Fatalf("TaskDoneWithoutModel(sentinel) = (%q, %q, %v, %v)", v, key, sentinel, ok)
	}
}

func TestIsLateNativeAbortAfterTurnEnd(t *testing.T) {
	u := proto.Item{ID: "u1", Role: "user", Kind: proto.KindText, Text: "Do work"}
	a := proto.Item{ID: "a1", Role: "assistant", Kind: proto.KindText, Text: "Done."}
	end := proto.Item{ID: "e1", Kind: "turn_duration", TurnDuration: &proto.TurnDuration{TurnID: "t1"}}
	info := proto.Item{ID: "i1", Role: "system", Kind: proto.KindNotice, Text: "info"}
	abort := proto.Item{ID: "n1", Role: "system", Kind: proto.KindNotice, Text: transcript.InterruptedNotice}

	cases := []struct {
		name  string
		items []proto.Item
		want  bool
	}{
		{"abort directly after turn_duration", []proto.Item{u, a, end, abort}, true},
		{"abort after turn_duration with non-abort notice between", []proto.Item{u, a, end, info, abort}, true},
		{"real abort after partial reply", []proto.Item{u, a, abort}, false},
		{"real abort with no output", []proto.Item{u, abort}, false},
		{"new prompt then immediate abort after prior closed round", []proto.Item{u, a, end, u, abort}, false},
		{"new assistant text then abort after prior closed round", []proto.Item{u, a, end, a, abort}, false},
		{"clean closed turn without abort", []proto.Item{u, a, end}, false},
		{"empty transcript", nil, false},
	}
	for _, tc := range cases {
		if got := IsLateNativeAbortAfterTurnEnd(tc.items); got != tc.want {
			t.Errorf("%s: IsLateNativeAbortAfterTurnEnd = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestWritesNativeTurnEndAndNativeTurnEndClosed(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	if !WritesNativeTurnEnd(proto.Session{Agent: "agy"}) {
		t.Fatal("expected agy agent to write native turn end")
	}
	if !WritesNativeTurnEnd(proto.Session{Launcher: "agy"}) {
		t.Fatal("expected agy launcher to write native turn end")
	}
	if !WritesNativeTurnEnd(proto.Session{Agent: "claude"}) || !WritesNativeTurnEnd(proto.Session{Agent: "codex"}) {
		t.Fatal("expected claude and codex to write native turn end")
	}
	if WritesNativeTurnEnd(proto.Session{Agent: "pi"}) {
		t.Fatal("pi should not be in WritesNativeTurnEnd")
	}
	if RequiresNativeTurnEnd(proto.Session{Agent: "agy"}) {
		t.Fatal("RequiresNativeTurnEnd must keep existing claude/codex scope")
	}

	agyRow := proto.Session{Agent: "agy", Status: proto.StatusDone}
	openWithReply := []proto.Item{
		{ID: "u1", Role: "user", Kind: proto.KindText, Text: "Run suite", TS: now.Add(-4 * time.Second)},
		{ID: "t1", Role: "assistant", Kind: proto.KindToolUse, Text: "run_command", TS: now.Add(-3 * time.Second)},
		{ID: "a1", Role: "assistant", Kind: proto.KindText, Text: "Still running...", TS: now.Add(-2 * time.Second)},
	}
	if NativeTurnEndClosed(agyRow, openWithReply) {
		t.Fatal("agy open turn with assistant text but no agy_turn_end must not be treated as closed")
	}
	if HasTurnDurationItem(openWithReply) {
		t.Fatal("openWithReply should not report HasTurnDurationItem")
	}
	closedAgy := append(append([]proto.Item(nil), openWithReply...), proto.Item{
		ID: "e1#turn_duration", Role: "system", Kind: "turn_duration", TS: now,
		TurnDuration: &proto.TurnDuration{Source: "agy_turn_end", ParentUUID: "a1", UserItemID: "u1"},
	})
	if !NativeTurnEndClosed(agyRow, closedAgy) || !HasTurnDurationItem(closedAgy) {
		t.Fatal("closed agy turn with agy_turn_end must report closed and HasTurnDurationItem")
	}
	openRound2 := append(append([]proto.Item(nil), closedAgy...), proto.Item{
		ID: "u2", Role: "user", Kind: proto.KindText, Text: "Next step", TS: now.Add(time.Second),
	})
	if !HasTurnDurationItem(openRound2) || NativeTurnEndClosed(proto.Session{Agent: "future", Status: proto.StatusDone}, openRound2) {
		t.Fatal("runtime with prior turn_duration and open follow-up turn must report HasTurnDurationItem=true, NativeTurnEndClosed=false")
	}
}
