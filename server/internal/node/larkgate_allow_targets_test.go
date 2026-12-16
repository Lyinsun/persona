package node

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func setupAllowTargetsNode(t *testing.T, policy proto.CommandGatePolicy, connectorTargets *proto.FeishuAllowTargets) (*Node, *fakeHub) {
	t.Helper()
	cfg := olCfg()
	cfg.Policy = policy
	cfg.ConnectorFeishuAllowTargets = connectorTargets
	cfg.CLI = &proto.LarkCLI{Bin: "/nonexistent/lark-cli"}
	n, fh := readCardBypassNode(t, cfg)
	n.larkRisks = map[string]string{
		"\x00im +messages-send":  "write",
		"\x00im +messages-reply": "write",
		"\x00im +chat-create":    "write",
		"\x00im messages delete": "high-risk-write",
		"\x00docs +update":       "write",
		"\x00docs +create":       "write",
		"\x00drive +delete":      "high-risk-write",
	}
	n.persistModes(testThread, proto.ModeDefault, "")
	return n, fh
}

func TestFeishuAllowTargetsDefaultOffRequiresCard(t *testing.T) {
	needsLarkGate(t)
	n, fh := setupAllowTargetsNode(t, proto.CommandGatePolicy{}, nil)
	out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
		`ex POST /conversations/7704735334747082004/messages '{"text":"hello"}'`,
		proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if out.decision != "deny" || len(fh.interactions()) != 1 {
		t.Fatalf("default off must raise confirmation card: out=%+v cards=%d", out, len(fh.interactions()))
	}
}

func TestFeishuAllowTargetsAllowsConfiguredTargetsAndDocs(t *testing.T) {
	needsLarkGate(t)
	targets := &proto.FeishuAllowTargets{
		ConversationIDs: []proto.FeishuTargetID{"7704735334747082004", "oc_evolution"},
		OpenIDs:         []proto.FeishuTargetID{"ou_owner_self"},
		BotIDs:          []proto.FeishuTargetID{"cli_bot_helper", "7700000000000000001"},
		AllowDocsWrite:  true,
	}
	cases := []struct {
		name    string
		command string
	}{
		{"ol numeric group", `ex POST /conversations/7704735334747082004/messages '{"text":"status update"}'`},
		{"ol numeric group with single-quoted dollar", `ex POST /conversations/7704735334747082004/messages '{"text":"cost is $5"}'`},
		{"ol group reply with path chat_id", `ex POST /conversations/7704735334747082004/messages/om_123/replies '{"text":"ack"}'`},
		{"ol bot conversation", `ex POST /conversations/7700000000000000001/messages '{"text":"ping bot"}'`},
		{"ol piped to jq", `ex POST /conversations/7704735334747082004/messages '{"text":"ok"}' | jq .`},
		{"cli chat_id", `lark-cli im +messages-send --chat-id oc_evolution --text "hello group"`},
		{"cli open_id", `lark-cli im +messages-send --open-id ou_owner_self --text "note to self"`},
		{"cli bot_id", `lark-cli im +messages-send --bot-id cli_bot_helper --text "ping"`},
		{"cli api chat_id", `lark-cli api POST '/open-apis/im/v1/messages?receive_id_type=chat_id' --data '{"receive_id":"oc_evolution","msg_type":"text","content":"{\"text\":\"hi\"}"}'`},
		{"cli docs update", `lark-cli docs +update --doc-id doc_123 --markdown "# title"`},
		{"ol docs patch", `ex PATCH /docs/doc_123 '{"title":"updated"}'`},
	}
	for _, tc := range cases {
		t.Run("command_gate/"+tc.name, func(t *testing.T) {
			n, fh := setupAllowTargetsNode(t, proto.CommandGatePolicy{FeishuAllowTargets: targets}, nil)
			out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), tc.command,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			if out.decision != "allow" || len(fh.interactions()) != 0 {
				t.Fatalf("expected allow without card for %q, got out=%+v cards=%d", tc.command, out, len(fh.interactions()))
			}
		})
	}
	// Also verify targets arriving from connector_gate work identically.
	t.Run("connector_gate_targets", func(t *testing.T) {
		n, fh := setupAllowTargetsNode(t, proto.CommandGatePolicy{}, targets)
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ex POST /conversations/7704735334747082004/messages '{"text":"via connector_gate"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if out.decision != "allow" || len(fh.interactions()) != 0 {
			t.Fatalf("expected connector_gate targets allow, got out=%+v cards=%d", out, len(fh.interactions()))
		}
	})
}

