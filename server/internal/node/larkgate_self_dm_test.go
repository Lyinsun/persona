package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
)

type stubLarkSelfDMVerifier struct {
	selfOpenID string
	selfErr    error
	chats      map[string]larkSelfDMChat
	chatErr    error
	members    map[string]larkSelfDMChatMembers
	membersErr error
	msgChats   map[string]string
	msgErr     error
}

func (s *stubLarkSelfDMVerifier) SelfOpenID(context.Context) (string, error) {
	if s.selfErr != nil {
		return "", s.selfErr
	}
	return s.selfOpenID, nil
}

func (s *stubLarkSelfDMVerifier) GetChat(_ context.Context, chatID string) (larkSelfDMChat, error) {
	if s.chatErr != nil {
		return larkSelfDMChat{}, s.chatErr
	}
	c, ok := s.chats[chatID]
	if !ok {
		return larkSelfDMChat{}, errors.New("chat not found")
	}
	return c, nil
}

func (s *stubLarkSelfDMVerifier) ListChatMembers(_ context.Context, chatID string) (larkSelfDMChatMembers, error) {
	if s.membersErr != nil {
		return larkSelfDMChatMembers{}, s.membersErr
	}
	m, ok := s.members[chatID]
	if !ok {
		return larkSelfDMChatMembers{}, errors.New("members not found")
	}
	return m, nil
}

func (s *stubLarkSelfDMVerifier) GetMessageChatID(_ context.Context, messageID string) (string, error) {
	if s.msgErr != nil {
		return "", s.msgErr
	}
	cid, ok := s.msgChats[messageID]
	if !ok {
		return "", errors.New("message not found")
	}
	return cid, nil
}

func newSelfDMTestCfg(enabled bool) proto.AssistantLark {
	cfg := olCfg()
	cfg.Gates[0].Plugin = "lark"
	cfg.LarkSelfDMAutoApprove = enabled
	cfg.CLI = &proto.LarkCLI{Bin: "/nonexistent/lark-cli"}
	return cfg
}

func newSelfDMStub() *stubLarkSelfDMVerifier {
	return &stubLarkSelfDMVerifier{
		selfOpenID: "ou_self_123",
		chats: map[string]larkSelfDMChat{
			"oc_self":  {ChatType: "p2p"},
			"oc_other": {ChatType: "p2p"},
			"oc_group": {ChatType: "group"},
			"oc_bot":   {ChatType: "p2p"},
		},
		members: map[string]larkSelfDMChatMembers{
			"oc_self":  {Users: []string{"ou_self_123"}, UserTotal: 1},
			"oc_other": {Users: []string{"ou_other_456"}, UserTotal: 1},
			"oc_group": {Users: []string{"ou_self_123", "ou_other_456"}, UserTotal: 2},
			"oc_bot":   {Users: []string{"ou_self_123"}, Bots: 1, UserTotal: 1, BotTotal: 1},
		},
		msgChats: map[string]string{
			"om_self":  "oc_self",
			"om_other": "oc_other",
		},
	}
}

func withSelfDMVerifier(t *testing.T, v larkSelfDMVerifier) {
	t.Helper()
	prev := larkSelfDMNewVerifier
	larkSelfDMNewVerifier = func(*Node, proto.AssistantLark) larkSelfDMVerifier { return v }
	t.Cleanup(func() { larkSelfDMNewVerifier = prev })
}

func setupSelfDMNode(t *testing.T, cfg proto.AssistantLark) (*Node, *fakeHub) {
	t.Helper()
	n, fh := readCardBypassNode(t, cfg)
	n.larkRisks = map[string]string{
		"\x00im +messages-send":  "write",
		"\x00im +messages-reply": "write",
	}
	n.persistModes(testThread, proto.ModeDefault, "")
	return n, fh
}

