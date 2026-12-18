//go:build !windows

package hub

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"
	"github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/herdr"
	"github.com/nwverse/persona/server/internal/node"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/screen"
)

// fakeClaudePTYSript runs inside a real Linux PTY and emulates Claude Code's TUI
// model-switch confirmation prompt ("Switch model?") and idle input box.
const fakeClaudePTYScript = `
import json, os, sys, termios, tty

msg_log = os.environ["FAKE_CLAUDE_MSG_LOG"]
transcript_path = os.environ.get("FAKE_CLAUDE_TRANSCRIPT", "")
force_dialog_model = os.environ.get("FAKE_CLAUDE_FORCE_DIALOG_MODEL", "")
rule = "─" * 80

def write(s):
    os.write(1, s.encode("utf-8"))

def draw_idle(extra=""):
    write("\x1b[2J\x1b[H")
    if extra:
        write(extra)
    write(f"{rule}\r\n❯ \r\n{rule}\r\n")

def draw_dialog(typed_model, shown_model):
    write("\x1b[2J\x1b[H")
    write(f"❯ /model {typed_model}\r\n")
    write(f"\x1b[2m{rule}\x1b[0m\r\n")
    write("\x1b[1mSwitch model?\x1b[0m\r\n")
    write("Your next response will be slower and use more tokens\r\n")
    write(f"This conversation is cached for the current model. Switching to {shown_model} means the full history gets re-read.\r\n")
    write(f"\x1b[36m❯ 1. Yes, switch to {shown_model}\x1b[0m\r\n")
    write("  2. No, go back\r\n")
    write("\x1b[2menter to confirm · esc to cancel\x1b[0m\r\n")

fd = 0
old = termios.tcgetattr(fd)
tty.setraw(fd)
try:
    state = "idle"
    buf = ""
    pending_typed = ""
    pending_shown = ""
    draw_idle()
    while True:
        chunk = os.read(fd, 4096)
        if not chunk:
            break
        text = chunk.decode("utf-8", errors="ignore")
        for ch in text:
            if state == "dialog":
                if ch in ("\r", "\n"):
                    with open(msg_log, "a", encoding="utf-8") as f:
                        f.write(f"CONFIRMED:{pending_shown}\n")
                    draw_idle(f"❯ /model {pending_typed}\r\n  ⎿  Set model to {pending_shown}\r\n")
                    state = "idle"
                    buf = ""
                elif ch == "\x1b":
                    with open(msg_log, "a", encoding="utf-8") as f:
                        f.write(f"CANCELED:{pending_shown}\n")
                    draw_idle()
                    state = "idle"
                    buf = ""
                continue
            if ch in ("\r", "\n"):
                line = buf.strip()
                buf = ""
                if line.startswith("/model "):
                    pending_typed = line[len("/model "):].strip()
                    pending_shown = force_dialog_model or pending_typed
                    state = "dialog"
                    draw_dialog(pending_typed, pending_shown)
                elif line:
                    with open(msg_log, "a", encoding="utf-8") as f:
                        f.write(f"MSG:{line}\n")
                    if transcript_path:
                        with open(transcript_path, "a", encoding="utf-8") as tf:
                            tf.write(json.dumps({"type": "user", "uuid": "u-e2e", "message": {"role": "user", "content": line}}) + "\n")
                    draw_idle(f"❯ {line}\r\n⏺ ack: {line}\r\n")
            elif ch == "\x03":
                sys.exit(0)
            elif ch not in ("\x1b",):
                buf += ch
finally:
    termios.tcsetattr(fd, termios.TCSADRAIN, old)
`

type ptyHerdrServer struct {
	sock   string
	ptmx   *os.File
	cmd    *exec.Cmd
	emuMu  sync.Mutex
	emu    *vt.Emulator
	sid    string
	cwd    string
	paneID string
}

