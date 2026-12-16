package agytranscripttest_test

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/node"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

type directAgyFixture struct {
	t        *testing.T
	rawID    string
	sid      string
	dir      string
	agyDir   string
	brainDir string
	call     func(method string, params, out any) error
	events   chan directEvent
	done     chan error
	stop     context.CancelFunc
}

type directEvent struct {
	method string
	params json.RawMessage
}

func newDirectAgyFixture(t *testing.T, rawID string) *directAgyFixture {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "agy-tt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	t.Setenv("PERSONA_HOME", dir)
	t.Setenv("HERDR_SOCKET_PATH", filepath.Join(dir, "herdr.sock"))
	agyDir := filepath.Join(dir, "agy")
	t.Setenv("ANTIGRAVITY_CLI_CONFIG_DIR", agyDir)
	brainDir := filepath.Join(agyDir, "brain", rawID)
	if err := os.MkdirAll(filepath.Join(brainDir, ".system_generated", "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	host, err := node.New("test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	device, manager := net.Pipe()
	events := make(chan directEvent, 64)
	peer := rpc.New("fixture-manager", manager)
	peer.OnEvent = func(method string, params json.RawMessage) {
		events <- directEvent{method: method, params: append(json.RawMessage(nil), params...)}
	}
	peer.OnRequest = func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		if method == "state.load" {
			return map[string]any{"sessions": map[string]any{}}, nil
		}
		return struct{}{}, nil
	}
	done := make(chan error, 1)
	go func() { done <- host.Serve(ctx, device, device, nil) }()
	go func() { _ = peer.Serve(ctx, manager) }()
	f := &directAgyFixture{
		t: t, rawID: rawID, sid: "agy-" + rawID, dir: dir, agyDir: agyDir, brainDir: brainDir,
		events: events, done: done, stop: cancel,
		call: func(method string, params, out any) error {
			callCtx, stop := context.WithTimeout(ctx, 10*time.Second)
			defer stop()
			return peer.Call(callCtx, method, params, out)
		},
	}
	t.Cleanup(func() {
		cancel()
		_ = manager.Close()
		_ = device.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("fixture Node did not stop")
		}
		_ = os.RemoveAll(dir)
	})
	deadline := time.Now().Add(5 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var info struct{}
		err := f.call("node.info", struct{}{}, &info)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("node RPC did not become ready: %v", err)
		}
		<-ticker.C
	}
	return f
}

func (f *directAgyFixture) writeTranscript(lines ...string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.brainDir, ".system_generated", "logs", "transcript.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *directAgyFixture) writeNotices(raw string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.brainDir, ".persona-prompt-notices"), []byte(raw), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *directAgyFixture) writeSteered(raw string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.brainDir, ".persona-steered-inputs"), []byte(raw), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *directAgyFixture) items() []proto.Item {
	f.t.Helper()
	var page struct {
		Items []proto.Item `json:"items"`
	}
	if err := f.call("session.items", map[string]any{"session_id": f.sid, "limit": 100}, &page); err != nil {
		f.t.Fatalf("session.items: %v", err)
	}
	return page.Items
}