func TestLarkSelfDMDefaultDisabledRequiresCard(t *testing.T) {
	needsLarkGate(t)
	withSelfDMVerifier(t, newSelfDMStub())
	n, fh := setupSelfDMNode(t, newSelfDMTestCfg(false))
	out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
		`lark-cli im +messages-send --as user --chat-id oc_self --text hello`,
		proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if out.decision != "deny" || len(fh.interactions()) != 1 {
		t.Fatalf("expected confirmation card when disabled, got out=%+v cards=%d", out, len(fh.interactions()))
	}
}

func TestLarkSelfDMAutoApproveVerifiedSelfChat(t *testing.T) {
	needsLarkGate(t)
	withSelfDMVerifier(t, newSelfDMStub())

	for _, tc := range []struct {
		name    string
		command string
	}{
		{"cli chat_id", `lark-cli im +messages-send --as user --chat-id oc_self --text hello`},
		{"cli markdown", `lark-cli im +messages-send --as user --chat-id oc_self --markdown hello`},
		{"cli content json", `lark-cli im +messages-send --as user --chat-id oc_self --content '{"text":"hello"}'`},
		{"cli reply", `lark-cli im +messages-reply --as user --message-id om_self --text hello`},
		{"cli api chat_id", `lark-cli api POST '/open-apis/im/v1/messages?receive_id_type=chat_id' --as user --data '{"receive_id":"oc_self","msg_type":"text","content":"{\"text\":\"hi\"}"}'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, fh := setupSelfDMNode(t, newSelfDMTestCfg(true))
			out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), tc.command,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			if out.decision != "allow" || len(fh.interactions()) != 0 {
				t.Fatalf("expected auto-approve without card, got out=%+v cards=%d", out, len(fh.interactions()))
			}
		})
	}
}

func TestLarkSelfDMRejectsNonSelfTargets(t *testing.T) {
	needsLarkGate(t)
	withSelfDMVerifier(t, newSelfDMStub())

	for _, tc := range []struct {
		name    string
		command string
	}{
		{"self open_id shortcut", `lark-cli im +messages-send --as user --open-id ou_self_123 --text hello`},
		{"self open_id raw api", `lark-cli api POST '/open-apis/im/v1/messages?receive_id_type=open_id' --as user --data '{"receive_id":"ou_self_123","msg_type":"text","content":"{\"text\":\"hi\"}"}'`},
		{"other user chat", `lark-cli im +messages-send --as user --chat-id oc_other --text hello`},
		{"other user open_id", `lark-cli im +messages-send --as user --open-id ou_other_456 --text hello`},
		{"other user reply", `lark-cli im +messages-reply --as user --message-id om_other --text hello`},
		{"group chat", `lark-cli im +messages-send --as user --chat-id oc_group --text hello`},
		{"bot p2p chat", `lark-cli im +messages-send --as user --chat-id oc_bot --text hello`},
		{"omitted_as_flag", `lark-cli im +messages-send --chat-id oc_self --text hello`},
		{"omitted_as_flag_reply", `lark-cli im +messages-reply --message-id om_self --text hello`},
		{"omitted_as_flag_api", `lark-cli api POST '/open-apis/im/v1/messages?receive_id_type=open_id' --data '{"receive_id":"ou_self_123","msg_type":"text","content":"{\"text\":\"hi\"}"}'`},
		{"as bot actor", `lark-cli im +messages-send --as bot --chat-id oc_self --text hello`},
		{"as other actor", `lark-cli im +messages-send --as auto --chat-id oc_self --text hello`},
		{"duplicate as actor", `lark-cli im +messages-send --as user --as user --chat-id oc_self --text hello`},
		{"duplicate as bot then user", `lark-cli im +messages-send --as bot --as user --chat-id oc_self --text hello`},
		{"dynamic as actor", `lark-cli im +messages-send --as $ACTOR --chat-id oc_self --text hello`},
		{"compound command", `lark-cli im +messages-send --as user --chat-id oc_self --text hello; echo done`},
		{"pipeline command", `lark-cli im +messages-send --as user --chat-id oc_self --text hello | cat`},
		{"gate http self chat lacks same-identity binding", `ex POST /conversations/oc_self/messages '{"text":"hello"}'`},
		{"gate http other chat", `ex POST /conversations/oc_other/messages '{"text":"hello"}'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, fh := setupSelfDMNode(t, newSelfDMTestCfg(true))
			out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), tc.command,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			if out.decision == "allow" || len(fh.interactions()) != 1 {
				t.Fatalf("expected confirmation card, got out=%+v cards=%d", out, len(fh.interactions()))
			}
		})
	}
}