func startPTYHerdrServer(t *testing.T, sid, cwd, msgLog, transcriptPath, forceDialogModel string) *ptyHerdrServer {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available for PTY E2E")
	}
	scriptPath := filepath.Join(t.TempDir(), "fake_claude_pty.py")
	if err := os.WriteFile(scriptPath, []byte(fakeClaudePTYScript), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("python3", "-u", scriptPath)
	cmd.Env = append(os.Environ(),
		"TERM=xterm-256color",
		"FAKE_CLAUDE_MSG_LOG="+msgLog,
		"FAKE_CLAUDE_TRANSCRIPT="+transcriptPath,
		"FAKE_CLAUDE_FORCE_DIALOG_MODEL="+forceDialogModel,
	)
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 30, Cols: 120})
	if err != nil {
		t.Fatalf("start PTY: %v", err)
	}
	emu := vt.NewEmulator(120, 30)
	vtDrained := make(chan struct{})
	go func() {
		defer close(vtDrained)
		_, _ = io.Copy(io.Discard, emu)
	}()

	srv := &ptyHerdrServer{
		ptmx:   ptmx,
		cmd:    cmd,
		emu:    emu,
		sid:    sid,
		cwd:    cwd,
		paneID: "w1:p1",
	}

	ptyDone := make(chan struct{})
	go func() {
		defer close(ptyDone)
		buf := make([]byte, 4096)
		for {
			n, err := ptmx.Read(buf)
			if n > 0 {
				srv.emuMu.Lock()
				_, _ = srv.emu.Write(buf[:n])
				srv.emuMu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()

	// Wait until the fake Claude Code prompt is painted in the real PTY.
	eventually(t, 5*time.Second, "fake claude PTY initial prompt", func() bool {
		return strings.Contains(srv.readScreen(false), "❯")
	})

	sockDir, err := os.MkdirTemp("/tmp", "t93pty")
	if err != nil {
		t.Fatal(err)
	}
	srv.sock = filepath.Join(sockDir, "h.sock")
	ln, err := herdr.Listen(srv.sock)
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.serveConn(c)
		}
	}()

	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.RemoveAll(sockDir)
		_ = ptmx.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		<-ptyDone
		_ = emu.Close()
		<-vtDrained
	})
	return srv
}

func (s *ptyHerdrServer) readScreen(ansi bool) string {
	s.emuMu.Lock()
	rendered := s.emu.Render()
	s.emuMu.Unlock()
	if ansi {
		return rendered
	}
	return screen.Plain(rendered)
}

func (s *ptyHerdrServer) serveConn(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	var req struct {
		ID     string         `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	_ = json.Unmarshal(line, &req)
	var result any = map[string]any{}
	switch req.Method {
	case "ping":
		result = map[string]any{"version": "0.1.0"}
	case "session.snapshot":
		result = map[string]any{
			"snapshot": map[string]any{
				"workspaces": []any{},
				"tabs":       []any{},
				"panes":      []any{},
				"agents": []any{
					map[string]any{
						"agent":                   "claude",
						"agent_status":            proto.StatusIdle,
						"pane_id":                 s.paneID,
						"tab_id":                  "w1:t1",
						"workspace_id":            "w1",
						"cwd":                     s.cwd,
						"terminal_title":          "claude",
						"terminal_title_stripped": "claude",
						"agent_session":           map[string]any{"kind": "id", "value": s.sid},
					},
				},
			},
		}
	case "pane.read":
		ansi := req.Params["format"] == "ansi"
		result = map[string]any{"read": map[string]any{"text": s.readScreen(ansi)}}
	case "agent.prompt":
		text, _ := req.Params["text"].(string)
		_, _ = s.ptmx.Write([]byte(text + "\r"))
	case "pane.send_input":
		text, _ := req.Params["text"].(string)
		_, _ = s.ptmx.Write([]byte(text))
	case "pane.send_keys":
		if raw, ok := req.Params["keys"].([]any); ok {
			for _, item := range raw {
				k, _ := item.(string)
				switch k {
				case "enter":
					_, _ = s.ptmx.Write([]byte("\r"))
				case "esc", "escape":
					_, _ = s.ptmx.Write([]byte("\x1b"))
				}
			}
		}
	}
	b, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
	_, _ = c.Write(append(b, '\n'))
}

func setupModesAutoConfirmE2E(t *testing.T, autoConfirm bool, forceDialogModel string) (*Hub, *rpc.Peer, string, string) {
	t.Helper()
	const sid = "11111111-2222-3333-4444-555555555555"
	// Short path under /tmp so node's Unix domain sockets stay within the 108-byte sun_path limit.
	home, err := os.MkdirTemp("/tmp", "t93h")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	cwd := filepath.Join(home, "proj")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	slug := strings.NewReplacer("/", "-", ".", "-").Replace(cwd)
	projDir := filepath.Join(home, ".claude", "projects", slug)
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	transcriptPath := filepath.Join(projDir, sid+".jsonl")
	seedLine := `{"type":"assistant","uuid":"a0","message":{"role":"assistant","model":"si_republic/seed","content":[{"type":"text","text":"ready"}]}}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(seedLine), 0o600); err != nil {
		t.Fatal(err)
	}
	msgLog := filepath.Join(t.TempDir(), "pty-events.log")

	ptySrv := startPTYHerdrServer(t, sid, cwd, msgLog, transcriptPath, forceDialogModel)

	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HERDR_SOCKET_PATH", ptySrv.sock)
	t.Setenv("PERSONA_NODE_ENGINE", "herdr")

	n, err := node.New("e2e")
	if err != nil {
		t.Fatalf("node.New: %v", err)
	}

	h := newTestHub(t)
	m := newMachine(h, MachineConfig{ID: "box", Name: "box", AutoConfirmModelSwitch: autoConfirm})
	h.byID["box"] = m

	h2nR, h2nW := io.Pipe()
	n2hR, n2hW := io.Pipe()
	peer := rpc.New("h", h2nW)
	peer.OnEvent = m.onEvent
	peer.OnRequest = func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		if method == "state.load" {
			return map[string]any{"sessions": map[string]any{}}, nil
		}
		return m.onRequest(ctx, method, params)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		_ = h2nW.Close()
		_ = n2hW.Close()
	})
	go func() { _ = peer.Serve(ctx, n2hR) }()
	go func() { _ = n.Serve(ctx, h2nR, n2hW) }()

	m.mu.Lock()
	m.peer, m.online = peer, true
	m.mu.Unlock()

	if err := peer.Call(ctx, "node.configure", map[string]any{
		"machine_id":                "box",
		"auto_confirm_model_switch": autoConfirm,
	}, nil); err != nil {
		t.Fatalf("node.configure: %v", err)
	}
	var listRes struct {
		Sessions []proto.Session `json:"sessions"`
	}
	if err := peer.Call(ctx, "sessions.list", map[string]any{}, &listRes); err != nil {
		t.Fatalf("sessions.list: %v", err)
	}
	setSessions(m, listRes.Sessions...)
	return h, peer, sid, msgLog
}

