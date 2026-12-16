package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/bus"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

type gateInvalidateDevices struct {
	Devices
	mu    sync.Mutex
	ids   []string
	calls []string
	errs  map[string]error
}

func (d *gateInvalidateDevices) ConnectedNodeIDs() []string { return append([]string(nil), d.ids...) }

func (d *gateInvalidateDevices) CallNode(_ context.Context, id, method string, _ json.RawMessage) (json.RawMessage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, id+" "+method)
	if err := d.errs[id]; err != nil {
		return nil, err
	}
	return json.RawMessage(`{}`), nil
}

func TestAssistantGateInvalidateBroadcastsAndIgnoresOldNodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "legacy text", err: fmt.Errorf("unknown method assistant.lark.invalidate")},
		{name: "structured code", err: &rpc.Error{Code: bus.CodeUnknownMethod, Message: "unsupported"}},
		{name: "wrapped legacy text", err: fmt.Errorf("node request: %w", &rpc.Error{Message: "unknown method assistant.lark.invalidate"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &gateInvalidateDevices{Devices: &fakeDevices{}, ids: []string{"new-node", "old-node"}, errs: map[string]error{"old-node": tc.err}}
			s := newTestService(t, &fakeHub{})
			s.devs = d
			b := NewBusHub(BusOptions{Devices: d})
			b.svc = s
			close(b.helloed)
			if _, err := b.Answer(context.Background(), "assistant.lark.invalidate", json.RawMessage(`{}`)); err != nil {
				t.Fatalf("invalidate with an older node: %v", err)
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			sort.Strings(d.calls)
			want := []string{"new-node assistant.lark.invalidate", "old-node assistant.lark.invalidate"}
			if !reflect.DeepEqual(d.calls, want) {
				t.Fatalf("node calls = %v, want %v", d.calls, want)
			}
		})
	}
}

// The file-only assistant.command_gate policy (#22620), kept by assistant/commandgate through commandGateHost.

// The manager.json reader the command gate component reads through (commandGateHost): a missing file is the zero
// policy, no error.
func TestReadCommandGatePolicyMissingFile(t *testing.T) {
	got, err := readCommandGatePolicy(filepath.Join(t.TempDir(), "manager.json"))
	if err != nil || !got.IsZero() {
		t.Fatalf("missing file: policy=%+v err=%v", got, err)
	}
}