func TestLarkSelfDMFailClosedOnVerifierErrors(t *testing.T) {
	needsLarkGate(t)
	cmd := `lark-cli im +messages-send --as user --chat-id oc_self --text hello`

	for _, tc := range []struct {
		name   string
		mutate func(*stubLarkSelfDMVerifier)
	}{
		{"auth status error", func(s *stubLarkSelfDMVerifier) { s.selfErr = errors.New("auth failed") }},
		{"empty self open_id", func(s *stubLarkSelfDMVerifier) { s.selfOpenID = "" }},
		{"get chat error", func(s *stubLarkSelfDMVerifier) { s.chatErr = context.DeadlineExceeded }},
		{"members error", func(s *stubLarkSelfDMVerifier) { s.membersErr = errors.New("missing scope") }},
		{"members truncated", func(s *stubLarkSelfDMVerifier) {
			m := s.members["oc_self"]
			m.Truncated = true
			s.members["oc_self"] = m
		}},
		{"members has_more", func(s *stubLarkSelfDMVerifier) {
			m := s.members["oc_self"]
			m.HasMore = true
			s.members["oc_self"] = m
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newSelfDMStub()
			tc.mutate(stub)
			withSelfDMVerifier(t, stub)
			n, fh := setupSelfDMNode(t, newSelfDMTestCfg(true))
			out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), cmd,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			if out.decision == "allow" || len(fh.interactions()) != 1 {
				t.Fatalf("expected fail-closed card, got out=%+v cards=%d", out, len(fh.interactions()))
			}
		})
	}
}

