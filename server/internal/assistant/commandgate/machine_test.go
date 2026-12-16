package commandgate

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestForOtherMachinePreservesGatePreferencesWithoutCredentials(t *testing.T) {
	disabled := false
	cfg := proto.AssistantLark{
		Rules: []proto.LarkRule{{Method: "CLI", Path: "/im/+messages-send", Action: "confirm"}},
		Policy: proto.CommandGatePolicy{
			AllowLocalDownloadPaths:  true,
			RelaxAmbiguousScriptGate: true,
			DisableBuiltinRules:      true,
			FeishuAllowTargets:       &proto.FeishuAllowTargets{ConversationIDs: []proto.FeishuTargetID{"7704735334747082004"}},
		},
		ApprovalInlinePreview:         &disabled,
		ApprovalInlinePreviewMaxChars: 200,
		LarkSelfDMAutoApprove:         true,
		ConnectorFeishuAllowRules: []proto.FeishuScopedAllowRule{{
			Connector: "lark",
			Action:    "POST /conversations/*/messages",
			Targets:   &proto.FeishuAllowTargets{OpenIDs: []proto.FeishuTargetID{"ou_owner"}, AllowDocsWrite: true},
		}},
		CLI:        &proto.LarkCLI{Bin: "/opt/tools/lark-cli", Profile: "secret-profile"},
		MCPServers: []proto.AssistantMCPServer{{ID: "ext", Command: "ext-mcp"}},
		Gates: []proto.CommandGate{
			{Command: "local", Env: map[string]string{"TOKEN": "secret-local"}},
			{Command: "relay", Auth: &proto.GateAuth{Header: "Authorization", Value: "secret-auth"}, Relay: true, BaseEnv: "GATE_BASE", SocketEnv: "GATE_SOCKET", Env: map[string]string{"PRIVATE": "secret-relay"}},
		},
	}
	got := ForOtherMachine(cfg)
	if got.ApprovalInlinePreview == nil || *got.ApprovalInlinePreview || got.ApprovalInlinePreviewMaxChars != 200 {
		t.Fatal("another computer must receive the preview preference")
	}
	if !got.LarkSelfDMAutoApprove {
		t.Fatal("another computer must receive lark_self_dm_auto_approve")
	}
	if !got.Policy.Equal(cfg.Policy) {
		t.Fatalf("policy mismatch: got=%+v want=%+v", got.Policy, cfg.Policy)
	}
	if len(got.ConnectorFeishuAllowRules) != 1 || !got.ConnectorFeishuAllowRules[0].Targets.Equal(cfg.ConnectorFeishuAllowRules[0].Targets) || got.ConnectorFeishuAllowRules[0].Action != cfg.ConnectorFeishuAllowRules[0].Action {
		t.Fatalf("connector allow rules mismatch: got=%+v want=%+v", got.ConnectorFeishuAllowRules, cfg.ConnectorFeishuAllowRules)
	}
	if got.CLI == nil || got.CLI.Bin != "lark-cli" || cfg.CLI.Bin != "/opt/tools/lark-cli" {
		t.Fatal("another computer must resolve its own CLI without mutating the source")
	}
	if len(got.Gates) != 1 || got.Gates[0].Command != "relay" || got.Gates[0].Env != nil || got.Gates[0].Auth != nil || cfg.Gates[1].Env == nil {
		t.Fatal("only credential-free relay gates may leave the manager")
	}
	wire, _ := json.Marshal(got)
	for _, secret := range []string{"secret-profile", "secret-local", "secret-auth", "secret-relay", "ext-mcp"} {
		if strings.Contains(string(wire), secret) {
			t.Fatalf("other machine leaked %q: %s", secret, wire)
		}
	}
}

type reloadTestHost struct {
	file         string
	invalidateFn func(context.Context) error
}

func (h *reloadTestHost) ConfigFile() string { return h.file }
func (h *reloadTestHost) ReadPolicy(file string) (proto.CommandGatePolicy, error) {
	return readTestPolicy(file)
}
func (h *reloadTestHost) InvalidateLark(ctx context.Context) error {
	if h.invalidateFn != nil {
		return h.invalidateFn(ctx)
	}
	return nil
}
func (h *reloadTestHost) Logf(string, ...any) {}

func TestComponentReloadTriggersInvalidateOnPolicyChangeAndForceSync(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "manager.json")
	t0 := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.WriteFile(cfgFile, []byte(`{"assistant":{"command_gate":{"allow_local_download_paths":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(cfgFile, t0, t0)

	hit := make(chan struct{}, 8)
	c := New(&reloadTestHost{
		file: cfgFile,
		invalidateFn: func(context.Context) error {
			hit <- struct{}{}
			return nil
		},
	})
	c.UseInterval(15 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	waitHit := func(label string) {
		t.Helper()
		select {
		case <-hit:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: timed out waiting for invalidate", label)
		}
	}

	t1 := t0.Add(2 * time.Second)
	if err := os.WriteFile(cfgFile, []byte(`{"assistant":{"command_gate":{"allow_local_download_paths":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(cfgFile, t1, t1)
	waitHit("enable allow_local_download_paths")
	if !c.Policy().AllowLocalDownloadPaths {
		t.Fatal("expected AllowLocalDownloadPaths=true after reload")
	}

	t2 := t1.Add(2 * time.Second)
	if err := os.WriteFile(cfgFile, []byte(`{"assistant":{"command_gate":{"allow_local_download_paths":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(cfgFile, t2, t2)
	waitHit("disable allow_local_download_paths")
	if c.Policy().AllowLocalDownloadPaths {
		t.Fatal("expected AllowLocalDownloadPaths=false after reload")
	}

	const sameLenTrue = `{"assistant":{"command_gate":{"allow_local_download_paths":true }}}`
	if err := os.WriteFile(cfgFile, []byte(sameLenTrue), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(cfgFile, t2, t2)
	if !c.Sync(ctx, true) {
		t.Fatal("force reload should detect same-mtime same-size change")
	}
	waitHit("force reload SIGHUP")
}