func noticeReceipt(entries ...map[string]any) string {
	raw, err := json.Marshal(map[string]any{"version": 1, "notices": entries})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func noticeEntry(input int, startedAt time.Time, text, noticeText, noticeAt, turnError string) map[string]any {
	notice := map[string]any{"text": noticeText, "ts": noticeAt}
	if turnError != "" {
		notice["error"] = map[string]any{"turn_error": turnError, "turn_error_kind": "user"}
	}
	return map[string]any{
		"input": input, "startedAt": float64(startedAt.UnixMilli()),
		"textHash": hashForTest(text), "notice": notice,
	}
}

func itemIndex(items []proto.Item, pred func(proto.Item) bool) int {
	for i, item := range items {
		if pred(item) {
			return i
		}
	}
	return -1
}

func TestAgyDirectReadRetryDuplicateAndSteeredInputFollowup(t *testing.T) {
	t.Run("automatic retry duplicate is hidden and notice ordinals stay aligned", func(t *testing.T) {
		f := newDirectAgyFixture(t, "44444444-5555-4666-8777-888888888811")
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		ts := func(d time.Duration) string { return at.Add(d).Format(time.RFC3339) }
		f.writeTranscript(
			`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"`+ts(0)+`","content":"Retry me."}`,
			`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"`+ts(time.Second)+`","content":""}`,
			`{"step_index":2,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"`+ts(2*time.Second)+`","content":"Retry me."}`,
			`{"step_index":3,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"`+ts(3*time.Second)+`","content":"Recovered."}`,
			`{"step_index":4,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"`+ts(4*time.Second)+`","content":"Next."}`,
			`{"step_index":5,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"`+ts(5*time.Second)+`","content":"Done."}`,
		)
		f.writeNotices(noticeReceipt(
			noticeEntry(1, at, "Retry me.", "API Error: First turn failed", ts(8*time.Second), "First turn failed"),
			noticeEntry(2, at.Add(4*time.Second), "Next.", "API Error: Second turn failed", ts(9*time.Second), "Second turn failed"),
		))
		items := f.items()
		var retryUsers int
		for _, item := range items {
			if item.Role == "user" && item.Text == "Retry me." {
				retryUsers++
			}
		}
		if retryUsers != 1 {
			t.Fatalf("retry duplicate was not hidden: got %d copies of the prompt in %+v", retryUsers, items)
		}
		recovered := itemIndex(items, func(it proto.Item) bool { return it.Text == "Recovered." })
		next := itemIndex(items, func(it proto.Item) bool { return it.Text == "Next." })
		done := itemIndex(items, func(it proto.Item) bool { return it.Text == "Done." })
		firstNotice := itemIndex(items, func(it proto.Item) bool { return it.Kind == "notice" && it.Text == "API Error: First turn failed" })
		secondNotice := itemIndex(items, func(it proto.Item) bool { return it.Kind == "notice" && it.Text == "API Error: Second turn failed" })
		if recovered < 0 || next < 0 || done < 0 || firstNotice < 0 || secondNotice < 0 {
			t.Fatalf("missing projected items: %+v", items)
		}
		if !(recovered < firstNotice && firstNotice < next) {
			t.Fatalf("first notice was flushed before the retry turn finished: recovered=%d notice=%d next=%d items=%+v", recovered, firstNotice, next, items)
		}
		if items[firstNotice].Seq != 4 {
			t.Fatalf("first notice seq = %d, want tail seq 4", items[firstNotice].Seq)
		}
		if !(done < secondNotice) || items[secondNotice].Seq != 6 {
			t.Fatalf("second notice did not match input ordinal 2 at tail seq 6: done=%d notice=%d item=%+v", done, secondNotice, items[secondNotice])
		}
	})

	for _, tc := range []struct {
		name       string
		rawSteered bool
	}{
		{name: "raw steered field"},
		{name: "persisted steered marker file"},
	} {
		t.Run("steered input stays in the current turn ("+tc.name+")", func(t *testing.T) {
			f := newDirectAgyFixture(t, map[bool]string{true: "44444444-5555-4666-8777-888888888812", false: "44444444-5555-4666-8777-888888888813"}[tc.rawSteered])
			at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			ts := func(d time.Duration) string { return at.Add(d).Format(time.RFC3339) }
			steeredField := ""
			if tc.rawSteered {
				steeredField = `,"steered":true`
			} else {
				f.writeSteered(`[{"ordinal":2,"text":"Steered follow-up."}]`)
			}
			f.writeTranscript(
				`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"`+ts(0)+`","content":"Owner request."}`,
				`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"`+ts(time.Second)+`","content":"Partial answer."}`,
				`{"step_index":2,"type":"USER_INPUT","source":"USER_EXPLICIT"`+steeredField+`,"status":"DONE","created_at":"`+ts(2*time.Second)+`","content":"Steered follow-up."}`,
				`{"step_index":3,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"`+ts(3*time.Second)+`","content":"Steered answer."}`,
				`{"step_index":4,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"`+ts(4*time.Second)+`","content":"Next request."}`,
				`{"step_index":5,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"`+ts(5*time.Second)+`","content":"Done."}`,
			)
			f.writeNotices(noticeReceipt(noticeEntry(1, at, "Owner request.", "API Error: Owner failed", ts(8*time.Second), "Owner failed")))
			items := f.items()
			steered := itemIndex(items, func(it proto.Item) bool { return it.Role == "user" && it.Text == "Steered follow-up." })
			answer := itemIndex(items, func(it proto.Item) bool { return it.Text == "Steered answer." })
			next := itemIndex(items, func(it proto.Item) bool { return it.Role == "user" && it.Text == "Next request." })
			notice := itemIndex(items, func(it proto.Item) bool { return it.Kind == "notice" && it.Text == "API Error: Owner failed" })
			if steered < 0 || answer < 0 || next < 0 || notice < 0 {
				t.Fatalf("missing projected items: %+v", items)
			}
			if !items[steered].Queued {
				t.Fatalf("steered user item was not marked queued: %+v", items[steered])
			}
			if !(steered < answer && answer < notice && notice < next) {
				t.Fatalf("notice was flushed at the steered input instead of the next non-steered boundary: steered=%d answer=%d notice=%d next=%d items=%+v", steered, answer, notice, next, items)
			}
			if items[notice].Seq != 4 {
				t.Fatalf("notice seq = %d, want turn tail seq 4", items[notice].Seq)
			}
		})
	}
}

func TestAgyDirectReadReceiptOnlyUpdateAppearsOnReload(t *testing.T) {
	f := newDirectAgyFixture(t, "44444444-5555-4666-8777-888888888814")
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ts := func(d time.Duration) string { return at.Add(d).Format(time.RFC3339) }
	f.writeTranscript(
		`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"`+ts(0)+`","content":"Check task."}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"`+ts(time.Second)+`","content":"Working."}`,
	)
	before := f.items()
	if itemIndex(before, func(it proto.Item) bool { return it.Kind == "notice" }) >= 0 {
		t.Fatalf("unexpected notice before receipt write: %+v", before)
	}
	f.writeNotices(noticeReceipt(noticeEntry(1, at, "Check task.", "API Error: Receipt only", ts(5*time.Second), "Receipt only")))
	after := f.items()
	notice := itemIndex(after, func(it proto.Item) bool { return it.Kind == "notice" && it.Text == "API Error: Receipt only" })
	if notice < 0 {
		t.Fatalf("receipt-only update was not reflected by the direct reader: %+v", after)
	}
	if after[notice].Seq != 2 {
		t.Fatalf("notice seq = %d, want tail seq 2", after[notice].Seq)
	}
}