func TestLarkSelfDMRespectsBoundariesAndHardBlocks(t *testing.T) {
	needsLarkGate(t)
	withSelfDMVerifier(t, newSelfDMStub())

	t.Run("origin inbox refused", func(t *testing.T) {
		n, fh := setupSelfDMNode(t, newSelfDMTestCfg(true))
		cwd := t.TempDir()
		n.procs[testThread].origin = originInbox
		out, err := n.larkCheckOutcome(context.Background(), testThread, cwd,
			`lark-cli im +messages-send --as user --chat-id oc_self --text hello`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if out.decision != "deny" || len(fh.interactions()) != 0 {
			t.Fatalf("expected inbox deny, got out=%+v cards=%d", out, len(fh.interactions()))
		}
	})

	t.Run("explicit deny rule", func(t *testing.T) {
		cfg := newSelfDMTestCfg(true)
		cfg.Gates[0].Rules = append([]proto.LarkRule{{
			Method: "POST",
			Path:   "/conversations/*/messages",
			Action: "deny",
		}}, cfg.Gates[0].Rules...)
		n, fh := setupSelfDMNode(t, cfg)
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ex POST /conversations/oc_self/messages '{"text":"hello"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if out.decision != "deny" || len(fh.interactions()) != 0 {
			t.Fatalf("expected explicit deny, got out=%+v cards=%d", out, len(fh.interactions()))
		}
	})

	t.Run("confirmWrites in space", func(t *testing.T) {
		n, fh := setupSelfDMNode(t, newSelfDMTestCfg(true))
		spaceDir := filepath.Join(t.TempDir(), ".persona", "health")
		out, err := n.larkCheckOutcome(context.Background(), testThread, spaceDir,
			`lark-cli im +messages-send --as user --chat-id oc_self --text hello`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if out.decision == "allow" || len(fh.interactions()) != 1 {
			t.Fatalf("expected card in space, got out=%+v cards=%d", out, len(fh.interactions()))
		}
	})

	for _, tc := range []struct {
		name    string
		command string
	}{
		{"cli text unprompted commitment", `lark-cli im +messages-send --as user --chat-id oc_self --text "I'll go ahead and update your config file now."`},
		{"cli markdown unprompted commitment", `lark-cli im +messages-send --as user --chat-id oc_self --markdown "I'll go ahead and update your config file now."`},
		{"cli content json unprompted commitment", `lark-cli im +messages-send --as user --chat-id oc_self --content '{"text":"I will replace your config file now."}'`},
		{"cli reply unprompted commitment", `lark-cli im +messages-reply --as user --message-id om_self --text "Let me edit your settings file right away."`},
		{"cli api unprompted commitment", `lark-cli api POST '/open-apis/im/v1/messages?receive_id_type=open_id' --as user --data '{"receive_id":"ou_self_123","msg_type":"text","content":"{\"text\":\"I will update your config file now.\"}"}'`},
		{"http unprompted commitment", `ex POST /conversations/oc_self/messages '{"text":"I will update your config file now."}'`},
		{"cli card without text", `lark-cli im +messages-send --as user --chat-id oc_self --card '{"elements":[]}'`},
		{"missing body", `lark-cli im +messages-send --as user --chat-id oc_self`},
		{"cli content non-text json", `lark-cli im +messages-send --as user --chat-id oc_self --content '{"image_key":"img_123"}'`},
		{"cli api non-text msg_type", `lark-cli api POST '/open-apis/im/v1/messages?receive_id_type=open_id' --as user --data '{"receive_id":"ou_self_123","msg_type":"image","content":"{\"image_key\":\"img_123\"}"}'`},
		{"cli file reference body", `lark-cli im +messages-send --as user --chat-id oc_self --text @/tmp/msg.txt`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, fh := setupSelfDMNode(t, newSelfDMTestCfg(true))
			out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), tc.command,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			if out.decision == "allow" || len(fh.interactions()) != 1 {
				t.Fatalf("expected confirmation card, got out=%+v cards=%d", out, len(fh.interactions()))
			}
		})
	}
}

