package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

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
	s, _, _, ext := privacyService(t)
	s.repositoryConfig = cfgFile
	ext.lark = proto.AssistantLark{
		Rules:      []proto.LarkRule{{Method: "CLI", Path: "/im/+messages-send", Action: "confirm"}},
		CLI:        &proto.LarkCLI{Bin: "/opt/lark/bin/lark-cli", Profile: "secret-profile"},
		Gates:      []proto.CommandGate{{Command: "direct", Env: map[string]string{"TOKEN": "secret-val"}}},
		MCPServers: []proto.AssistantMCPServer{{ID: "ext", Command: "ext-mcp"}},
	}
	primary, err := s.assistantLark(ctx, "server")
	if err != nil || !primary.Policy.Equal(wantPolicy) {
		t.Fatalf("primary policy = %+v err=%v", primary.Policy, err)
	}
	other, err := s.assistantLark(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	wantOther := proto.AssistantLark{Rules: ext.lark.Rules, CLI: &proto.LarkCLI{Bin: "lark-cli"}, Policy: wantPolicy, ApprovalInlinePreviewMaxChars: 8000}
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

func TestOwnConfigAndSettingsBranchPermissionAndMirrorExcludeInternal(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "manager.json")
	if err := os.WriteFile(cfgFile, []byte(`{"assistant":{"branch_default_permission_mode":"bypassPermissions","approval_mirror_exclude_internal":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := readOwnConfig(cfgFile)
	if err != nil {
		t.Fatalf("readOwnConfig: %v", err)
	}
	h := cfg.over(Hello{})
	if h.Assistant.BranchDefaultPermissionMode != proto.ModeBypass || !h.Assistant.ApprovalMirrorExcludeInternal {
		t.Fatalf("unexpected own config: %+v", h.Assistant)
	}
	badFile := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(badFile, []byte(`{"assistant":{"branch_default_permission_mode":"yoloMode"}}`), 0o600)
	if _, err := readOwnConfig(badFile); err == nil {
		t.Fatal("expected error for invalid branch_default_permission_mode")
	}

	ctx := context.Background()
	s := newTestService(t, &fakeHub{})
	if !s.approvalMirrorToolAllowed(ctx, proto.Interaction{ToolName: "schedule_routine", Kind: proto.IxPermission}) {
		t.Fatal("default off must keep schedule_routine mirrored")
	}
	req := httptest.NewRequest(http.MethodPut, "/api/v1/assistant", bytes.NewBufferString(`{"approval_mirror_exclude_internal":true,"supervised_tasks_quiet_unread":true,"branch_default_permission_mode":"bypassPermissions"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.putSettings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status=%d body=%s", rec.Code, rec.Body.String())
	}
	var view struct {
		ApprovalMirrorExcludeInternal bool     `json:"approval_mirror_exclude_internal"`
		SupervisedTasksQuietUnread    bool     `json:"supervised_tasks_quiet_unread"`
		BranchDefaultPermissionMode   string   `json:"branch_default_permission_mode"`
		ApprovalMirrorTools           []string `json:"approval_mirror_tools"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.ApprovalMirrorExcludeInternal || !view.SupervisedTasksQuietUnread || view.BranchDefaultPermissionMode != proto.ModeBypass {
		t.Fatalf("unexpected persisted view: %+v", view)
	}
	for _, tool := range []string{"schedule_routine", "schedule_followup", "todo_complete", "todo_create", "todo_update", "watch_source", "kb_update", "agent_start"} {
		if slices.Contains(view.ApprovalMirrorTools, tool) || s.approvalMirrorToolAllowed(ctx, proto.Interaction{ToolName: tool, Kind: proto.IxPermission, WriteOperation: true}) {
			t.Errorf("internal tool %q must be excluded from mirror", tool)
		}
	}
	for _, keep := range []string{"Write", "Edit", "mail_send"} {
		if !s.approvalMirrorToolAllowed(ctx, proto.Interaction{ToolName: keep, Kind: proto.IxPermission}) {
			t.Errorf("tool %q must remain mirrored", keep)
		}
	}
	badRec := httptest.NewRecorder()
	s.putSettings(badRec, httptest.NewRequest(http.MethodPut, "/api/v1/assistant", bytes.NewBufferString(`{"branch_default_permission_mode":"invalid"}`)))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid branch_default_permission_mode status=%d, want 400", badRec.Code)
	}
	// JSON null clears personal override so manager.json default inheritance resumes.
	fh := &fakeHub{}
	fh.hello.Assistant.ApprovalMirrorExcludeInternal = true
	s.hub = fh
	s.putSettings(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/api/v1/assistant", bytes.NewBufferString(`{"approval_mirror_exclude_internal":false}`)))
	if s.approvalMirrorExcludeInternalOn(ctx, s.settings(ctx)) {
		t.Fatal("explicit personal false must override manager default true")
	}
	clearRec := httptest.NewRecorder()
	s.putSettings(clearRec, httptest.NewRequest(http.MethodPut, "/api/v1/assistant", bytes.NewBufferString(`{"approval_mirror_exclude_internal":null}`)))
	if clearRec.Code != http.StatusOK || s.settings(ctx).ApprovalMirrorExcludeInternal != nil || !s.approvalMirrorExcludeInternalOn(ctx, s.settings(ctx)) {
		t.Fatalf("null should clear override and resume manager default true: status=%d val=%v", clearRec.Code, s.settings(ctx).ApprovalMirrorExcludeInternal)
	}
}

func TestBranchDefaultPermissionModeAppliesToNonMainStartOnly(t *testing.T) {
	ctx := context.Background()
	var captured []map[string]any
	f := newFakeHub().withMachine()
	f.answerNode(DeviceAssistantPrepare, func(_ string, _ json.RawMessage) (any, error) {
		return map[string]any{"cwd": "/tmp/asst"}, nil
	})
	f.answerNode(DeviceAssistantSend, func(_ string, raw json.RawMessage) (any, error) {
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		captured = append(captured, m)
		return map[string]any{"session_id": "s_new"}, nil
	})
	s := newTestService(t, f)
	setSettings(t, s, func(v *Settings) {
		v.MachineID, v.DefaultPermissionMode, v.BranchDefaultPermissionMode = "server", proto.ModeDefault, proto.ModeBypass
	})
	if _, err := s.start(ctx, StartParams{Text: "branch", Main: false}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.start(ctx, StartParams{Text: "main", Main: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.start(ctx, StartParams{Text: "explicit", Main: false, PermissionMode: proto.ModePlan}); err != nil {
		t.Fatal(err)
	}
	if len(captured) != 3 || captured[0]["permission_mode"] != proto.ModeBypass || captured[0][assistantwire.DefaultPermissionModeParam] != proto.ModeBypass ||
		captured[1]["permission_mode"] != proto.ModeDefault || captured[2]["permission_mode"] != proto.ModePlan {
		t.Fatalf("unexpected captured starts: %+v", captured)
	}
}
