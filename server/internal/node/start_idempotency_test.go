package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/node/startreceipt"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestStartIdempotencyDeduplicatesLiveAndRestartedRPCs(t *testing.T) {
	n, hub := runtimeNode(t)
	n.dir = t.TempDir()
	assistantHub(hub)
	rt := dialRuntime(t, n, dshHello())
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	rt.answer = func(method string, _ json.RawMessage) (any, error) {
		if method != "session.start" {
			return map[string]any{"ok": true}, nil
		}
		call := calls.Add(1)
		if call == 1 {
			close(entered)
			<-release
		}
		return map[string]any{"session": proto.Session{SessionID: fmt.Sprintf("runtime-%d", call),
			Cwd: n.home, Launcher: "dsh", Status: proto.StatusIdle}}, nil
	}
	start := func(n *Node, key proto.StartIdempotencyKey) (string, error) {
		out, err := nodeCall(t, n, "session.start", map[string]any{
			"idempotency_key": key, "cwd": n.home, "launcher": "dsh", "prompt": "hello",
		})
		if err != nil {
			return "", err
		}
		var res struct{ Session proto.Session }
		err = json.Unmarshal(out, &res)
		return res.Session.SessionID, err
	}
	type reply struct {
		sid string
		err error
	}
	key := proto.NewStartIdempotencyKey(time.Now())
	replies := make(chan reply, 2)
	call := func() {
		sid, err := start(n, key)
		replies <- reply{sid, err}
	}
	go call()
	select {
	case <-entered:
	case got := <-replies:
		t.Fatalf("first start did not reach the runtime: session=%q err=%v", got.sid, got.err)
	case <-time.After(5 * time.Second):
		t.Fatal("runtime did not receive start")
	}
	go call()
	close(release)
	for range 2 {
		if r := <-replies; r.sid != "runtime-1" || r.err != nil {
			t.Fatalf("same key returned %+v", r)
		}
	}
	if got, err := start(n, proto.NewStartIdempotencyKey(time.Now())); err != nil || got != "runtime-2" {
		t.Fatalf("new key: session=%q, err=%v", got, err)
	}
	// A fresh Node does not need visibility of the original runtime or the
	// session state to return the committed receipt.
	restarted := &Node{dir: n.dir, home: n.home}
	if got, err := start(restarted, key); err != nil || got != "runtime-1" {
		t.Fatalf("key after restart: session=%q, err=%v", got, err)
	}
	status, err := nodeCall(t, restarted, proto.MethodStartStatus, proto.StartStatusParams{OpID: proto.StartOpID(key)})
	var result proto.StartStatus
	if err != nil || json.Unmarshal(status, &result) != nil || result.State != proto.StartStatusStarted || result.SessionID != "runtime-1" {
		t.Fatalf("legacy status after restart: %s, %v", status, err)
	}
	legacy, err := nodeCall(t, restarted, "session.start", map[string]any{"op_id": key, "cwd": n.home, "launcher": "dsh"})
	if err != nil || !json.Valid(legacy) {
		t.Fatalf("legacy replay after restart: %s, %v", legacy, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("runtime starts = %d, want two distinct keys", calls.Load())
	}
}

func TestStartIdempotencyPruningPreservesUncertaintyAndSessionIdentity(t *testing.T) {
	n := &Node{dir: t.TempDir(), state: newState()}
	now := time.Now()
	old := proto.NewStartIdempotencyKey(now.Add(-proto.StartIdempotencyKeep - 2*time.Hour))
	unseen := proto.NewStartIdempotencyKey(now.Add(-proto.StartIdempotencyKeep - time.Hour))
	dir := filepath.Join(n.dir, startreceipt.DirName)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(dir, string(old))
	if err := os.WriteFile(oldPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := n.startRequests.Begin(t.Context(), n.dir, proto.NewStartIdempotencyKey(now)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired reservation still exists: %v", err)
	}
	restarted := &Node{dir: n.dir, state: newState()}
	_, err := nodeCall(t, restarted, proto.MethodStartStatus, proto.StartStatusParams{IdempotencyKey: old})
	var coded *rpc.Error
	if !errors.As(err, &coded) || coded.Code != proto.CodeStartOutcomeUnknown {
		t.Fatalf("pruned reservation no longer proves absence: %v", err)
	}
	raw, err := nodeCall(t, restarted, proto.MethodStartStatus, proto.StartStatusParams{IdempotencyKey: unseen})
	var status proto.StartStatus
	if err != nil || json.Unmarshal(raw, &status) != nil || status.State != proto.StartStatusUnknown || !status.RetrySafe {
		t.Fatalf("unseen key should still be distinguishable from the pruned key: %s, %v", raw, err)
	}
	fresh := proto.NewStartIdempotencyKey(now)
	raw, err = nodeCall(t, restarted, proto.MethodStartStatus, proto.StartStatusParams{IdempotencyKey: fresh})
	status = proto.StartStatus{}
	if err != nil || json.Unmarshal(raw, &status) != nil || status.State != proto.StartStatusUnknown || status.RetrySafe {
		t.Fatalf("a fresh key can still dispatch: %s, %v", raw, err)
	}
	restarted.state.put("original-session", sessionState{StartOpID: string(old)})
	raw, err = nodeCall(t, restarted, proto.MethodStartStatus, proto.StartStatusParams{IdempotencyKey: old})
	if err != nil || json.Unmarshal(raw, &status) != nil || status.State != proto.StartStatusStarted || status.SessionID != "original-session" {
		t.Fatalf("persisted session no longer identifies the pruned operation: %s, %v", raw, err)
	}
}