func TestAssistantLarkInjectsPolicyAndForwardsToOtherMachine(t *testing.T) {
	ctx := context.Background()
	cfgFile := filepath.Join(t.TempDir(), "manager.json")
	if err := os.WriteFile(cfgFile, []byte(`{"assistant":{"command_gate":{"allow_local_download_paths":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// s.ext == nil still returns Policy.
	sNoExt := newTestService(t, &fakeHub{})
	sNoExt.repositoryConfig = cfgFile
	gotNoExt, err := sNoExt.assistantLark(ctx, "server")
	if err != nil {
		t.Fatal(err)
	}
	wantPolicy := proto.CommandGatePolicy{AllowLocalDownloadPaths: true}
	if !gotNoExt.Policy.Equal(wantPolicy) {
		t.Fatalf("s.ext == nil policy = %+v, want %+v", gotNoExt.Policy, wantPolicy)
	}

	// s.ext != nil injects Policy for both primary and other machines while stripping credentials on other machines.
	s, _, _, ext := privacyService(t)
	s.repositoryConfig = cfgFile
	ext.lark = proto.AssistantLark{
		Rules:      []proto.LarkRule{{Method: "CLI", Path: "/im/+messages-send", Action: "confirm"}},
		CLI:        &proto.LarkCLI{Bin: "/opt/lark/bin/lark-cli", Profile: "secret-profile"},
		Gates:      []proto.CommandGate{{Command: "direct", Env: map[string]string{"TOKEN": "secret-val"}}},
		MCPServers: []proto.AssistantMCPServer{{ID: "ext", Command: "ext-mcp"}},
	}

	primary, err := s.assistantLark(ctx, "server")
	if err != nil {
		t.Fatal(err)
	}
	if !primary.Policy.Equal(wantPolicy) {
		t.Fatalf("primary policy = %+v, want %+v", primary.Policy, wantPolicy)
	}

	other, err := s.assistantLark(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	wantOther := proto.AssistantLark{
		Rules:                         ext.lark.Rules,
		CLI:                           &proto.LarkCLI{Bin: "lark-cli"},
		Policy:                        wantPolicy,
		ApprovalInlinePreviewMaxChars: 8000,
	}
	if !reflect.DeepEqual(other, wantOther) {
		t.Fatalf("other machine:\n got: %+v\nwant: %+v", other, wantOther)
	}
	wire, _ := json.Marshal(other)
	for _, secret := range []string{"secret-profile", "secret-val", "ext-mcp"} {
		if strings.Contains(string(wire), secret) {
			t.Fatalf("other machine leaked %q: %s", secret, wire)
		}
	}
}

type notifyingGateDevices struct {
	Devices
	mu    sync.Mutex
	ids   []string
	calls []string
	hit   chan string
}

func (d *notifyingGateDevices) ConnectedNodeIDs() []string { return append([]string(nil), d.ids...) }

func (d *notifyingGateDevices) CallNode(_ context.Context, id, method string, _ json.RawMessage) (json.RawMessage, error) {
	d.mu.Lock()
	d.calls = append(d.calls, id+" "+method)
	d.mu.Unlock()
	if d.hit != nil {
		select {
		case d.hit <- id + " " + method:
		default:
		}
	}
	return json.RawMessage(`{}`), nil
}

func TestCommandGateReloadTriggersInvalidateAssistantLark(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "manager.json")
	t0 := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.WriteFile(cfgFile, []byte(`{"assistant":{"command_gate":{"allow_local_download_paths":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(cfgFile, t0, t0)

	dev := &notifyingGateDevices{
		Devices: &fakeDevices{},
		ids:     []string{"node-a"},
		hit:     make(chan string, 8),
	}
	s := New(Options{Hub: &fakeHub{}, Devices: dev, RepositoryConfig: cfgFile})
	s.commandGate.UseInterval(15 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.commandGate.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	waitInvalidate := func(label string) {
		t.Helper()
		select {
		case call := <-dev.hit:
			want := "node-a " + assistantwire.MethodAssistantLarkInvalidate
			if call != want {
				t.Fatalf("%s: call = %q, want %q", label, call, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: timed out waiting for %s", label, assistantwire.MethodAssistantLarkInvalidate)
		}
	}

	// Flip to true -> reload loop detects change and broadcasts invalidation.
	t1 := t0.Add(2 * time.Second)
	if err := os.WriteFile(cfgFile, []byte(`{"assistant":{"command_gate":{"allow_local_download_paths":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(cfgFile, t1, t1)
	waitInvalidate("enable allow_local_download_paths")

	got, err := s.assistantLark(ctx, "node-a")
	if err != nil || !got.Policy.AllowLocalDownloadPaths {
		t.Fatalf("after enable: got=%+v err=%v", got, err)
	}

	// Flip back to false -> reload loop broadcasts invalidation again.
	t2 := t1.Add(2 * time.Second)
	if err := os.WriteFile(cfgFile, []byte(`{"assistant":{"command_gate":{"allow_local_download_paths":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(cfgFile, t2, t2)
	waitInvalidate("disable allow_local_download_paths")

	got, err = s.assistantLark(ctx, "node-a")
	if err != nil || got.Policy.AllowLocalDownloadPaths {
		t.Fatalf("after disable: got=%+v err=%v", got, err)
	}

	// Force reload (as on SIGHUP) picks up a change even when mtime and size are held identical.
	const sameLenTrue = `{"assistant":{"command_gate":{"allow_local_download_paths":true }}}`
	if len(sameLenTrue) != len(`{"assistant":{"command_gate":{"allow_local_download_paths":false}}}`) {
		t.Fatalf("test fixture length mismatch")
	}
	if err := os.WriteFile(cfgFile, []byte(sameLenTrue), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(cfgFile, t2, t2)
	if !s.commandGate.Sync(ctx, true) {
		t.Fatal("force reload should detect same-mtime same-size change")
	}
	waitInvalidate("force reload SIGHUP")
}