func loadMachineConfigFromHubJSON(t *testing.T, dir string) (MachineConfig, devices.MachineConfig) {
	t.Helper()
	hcfg, err := readConfigFile(dir)
	if err != nil {
		t.Fatalf("readConfigFile(hub.json): %v", err)
	}
	if len(hcfg.Machines) != 1 {
		t.Fatalf("hub.Config machines = %d, want 1", len(hcfg.Machines))
	}
	// Verify the exact JSON wire handoff from hub.MachineConfig -> devices.MachineConfig.
	wire, err := json.Marshal(hcfg.Machines[0])
	if err != nil {
		t.Fatalf("marshal hub.MachineConfig: %v", err)
	}
	var dcfg devices.MachineConfig
	if err := json.Unmarshal(wire, &dcfg); err != nil {
		t.Fatalf("unmarshal devices.MachineConfig: %v", err)
	}
	return hcfg.Machines[0], dcfg
}

func TestModesAutoConfirmPTYE2E(t *testing.T) {
	const target = "model_api/seed-serving-dev-test-20261128"

	t.Run("disabled reproduces 502 and leaves 409 dialog_open", func(t *testing.T) {
		h, _, sid, msgLog := setupModesAutoConfirmE2E(t, false, "")
		w := modelsRequest(h, http.MethodPost, "/api/v1/sessions/box/"+sid+"/modes", fmt.Sprintf(`{"model":%q}`, target))
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "可能没切到") {
			t.Fatalf("POST /modes (disabled) = %d %s, want 502 unconfirmed", w.Code, w.Body.String())
		}
		// Follow-up message must observe the left-open Switch model? dialog as 409 dialog_open.
		msgW := modelsRequest(h, http.MethodPost, "/api/v1/sessions/box/"+sid+"/messages", `{"text":"blocked by dialog"}`)
		var errBody struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(msgW.Body.Bytes(), &errBody)
		if msgW.Code != http.StatusConflict || errBody.Code != "dialog_open" {
			t.Fatalf("POST /messages after unconfirmed /modes = %d %s, want 409 dialog_open", msgW.Code, msgW.Body.String())
		}
		if b, err := os.ReadFile(msgLog); err == nil && len(b) > 0 {
			t.Fatalf("disabled mode must not confirm or deliver message, log=%q", string(b))
		}
	})

	t.Run("enabled auto-confirms Switch model? and keeps session unblocked", func(t *testing.T) {
		h, _, sid, msgLog := setupModesAutoConfirmE2E(t, true, "")
		w := modelsRequest(h, http.MethodPost, "/api/v1/sessions/box/"+sid+"/modes", fmt.Sprintf(`{"model":%q}`, target))
		if w.Code != http.StatusOK {
			t.Fatalf("POST /modes (enabled) = %d %s, want 200", w.Code, w.Body.String())
		}
		var out struct {
			Changed bool `json:"changed"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || !out.Changed {
			t.Fatalf("POST /modes reply = %s, want changed=true", w.Body.String())
		}
		// Follow-up message succeeds with no dialog_open deadlock.
		msgW := modelsRequest(h, http.MethodPost, "/api/v1/sessions/box/"+sid+"/messages", `{"text":"hello after switch"}`)
		if msgW.Code != http.StatusOK {
			t.Fatalf("POST /messages after auto-confirmed /modes = %d %s, want 200", msgW.Code, msgW.Body.String())
		}
		eventually(t, 3*time.Second, "PTY recorded confirmed switch and follow-up message", func() bool {
			b, err := os.ReadFile(msgLog)
			if err != nil {
				return false
			}
			logText := string(b)
			return strings.Contains(logText, "CONFIRMED:"+target) && strings.Contains(logText, "MSG:hello after switch")
		})
	})

	t.Run("enabled rejects mismatched dialog model and cancels without leaving dialog_open", func(t *testing.T) {
		h, _, sid, msgLog := setupModesAutoConfirmE2E(t, true, "model_api/wrong-model")
		w := modelsRequest(h, http.MethodPost, "/api/v1/sessions/box/"+sid+"/modes", fmt.Sprintf(`{"model":%q}`, target))
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "目标不匹配") {
			t.Fatalf("POST /modes (mismatch) = %d %s, want 502 mismatch", w.Code, w.Body.String())
		}
		// Esc canceled the Switch model? dialog, so follow-up messages are NOT deadlocked.
		msgW := modelsRequest(h, http.MethodPost, "/api/v1/sessions/box/"+sid+"/messages", `{"text":"still usable"}`)
		if msgW.Code != http.StatusOK {
			t.Fatalf("POST /messages after mismatch cancel = %d %s, want 200", msgW.Code, msgW.Body.String())
		}
		eventually(t, 3*time.Second, "PTY recorded CANCELED and follow-up message", func() bool {
			b, err := os.ReadFile(msgLog)
			if err != nil {
				return false
			}
			logText := string(b)
			return strings.Contains(logText, "CANCELED:model_api/wrong-model") &&
				!strings.Contains(logText, "CONFIRMED:") &&
				strings.Contains(logText, "MSG:still usable")
		})
	})

	t.Run("hub.json config load propagates through devices.MachineConfig and revokes on reload handoff", func(t *testing.T) {
		cfgDir := t.TempDir()
		cfgPath := filepath.Join(cfgDir, "hub.json")
		writeCfg := func(enabled bool) {
			t.Helper()
			payload := fmt.Sprintf(`{"listen":":18660","token":"e2e-token","machines":[{"id":"box","name":"box","kind":"local","auto_confirm_model_switch":%v}]}`, enabled)
			if err := os.WriteFile(cfgPath, []byte(payload), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		// 1. Load enabled config from disk via real readConfigFile -> devices.MachineConfig -> node.configure -> switch succeeds.
		writeCfg(true)
		hcfg, dcfg := loadMachineConfigFromHubJSON(t, cfgDir)
		if !hcfg.AutoConfirmModelSwitch || !dcfg.AutoConfirmModelSwitch {
			t.Fatalf("expected true across hub->devices config handoff, got hub=%v devices=%v", hcfg.AutoConfirmModelSwitch, dcfg.AutoConfirmModelSwitch)
		}
		h, peer, sid, _ := setupModesAutoConfirmE2E(t, dcfg.AutoConfirmModelSwitch, "")
		if w := modelsRequest(h, http.MethodPost, "/api/v1/sessions/box/"+sid+"/modes", fmt.Sprintf(`{"model":%q}`, target)); w.Code != http.StatusOK {
			t.Fatalf("POST /modes after disk enable = %d %s, want 200", w.Code, w.Body.String())
		}

		// 2. Revoke on disk -> reload config via readConfigFile -> deliver full node.configure handoff -> switch reverts to 502 + 409 dialog_open.
		writeCfg(false)
		hcfg2, dcfg2 := loadMachineConfigFromHubJSON(t, cfgDir)
		if hcfg2.AutoConfirmModelSwitch || dcfg2.AutoConfirmModelSwitch {
			t.Fatalf("expected false after disk revoke, got hub=%v devices=%v", hcfg2.AutoConfirmModelSwitch, dcfg2.AutoConfirmModelSwitch)
		}
		if err := peer.Call(context.Background(), "node.configure", map[string]any{
			"machine_id":                "box",
			"auto_confirm_model_switch": dcfg2.AutoConfirmModelSwitch,
		}, nil); err != nil {
			t.Fatalf("revocation node.configure: %v", err)
		}
		const target2 = "model_api/seed-serving-dev-test-20261201"
		if w := modelsRequest(h, http.MethodPost, "/api/v1/sessions/box/"+sid+"/modes", fmt.Sprintf(`{"model":%q}`, target2)); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "可能没切到") {
			t.Fatalf("POST /modes after disk revoke = %d %s, want 502 unconfirmed", w.Code, w.Body.String())
		}
		msgW := modelsRequest(h, http.MethodPost, "/api/v1/sessions/box/"+sid+"/messages", `{"text":"blocked after revoke"}`)
		var errBody struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(msgW.Body.Bytes(), &errBody)
		if msgW.Code != http.StatusConflict || errBody.Code != "dialog_open" {
			t.Fatalf("POST /messages after revoke = %d %s, want 409 dialog_open", msgW.Code, msgW.Body.String())
		}
	})
}
