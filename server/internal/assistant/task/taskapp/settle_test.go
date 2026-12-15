package taskapp

import (
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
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

	// All agents stopped with a settle holder: accept refusal names what holds it.
	wait := FormatResumedAcceptWait(len(items), func(i int) (string, string, string, bool, bool, bool, bool, proto.Session) {
		it := items[i]
		return it.machine, it.sid, it.title, it.listed, it.unreachable, it.settled, it.aw, it.row
	})
	err := StaleAcceptRefusalWithDetail("todo_1", "accepted", true, true, new(time.Now()), wait)
	if err == nil || !strings.Contains(err.Error(), "all agents have stopped") || !strings.Contains(err.Error(), "box-a / Codex helper") {
		t.Fatalf("unexpected refusal: %v", err)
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
	if since, ok := AllStoppedSince(codexStopped, now); !ok || !since.Equal(old) {
		t.Fatalf("codex_history stopped = (%v, %v), want (%v, true)", since, ok, old)
	}
}