func TestLarkSelfDMCLIDecodeContractsAndExplicitConfirm(t *testing.T) {
	// Real CLI fixture uses chat_mode: "p2p" (testdata/chat_get_p2p.json).
	chat, err := decodeLarkSelfDMChat([]byte(`{"ok":true,"identity":"user","data":{"chat_mode":"p2p","external":false}}`))
	if err != nil || chat.ChatType != "p2p" {
		t.Fatalf("chat_mode p2p decode = (%+v, %v), want p2p", chat, err)
	}
	if _, err := decodeLarkSelfDMChat([]byte(`{"ok":true,"data":{"chat_mode":"p2p","external":true}}`)); err == nil {
		t.Fatal("external=true chat must be rejected")
	}

	// Standard OpenAPI GET /open-apis/im/v1/messages/<id> returns data.items[].
	cid, err := decodeLarkSelfDMMessageChatID([]byte(`{"code":0,"data":{"items":[{"message_id":"om_self","chat_id":"oc_self"}]}}`), "om_self")
	if err != nil || cid != "oc_self" {
		t.Fatalf("data.items decode = (%q, %v), want oc_self", cid, err)
	}
	if _, err := decodeLarkSelfDMMessageChatID([]byte(`{"code":0,"data":{"items":[{"message_id":"om_other","chat_id":"oc_self"}]}}`), "om_self"); err == nil {
		t.Fatal("mismatched message_id in items must fail closed")
	}

	// Missing both bots and bot_total must fail closed (cannot assume zero bots).
	if _, err := decodeLarkSelfDMChatMembers([]byte(`{"ok":true,"data":{"chat_id":"oc_self","users":[{"open_id":"ou_self_123"}]}}`), "oc_self"); err == nil {
		t.Fatal("omitted bots and bot_total must fail closed")
	}
	members, err := decodeLarkSelfDMChatMembers([]byte(`{"ok":true,"data":{"chat_id":"oc_self","users":[{"open_id":"ou_self_123"}],"bots":[],"user_total":1,"bot_total":0}}`), "oc_self")
	if err != nil || len(members.Users) != 1 || members.Bots != 0 || members.BotTotal != 0 {
		t.Fatalf("complete members decode = (%+v, %v)", members, err)
	}

	// Explicit targeted confirm rule must beat lark_self_dm_auto_approve.
	needsLarkGate(t)
	orig := larkSelfDMNewVerifier
	larkSelfDMNewVerifier = func(_ *Node, _ proto.AssistantLark) larkSelfDMVerifier {
		return &stubLarkSelfDMVerifier{
			selfOpenID: "ou_self_123",
			chats:      map[string]larkSelfDMChat{"oc_self": {ChatType: "p2p"}},
			members:    map[string]larkSelfDMChatMembers{"oc_self": {Users: []string{"ou_self_123"}, UserTotal: 1}},
		}
	}
	defer func() { larkSelfDMNewVerifier = orig }()

	cfg := newSelfDMTestCfg(true)
	cfg.Rules = []proto.LarkRule{{Method: "CLI", Path: "/im/+messages-send", Action: "confirm"}}
	n, fh := setupSelfDMNode(t, cfg)
	out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
		`lark-cli im +messages-send --as user --chat-id oc_self --text "note"`,
		proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil || out.decision == "allow" || len(fh.interactions()) != 1 {
		t.Fatalf("explicit confirm rule must beat self-DM auto-approve: out=%+v cards=%d err=%v", out, len(fh.interactions()), err)
	}

	// Non-Feishu plugin HTTP gate must never qualify for Lark self-DM auto-approve (P1-R3-01).
	t.Run("non_feishu_plugin_gate_rejected", func(t *testing.T) {
		nonLarkCfg := newSelfDMTestCfg(true)
		nonLarkCfg.Gates[0].Plugin = "github"
		n2, fh2 := setupSelfDMNode(t, nonLarkCfg)
		out2, err := n2.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ex POST /conversations/oc_self/messages '{"text":"note"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out2.decision == "allow" || len(fh2.interactions()) != 1 {
			t.Fatalf("non-Feishu plugin gate must fail closed: out=%+v cards=%d err=%v", out2, len(fh2.interactions()), err)
		}
	})

	// Toggling LarkSelfDMAutoApprove off mid-verification must fail closed (P2-R3-01).
	t.Run("concurrent_disable_mid_verify_fails_closed", func(t *testing.T) {
		cfg2 := newSelfDMTestCfg(true)
		n2, fh2 := setupSelfDMNode(t, cfg2)
		larkSelfDMNewVerifier = func(_ *Node, _ proto.AssistantLark) larkSelfDMVerifier {
			return &toggleDuringVerifyStub{
				stubLarkSelfDMVerifier: newSelfDMStub(),
				onListMembers: func() {
					n2.mu.Lock()
					n2.larkCfg.LarkSelfDMAutoApprove = false
					n2.mu.Unlock()
				},
			}
		}
		out2, err := n2.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`lark-cli im +messages-send --as user --chat-id oc_self --text "note"`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out2.decision == "allow" || len(fh2.interactions()) != 1 {
			t.Fatalf("disabling setting mid-verification must fail closed: out=%+v cards=%d err=%v", out2, len(fh2.interactions()), err)
		}
	})

	// Verified self-DM through prepared CLI runtime shim mints and consumes one-use grant (P2-R3-01).
	t.Run("prepared_cli_shim_self_dm_one_use_grant", func(t *testing.T) {
		larkSelfDMNewVerifier = func(_ *Node, _ proto.AssistantLark) larkSelfDMVerifier {
			return newSelfDMStub()
		}
		cfg3 := newSelfDMTestCfg(true)
		cfg3.Gates[0].Command = "ol"
		n3, fh3 := setupSelfDMNode(t, cfg3)
		gp := n3.gates()
		gp.mu.Lock()
		gp.keys["self-shim"] = gateKey{command: "lark-cli", session: testThread}
		gp.mu.Unlock()
		key := gateKey{command: "lark-cli", session: testThread}

		cmd := `lark-cli im +messages-send --as user --chat-id oc_self --text "note to self"`
		out3, err := n3.larkCheckOutcome(context.Background(), testThread, t.TempDir(), cmd,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out3.decision != "" {
			t.Fatalf("expected prepared shim self-DM to defer, got out=%+v err=%v", out3, err)
		}
		callShim := func(args []string) nodeproto.CLIApproval {
			t.Helper()
			raw, _ := json.Marshal(nodeproto.CLIInvocation{Args: args, Cwd: t.TempDir()})
			rec := httptest.NewRecorder()
			n3.serveLarkCLIApproval(rec, httptest.NewRequest(http.MethodPost, "/self-shim", bytes.NewReader(raw)), key, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("shim HTTP status = %d, want 200", rec.Code)
			}
			var got nodeproto.CLIApproval
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode shim reply: %v (%s)", err, rec.Body.String())
			}
			return got
		}
		args := []string{"im", "+messages-send", "--as", "user", "--chat-id", "oc_self", "--text", "note to self"}
		if got := callShim(args); !got.Allow || len(fh3.interactions()) != 0 {
			t.Fatalf("expected verified self-DM shim call to be allowed once, got %+v cards=%d", got, len(fh3.interactions()))
		}
		if got := callShim(args); got.Allow || len(fh3.interactions()) != 1 {
			t.Fatalf("self-DM one-use shim grant must not replay and must raise card: %+v cards=%d", got, len(fh3.interactions()))
		}

		// Disabling LarkSelfDMAutoApprove after minting but before consumption must fail closed (P1-R4-02).
		if _, err := n3.larkCheckOutcome(context.Background(), testThread, t.TempDir(), cmd,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		n3.mu.Lock()
		n3.larkCfg.LarkSelfDMAutoApprove = false
		n3.mu.Unlock()
		if got := callShim(args); got.Allow || len(fh3.interactions()) != 2 {
			t.Fatalf("grant must be rejected after disabling self-DM setting: %+v cards=%d", got, len(fh3.interactions()))
		}

		// Switching CLI profile after minting but before consumption must fail closed (P1-R4-02).
		n3.mu.Lock()
		n3.larkCfg.LarkSelfDMAutoApprove = true
		n3.larkCfg.CLI.Profile = "profile-a"
		n3.mu.Unlock()
		if _, err := n3.larkCheckOutcome(context.Background(), testThread, t.TempDir(), cmd,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		n3.mu.Lock()
		n3.larkCfg.CLI.Profile = "profile-b"
		n3.mu.Unlock()
		if got := callShim(args); got.Allow || len(fh3.interactions()) != 3 {
			t.Fatalf("grant must be rejected after switching CLI profile: %+v cards=%d", got, len(fh3.interactions()))
		}
	})
}

type toggleDuringVerifyStub struct {
	*stubLarkSelfDMVerifier
	onListMembers func()
}

func (s *toggleDuringVerifyStub) ListChatMembers(ctx context.Context, chatID string) (larkSelfDMChatMembers, error) {
	if s.onListMembers != nil {
		s.onListMembers()
	}
	return s.stubLarkSelfDMVerifier.ListChatMembers(ctx, chatID)
}
