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
	cfgFile, badFile := filepath.Join(dir, "manager.json"), filepath.Join(dir, "bad.json")
	_ = os.WriteFile(cfgFile, []byte(`{"assistant":{"branch_default_permission_mode":"bypassPermissions","approval_mirror_exclude_internal":true,"auto_approve_todo_complete":true}}`), 0o600)
	cfg, err := readOwnConfig(cfgFile)
	if err != nil {
		t.Fatalf("readOwnConfig: %v", err)
	}
	if h := cfg.over(Hello{}); h.Assistant.BranchDefaultPermissionMode != proto.ModeBypass || !h.Assistant.ApprovalMirrorExcludeInternal || !h.Assistant.AutoApproveTodoComplete {
		t.Fatalf("unexpected own config: %+v", h.Assistant)
	}
	_ = os.WriteFile(badFile, []byte(`{"assistant":{"branch_default_permission_mode":"yoloMode"}}`), 0o600)
	if _, err := readOwnConfig(badFile); err == nil {
		t.Fatal("expected error for invalid branch_default_permission_mode")
	}

	ctx := context.Background()
	s := newTestService(t, &fakeHub{})
	if !s.approvalMirrorToolAllowed(ctx, proto.Interaction{ToolName: "schedule_routine", Kind: proto.IxPermission}) {
		t.Fatal("default off must keep schedule_routine mirrored")
	}
	putMgr := func(path, hdr, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPut, path, bytes.NewBufferString(body))
		r.Header.Set("Content-Type", "application/json")
		if hdr != "" {
			r.Header.Set("X-Persona-Manager", hdr)
		}
		w := httptest.NewRecorder()
		s.putSettings(w, r)
		return w
	}
	for _, tc := range []struct {
		path, hdr, body string
		want            int
	}{
		{"/api/v1/assistant", "", `{"auto_approve_todo_complete":true}`, http.StatusBadRequest},
		{"/api/v1/assistant", "wrong-mgr", `{"auto_approve_todo_complete":true}`, http.StatusForbidden},
		{"/api/v1/assistant?manager=wrong-mgr", s.managerIdentity(), `{"auto_approve_todo_complete":true}`, http.StatusBadRequest},
		{"/api/v1/assistant", "", `{"branch_default_permission_mode":"invalid"}`, http.StatusBadRequest},
	} {
		if w := putMgr(tc.path, tc.hdr, tc.body); w.Code != tc.want {
			t.Fatalf("put %s hdr=%q status=%d, want %d", tc.path, tc.hdr, w.Code, tc.want)
		}
	}
	rec := putMgr("/api/v1/assistant", s.managerIdentity(), `{"approval_mirror_exclude_internal":true,"auto_approve_todo_complete":true,"supervised_tasks_quiet_unread":true,"branch_default_permission_mode":"bypassPermissions"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status=%d body=%s", rec.Code, rec.Body.String())
	}
	var view assistantView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || !view.ApprovalMirrorExcludeInternal || !view.AutoApproveTodoComplete || !view.SupervisedTasksQuietUnread || view.BranchDefaultPermissionMode != proto.ModeBypass {
		t.Fatalf("unexpected persisted view: err=%v view=%+v", err, view)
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
	// JSON null clears personal override so manager.json default inheritance resumes.
	fh := &fakeHub{}
	fh.hello.Assistant.ApprovalMirrorExcludeInternal, fh.hello.Assistant.AutoApproveTodoComplete = true, true
	s.hub = fh
	for _, tc := range []struct {
		body    string
		wantPtr *bool
		wantEff bool
	}{
		{`{"approval_mirror_exclude_internal":false,"auto_approve_todo_complete":false}`, new(false), false},
		{`{"auto_approve_todo_complete":true}`, new(true), true},
		{`{"approval_mirror_exclude_internal":null,"auto_approve_todo_complete":null}`, nil, true},
	} {
		if w := putMgr("/api/v1/assistant", s.managerIdentity(), tc.body); w.Code != http.StatusOK {
			t.Fatalf("put %s status=%d", tc.body, w.Code)
		}
		s.prefs.mu.Lock()
		s.prefs.cached = nil
		s.prefs.mu.Unlock()
		v := s.settings(ctx)
		eff := s.viewWithSettings(ctx, v, false).AutoApproveTodoComplete
		if (tc.wantPtr == nil) != (v.AutoApproveTodoComplete == nil) || (tc.wantPtr != nil && *v.AutoApproveTodoComplete != *tc.wantPtr) || eff != tc.wantEff {
			t.Fatalf("reload %s: ptr=%v eff=%v", tc.body, v.AutoApproveTodoComplete, eff)
		}
	}
	if s.settings(ctx).ApprovalMirrorExcludeInternal != nil || !s.approvalMirrorExcludeInternalOn(ctx, s.settings(ctx)) {
		t.Fatal("null should clear approval_mirror_exclude_internal and resume manager default")
	}
}

func TestAutoApproveTodoCompleteSkipsCardAndKeepsDeleteRedline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	e := newTodoEnv(t, nil)
	setSettings(t, e.s, func(v *Settings) { v.MachineID, v.Main = "server", "main_conv" })
	e.f.setSessions("server", proto.Session{SessionID: "main_conv", MachineID: "server", Assistant: true}, proto.Session{SessionID: "aside_main", MachineID: "server", Assistant: true}, proto.Session{SessionID: "agent_live", MachineID: "server", Status: proto.StatusWorking, State: proto.StateWorking}, proto.Session{SessionID: "agent_off", MachineID: "server", Status: proto.StatusOffline, State: proto.StateOffline})
	e.s.originSet(ctx, "server", "aside_main", OriginAside, "main_conv", "")
	for _, td := range []Todo{
		{ID: "t_live", Title: "Live task", Origin: "other_conv", Agents: []TodoAgent{{MachineID: "server", SessionID: "agent_live"}}},
		{ID: "t_del", Title: "Delete me", Origin: "main_conv"},
		{ID: "t_concern", Title: "Concern", Kind: "concern", Origin: "main_conv"},
		{ID: "t_aside", Title: "Aside live", Origin: "main_conv", Agents: []TodoAgent{{MachineID: "server", SessionID: "agent_live"}}},
		{ID: "t_unowned", Title: "Unowned live", Agents: []TodoAgent{{MachineID: "server", SessionID: "agent_live"}}},
		{ID: "t_race", Title: "Race live", Origin: "main_conv", Agents: []TodoAgent{{MachineID: "server", SessionID: "agent_live"}}},
		{ID: "t_multi", Title: "Multi machine", Origin: "main_conv", Agents: []TodoAgent{{MachineID: "server", SessionID: "agent_live"}, {MachineID: "missing_node", SessionID: "agent_x"}}},
		{ID: "t_plain_race", Title: "Plain race", Origin: "main_conv"},
		{ID: "t_wake_race", Title: "Wake race", Origin: "main_conv", Agents: []TodoAgent{{MachineID: "server", SessionID: "agent_off"}}},
	} {
		putTodo(e.s, td)
	}
	shown := make(chan proto.Interaction, 2)
	expectCard := func(self, tool, id string) {
		t.Helper()
		go answerArchiveCard(t, e.s, false, shown)
		if res, err := runJSON(t, e.s, self, tool, map[string]any{"id": id}); err != nil || !strings.Contains(res, "nothing changed") || (<-shown).ToolName != tool {
			t.Fatalf("%s/%s(%s) must confirm: res=%q err=%v", self, tool, id, res, err)
		}
	}
	// 1. Default false: todo_complete on a live-agent task still asks on phone.
	expectCard("main_conv", "todo_complete", "t_live")
	// 2. Opt-in true: main completes live-agent task directly (0 cards); concern, todo_delete, aside MCP, unowned, multi-machine error, and commit races all stay protected.
	setSettings(t, e.s, func(v *Settings) { v.AutoApproveTodoComplete = new(true) })
	if res, err := e.s.toolTodoDone(ctx, "server", "main_conv", "todo_complete", json.RawMessage(`{"id":"t_live"}`)); err != nil || !strings.HasPrefix(res, "Completed: ") || todoNow(e.s, "t_live").DoneAt == nil {
		t.Fatalf("auto_approve_todo_complete=true should complete directly: res=%q err=%v", res, err)
	}
	if _, err := e.s.toolTodoDone(ctx, "server", "main_conv", "todo_complete", json.RawMessage(`{"id":"t_concern"}`)); err == nil || !strings.Contains(err.Error(), "concern") {
		t.Fatalf("concern must stay refused: err=%v", err)
	}
	expectCard("main_conv", "todo_delete", "t_del")
	expectCard("other_conv", "todo_complete", "t_unowned")
	expectCard("main_conv", "todo_complete", "t_multi")
	go answerArchiveCard(t, e.s, false, shown)
	if res := e.s.Tool(ctx, ToolCall{MachineID: "server", SessionID: "aside_main", Name: "todo_complete", Arguments: json.RawMessage(`{"id":"t_aside"}`)}); !strings.Contains(toolText(res), "nothing changed") || (<-shown).ToolName != "todo_complete" {
		t.Fatalf("main's aside must still confirm via MCP: %+v", res)
	}
	e.s.editWriteHook = func(id string) {
		if id == "t_race" || id == "t_plain_race" {
			cur := todoNow(e.s, id)
			cur.Agents = append(cur.Agents, TodoAgent{MachineID: "server", SessionID: "agent_new"})
			putTodo(e.s, cur)
		}
		if id == "t_wake_race" {
			e.f.setSessions("server", proto.Session{SessionID: "agent_off", MachineID: "server", Status: proto.StatusWorking, State: proto.StateWorking})
		}
	}
	for _, id := range []string{"t_race", "t_plain_race", "t_wake_race"} {
		if _, err := e.s.toolTodoDone(ctx, "server", "main_conv", "todo_complete", json.RawMessage(`{"id":"`+id+`"}`)); err == nil || todoNow(e.s, id).DoneAt != nil {
			t.Fatalf("%s: commit-time mutation must abort close: err=%v", id, err)
		}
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