func TestFeishuAllowTargetsFailClosedSecurityInvariants(t *testing.T) {
	needsLarkGate(t)
	targets := &proto.FeishuAllowTargets{
		ConversationIDs: []proto.FeishuTargetID{"7704735334747082004", "oc_evolution"},
		OpenIDs:         []proto.FeishuTargetID{"ou_owner_self"},
		BotIDs:          []proto.FeishuTargetID{"cli_bot_helper"},
		AllowDocsWrite:  true,
	}

	blocked := []struct {
		name    string
		command string
	}{
		{"stranger group", `ex POST /conversations/9999999999999/messages '{"text":"hi"}'`},
		{"stranger DM open_id", `lark-cli im +messages-send --open-id ou_stranger --text "hi"`},
		{"variable expansion in path", `FID=7704735334747082004; ex POST /conversations/$FID/messages '{"text":"hi"}'`},
		{"variable expansion in cli target", `lark-cli im +messages-send --chat-id "$FID" --text "hi"`},
		{"cmd substitution in target", `ex POST /conversations/$(cat /tmp/id)/messages '{"text":"hi"}'`},
		{"cmd substitution in cli text", `lark-cli im +messages-send --chat-id oc_evolution --text "$(whoami)"`},
		{"multi-target mixed one bad", `ex POST /conversations/7704735334747082004/messages '{"text":"a"}' && ex POST /conversations/9999999999999/messages '{"text":"b"}'`},
		{"conflicting body target", `ex POST /conversations/7704735334747082004/messages '{"text":"a","conversation_id":"9999999999999"}'`},
		{"two cli target flags", `lark-cli im +messages-send --chat-id oc_evolution --open-id ou_stranger --text "hi"`},
		{"reply without conversation_id", `ex POST /messages/om_123/replies '{"text":"ack"}'`},
		{"cli reply without chat proof", `lark-cli im +messages-reply --message-id om_123 --text "ack"`},
		{"create group chat", `lark-cli im +chat-create --name "new group"`},
		{"ol create conversation", `ex POST /conversations '{"name":"new group"}'`},
		{"delete message", `ex DELETE /conversations/7704735334747082004/messages/om_1`},
		{"cli delete message", `lark-cli im messages delete --message-id om_1`},
		{"drive delete despite allow_docs_write", `lark-cli drive +delete --file-token f_123`},
		{"doc permission mutation despite allow_docs_write", `ex POST /drive/f_123/permissions '{"public":true}'`},
		{"doc DELETE despite allow_docs_write", `ex DELETE /docs/doc_123`},
	}
	for _, tc := range blocked {
		t.Run(tc.name, func(t *testing.T) {
			n, fh := setupAllowTargetsNode(t, proto.CommandGatePolicy{FeishuAllowTargets: targets}, nil)
			out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), tc.command,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			if out.decision == "allow" || len(fh.interactions()) == 0 && out.decision != "deny" {
				t.Fatalf("case %q must fail closed (never allow), got out=%+v cards=%d", tc.name, out, len(fh.interactions()))
			}
		})
	}

	// Docs write stays behind confirmation when allow_docs_write is false.
	t.Run("docs_write_disabled_by_default", func(t *testing.T) {
		noDocs := &proto.FeishuAllowTargets{ConversationIDs: []proto.FeishuTargetID{"7704735334747082004"}, AllowDocsWrite: false}
		n, fh := setupAllowTargetsNode(t, proto.CommandGatePolicy{FeishuAllowTargets: noDocs}, nil)
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`lark-cli docs +update --doc-id doc_123 --markdown "# hi"`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if out.decision == "allow" || len(fh.interactions()) != 1 {
			t.Fatalf("docs write must ask when allow_docs_write=false: out=%+v cards=%d", out, len(fh.interactions()))
		}
	})

	// Explicit deny rule always wins over feishu_allow_targets.
	t.Run("explicit_deny_wins", func(t *testing.T) {
		n, fh := setupAllowTargetsNode(t, proto.CommandGatePolicy{FeishuAllowTargets: targets}, nil)
		n.larkCfg.Gates[0].Rules = append([]proto.LarkRule{{
			Method: "POST",
			Path:   "/conversations/7704735334747082004/messages",
			Action: "deny",
		}}, n.larkCfg.Gates[0].Rules...)
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ex POST /conversations/7704735334747082004/messages '{"text":"blocked"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if out.decision != "deny" || len(fh.interactions()) != 0 {
			t.Fatalf("explicit deny must win with 0 cards: out=%+v cards=%d", out, len(fh.interactions()))
		}
	})

	// Space and Inbox boundaries always stay enforced.
	t.Run("space_stays_strict", func(t *testing.T) {
		n, fh := setupAllowTargetsNode(t, proto.CommandGatePolicy{FeishuAllowTargets: targets}, nil)
		spaceDir := filepath.Join(t.TempDir(), ".persona", "health")
		out, err := n.larkCheckOutcome(context.Background(), testThread, spaceDir,
			`ex POST /conversations/7704735334747082004/messages '{"text":"from space"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if out.decision == "allow" || len(fh.interactions()) != 1 {
			t.Fatalf("space must confirm: out=%+v cards=%d", out, len(fh.interactions()))
		}
	})
}
