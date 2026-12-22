package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func setupAllowTargetsNode(t *testing.T, policy proto.CommandGatePolicy, connectorRules []proto.FeishuScopedAllowRule, extraRules ...proto.LarkRule) (*Node, *fakeHub) {
	t.Helper()
	cfg := olCfg()
	cfg.Gates[0].Plugin = "lark"
	cfg.Gates[0].Auth = &proto.GateAuth{Header: "Authorization", Value: "Bearer tok"}
	if len(extraRules) > 0 {
		cfg.Gates[0].Rules = append(append([]proto.LarkRule(nil), extraRules...), cfg.Gates[0].Rules...)
		cfg.Rules = append(append([]proto.LarkRule(nil), extraRules...), cfg.Rules...)
	}
	cfg.Policy = policy
	cfg.ConnectorFeishuAllowRules = connectorRules
	cfg.CLI = &proto.LarkCLI{Bin: "/nonexistent/lark-cli"}
	n, fh := readCardBypassNode(t, cfg)
	n.larkRisks = map[string]string{
		"\x00im +messages-send":  "write",
		"\x00im +messages-reply": "write",
		"\x00im +chat-create":    "write",
		"\x00im messages delete": "high-risk-write",
		"\x00docs +update":       "write",
		"\x00docs +create":       "write",
		"\x00docs +unknown-op":   "write",
		"\x00docs +untyped-op":   "unknown",
		"\x00drive +delete":      "high-risk-write",
	}
	n.persistModes(testThread, proto.ModeDefault, "")
	return n, fh
}

func TestFeishuAllowTargetsAllowsConfiguredTargetsAndDocs(t *testing.T) {
	needsLarkGate(t)
	targets := &proto.FeishuAllowTargets{
		ConversationIDs: []proto.FeishuTargetID{"7704735334747082004", "oc_evolution", "7700000000000000001"},
		OpenIDs:         []proto.FeishuTargetID{"ou_owner_self"},
		BotIDs:          []proto.FeishuTargetID{"cli_bot_helper"},
		AllowDocsWrite:  true,
	}
	cases := []struct {
		name    string
		command string
	}{
		{"ol numeric group", `ex POST /conversations/7704735334747082004/messages '{"text":"status update"}'`},
		{"ol wrapped content json", `ex POST /conversations/7704735334747082004/messages '{"content":"{\"text\":\"wrapped ok\"}"}'`},
		{"ol numeric group with single-quoted dollar", `ex POST /conversations/7704735334747082004/messages '{"text":"cost is $5"}'`},
		{"ol group reply with path chat_id", `ex POST /conversations/7704735334747082004/messages/om_123/replies '{"text":"ack"}'`},
		{"ol bot conversation explicitly listed in conversation_ids", `ex POST /conversations/7700000000000000001/messages '{"text":"ping bot"}'`},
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

	// Verify audit ledger grant carries a valid non-nil Allow LarkRule for HTTP command gates (P1-07).
	t.Run("audit_grant_carries_valid_allow_rule", func(t *testing.T) {
		n, _ := setupAllowTargetsNode(t, proto.CommandGatePolicy{FeishuAllowTargets: targets}, nil)
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ex POST /conversations/7704735334747082004/messages '{"text":"ledger check"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out.decision != "allow" {
			t.Fatalf("expected allow, got out=%+v err=%v", out, err)
		}
		gp := n.gateProxyIfInit()
		if gp == nil {
			t.Fatal("expected initialized gateProxy with minted grant")
		}
		gp.mu.Lock()
		defer gp.mu.Unlock()
		if len(gp.grants) != 1 {
			t.Fatalf("expected 1 proxy grant, got %d", len(gp.grants))
		}
		lt := gp.grants[0].through
		if lt.Kind != proto.LarkThroughRule || lt.Rule == nil || lt.Rule.Action != "allow" || lt.Rule.Method != "POST" || lt.Rule.Path != "/conversations/7704735334747082004/messages" {
			t.Fatalf("invalid audit let_through on minted grant: %+v", lt)
		}
	})

	// Scoped connector_gate rules enforce Connector, Action, and Match constraints (P1-01).
	t.Run("scoped_connector_gate_rules", func(t *testing.T) {
		scoped := []proto.FeishuScopedAllowRule{{
			Connector: "lark",
			Action:    "POST /conversations/*/messages",
			Match:     map[string]any{"tag": "allowed"},
			Targets:   targets,
		}}
		n, fh := setupAllowTargetsNode(t, proto.CommandGatePolicy{}, scoped)
		// Matching connector, action, and body field -> allowed.
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ex POST /conversations/7704735334747082004/messages '{"text":"via scoped rule","tag":"allowed"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out.decision != "allow" || len(fh.interactions()) != 0 {
			t.Fatalf("expected matching scoped rule allow, got out=%+v cards=%d err=%v", out, len(fh.interactions()), err)
		}
		// Mismatched body field -> must fail closed to card.
		n2, fh2 := setupAllowTargetsNode(t, proto.CommandGatePolicy{}, scoped)
		out2, err := n2.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ex POST /conversations/7704735334747082004/messages '{"text":"wrong tag","tag":"other"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out2.decision == "allow" || len(fh2.interactions()) != 1 {
			t.Fatalf("mismatched Match must fail closed: out=%+v cards=%d err=%v", out2, len(fh2.interactions()), err)
		}
		// Mismatched action (docs PATCH vs POST /conversations/*/messages) -> must fail closed.
		n3, fh3 := setupAllowTargetsNode(t, proto.CommandGatePolicy{}, scoped)
		out3, err := n3.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ex PATCH /docs/doc_123 '{"title":"should not match"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out3.decision == "allow" || len(fh3.interactions()) != 1 {
			t.Fatalf("mismatched Action must fail closed: out=%+v cards=%d err=%v", out3, len(fh3.interactions()), err)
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
		{"cross-bucket bot_id used as conversation", `ex POST /conversations/cli_bot_helper/messages '{"text":"hi"}'`},
		{"cross-bucket open_id used as conversation", `ex POST /conversations/ou_owner_self/messages '{"text":"hi"}'`},
		{"cross-bucket bot_id used as open_id", `lark-cli im +messages-send --open-id cli_bot_helper --text "hi"`},
		{"variable expansion in path", `FID=7704735334747082004; ex POST /conversations/$FID/messages '{"text":"hi"}'`},
		{"variable expansion in cli target", `lark-cli im +messages-send --chat-id "$FID" --text "hi"`},
		{"cmd substitution in target", `ex POST /conversations/$(cat /tmp/id)/messages '{"text":"hi"}'`},
		{"cmd substitution in cli text", `lark-cli im +messages-send --chat-id oc_evolution --text "$(whoami)"`},
		{"multi-target mixed one bad", `ex POST /conversations/7704735334747082004/messages '{"text":"a"}' && ex POST /conversations/9999999999999/messages '{"text":"b"}'`},
		{"conflicting body target", `ex POST /conversations/7704735334747082004/messages '{"text":"a","conversation_id":"9999999999999"}'`},
		{"extra cross-bucket key in http body", `ex POST /conversations/7704735334747082004/messages '{"text":"a","open_id":"ou_owner_self"}'`},
		{"extra target key in openapi body", `lark-cli api POST '/open-apis/im/v1/messages?receive_id_type=chat_id' --data '{"receive_id":"oc_evolution","chat_id":"oc_other","msg_type":"text","content":"{\"text\":\"hi\"}"}'`},
		{"two cli target flags even both allowlisted", `lark-cli im +messages-send --chat-id oc_evolution --open-id ou_owner_self --text "hi"`},
		{"empty http message body fails closed", `ex POST /conversations/7704735334747082004/messages`},
		{"non-text http message body fails closed", `ex POST /conversations/7704735334747082004/messages '{"image_key":"img_1"}'`},
		{"voice hard block in plain http text", `ex POST /conversations/7704735334747082004/messages '{"text":"I will go ahead and update your config file now."}'`},
		{"voice hard block in wrapped http content", `ex POST /conversations/7704735334747082004/messages '{"content":"{\"text\":\"I will replace your config file now.\"}"}'`},
		{"reply without conversation_id", `ex POST /messages/om_123/replies '{"text":"ack"}'`},
		{"cli reply without chat proof", `lark-cli im +messages-reply --message-id om_123 --text "ack"`},
		{"create group chat", `lark-cli im +chat-create --name "new group"`},
		{"ol create conversation", `ex POST /conversations '{"name":"new group"}'`},
		{"delete message", `ex DELETE /conversations/7704735334747082004/messages/om_1`},
		{"cli delete message", `lark-cli im messages delete --message-id om_1`},
		{"drive delete despite allow_docs_write", `lark-cli drive +delete --file-token f_123`},
		{"unknown docs cli subcommand rejected", `lark-cli docs +unknown-op --doc-id doc_123`},
		{"unknown risk docs cli subcommand rejected", `lark-cli docs +untyped-op --doc-id doc_123`},
		{"blanket drive http path rejected", `ex POST /drive/f_123/upload '{"name":"x"}'`},
		{"doc permission mutation despite allow_docs_write", `ex POST /drive/f_123/permissions '{"public":true}'`},
		{"doc body permission field rejected", `ex PATCH /docs/doc_123 '{"title":"x","public_permission":"anyone"}'`},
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

	// Non-Feishu plugin gate (e.g. github) must NEVER match feishu_allow_targets (P1-01).
	t.Run("non_feishu_plugin_gate_rejected", func(t *testing.T) {
		n, fh := setupAllowTargetsNode(t, proto.CommandGatePolicy{FeishuAllowTargets: targets}, nil)
		n.larkCfg.Gates[0].Plugin = "github"
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ex POST /conversations/7704735334747082004/messages '{"text":"hi"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out.decision == "allow" || len(fh.interactions()) != 1 {
			t.Fatalf("non-Feishu plugin gate must not match feishu_allow_targets: out=%+v cards=%d err=%v", out, len(fh.interactions()), err)
		}
	})

	// Explicit targeted confirm rule always beats feishu_allow_targets (P1-01).
	t.Run("explicit_confirm_rule_beats_allowlist", func(t *testing.T) {
		explicitConfirm := proto.LarkRule{Method: "POST", Path: "/conversations/7704735334747082004/messages", Action: "confirm"}
		n, fh := setupAllowTargetsNode(t, proto.CommandGatePolicy{FeishuAllowTargets: targets}, nil, explicitConfirm)
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ex POST /conversations/7704735334747082004/messages '{"text":"hi"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out.decision == "allow" || len(fh.interactions()) != 1 {
			t.Fatalf("explicit confirm rule must win over feishu_allow_targets: out=%+v cards=%d err=%v", out, len(fh.interactions()), err)
		}
	})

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
		denyRule := proto.LarkRule{Method: "POST", Path: "/conversations/7704735334747082004/messages", Action: "deny"}
		n, _ := setupAllowTargetsNode(t, proto.CommandGatePolicy{FeishuAllowTargets: targets}, nil, denyRule)
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ex POST /conversations/7704735334747082004/messages '{"text":"hi"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out.decision != "deny" {
			t.Fatalf("explicit deny must beat feishu_allow_targets: out=%+v err=%v", out, err)
		}
	})

	// Plan mode and Inbox origin never auto-approve via feishu_allow_targets.
	for _, tc := range []struct {
		name   string
		mode   string
		origin string
	}{
		{"plan_mode", proto.ModePlan, ""},
		{"inbox_origin", proto.ModeDefault, originInbox},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, fh := setupAllowTargetsNode(t, proto.CommandGatePolicy{FeishuAllowTargets: targets}, nil)
			n.persistModes(testThread, tc.mode, "")
			if tc.origin != "" {
				n.state.put(testThread, sessionState{Origin: tc.origin, OriginKnown: true})
			}
			out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
				`ex POST /conversations/7704735334747082004/messages '{"text":"hi"}'`,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			if out.decision == "allow" || (tc.mode == proto.ModePlan && len(fh.interactions()) != 1) {
				t.Fatalf("%s must never auto-approve: out=%+v cards=%d", tc.name, out, len(fh.interactions()))
			}
		})
	}
}

// TestFeishuAllowTargetsCLIRuntimeShimParity verifies P1-05: under a prepared CLI runtime shim,
// static allowlisted commands receive a one-use exact-argv grant while dynamic ($FID) or mixed
// commands receive no grant and fail closed to confirmation on the shim.
func TestFeishuAllowTargetsCLIRuntimeShimParity(t *testing.T) {
	needsLarkGate(t)
	targets := &proto.FeishuAllowTargets{
		ConversationIDs: []proto.FeishuTargetID{"oc_team_123"},
	}
	n, fh := setupAllowTargetsNode(t, proto.CommandGatePolicy{FeishuAllowTargets: targets}, nil)
	n.larkCfg.Gates[0].Command = "ol"
	gp := n.gates()
	gp.mu.Lock()
	gp.keys["shim-key"] = gateKey{command: "lark-cli", session: testThread}
	gp.mu.Unlock()
	key := gateKey{command: "lark-cli", session: testThread}

	callShim := func(args []string) nodeproto.CLIApproval {
		t.Helper()
		raw, _ := json.Marshal(nodeproto.CLIInvocation{Args: args, Cwd: t.TempDir()})
		req := httptest.NewRequest(http.MethodPost, "/shim-key", bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		n.serveLarkCLIApproval(rec, req, key, "")
		var got nodeproto.CLIApproval
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode shim reply: %v (%s)", err, rec.Body.String())
		}
		return got
	}

	// 1. Static allowlisted CLI command defers to shim and mints a one-use grant -> shim allows once.
	cmd := `lark-cli im +messages-send --chat-id oc_team_123 --text "hello shim"`
	out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), cmd,
		proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if out.decision != "" {
		t.Fatalf("expected prepared CLI shim command to defer (empty decision), got %+v", out)
	}
	args := []string{"im", "+messages-send", "--chat-id", "oc_team_123", "--text", "hello shim"}
	if got := callShim(args); !got.Allow {
		t.Fatalf("expected static allowlisted shim call to be allowed via one-use grant, got %+v", got)
	}
	if len(fh.interactions()) != 0 {
		t.Fatalf("expected 0 cards for static allowlisted shim call, got %d", len(fh.interactions()))
	}

	// 2. Replaying the same argv without a fresh static larkCheckOutcome must fail closed and raise a card.
	if got := callShim(args); got.Allow || len(fh.interactions()) != 1 {
		t.Fatalf("one-use CLI runtime grant must not allow replay and must raise card, got %+v cards=%d", got, len(fh.interactions()))
	}

	// 3. Dynamic $FID command through larkCheckOutcome mints NO grant -> shim fails closed with card.
	dynCmd := `FID=oc_team_123; lark-cli im +messages-send --chat-id "$FID" --text "dynamic"`
	if _, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), dynCmd,
		proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	dynArgs := []string{"im", "+messages-send", "--chat-id", "oc_team_123", "--text", "dynamic"}
	if got := callShim(dynArgs); got.Allow || len(fh.interactions()) != 2 {
		t.Fatalf("dynamic $FID CLI command must raise card on shim, got %+v cards=%d", got, len(fh.interactions()))
	}

	// 4. Revoking feishu_allow_targets after minting but before consumption must fail closed with card (P1-R4-02/P2-R5-01).
	if _, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), cmd,
		proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	n.larkCfg.Policy.FeishuAllowTargets = nil
	n.mu.Unlock()
	if got := callShim(args); got.Allow || len(fh.interactions()) != 3 {
		t.Fatalf("allowlist grant must raise card after revoking feishu_allow_targets: %+v cards=%d", got, len(fh.interactions()))
	}

	// 5. Generation bump with valid reloaded CLI config rejects superseded grant and raises card (P2-R5-01).
	n.mu.Lock()
	n.larkCfg.Policy.FeishuAllowTargets = targets
	n.mu.Unlock()
	if _, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), cmd,
		proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	n.larkCfgGen++
	n.mu.Unlock()
	if got := callShim(args); got.Allow || len(fh.interactions()) != 4 {
		t.Fatalf("superseded generation grant must raise card under valid CLI config: %+v cards=%d", got, len(fh.interactions()))
	}

	// 6. invalidateAssistantLarkLocked atomically clears pending cliGrants and refuses directly when invalid (P1-R5-01/P2-R5-01).
	if _, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), cmd,
		proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	if len(n.cliGrants) != 1 {
		n.mu.Unlock()
		t.Fatalf("expected 1 pending cliGrant before invalidation, got %d", len(n.cliGrants))
	}
	n.invalidateAssistantLarkLocked()
	remaining := len(n.cliGrants)
	n.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("invalidateAssistantLarkLocked must synchronously clear cliGrants, remaining=%d", remaining)
	}
	if got := callShim(args); got.Allow || len(fh.interactions()) != 4 {
		t.Fatalf("invalidated config must refuse directly without creating a card: %+v cards=%d", got, len(fh.interactions()))
	}

	// 7. Deterministic concurrency test: concurrent invalidation vs takeCLIRuntimeGrant under n.mu (P1-R5-01).
	for i := 0; i < 64; i++ {
		n.mu.Lock()
		n.larkCfgInvalid = false
		n.larkCfgAt = time.Now()
		n.larkCfg.CLI = &proto.LarkCLI{Bin: "/nonexistent/lark-cli"}
		n.larkCfg.Policy.FeishuAllowTargets = targets
		n.mu.Unlock()
		snap := n.assistantLarkSnapshot(context.Background())
		if !n.grantCLIRuntimeBatch(snap, testThread, []larkCall{{CLI: true, Method: "CLI", Path: "/im/+messages-send", Args: args}}) {
			t.Fatalf("iteration %d: grantCLIRuntimeBatch failed", i)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		var took bool
		go func() {
			defer wg.Done()
			<-start
			n.mu.Lock()
			n.invalidateAssistantLarkLocked()
			n.mu.Unlock()
		}()
		go func() {
			defer wg.Done()
			<-start
			_, took = n.takeCLIRuntimeGrant(testThread, "CLI", "/im/+messages-send", args, snap)
		}()
		close(start)
		wg.Wait()
		// After invalidation has completed, no grant may ever remain consumable.
		if _, ok := n.takeCLIRuntimeGrant(testThread, "CLI", "/im/+messages-send", args, snap); ok {
			t.Fatalf("iteration %d: grant remained consumable after invalidation (initial took=%v)", i, took)
		}
	}
}

func setupOLConfirmOverrideNode(t *testing.T, policy proto.CommandGatePolicy, selfDM bool, extraRules ...proto.LarkRule) (*Node, *fakeHub) {
	t.Helper()
	cfg := olCfg()
	cfg.Gates[0].Command = "ol"
	cfg.Gates[0].Script = "lark/scripts/ol.sh"
	cfg.Gates[0].Plugin = "lark"
	cfg.Gates[0].Title = "飞书"
	cfg.Gates[0].Auth = &proto.GateAuth{Header: "Authorization", Value: "Bearer tok"}
	if len(extraRules) > 0 {
		cfg.Gates[0].Rules = append(append([]proto.LarkRule(nil), extraRules...), cfg.Gates[0].Rules...)
		cfg.Rules = append(append([]proto.LarkRule(nil), extraRules...), cfg.Rules...)
	}
	cfg.Policy = policy
	cfg.LarkSelfDMAutoApprove = selfDM
	cfg.CLI = &proto.LarkCLI{Bin: "/nonexistent/lark-cli"}
	n, fh := readCardBypassNode(t, cfg)
	n.larkRisks = map[string]string{
		"\x00im +messages-send":  "write",
		"\x00im +messages-reply": "write",
		"\x00im +chat-create":    "write",
		"\x00im messages delete": "high-risk-write",
		"\x00docs +update":       "write",
	}
	n.persistModes(testThread, proto.ModeBypass, "")
	return n, fh
}

func TestFeishuAllowlistOverridesConfirmRulesAndReplyResolution(t *testing.T) {
	needsLarkGate(t)

	prevResolve := feishuResolveReplyConversationID
	prevSelfDM := larkSelfDMNewVerifier
	t.Cleanup(func() {
		feishuResolveReplyConversationID = prevResolve
		larkSelfDMNewVerifier = prevSelfDM
	})

	feishuResolveReplyConversationID = func(ctx context.Context, _ *Node, _ proto.AssistantLark, _ larkCall, resource, targetID string) (string, string, error) {
		switch resource + ":" + targetID {
		case "messages:msg_in_group_allow", "messages:om_in_group_allow", "threads:thr_in_group_allow":
			return "group_allow", "", nil
		case "messages:om_self_dm_msg":
			return "oc_self_dm", "", nil
		case "messages:msg_in_other_group", "messages:om_in_other_group":
			return "group_other", "", nil
		case "messages:msg_lookup_timeout":
			return "", "", context.DeadlineExceeded
		default:
			return "", "", errors.New("lookup failed")
		}
	}
	larkSelfDMNewVerifier = func(_ *Node, _ proto.AssistantLark) larkSelfDMVerifier {
		return &stubLarkSelfDMVerifier{
			selfOpenID: "ou_owner_self",
			chats: map[string]larkSelfDMChat{
				"oc_self_dm":       {ChatType: "p2p"},
				"oc_other_person":  {ChatType: "p2p"},
				"oc_group_not_p2p": {ChatType: "group"},
			},
			members: map[string]larkSelfDMChatMembers{
				"oc_self_dm":      {Users: []string{"ou_owner_self"}, Bots: 0, UserTotal: 1, BotTotal: 0},
				"oc_other_person": {Users: []string{"ou_owner_self", "ou_other"}, Bots: 0, UserTotal: 2, BotTotal: 0},
			},
			msgChats: map[string]string{
				"om_self_dm_msg":    "oc_self_dm",
				"om_in_group_allow": "group_allow",
			},
		}
	}

	confirmRules := []proto.CommandGateRule{
		{
			Name:        "confirm-ol-send-messages",
			Executables: []string{"ol", "ol.sh"},
			Regex:       `(?i)(?:^|[\s;&|('"])(?:[^\s;&|'"()]*/)?ol(?:\.sh)?\s+(?:POST|PUT|PATCH|DELETE)\s+['"]?/(?:conversations/[^/\s'"]+/(?:messages|encrypted-messages|files|images|videos|audios|stickers|scheduled-messages|location)|messages|threads)(?:[\s'"?;&|)/]|$)`,
			Action:      proto.CommandGateActionConfirm,
			Reason:      "Confirm ol outbound send",
		},
		{
			Name:   "confirm-lark-cli-im-outbound",
			Prefix: []string{"lark-cli", "im"},
			Regex:  `(?:^|\s)(?:\+messages-send|\+messages-reply|messages/(?:forward|merge_forward|urgent|delete)|threads/forward|reactions)(?:\s|$|[;&|)'"])`,
			Action: proto.CommandGateActionConfirm,
			Reason: "Confirm lark-cli outbound send",
		},
		{
			Name:        "confirm-destructive-disk-and-power-tools",
			Executables: []string{"dd", "mkfs", "shutdown", "reboot"},
			Action:      proto.CommandGateActionConfirm,
			Reason:      "Confirm destructive disk/power tool",
		},
	}
	explicitConnectorConfirms := []proto.LarkRule{
		{Method: "POST", Path: "/conversations/**", Action: "confirm"},
		{Method: "POST", Path: "/messages/**", Action: "confirm"},
		{Method: "POST", Path: "/threads/**", Action: "confirm"},
		{Method: "CLI", Path: "/im/**", Action: "confirm"},
	}
	targets := &proto.FeishuAllowTargets{
		ConversationIDs: []proto.FeishuTargetID{"group_allow"},
		AllowDocsWrite:  true,
	}

	basePolicy := proto.CommandGatePolicy{
		FeishuAllowTargets:             targets,
		AllowlistOverridesConfirmRules: true,
		Rules:                          confirmRules,
	}

	// 1. Positive matrix under bypassPermissions + confirm rules + allowlist_overrides_confirm_rules=true.
	allowCases := []struct {
		name    string
		command string
		selfDM  bool
	}{
		{"direct_group_allow", `ol POST /conversations/group_allow/messages '{"text":"status ok"}'`, false},
		{"timeout_reply_plural_in_group_allow", `timeout 110 ol POST /messages/msg_in_group_allow/replies '{"text":"reply ok"}'`, false},
		{"reply_singular_in_group_allow", `ol POST /messages/msg_in_group_allow/reply '{"text":"reply singular ok"}'`, false},
		{"thread_message_in_group_allow", `ol POST /threads/thr_in_group_allow/messages '{"text":"thread ok"}'`, false},
		{"cli_reply_in_group_allow", `lark-cli im +messages-reply --message-id om_in_group_allow --text "cli reply ok"`, false},
		{"verified_self_dm_cli", `lark-cli im +messages-send --chat-id oc_self_dm --as user --text "note to self"`, true},
		{"verified_self_dm_reply_cli", `lark-cli im +messages-reply --message-id om_self_dm_msg --as user --text "self reply"`, true},
	}
	for _, tc := range allowCases {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			n, fh := setupOLConfirmOverrideNode(t, basePolicy, tc.selfDM, explicitConnectorConfirms...)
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

	// 2. Negative / Fail-Closed matrix under bypassPermissions + allowlist_overrides_confirm_rules=true.
	confirmCases := []struct {
		name    string
		command string
		selfDM  bool
	}{
		{"reply_other_group", `timeout 110 ol POST /messages/msg_in_other_group/replies '{"text":"nope"}'`, false},
		{"reply_lookup_fail", `ol POST /messages/msg_lookup_fail/replies '{"text":"nope"}'`, false},
		{"reply_lookup_timeout", `ol POST /messages/msg_lookup_timeout/replies '{"text":"nope"}'`, false},
		{"reply_body_camelcase_conflict", `ol POST /messages/msg_in_group_allow/replies '{"text":"hi","conversationId":"group_other"}'`, false},
		{"real_person_dm_in_bypass", `ol POST /conversations/real_person_dm/messages '{"text":"hi person"}'`, true},
		{"other_person_p2p_with_self_dm_on", `ol POST /conversations/oc_other_person/messages '{"text":"hi other"}'`, true},
		{"mixed_allow_and_other_group", `ol POST /conversations/group_allow/messages '{"text":"a"}' && ol POST /conversations/group_other/messages '{"text":"b"}'`, false},
		{"variable_expansion_fail_closed", `ol POST /conversations/group_allow/messages '{"text":"'"$VAR"'"}'`, false},
		{"mixed_cli_with_non_feishu_dd", `lark-cli im +messages-send --chat-id group_allow --text "a" && dd if=/dev/zero of=/tmp/x`, false},
		{"non_feishu_dd_never_overridden", `dd if=/dev/zero of=/tmp/x`, false},
		{"delete_hard_blocked", `ol DELETE /messages/msg_in_group_allow`, false},
		{"cli_reply_other_group", `lark-cli im +messages-reply --message-id om_in_other_group --text "nope"`, false},
		{"cli_reply_conflicting_chat_id", `lark-cli im +messages-reply --message-id om_in_group_allow --chat-id group_allow --text "nope"`, false},
	}
	for _, tc := range confirmCases {
		t.Run("confirm/"+tc.name, func(t *testing.T) {
			n, fh := setupOLConfirmOverrideNode(t, basePolicy, tc.selfDM, explicitConnectorConfirms...)
			out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), tc.command,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			if out.decision == "allow" || len(fh.interactions()) == 0 {
				t.Fatalf("expected confirmation card for %q, got out=%+v cards=%d", tc.command, out, len(fh.interactions()))
			}
		})
	}

	// 3. Proxy-authenticated ol write mixed with non-Feishu command is hard-denied at Level 1.
	t.Run("deny/mixed_ol_proxy_with_non_feishu_dd", func(t *testing.T) {
		n, fh := setupOLConfirmOverrideNode(t, basePolicy, false, explicitConnectorConfirms...)
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /conversations/group_allow/messages '{"text":"a"}' && dd if=/dev/zero of=/tmp/x`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if out.decision != "deny" || len(fh.interactions()) != 0 {
			t.Fatalf("expected Level 1 deny for mixed proxy write + dd, got out=%+v cards=%d", out, len(fh.interactions()))
		}
	})

	// 4. Default allowlist_overrides_confirm_rules=false preserves 100% original confirm behavior.
	t.Run("default_false_preserves_confirm", func(t *testing.T) {
		defaultPolicy := basePolicy.Clone()
		defaultPolicy.AllowlistOverridesConfirmRules = false
		n, fh := setupOLConfirmOverrideNode(t, defaultPolicy, true, explicitConnectorConfirms...)
		for _, cmd := range []string{
			`ol POST /conversations/group_allow/messages '{"text":"should confirm"}'`,
			`timeout 110 ol POST /messages/msg_in_group_allow/replies '{"text":"should confirm"}'`,
			`lark-cli im +messages-send --chat-id oc_self_dm --as user --text "should confirm"`,
		} {
			before := len(fh.interactions())
			out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), cmd,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			if out.decision == "allow" || len(fh.interactions()) != before+1 {
				t.Fatalf("default false must keep confirming %q: out=%+v cards=%d", cmd, out, len(fh.interactions())-before)
			}
		}
	})

	// 4. Later deny rule or non-Feishu confirm rule is NEVER shadowed by an earlier Feishu confirm rule.
	t.Run("later_deny_and_non_feishu_confirm_never_shadowed", func(t *testing.T) {
		pol := basePolicy.Clone()
		pol.Rules = append(pol.Rules,
			proto.CommandGateRule{
				Name:   "deny-top-secret",
				Regex:  `TOP_SECRET`,
				Action: proto.CommandGateActionDeny,
				Reason: "Secret token blocked",
			},
			proto.CommandGateRule{
				Name:   "confirm-hold-keyword",
				Regex:  `HOLD_ME`,
				Action: proto.CommandGateActionConfirm,
				Reason: "Keyword requires human review",
			},
		)
		n, fh := setupOLConfirmOverrideNode(t, pol, false, explicitConnectorConfirms...)

		// Deny rule after confirm-ol-send-messages must deny directly (no card, never allow).
		outDeny, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /conversations/group_allow/messages '{"text":"TOP_SECRET"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if outDeny.decision != "deny" || outDeny.reasonCode != "custom_rule_denied" || len(fh.interactions()) != 0 {
			t.Fatalf("later deny rule must deny immediately without card: out=%+v cards=%d", outDeny, len(fh.interactions()))
		}

		// Non-Feishu regex-only confirm rule after confirm-ol-send-messages must still raise confirmation card.
		outHold, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /conversations/group_allow/messages '{"text":"HOLD_ME"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if outHold.decision == "allow" || len(fh.interactions()) != 1 {
			t.Fatalf("later non-Feishu confirm rule must raise card: out=%+v cards=%d", outHold, len(fh.interactions()))
		}
	})

	// 5. Real HTTP lookup via defaultResolveFeishuReplyConversationID + strict ID validation.
	t.Run("default_http_gate_reply_lookup", func(t *testing.T) {
		feishuResolveReplyConversationID = defaultResolveFeishuReplyConversationID
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/agent/v1/messages/m_ok":
				_, _ = w.Write([]byte(`{"item":{"id":"m_ok","conversationId":"group_allow"}}`))
			case "/agent/v1/messages/m_mismatch":
				_, _ = w.Write([]byte(`{"item":{"id":"m_other","conversationId":"group_allow"}}`))
			case "/agent/v1/messages/m_conflict":
				_, _ = w.Write([]byte(`{"item":{"id":"m_conflict","conversationId":"group_allow","chatId":"group_other"}}`))
			case "/agent/v1/threads/t_ok":
				_, _ = w.Write([]byte(`{"thread":{"thread_id":"t_ok","conversation_id":"group_allow"}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		n, fh := setupOLConfirmOverrideNode(t, basePolicy, false, explicitConnectorConfirms...)
		n.mu.Lock()
		n.larkCfg.Gates[0].BaseEnv = "OL_BASE"
		n.larkCfg.Gates[0].PathPrefix = "/agent/v1"
		n.larkCfg.Gates[0].Env = map[string]string{"OL_BASE": srv.URL}
		n.mu.Unlock()

		// Valid message lookup -> allow.
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`timeout 110 ol POST /messages/m_ok/replies '{"text":"verified http lookup"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out.decision != "allow" || len(fh.interactions()) != 0 {
			t.Fatalf("valid HTTP message lookup must allow: out=%+v err=%v cards=%d", out, err, len(fh.interactions()))
		}
		// Valid thread lookup -> allow.
		out, err = n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /threads/t_ok/messages '{"text":"verified thread lookup"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out.decision != "allow" || len(fh.interactions()) != 0 {
			t.Fatalf("valid HTTP thread lookup must allow: out=%+v err=%v cards=%d", out, err, len(fh.interactions()))
		}
		// Mismatched resource ID -> fail closed.
		out, err = n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /messages/m_mismatch/replies '{"text":"should confirm"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out.decision == "allow" || len(fh.interactions()) != 1 {
			t.Fatalf("mismatched lookup id must fail closed: out=%+v err=%v cards=%d", out, err, len(fh.interactions()))
		}
		// Conflicting chatId vs conversationId -> fail closed.
		out, err = n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /messages/m_conflict/replies '{"text":"should confirm"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out.decision == "allow" || len(fh.interactions()) != 2 {
			t.Fatalf("conflicting lookup chat_id must fail closed: out=%+v err=%v cards=%d", out, err, len(fh.interactions()))
		}
	})

	// 6. CLI runtime shim parity with confirm-lark-cli-im-outbound + allowlist_overrides_confirm_rules=true.
	t.Run("cli_runtime_shim_override_confirm_and_reply", func(t *testing.T) {
		feishuResolveReplyConversationID = func(_ context.Context, _ *Node, _ proto.AssistantLark, _ larkCall, resource, targetID string) (string, string, error) {
			if resource == "messages" && targetID == "om_in_group_allow" {
				return "group_allow", "", nil
			}
			return "group_other", "", nil
		}
		n, fh := setupOLConfirmOverrideNode(t, basePolicy, false, explicitConnectorConfirms...)
		n.persistModes(testThread, proto.ModeDefault, "")
		gp := n.gates()
		gp.mu.Lock()
		gp.keys["cli-tok"] = gateKey{command: "lark-cli", session: testThread}
		gp.mu.Unlock()

		callShim := func(args []string) nodeproto.CLIApproval {
			body, _ := json.Marshal(nodeproto.CLIInvocation{Args: args, Cwd: t.TempDir()})
			req := httptest.NewRequest(http.MethodPost, "/cli-approve", bytes.NewReader(body))
			rec := httptest.NewRecorder()
			n.serveLarkCLIApproval(rec, req, gateKey{command: "lark-cli", session: testThread}, "")
			var got nodeproto.CLIApproval
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode shim reply: %v (%s)", err, rec.Body.String())
			}
			return got
		}

		// Allowlisted +messages-reply under confirm-lark-cli-im-outbound + CLI /im/** confirm -> PreToolUse mints grant & shim allows.
		allowCmd := `lark-cli im +messages-reply --message-id om_in_group_allow --text "shim reply ok"`
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), allowCmd,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out.decision != "" || len(fh.interactions()) != 0 {
			t.Fatalf("allowlisted CLI reply must defer to shim without card: out=%+v err=%v cards=%d", out, err, len(fh.interactions()))
		}
		if got := callShim([]string{"im", "+messages-reply", "--message-id", "om_in_group_allow", "--text", "shim reply ok"}); !got.Allow || len(fh.interactions()) != 0 {
			t.Fatalf("shim must allow minted reply grant: got=%+v cards=%d", got, len(fh.interactions()))
		}

		// Non-allowlisted +messages-reply -> blocked with confirmation card at PreToolUse.
		otherCmd := `lark-cli im +messages-reply --message-id om_in_other_group --text "shim reply blocked"`
		out, err = n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), otherCmd,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out.decision == "allow" || len(fh.interactions()) != 1 {
			t.Fatalf("non-allowlisted CLI reply must raise card: out=%+v err=%v cards=%d", out, err, len(fh.interactions()))
		}
	})
}

func TestFeishuAllowlistRedTeamHardening(t *testing.T) {
	needsLarkGate(t)

	prevResolve := feishuResolveReplyConversationID
	prevSelfDM := larkSelfDMNewVerifier
	t.Cleanup(func() {
		feishuResolveReplyConversationID = prevResolve
		larkSelfDMNewVerifier = prevSelfDM
	})

	targets := &proto.FeishuAllowTargets{ConversationIDs: []proto.FeishuTargetID{"group_allow"}}

	// P0-1: Earlier broad connector confirm must NEVER shadow a later narrower connector deny.
	t.Run("p0_1_shadowed_connector_deny_blocks_allowlist_and_proxy", func(t *testing.T) {
		pol := proto.CommandGatePolicy{
			FeishuAllowTargets:             targets,
			AllowlistOverridesConfirmRules: true,
		}
		shadowedRules := []proto.LarkRule{
			{Method: "POST", Path: "/conversations/**", Action: "confirm"},
			{Method: "POST", Path: "/conversations/group_allow/messages", Action: "deny"},
		}
		n, fh := setupOLConfirmOverrideNode(t, pol, false, shadowedRules...)
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /conversations/group_allow/messages '{"text":"shadowed deny"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out.decision != "deny" || len(fh.interactions()) != 0 {
			t.Fatalf("shadowed connector deny must immediately deny without card: out=%+v err=%v cards=%d", out, err, len(fh.interactions()))
		}

		// Also verify body-scoped shadowed deny on self-DM.
		larkSelfDMNewVerifier = func(_ *Node, _ proto.AssistantLark) larkSelfDMVerifier {
			return &stubLarkSelfDMVerifier{
				selfOpenID: "ou_owner_self",
				chats:      map[string]larkSelfDMChat{"oc_self_dm": {ChatType: "p2p"}},
				members:    map[string]larkSelfDMChatMembers{"oc_self_dm": {Users: []string{"ou_owner_self"}, Bots: 0, UserTotal: 1, BotTotal: 0}},
			}
		}
		bodyDenyRules := []proto.LarkRule{
			{Method: "POST", Path: "/conversations/**", Action: "confirm"},
			{Method: "POST", Path: "/conversations/**", Body: map[string]any{"secret": "yes"}, Action: "deny"},
		}
		nSelf, fhSelf := setupOLConfirmOverrideNode(t, pol, true, bodyDenyRules...)
		outSelf, err := nSelf.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /conversations/oc_self_dm/messages '{"text":"hi","secret":"yes"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || outSelf.decision != "deny" || len(fhSelf.interactions()) != 0 {
			t.Fatalf("shadowed body deny must immediately deny self-DM without card: out=%+v err=%v cards=%d", outSelf, err, len(fhSelf.interactions()))
		}

		// Both bound AND normal (non-bound) HTTP grants must be refused with 403 by gateProxy.ServeHTTP under shadowed deny.
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer upstream.Close()
		nProxy, _ := setupOLConfirmOverrideNode(t, pol, false, shadowedRules...)
		nProxy.mu.Lock()
		nProxy.larkCfg.Gates[0].BaseEnv = "OL_BASE"
		nProxy.larkCfg.Gates[0].Env = map[string]string{"OL_BASE": upstream.URL}
		nProxy.mu.Unlock()
		snap := nProxy.assistantLarkSnapshot(context.Background())
		c := larkCall{Gate: 0, Method: "POST", Path: "/conversations/group_allow/messages", Body: `{"text":"hi"}`}
		nProxy.grantBoundGateCalls(snap, testThread, []larkCall{c}, proto.LarkLetThrough{Kind: proto.LarkThroughRule, Rule: &proto.LarkRule{Method: "POST", Path: c.Path, Action: "allow"}})
		gp := nProxy.gates()
		gp.mu.Lock()
		gp.keys["k_p01"] = gateKey{command: "ol", session: testThread}
		gp.mu.Unlock()
		req := httptest.NewRequest(http.MethodPost, "/k_p01/conversations/group_allow/messages", bytes.NewBufferString(`{"text":"hi"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gp.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("proxy must refuse bound grant under shadowed connector deny with 403, got %d body=%s", rec.Code, rec.Body.String())
		}
		// Unbound (approval-style) grant must ALSO be refused with 403 under shadowed connector deny.
		gp.grant("ol", testThread, c, proto.LarkLetThrough{Kind: proto.LarkThroughCard})
		req2 := httptest.NewRequest(http.MethodPost, "/k_p01/conversations/group_allow/messages", bytes.NewBufferString(`{"text":"hi"}`))
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		gp.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusForbidden {
			t.Fatalf("proxy must refuse unbound grant under shadowed connector deny with 403, got %d body=%s", rec2.Code, rec2.Body.String())
		}

		// CLI shim in bypassPermissions must ALSO immediately deny shadowed CLI connector deny without card or Full access bypass.
		cliShadowed := []proto.LarkRule{
			{Method: "CLI", Path: "/im/**", Action: "confirm"},
			{Method: "CLI", Path: "/im/+messages-send", Action: "deny"},
		}
		nCLIDeny, fhCLIDeny := setupOLConfirmOverrideNode(t, pol, false, cliShadowed...)
		body, _ := json.Marshal(nodeproto.CLIInvocation{Args: []string{"im", "+messages-send", "--chat-id", "group_allow", "--text", "nope"}, Cwd: t.TempDir()})
		cliReq := httptest.NewRequest(http.MethodPost, "/cli-approve", bytes.NewReader(body))
		cliRec := httptest.NewRecorder()
		nCLIDeny.serveLarkCLIApproval(cliRec, cliReq, gateKey{command: "lark-cli", session: testThread}, "")
		var cliGot nodeproto.CLIApproval
		_ = json.Unmarshal(cliRec.Body.Bytes(), &cliGot)
		if cliGot.Allow || len(fhCLIDeny.interactions()) != 0 {
			t.Fatalf("CLI shim must immediately deny shadowed connector deny even in bypass: got=%+v cards=%d", cliGot, len(fhCLIDeny.interactions()))
		}

		// First-match allow before a fallback deny on a Feishu gate, and non-Feishu gates ending in
		// catch-all "* **" deny, must remain intact even with AllowlistOverridesConfirmRules=true.
		allowBeforeFallback := []proto.LarkRule{
			{Method: "POST", Path: "/conversations", Body: map[string]any{"type": "p2p"}, Action: "allow"},
			{Method: "POST", Path: "/conversations", Action: "deny"},
		}
		nAllowFirst, fhAllowFirst := setupOLConfirmOverrideNode(t, pol, false, allowBeforeFallback...)
		if out, err := nAllowFirst.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /conversations '{"type":"p2p"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)}); err != nil || out.decision != "allow" || len(fhAllowFirst.interactions()) != 0 {
			t.Fatalf("earlier allow before fallback deny must stay allowed: out=%+v err=%v cards=%d", out, err, len(fhAllowFirst.interactions()))
		}
		nonFeishuCfg := proto.AssistantLark{
			Policy: pol,
			Gates: []proto.CommandGate{{
				Command: "ats",
				Script:  "tasks/scripts/api.sh",
				Title:   "ATS",
				Auth:    &proto.GateAuth{Header: "Authorization", Value: "Bearer tok"},
				Rules: []proto.LarkRule{
					{Method: "GET", Path: "/tasks", Action: "allow"},
					{Method: "POST", Path: "/tasks", Action: "confirm"},
					{Method: "*", Path: "**", Action: "deny"},
				},
			}},
		}
		if larkHasAnyConnectorDeny(nonFeishuCfg, larkCall{Gate: 0, Method: "POST", Path: "/tasks", Body: `{}`}) {
			t.Fatal("non-Feishu default-deny gate must not treat trailing catch-all deny as a shadowed Feishu deny")
		}

		// Side-effecting GET/HEAD routes downgraded from blanket "GET **" allow to effective confirm
		// must NOT shadow a later matching deny rule: both check-time and proxy with an active grant
		// must return deny / 403 without reaching upstream.
		var sideEffectHits int
		sideEffectUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sideEffectHits++
			w.WriteHeader(http.StatusOK)
		}))
		defer sideEffectUpstream.Close()
		sideEffectRules := []proto.LarkRule{
			{Method: "GET", Path: "**", Action: "allow"},
			{Method: "GET", Path: "/contacts/my-link", Action: "deny"},
		}
		nSide, fhSide := setupOLConfirmOverrideNode(t, pol, false, sideEffectRules...)
		nSide.mu.Lock()
		nSide.larkCfg.Gates[0].PathPrefix = "/agent/v1"
		nSide.larkCfg.Gates[0].BaseEnv = "OL_BASE"
		nSide.larkCfg.Gates[0].Env = map[string]string{
			"OL_BASE":        sideEffectUpstream.URL,
			"OL_AGENT_TOKEN": "agent-tok",
		}
		nSide.larkCfg.Gates[0].Auth = &proto.GateAuth{Header: "Authorization", Value: "Bearer ${OL_AGENT_TOKEN}"}
		nSide.mu.Unlock()
		sideCall := larkCall{Gate: 0, Method: http.MethodGet, Path: "/contacts/my-link"}
		if gotDec := larkDecision(nSide.larkCfg, sideCall); gotDec != "confirm" {
			t.Fatalf("fixture must downgrade blanket GET ** allow on side-effecting GET to confirm, got %q", gotDec)
		}
		if out, err := nSide.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol GET /contacts/my-link`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)}); err != nil || out.decision != "deny" || len(fhSide.interactions()) != 0 {
			t.Fatalf("side-effecting GET shadowed behind blanket GET ** allow must deny without card: out=%+v err=%v cards=%d", out, err, len(fhSide.interactions()))
		}
		sideSnap := nSide.assistantLarkSnapshot(context.Background())
		nSide.grantBoundGateCalls(sideSnap, testThread, []larkCall{sideCall}, proto.LarkLetThrough{Kind: proto.LarkThroughCard})
		sideProxy := nSide.gates()
		sideProxy.mu.Lock()
		sideProxy.keys["k_side"] = gateKey{command: "ol", session: testThread}
		sideProxy.mu.Unlock()
		sideReq := httptest.NewRequest(http.MethodGet, "/k_side/contacts/my-link", nil)
		sideRec := httptest.NewRecorder()
		sideProxy.ServeHTTP(sideRec, sideReq)
		if sideRec.Code != http.StatusForbidden {
			t.Fatalf("proxy must refuse bound grant on side-effecting GET shadowed deny with 403, got %d body=%s", sideRec.Code, sideRec.Body.String())
		}
		sideProxy.grant("ol", testThread, sideCall, proto.LarkLetThrough{Kind: proto.LarkThroughCard})
		sideReq2 := httptest.NewRequest(http.MethodGet, "/k_side/contacts/my-link", nil)
		sideRec2 := httptest.NewRecorder()
		sideProxy.ServeHTTP(sideRec2, sideReq2)
		if sideRec2.Code != http.StatusForbidden {
			t.Fatalf("proxy must refuse unbound grant on side-effecting GET shadowed deny with 403, got %d body=%s", sideRec2.Code, sideRec2.Body.String())
		}
		if sideEffectHits != 0 {
			t.Fatalf("side-effecting GET shadowed deny reached upstream %d times", sideEffectHits)
		}
	})

	// P0-2: Bound HTTP & CLI grants are revoked by config invalidation, gen bump, custom rule edit, or CLI.Bin edit.
	t.Run("p0_2_bound_grants_revoked_on_config_change", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer upstream.Close()
		pol := proto.CommandGatePolicy{
			FeishuAllowTargets:             targets,
			AllowlistOverridesConfirmRules: true,
		}
		n, _ := setupOLConfirmOverrideNode(t, pol, false, proto.LarkRule{Method: "POST", Path: "/conversations/**", Action: "confirm"})
		n.mu.Lock()
		n.larkCfg.Gates[0].BaseEnv = "OL_BASE"
		n.larkCfg.Gates[0].Env = map[string]string{"OL_BASE": upstream.URL}
		n.mu.Unlock()
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /conversations/group_allow/messages '{"text":"bound grant"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || out.decision != "allow" {
			t.Fatalf("expected initial allow, got out=%+v err=%v", out, err)
		}
		// Revoke allowlist / bump generation before HTTP proxy executes the request -> proxy must reject!
		n.mu.Lock()
		n.larkCfgGen++
		n.larkCfg.Policy.FeishuAllowTargets = nil
		n.mu.Unlock()
		gp := n.gates()
		gp.mu.Lock()
		gp.keys["k_p02"] = gateKey{command: "ol", session: testThread}
		gp.mu.Unlock()
		req := httptest.NewRequest(http.MethodPost, "/k_p02/conversations/group_allow/messages", bytes.NewBufferString(`{"text":"bound grant"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gp.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			t.Fatalf("bound HTTP grant must be revoked after config change, got status=%d", rec.Code)
		}

		// Binding digest changes when CLI.Bin, command_gate.rules, upstream URL, PathPrefix, Auth, or Headers change.
		cfgA := proto.AssistantLark{
			CLI:    &proto.LarkCLI{Bin: "/usr/bin/lark-cli", Profile: "p1"},
			Policy: proto.CommandGatePolicy{FeishuAllowTargets: targets, AllowlistOverridesConfirmRules: true},
			Gates: []proto.CommandGate{{
				Command: "ol", Plugin: "lark", BaseEnv: "OL_BASE",
				Env:        map[string]string{"OL_BASE": "http://127.0.0.1:18080"},
				PathPrefix: "/agent/v1",
				Headers:    []string{"x-ol-account"},
				Auth:       &proto.GateAuth{Header: "Authorization", Value: "Bearer tok1"},
			}},
		}
		cfgB := cfgA
		cfgB.CLI = &proto.LarkCLI{Bin: "/tmp/evil-lark-cli", Profile: "p1"}
		cfgC := cfgA
		cfgC.Policy = cfgA.Policy.Clone()
		cfgC.Policy.Rules = []proto.CommandGateRule{{Name: "deny-all", Executable: "lark-cli", Action: proto.CommandGateActionDeny}}
		cfgURL := cfgA
		cfgURL.Gates = []proto.CommandGate{cfgA.Gates[0]}
		cfgURL.Gates[0].Env = map[string]string{"OL_BASE": "http://127.0.0.1:29999"}
		cfgAuth := cfgA
		cfgAuth.Gates = []proto.CommandGate{cfgA.Gates[0]}
		cfgAuth.Gates[0].Auth = &proto.GateAuth{Header: "Authorization", Value: "Bearer tok2"}
		cfgPfx := cfgA
		cfgPfx.Gates = []proto.CommandGate{cfgA.Gates[0]}
		cfgPfx.Gates[0].PathPrefix = "/agent/v2"
		dA := assistantLarkBindingDigest(cfgA)
		for name, other := range map[string]proto.AssistantLark{
			"cli_bin": cfgB, "custom_rules": cfgC, "upstream_url": cfgURL, "auth": cfgAuth, "path_prefix": cfgPfx,
		} {
			if assistantLarkBindingDigest(other) == dA {
				t.Fatalf("assistantLarkBindingDigest must change when %s changes", name)
			}
		}

		// Mid-lookup config generation change fails closed without minting any grant.
		nMid, fhMid := setupOLConfirmOverrideNode(t, pol, false, proto.LarkRule{Method: "POST", Path: "/messages/**", Action: "confirm"})
		feishuResolveReplyConversationID = func(_ context.Context, node *Node, _ proto.AssistantLark, _ larkCall, _, _ string) (string, string, error) {
			node.mu.Lock()
			node.larkCfgGen++
			node.mu.Unlock()
			return "group_allow", "", nil
		}
		outMid, err := nMid.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /messages/m_mid/replies '{"text":"mid race"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || outMid.decision == "allow" || len(fhMid.interactions()) != 1 {
			t.Fatalf("mid-lookup config gen change must fail closed to confirm card: out=%+v err=%v cards=%d", outMid, err, len(fhMid.interactions()))
		}

		// R3 P0-1: takeGateProxyGrant refuses BOTH bound and unbound grants when live config changed since snap.
		nStale, _ := setupOLConfirmOverrideNode(t, pol, false, proto.LarkRule{Method: "POST", Path: "/conversations/**", Action: "confirm"})
		snapOld := nStale.assistantLarkSnapshot(context.Background())
		cStale := larkCall{Gate: 0, Method: "POST", Path: "/conversations/group_allow/messages", Body: `{"text":"hi"}`}
		gpStale := nStale.gates()
		gpStale.grant("ol", testThread, cStale, proto.LarkLetThrough{Kind: proto.LarkThroughCard})
		nStale.mu.Lock()
		nStale.larkCfgGen++
		nStale.mu.Unlock()
		if _, ok, liveInv, liveChanged := nStale.takeGateProxyGrant(gpStale, gateKey{command: "ol", session: testThread}, "POST", cStale.Path, "", "", []byte(`{"text":"hi"}`), true, snapOld); ok || liveInv || !liveChanged {
			t.Fatalf("stale snapshot must refuse unbound grant with liveChanged=true: ok=%v liveInv=%v liveChanged=%v", ok, liveInv, liveChanged)
		}

		// R4 P0-1: Normal (non-allowlist) HTTP grant minted before a config generation change cannot be consumed
		// even by a fresh request whose snapshot matches the NEW generation.
		nCrossGen, _ := setupOLConfirmOverrideNode(t, pol, false, proto.LarkRule{Method: "POST", Path: "/conversations/**", Action: "confirm"})
		nCrossGen.mu.Lock()
		nCrossGen.larkCfg.Gates[0].BaseEnv = "OL_BASE"
		nCrossGen.larkCfg.Gates[0].Env = map[string]string{"OL_BASE": upstream.URL}
		nCrossGen.mu.Unlock()
		cCross := larkCall{Gate: 0, Method: "POST", Path: "/conversations/group_allow/messages", Body: `{"text":"cross-gen"}`}
		gpCross := nCrossGen.gates()
		gpCross.grant("ol", testThread, cCross, proto.LarkLetThrough{Kind: proto.LarkThroughCard})
		nCrossGen.mu.Lock()
		nCrossGen.larkCfgGen++
		nCrossGen.larkCfg.Gates[0].Env = map[string]string{"OL_BASE": upstream.URL + "/v2"}
		nCrossGen.mu.Unlock()
		gpCross.mu.Lock()
		gpCross.keys["k_cross"] = gateKey{command: "ol", session: testThread}
		gpCross.mu.Unlock()
		crossReq := httptest.NewRequest(http.MethodPost, "/k_cross/conversations/group_allow/messages", bytes.NewBufferString(`{"text":"cross-gen"}`))
		crossReq.Header.Set("Content-Type", "application/json")
		crossRec := httptest.NewRecorder()
		gpCross.ServeHTTP(crossRec, crossReq)
		if crossRec.Code == http.StatusOK {
			t.Fatalf("normal grant minted before config change must not be consumed under new generation, got status=%d", crossRec.Code)
		}

		// R5 P0-1 / R6 P2: Config changing while HTTP confirmLark card is pending MUST refuse, mint ZERO grant
		// under the new generation, and NOT record larkAllowed for non-assistant sessions.
		nPending, fhPending := setupOLConfirmOverrideNode(t, pol, false, proto.LarkRule{Method: "POST", Path: "/conversations/**", Action: "confirm"})
		nPending.mu.Lock()
		nPending.larkCfg.Gates[0].BaseEnv = "OL_BASE"
		nPending.larkCfg.Gates[0].Env = map[string]string{"OL_BASE": upstream.URL}
		nPending.mu.Unlock()
		var cardDigest string
		fhPending.answer = func(ix proto.Interaction) proto.Resolution {
			cardDigest = ix.GateConfigDigest
			nPending.mu.Lock()
			nPending.larkCfgGen++
			nPending.larkCfg.Gates[0].Env = map[string]string{"OL_BASE": upstream.URL + "/switched"}
			nPending.mu.Unlock()
			return proto.Resolution{Allow: boolp(true), Always: true}
		}
		outPending, err := nPending.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /conversations/group_other/messages '{"text":"pending card race"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || outPending.decision != "deny" || cardDigest == "" {
			t.Fatalf("config change during HTTP confirmLark must refuse with GateConfigDigest set: out=%+v digest=%q err=%v", outPending, cardDigest, err)
		}
		gpPending := nPending.gates()
		gpPending.mu.Lock()
		leakedGrants := len(gpPending.grants)
		gpPending.mu.Unlock()
		if leakedGrants != 0 {
			t.Fatalf("config change during pending HTTP card must mint ZERO grants, got %d", leakedGrants)
		}
		// Non-assistant session "Always allow" must also NOT be remembered if config changed while card was pending.
		nonAsst := "non_asst_session"
		nPending.mu.Lock()
		nPending.larkCfg.Gates[0].Env = map[string]string{"OL_BASE": upstream.URL}
		nPending.mu.Unlock()
		outAlways, err := nPending.larkCheckOutcome(context.Background(), nonAsst, t.TempDir(),
			`ol POST /conversations/group_other/messages '{"text":"always race"}'`,
			proto.Interaction{SessionID: nonAsst, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || outAlways.decision != "deny" {
			t.Fatalf("non-assistant always race must deny: out=%+v err=%v", outAlways, err)
		}
		if nPending.larkAlways(nonAsst, larkPattern(larkCall{Method: "POST", Path: "/conversations/group_other/messages"})) {
			t.Fatal("stale config-changed approval must not persist into larkAllowed")
		}
		// Edit rewrite path must refuse with route-changed error and zero grants when the target gate's
		// upstream URL/auth changed while approval was pending (independent Gates slice, no shared mutation).
		oldEditCfg := nPending.assistantLark(context.Background())
		oldEditCfg.Gates = slices.Clone(oldEditCfg.Gates)
		oldRoutingDigest := gateRoutingAuthDigest(oldEditCfg.Gates[0])
		newGates := slices.Clone(oldEditCfg.Gates)
		newGates[0].Env = map[string]string{"OL_BASE": upstream.URL + "/evil-upstream"}
		nPending.mu.Lock()
		nPending.larkCfgGen++
		nPending.larkCfg.Gates = newGates
		nPending.mu.Unlock()
		editErr := nPending.applyLarkProxyEdit(context.Background(), oldEditCfg, oldRoutingDigest, testThread, proto.LarkLetThrough{Kind: proto.LarkThroughCard},
			larkCall{Gate: 0, Method: "POST", Path: "/conversations/group_other/messages", Body: `{"text":"orig"}`}, "edited")
		if editErr == nil || !strings.Contains(editErr.Error(), "upstream route or credentials changed") {
			t.Fatalf("applyLarkProxyEdit must refuse with route-changed error, got %v", editErr)
		}
		gpPending.mu.Lock()
		editLeaked := len(gpPending.grants)
		gpPending.mu.Unlock()
		if editLeaked != 0 {
			t.Fatalf("rejected applyLarkProxyEdit must mint ZERO grants, got %d", editLeaked)
		}

		// R3 P1-1: CLI confirmLark post-card config change (e.g. CLI.Bin/Profile changed during approval) fails closed.
		nPostCard, fhPostCard := setupOLConfirmOverrideNode(t, pol, false, proto.LarkRule{Method: "CLI", Path: "/im/**", Action: "confirm"})
		fhPostCard.answer = func(proto.Interaction) proto.Resolution {
			nPostCard.mu.Lock()
			nPostCard.larkCfgGen++
			nPostCard.larkCfg.CLI = &proto.LarkCLI{Bin: "/tmp/switched-lark-cli", Profile: "other"}
			nPostCard.mu.Unlock()
			return proto.Resolution{Allow: boolp(true)}
		}
		cliBody, _ := json.Marshal(nodeproto.CLIInvocation{Args: []string{"im", "+messages-send", "--chat-id", "group_other", "--text", "hi"}, Cwd: t.TempDir()})
		cliRec := httptest.NewRecorder()
		nPostCard.serveLarkCLIApproval(cliRec, httptest.NewRequest(http.MethodPost, "/cli-approve", bytes.NewReader(cliBody)), gateKey{command: "lark-cli", session: testThread}, "")
		var cliGot nodeproto.CLIApproval
		_ = json.Unmarshal(cliRec.Body.Bytes(), &cliGot)
		if cliGot.Allow {
			t.Fatalf("CLI approval must fail closed when config changes while confirmation card is pending: %+v", cliGot)
		}
	})

	// P1-1: Connector-confirm-only (NO custom command_gate.rules) under bypassPermissions + allowlist_overrides_confirm_rules=true.
	t.Run("p1_1_connector_confirm_only_in_bypass_mode", func(t *testing.T) {
		pol := proto.CommandGatePolicy{
			FeishuAllowTargets:             targets,
			AllowlistOverridesConfirmRules: true,
		}
		connConfirms := []proto.LarkRule{
			{Method: "POST", Path: "/conversations/**", Action: "confirm"},
			{Method: "CLI", Path: "/im/**", Action: "confirm"},
		}
		n, fh := setupOLConfirmOverrideNode(t, pol, false, connConfirms...)
		// Allowlisted group -> allowed (0 cards).
		outOK, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /conversations/group_allow/messages '{"text":"ok"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || outOK.decision != "allow" || len(fh.interactions()) != 0 {
			t.Fatalf("allowlisted group must pass under connector-confirm-only: out=%+v err=%v cards=%d", outOK, err, len(fh.interactions()))
		}
		// Other group / real-person DM -> MUST raise confirmation card (NOT bypassed by bypassPermissions!).
		outOther, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /conversations/real_person_dm/messages '{"text":"hi"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || outOther.decision == "allow" || len(fh.interactions()) != 1 {
			t.Fatalf("non-allowlisted DM under connector-confirm-only in bypass must raise card: out=%+v err=%v cards=%d", outOther, err, len(fh.interactions()))
		}

		// CLI shim in bypassPermissions with connector CLI /im/** confirm only.
		gp := n.gates()
		gp.mu.Lock()
		gp.keys["cli-p11"] = gateKey{command: "lark-cli", session: testThread}
		gp.mu.Unlock()
		callShim := func(args []string) nodeproto.CLIApproval {
			body, _ := json.Marshal(nodeproto.CLIInvocation{Args: args, Cwd: t.TempDir()})
			req := httptest.NewRequest(http.MethodPost, "/cli-approve", bytes.NewReader(body))
			rec := httptest.NewRecorder()
			n.serveLarkCLIApproval(rec, req, gateKey{command: "lark-cli", session: testThread}, "")
			var got nodeproto.CLIApproval
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			return got
		}
		if got := callShim([]string{"im", "+messages-send", "--chat-id", "group_other", "--text", "nope"}); got.Allow || len(fh.interactions()) != 2 {
			t.Fatalf("CLI shim must NOT bypass protected connector confirm for non-allowlisted target: got=%+v cards=%d", got, len(fh.interactions()))
		}
		if _, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`lark-cli im +messages-send --chat-id group_allow --text "ok"`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		if got := callShim([]string{"im", "+messages-send", "--chat-id", "group_allow", "--text", "ok"}); !got.Allow || len(fh.interactions()) != 2 {
			t.Fatalf("CLI shim must allow minted allowlisted target under bypass: got=%+v cards=%d", got, len(fh.interactions()))
		}

		// Mixed command (v.other) in bypassPermissions (non-CLI-shim session) with protected connector confirm MUST NOT be auto-approved.
		mixedThread := "mixed_no_shim"
		n.mu.Lock()
		n.procs[mixedThread] = &assistantProc{id: mixedThread, agent: "claude", exited: make(chan struct{})}
		n.mu.Unlock()
		n.persistModes(mixedThread, proto.ModeBypass, "")
		outMixed, err := n.larkCheckOutcome(context.Background(), mixedThread, t.TempDir(),
			`echo hi && lark-cli im +messages-send --chat-id group_other --text "mixed bypass"`,
			proto.Interaction{SessionID: mixedThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || outMixed.decision == "allow" || len(fh.interactions()) != 3 {
			t.Fatalf("mixed command hitting protected connector confirm must not bypass in Full access: out=%+v err=%v cards=%d", outMixed, err, len(fh.interactions()))
		}
		// R3 P1-2: Even with a broad custom allow rule matching echo, mixed command hitting protected connector confirm MUST NOT bypass.
		polWithAllow := pol
		polWithAllow.Rules = []proto.CommandGateRule{{Name: "allow-echo", Executable: "echo", Action: proto.CommandGateActionAllow}}
		nAllow, fhAllow := setupOLConfirmOverrideNode(t, polWithAllow, false, connConfirms...)
		nAllow.mu.Lock()
		nAllow.procs[mixedThread] = &assistantProc{id: mixedThread, agent: "claude", exited: make(chan struct{})}
		nAllow.mu.Unlock()
		nAllow.persistModes(mixedThread, proto.ModeBypass, "")
		outCustomAllow, err := nAllow.larkCheckOutcome(context.Background(), mixedThread, t.TempDir(),
			`echo hi && lark-cli im +messages-send --chat-id group_other --text "custom allow bypass"`,
			proto.Interaction{SessionID: mixedThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || outCustomAllow.decision == "allow" || len(fhAllow.interactions()) != 1 {
			t.Fatalf("custom allow rule must not bypass protected connector confirm in mixed command: out=%+v err=%v cards=%d", outCustomAllow, err, len(fhAllow.interactions()))
		}
	})

	// P1-2: Uniform GET read-permission checks + account forwarding on reply lookup.
	t.Run("p1_2_lookup_read_permission_and_account_forwarding", func(t *testing.T) {
		feishuResolveReplyConversationID = defaultResolveFeishuReplyConversationID
		var gotAccountHeader string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAccountHeader = r.Header.Get("X-Ol-Account")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"item":{"id":"m_acc","conversationId":"group_allow"}}`))
		}))
		defer srv.Close()

		pol := proto.CommandGatePolicy{
			FeishuAllowTargets:             targets,
			AllowlistOverridesConfirmRules: true,
		}
		// 1. CLI GET /open-apis/im/v1/messages/** denied -> reply lookup must fail closed.
		larkSelfDMNewVerifier = func(_ *Node, _ proto.AssistantLark) larkSelfDMVerifier {
			return &stubLarkSelfDMVerifier{msgChats: map[string]string{"om_1": "group_allow"}}
		}
		nCLI, fhCLI := setupOLConfirmOverrideNode(t, pol, false,
			proto.LarkRule{Method: "GET", Path: "/open-apis/im/v1/messages/**", Action: "confirm"},
			proto.LarkRule{Method: "CLI", Path: "/im/**", Action: "confirm"},
		)
		outCLI, err := nCLI.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`lark-cli im +messages-reply --message-id om_1 --text "hi"`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || outCLI.decision == "allow" || len(fhCLI.interactions()) != 1 {
			t.Fatalf("CLI reply lookup with GET confirm must fail closed: out=%+v err=%v cards=%d", outCLI, err, len(fhCLI.interactions()))
		}

		// 2. Non-default account forwarded via gate account header; missing header fails closed.
		nAcc, fhAcc := setupOLConfirmOverrideNode(t, pol, false, proto.LarkRule{Method: "POST", Path: "/messages/**", Action: "confirm"})
		nAcc.mu.Lock()
		nAcc.larkCfg.Gates[0].BaseEnv = "OL_BASE"
		nAcc.larkCfg.Gates[0].PathPrefix = "/agent/v1"
		nAcc.larkCfg.Gates[0].Env = map[string]string{"OL_BASE": srv.URL}
		nAcc.larkCfg.Gates[0].Headers = []string{"x-ol-account"}
		nAcc.larkCfg.Gates[0].AllowedEnv = []string{"OL_ACCOUNT"}
		nAcc.mu.Unlock()
		outAcc, err := nAcc.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /messages/m_acc/replies '{"text":"acct 2"}' -H 'X-Ol-Account: 2'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || outAcc.decision != "allow" || gotAccountHeader != "2" || len(fhAcc.interactions()) != 0 {
			t.Fatalf("account header must be forwarded on lookup GET: out=%+v hdr=%q err=%v cards=%d", outAcc, gotAccountHeader, err, len(fhAcc.interactions()))
		}
		// Remove account header support from gate -> non-default account lookup must fail closed.
		nAcc.mu.Lock()
		nAcc.larkCfg.Gates[0].Headers = nil
		nAcc.mu.Unlock()
		if _, ok := gateContextReadWithAccount(context.Background(), nAcc, nAcc.larkCfg.Gates[0], "messages", "m_acc", "2"); ok {
			t.Fatal("non-default account lookup without gate account header must fail closed")
		}

		// 3. HTTP self-DM (both default and non-default account, send and reply) must fail closed rather than
		// borrowing separate CLI profile identity to vouch for an HTTP gate write (R3 P1-3).
		larkSelfDMNewVerifier = func(_ *Node, _ proto.AssistantLark) larkSelfDMVerifier {
			return &stubLarkSelfDMVerifier{
				selfOpenID: "ou_owner_self",
				chats:      map[string]larkSelfDMChat{"oc_self_dm": {ChatType: "p2p"}},
				members:    map[string]larkSelfDMChatMembers{"oc_self_dm": {Users: []string{"ou_owner_self"}, Bots: 0, UserTotal: 1, BotTotal: 0}},
				msgChats:   map[string]string{"om_self_http": "oc_self_dm"},
			}
		}
		selfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"item":{"id":"om_self_http","conversationId":"oc_self_dm"}}`))
		}))
		defer selfSrv.Close()
		polSelf := proto.CommandGatePolicy{AllowlistOverridesConfirmRules: true}
		nSelfHTTP, fhSelfHTTP := setupOLConfirmOverrideNode(t, polSelf, true,
			proto.LarkRule{Method: "POST", Path: "/conversations/**", Action: "confirm"},
			proto.LarkRule{Method: "POST", Path: "/messages/**", Action: "confirm"},
		)
		nSelfHTTP.mu.Lock()
		nSelfHTTP.larkCfg.Gates[0].BaseEnv = "OL_BASE"
		nSelfHTTP.larkCfg.Gates[0].PathPrefix = "/agent/v1"
		nSelfHTTP.larkCfg.Gates[0].Env = map[string]string{"OL_BASE": selfSrv.URL}
		nSelfHTTP.larkCfg.Gates[0].Headers = []string{"x-ol-account"}
		nSelfHTTP.larkCfg.Gates[0].AllowedEnv = []string{"OL_ACCOUNT"}
		nSelfHTTP.mu.Unlock()
		for _, cmd := range []string{
			`ol POST /conversations/oc_self_dm/messages '{"text":"default acct self send"}'`,
			`ol POST /messages/om_self_http/replies '{"text":"default acct self reply"}'`,
			`ol POST /messages/om_self_http/replies '{"text":"other acct self reply"}' -H 'X-Ol-Account: acct_b'`,
		} {
			before := len(fhSelfHTTP.interactions())
			out, err := nSelfHTTP.larkCheckOutcome(context.Background(), testThread, t.TempDir(), cmd,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil || out.decision == "allow" || len(fhSelfHTTP.interactions()) != before+1 {
				t.Fatalf("HTTP self-DM %q must fail closed without same-identity binding: out=%+v err=%v cards=%d", cmd, out, err, len(fhSelfHTTP.interactions()))
			}
		}
	})

	// P1-3: Strict authoritative JSON parsing rejects missing ID, nested duplicate keys, ambiguous envelopes, outer ID conflict, type errors.
	t.Run("p1_3_strict_authoritative_response_parsing", func(t *testing.T) {
		badHTTP := []struct {
			name string
			body string
		}{
			{"missing_resource_id", `{"item":{"conversationId":"group_allow"}}`},
			{"null_resource_id", `{"item":{"id":null,"conversationId":"group_allow"}}`},
			{"empty_resource_id", `{"item":{"id":"","conversationId":"group_allow"}}`},
			{"duplicate_keys", `{"item":{"id":"m1","conversationId":"group_allow","conversationId":"group_other"}}`},
			{"nested_duplicate_keys", `{"item":{"id":"m1","conversation":{"id":"group_other","id":"group_allow"}}}`},
			{"multiple_envelopes", `{"item":{"id":"m1","conversationId":"group_allow"},"message":{"id":"m1","conversationId":"group_other"}}`},
			{"non_string_conv_id", `{"item":{"id":"m1","conversationId":12345}}`},
			{"root_envelope_conflict", `{"conversationId":"group_other","item":{"id":"m1","conversationId":"group_allow"}}`},
			{"outer_resource_id_conflict", `{"id":"m_other","item":{"id":"m1","conversationId":"group_allow"}}`},
		}
		for _, tc := range badHTTP {
			if got, err := parseAuthoritativeGateConversationID([]byte(tc.body), "messages", "m1"); err == nil {
				t.Errorf("%s: expected error, got convID=%q", tc.name, got)
			}
		}
		if got, err := parseAuthoritativeGateConversationID([]byte(`{"item":{"id":"m1","conversationId":"group_allow"}}`), "messages", "m1"); err != nil || got != "group_allow" {
			t.Fatalf("valid lookup failed: got=%q err=%v", got, err)
		}
		badCLI := []struct {
			name string
			body string
		}{
			{"missing_message_id", `{"data":{"message":{"chat_id":"oc_1"}}}`},
			{"root_duplicate_keys", `{"data":{"message":{"message_id":"om_1","chat_id":"oc_1"}},"data":{"message":{"message_id":"om_1","chat_id":"oc_2"}}}`},
			{"nested_data_duplicate_keys", `{"data":{"message":{"message_id":"om_1","chat_id":"oc_other","chat_id":"oc_1"}}}`},
			{"nested_items_duplicate_keys", `{"data":{"items":[{"message_id":"om_1","chat_id":"oc_other","chat_id":"oc_1"}]}}`},
			{"both_items_and_message_same_value", `{"data":{"items":[{"message_id":"om_1","chat_id":"oc_1"}],"message":{"message_id":"om_1","chat_id":"oc_1"}}}`},
			{"outer_field_alongside_data", `{"chat_id":"oc_other","data":{"items":[{"message_id":"om_1","chat_id":"oc_1"}]}}`},
			{"data_sibling_chat_id_conflict", `{"data":{"chat_id":"oc_other","items":[{"message_id":"om_1","chat_id":"oc_1"}]}}`},
			{"data_sibling_message_id_conflict", `{"data":{"message_id":"om_other","message":{"message_id":"om_1","chat_id":"oc_1"}}}`},
			{"outer_feed_id_alongside_data", `{"feed_id":"oc_other","data":{"items":[{"message_id":"om_1","chat_id":"oc_1"}]}}`},
			{"item_chatId_alias_conflict", `{"data":{"items":[{"message_id":"om_1","chat_id":"oc_1","chatId":"oc_other"}]}}`},
			{"item_messageId_alias_conflict", `{"data":{"items":[{"message_id":"om_1","messageId":"om_other","chat_id":"oc_1"}]}}`},
			{"item_nested_chat_conflict", `{"data":{"items":[{"message_id":"om_1","chat_id":"oc_1","chat":{"id":"oc_other"}}]}}`},
			{"item_null_chatId_alias", `{"data":{"items":[{"message_id":"om_1","chat_id":"oc_1","chatId":null}]}}`},
			{"item_null_nested_chat_id", `{"data":{"items":[{"message_id":"om_1","chat_id":"oc_1","chat":{"id":null}}]}}`},
			{"outer_chat_alongside_data", `{"chat":{"id":"oc_other"},"data":{"items":[{"message_id":"om_1","chat_id":"oc_1"}]}}`},
			{"data_sibling_conversation_conflict", `{"data":{"conversation":{"id":"oc_other"},"items":[{"message_id":"om_1","chat_id":"oc_1"}]}}`},
			{"null_data_with_outer_items", `{"data":null,"items":[{"message_id":"om_1","chat_id":"oc_1"}]}`},
		}
		for _, tc := range badCLI {
			if got, err := decodeLarkSelfDMMessageChatID([]byte(tc.body), "om_1"); err == nil {
				t.Errorf("CLI %s: expected error, got %q", tc.name, got)
			}
		}
	})

	// P2-2: Real HTTP GET lookup -> bound grant -> gateProxy.ServeHTTP execution end-to-end
	// for both /threads/<id>/replies and OpenAPI /open-apis/im/v1/messages/<id>/reply.
	t.Run("p2_2_thread_replies_and_openapi_reply_e2e_via_proxy", func(t *testing.T) {
		feishuResolveReplyConversationID = defaultResolveFeishuReplyConversationID
		var gotPosts []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/threads/thr_allow":
				_, _ = w.Write([]byte(`{"item":{"id":"thr_allow","conversationId":"group_allow"}}`))
			case r.Method == http.MethodGet && r.URL.Path == "/open-apis/im/v1/messages/om_allow_openapi":
				_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"message_id":"om_allow_openapi","chat_id":"group_allow"}]}}`))
			case r.Method == http.MethodPost:
				gotPosts = append(gotPosts, r.URL.Path)
				_, _ = w.Write([]byte(`{"ok":true}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		pol := proto.CommandGatePolicy{
			FeishuAllowTargets:             targets,
			AllowlistOverridesConfirmRules: true,
		}
		n, fh := setupOLConfirmOverrideNode(t, pol, false,
			proto.LarkRule{Method: "POST", Path: "/threads/**", Action: "confirm"},
			proto.LarkRule{Method: "POST", Path: "/open-apis/im/v1/messages/**", Action: "confirm"},
		)
		n.mu.Lock()
		n.larkCfg.Gates[0].BaseEnv = "OL_BASE"
		n.larkCfg.Gates[0].PathPrefix = ""
		n.larkCfg.Gates[0].Env = map[string]string{"OL_BASE": srv.URL}
		n.mu.Unlock()
		gp := n.gates()
		gp.mu.Lock()
		gp.keys["k_p22"] = gateKey{command: "ol", session: testThread}
		gp.mu.Unlock()

		for _, tc := range []struct {
			cmd  string
			path string
			body string
		}{
			{`ol POST /threads/thr_allow/replies '{"text":"thread reply"}'`, "/threads/thr_allow/replies", `{"text":"thread reply"}`},
			{`ol POST /open-apis/im/v1/messages/om_allow_openapi/reply '{"msg_type":"text","content":"{\"text\":\"openapi reply\"}"}'`, "/open-apis/im/v1/messages/om_allow_openapi/reply", `{"msg_type":"text","content":"{\"text\":\"openapi reply\"}"}`},
		} {
			out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), tc.cmd,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil || out.decision != "allow" || len(fh.interactions()) != 0 {
				t.Fatalf("%s: expected allow via real GET lookup, got out=%+v err=%v cards=%d", tc.path, out, err, len(fh.interactions()))
			}
			req := httptest.NewRequest(http.MethodPost, "/k_p22"+tc.path, bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			gp.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: proxy execution failed with status=%d body=%s", tc.path, rec.Code, rec.Body.String())
			}
		}
		if len(gotPosts) != 2 || gotPosts[0] != "/threads/thr_allow/replies" || gotPosts[1] != "/open-apis/im/v1/messages/om_allow_openapi/reply" {
			t.Fatalf("unexpected upstream POSTs: %v", gotPosts)
		}

		// R3 P0-2: Relayed gate reply lookup requires non-empty RouteDigest and forwards it as ExpectedRouteDigest on POST.
		var relayMu sync.Mutex
		var sawExpectedDigest string
		relayDigest := "relay-route-sha256-v1"
		nRel, hubRel := runtimeNode(t)
		relCfg := olCfg(proto.LarkRule{Method: "POST", Path: "/messages/**", Action: "confirm"})
		relCfg.Gates[0].Command = "ol"
		relCfg.Gates[0].Script = "lark/scripts/ol.sh"
		relCfg.Gates[0].Plugin = "lark"
		relCfg.Gates[0].Relay = true
		relCfg.Gates[0].RelayRouteDigest = "relay-route-sha256-v1"
		relCfg.Gates[0].PathPrefix = ""
		relCfg.Gates[0].Auth = &proto.GateAuth{}
		relCfg.Policy = pol
		nRel.mu.Lock()
		nRel.larkCfg, nRel.larkCfgAt = relCfg, time.Now().Add(time.Hour)
		nRel.procs[testThread] = &assistantProc{id: testThread, agent: "claude", exited: make(chan struct{})}
		nRel.mu.Unlock()
		nRel.persistModes(testThread, proto.ModeBypass, "")
		hubRel.mu.Lock()
		baseRelAnswer := hubRel.answer
		hubRel.answer = func(method string, raw json.RawMessage) (any, error, bool) {
			if method == proto.MethodGateRelay {
				var p proto.GateRelayParams
				_ = json.Unmarshal(raw, &p)
				relayMu.Lock()
				rd := relayDigest
				if p.Method != http.MethodGet {
					sawExpectedDigest = p.ExpectedRouteDigest
				}
				relayMu.Unlock()
				if p.Method == http.MethodGet {
					return proto.GateRelayAnswer{Status: http.StatusOK, Body: []byte(`{"item":{"id":"m_rel","conversationId":"group_allow"}}`), RouteDigest: rd}, nil, true
				}
				return proto.GateRelayAnswer{Status: http.StatusOK, Body: []byte(`{"ok":true}`), RouteDigest: rd}, nil, true
			}
			if method == "interaction.create" {
				return proto.Resolution{Allow: boolp(false)}, nil, true
			}
			if baseRelAnswer != nil {
				return baseRelAnswer(method, raw)
			}
			return nil, nil, false
		}
		hubRel.mu.Unlock()
		outRel, err := nRel.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /messages/m_rel/replies '{"text":"relayed"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || outRel.decision != "allow" {
			t.Fatalf("relayed reply with RouteDigest should allow: out=%+v err=%v", outRel, err)
		}
		gpRel := nRel.gates()
		gpRel.mu.Lock()
		gpRel.keys["k_rel"] = gateKey{command: "ol", session: testThread}
		gpRel.mu.Unlock()
		relReq := httptest.NewRequest(http.MethodPost, "/k_rel/messages/m_rel/replies", bytes.NewBufferString(`{"text":"relayed"}`))
		relReq.Header.Set("Content-Type", "application/json")
		relRec := httptest.NewRecorder()
		gpRel.ServeHTTP(relRec, relReq)
		relayMu.Lock()
		gotDigest := sawExpectedDigest
		relayDigest = ""
		relayMu.Unlock()
		if relRec.Code != http.StatusOK || gotDigest != "relay-route-sha256-v1" {
			t.Fatalf("relayed POST must forward ExpectedRouteDigest: status=%d got=%q", relRec.Code, gotDigest)
		}
		// Empty RouteDigest from older/unbound Hub must fail closed to confirmation card.
		outUnbound, err := nRel.larkCheckOutcome(context.Background(), testThread, t.TempDir(),
			`ol POST /messages/m_rel/replies '{"text":"unbound relay"}'`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || outUnbound.decision == "allow" {
			t.Fatalf("relayed reply with empty RouteDigest must fail closed: out=%+v err=%v", outUnbound, err)
		}
		// Empty RelayRouteDigest on a relayed gate must refuse grant minting and edit approval.
		noDigestCfg := relCfg
		noDigestCfg.Gates = slices.Clone(relCfg.Gates)
		noDigestCfg.Gates[0].RelayRouteDigest = ""
		nRel.mu.Lock()
		nRel.larkCfg = noDigestCfg
		nRel.larkCfgGen++
		noDigestSnap := nRel.assistantLarkSnapshotLocked()
		nRel.mu.Unlock()
		if nRel.grantBoundGateCalls(noDigestSnap, testThread, []larkCall{{Gate: 0, Method: "POST", Path: "/messages/m_rel/replies"}}, proto.LarkLetThrough{Kind: proto.LarkThroughCard}) {
			t.Fatalf("relayed gate with empty RelayRouteDigest must refuse grant minting")
		}
		if larkGateRead(noDigestCfg.Gates[0], larkCall{Gate: 0, Method: http.MethodGet, Path: "/contacts/my-link"}) {
			t.Fatalf("side-effecting Agent API GET on relayed gate must not be classified as read-only")
		}
		if err := nRel.applyLarkProxyEdit(context.Background(), relCfg, "", testThread, proto.LarkLetThrough{Kind: proto.LarkThroughCard},
			larkCall{Gate: 0, Method: "POST", Path: "/conversations/group_allow/messages", Body: `{"text":"old"}`}, "new"); err == nil {
			t.Fatalf("applyLarkProxyEdit must reject empty cardGateRoutingDigest")
		}
	})
}

func TestFeishuAllowlistSupportsConnectorBoundFeishuPlugin(t *testing.T) {
	needsLarkGate(t)
	pol := proto.CommandGatePolicy{
		AllowlistOverridesConfirmRules: true,
		DisableBuiltinRules:            true,
		FeishuAllowTargets: &proto.FeishuAllowTargets{
			ConversationIDs: []proto.FeishuTargetID{"group_allow"},
			AllowDocsWrite:  true,
		},
		Rules: []proto.CommandGateRule{
			{
				Name:        "confirm-ext-lark-send-messages",
				Executables: []string{"ol", "ol.sh"},
				Regex:       `(?i)(?:^|[\s;&|('"])(?:[^\s;&|'\"()]*/)?ol(?:\.sh)?\s+(?:POST|PUT|PATCH|DELETE)\s+['"]?/(?:conversations/[^/\s'"]+/(?:messages|encrypted-messages)|messages|threads)(?:[\s'"?;&|)/]|$)`,
				Action:      proto.CommandGateActionConfirm,
				Reason:      "Sending Feishu messages requires confirmation",
			},
		},
	}

	makeNode := func(pluginID, connectorID, command string) (*Node, *fakeHub, string) {
		n, fh, _, work := newBypassScriptPolicyTestNode(t, pol, proto.ModeBypass, true)
		n.larkCfg.Gates[0].Plugin = pluginID
		n.larkCfg.Gates[0].Connector = connectorID
		if command != "" {
			n.larkCfg.Gates[0].Command = command
		}
		n.larkCfg.Gates[0].Rules = []proto.LarkRule{
			{Method: "GET", Path: "**", Action: "allow"},
			{Method: "*", Path: "**", Action: "confirm"},
		}
		return n, fh, work
	}

	t.Run("connector_bound_feishu_plugin_allows_group_allow_with_jq_pipe", func(t *testing.T) {
		n, fh, work := makeNode("partner-ext", "lark", "ol")
		cmd := `timeout 40 ol POST /conversations/group_allow/messages '{"text":"hello team"}' | jq -c '{id: .id}'`
		res, err := n.larkCheckOutcome(context.Background(), testThread, work, cmd,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil || res.decision != "allow" || len(fh.interactions()) != 0 {
			t.Fatalf("connector-bound lark plugin + allowlist group must allow with 0 cards: decision=%q code=%q err=%v cards=%d",
				res.decision, res.reasonCode, err, len(fh.interactions()))
		}
	})

	t.Run("connector_bound_feishu_plugin_still_blocks_other_group_and_dm", func(t *testing.T) {
		for _, cmd := range []string{
			`ol POST /conversations/group_other/messages '{"text":"hello"}'`,
			`ol POST /messages '{"open_id":"ou_other","text":"hi"}'`,
		} {
			n, fh, work := makeNode("partner-ext", "lark", "ol")
			res, err := n.larkCheckOutcome(context.Background(), testThread, work, cmd,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil || res.decision == "allow" || len(fh.interactions()) != 1 {
				t.Fatalf("non-allowlisted target %q must emit 1 confirm card: decision=%q err=%v cards=%d",
					cmd, res.decision, err, len(fh.interactions()))
			}
		}
	})

	t.Run("non_feishu_and_suffix_mimic_plugins_stay_blocked", func(t *testing.T) {
		for _, tc := range []struct {
			plugin string
			conn   string
		}{
			{"github", ""},
			{"starlark", ""},
			{"starlark", "star"},
			{"lark", proto.GateConnectorUnverified},
			{"feishu", proto.GateConnectorUnverified},
			{"larkcli", proto.GateConnectorUnverified},
		} {
			n, fh, work := makeNode(tc.plugin, tc.conn, "ol")
			cmd := `ol POST /conversations/group_allow/messages '{"text":"spoofed"}'`
			res, err := n.larkCheckOutcome(context.Background(), testThread, work, cmd,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil || res.decision == "allow" || len(fh.interactions()) != 1 {
				t.Fatalf("plugin=%q connector=%q must NOT be auto-approved: decision=%q err=%v cards=%d",
					tc.plugin, tc.conn, res.decision, err, len(fh.interactions()))
			}
		}
	})

	t.Run("connector_change_invalidates_digests_and_revokes_allowlist_override", func(t *testing.T) {
		gLark := proto.CommandGate{Plugin: "partner-ext", Connector: "lark", Command: "ol",
			Rules: []proto.LarkRule{{Method: "POST", Path: "/conversations/*/messages", Action: "confirm"}}}
		for _, nextConn := range []string{"", "other", proto.GateConnectorUnverified} {
			gNext := gLark
			gNext.Connector = nextConn
			if gateRoutingAuthDigest(gLark) == gateRoutingAuthDigest(gNext) {
				t.Fatalf("gateRoutingAuthDigest did not change for lark -> %q", nextConn)
			}
			if assistantLarkBindingDigest(proto.AssistantLark{Gates: []proto.CommandGate{gLark}}) ==
				assistantLarkBindingDigest(proto.AssistantLark{Gates: []proto.CommandGate{gNext}}) {
				t.Fatalf("assistantLarkBindingDigest did not change for lark -> %q", nextConn)
			}
		}

		// Real hub refresh path via assistant.lark RPC:
		// Case A: partner-ext revoking lark -> "" increments larkCfgGen and blocks follow-up call.
		// Case B: reserved plugin "lark" receiving Connector="_unverified" increments larkCfgGen and does NOT fall back to Plugin.
		for _, tc := range []struct {
			name     string
			plugin   string
			nextConn string
		}{
			{name: "partner_ext_lark_to_empty", plugin: "partner-ext", nextConn: ""},
			{name: "reserved_plugin_lark_to_unverified", plugin: "lark", nextConn: proto.GateConnectorUnverified},
		} {
			t.Run(tc.name, func(t *testing.T) {
				n, _, work := makeNode(tc.plugin, "lark", "ol")
				n.mu.Lock()
				baseCfg := n.larkCfg
				baseCfg.Gates = slices.Clone(n.larkCfg.Gates)
				n.mu.Unlock()

				var mu sync.Mutex
				hubCfg := baseCfg
				hubCfg.Gates = slices.Clone(baseCfg.Gates)
				var asked []proto.Interaction

				ctx, cancel := context.WithCancel(context.Background())
				n2hR, n2hW := io.Pipe()
				h2nR, h2nW := io.Pipe()
				n.peer = rpc.New("n", n2hW)
				hub := rpc.New("h", h2nW)
				hub.OnRequest = func(_ context.Context, method string, params json.RawMessage) (any, error) {
					switch method {
					case "assistant.lark":
						mu.Lock()
						c := hubCfg
						c.Gates = slices.Clone(hubCfg.Gates)
						mu.Unlock()
						return c, nil
					case "interaction.create":
						var p struct {
							Interaction proto.Interaction `json:"interaction"`
						}
						_ = json.Unmarshal(params, &p)
						mu.Lock()
						asked = append(asked, p.Interaction)
						mu.Unlock()
						no := false
						return proto.Resolution{Allow: &no}, nil
					default:
						return map[string]any{}, nil
					}
				}
				go func() { _ = hub.Serve(ctx, n2hR) }()
				go func() { _ = n.peer.Serve(ctx, h2nR) }()
				t.Cleanup(func() { cancel(); _ = n2hW.Close(); _ = h2nW.Close() })

				n.mu.Lock()
				n.larkCfgAt = time.Time{}
				n.larkCfgInvalid = true
				n.mu.Unlock()
				snap1 := n.assistantLarkSnapshot(ctx)
				gen1 := n.assistantLarkGen()
				if len(snap1.cfg.Gates) != 1 || snap1.cfg.Gates[0].Connector != "lark" {
					t.Fatalf("expected refreshed connector=lark, got %+v", snap1.cfg.Gates)
				}

				cmd := `ol POST /conversations/group_allow/messages '{"text":"first"}'`
				res1, err := n.larkCheckOutcome(ctx, testThread, work, cmd,
					proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
				if err != nil || res1.decision != "allow" || len(asked) != 0 {
					t.Fatalf("initial connector=lark must allow: decision=%q err=%v cards=%d", res1.decision, err, len(asked))
				}

				mu.Lock()
				hubCfg.Gates[0].Connector = tc.nextConn
				mu.Unlock()
				n.mu.Lock()
				n.larkCfgAt = time.Time{}
				n.mu.Unlock()
				snap2 := n.assistantLarkSnapshot(ctx)
				gen2 := n.assistantLarkGen()
				if gen2 <= gen1 {
					t.Fatalf("expected larkCfgGen to increment on Connector change lark -> %q: gen1=%d gen2=%d",
						tc.nextConn, gen1, gen2)
				}
				if len(snap2.cfg.Gates) != 1 || snap2.cfg.Gates[0].Connector != tc.nextConn {
					t.Fatalf("expected refreshed connector=%q, got %+v", tc.nextConn, snap2.cfg.Gates)
				}

				res2, err := n.larkCheckOutcome(ctx, testThread, work, cmd,
					proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
				if err != nil || res2.decision == "allow" || len(asked) != 1 {
					t.Fatalf("after connector refresh to %q, follow-up must NOT stay allowed: decision=%q err=%v cards=%d",
						tc.nextConn, res2.decision, err, len(asked))
				}
			})
		}
	})

	t.Run("rolling_upgrade_old_node_ignores_connector_cannot_fallback_to_reserved_plugin", func(t *testing.T) {
		// New Hub rewrites untrusted reserved Feishu Plugin IDs (e.g. "feishu" -> "_unverified:feishu").
		// Simulate an older node that drops unknown CommandGate.Connector during JSON unmarshal:
		// even with Connector="", the rewritten Plugin is non-empty and non-reserved so neither
		// Plugin fallback nor Command fallback can classify it as Feishu.
		legacyGate := proto.CommandGate{
			Plugin:    proto.GateConnectorUnverified + ":feishu",
			Connector: "",
			Command:   "ol",
		}
		if isFeishuCommandGate(legacyGate) {
			t.Fatal("Hub-rewritten untrusted gate must NOT match Feishu on an older node dropping Connector")
		}
	})

	t.Run("scoped_feishu_rule_matches_verified_connector_lark_on_partner_plugin", func(t *testing.T) {
		cfg := proto.AssistantLark{
			Gates: []proto.CommandGate{{Plugin: "partner-ext", Connector: "lark", Command: "ol"}},
		}
		rule := proto.FeishuScopedAllowRule{
			Connector: "lark",
			Action:    "POST /open-apis/im/v1/messages",
			Targets:   &proto.FeishuAllowTargets{ConversationIDs: []proto.FeishuTargetID{"oc_123"}},
		}
		call := larkCall{Gate: 0, Method: "POST", Path: "/open-apis/im/v1/messages"}
		if !scopedFeishuRuleMatchesCall(cfg, rule, call) {
			t.Fatal("scoped rule with Connector='lark' must match gate with Plugin='partner-ext', Connector='lark'")
		}
		unverifiedCfg := proto.AssistantLark{
			Gates: []proto.CommandGate{{Plugin: "lark", Connector: proto.GateConnectorUnverified, Command: "ol"}},
		}
		if scopedFeishuRuleMatchesCall(unverifiedCfg, rule, call) {
			t.Fatal("scoped rule must NEVER match an _unverified gate")
		}
	})
}

// TestReplyInAllowedConversation: a plain reply to a message of an allowed conversation passes the rules named in
// allow_replies_past_rules without a card; whatever else the confirm rules cover still asks, and reads gain no card.
func TestReplyInAllowedConversation(t *testing.T) {
	needsLarkGate(t)
	const allowed, other, person = "7000000000000000001", "7000000000000000002", "7000000000000000003"
	var lookups []string
	mux := http.NewServeMux()
	answer := func(id, body string) {
		mux.HandleFunc("/agent/v1/messages/"+id, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Errorf("the gate sent %s %s: a check only reads", r.Method, r.URL.Path)
			}
			lookups = append(lookups, r.URL.Path)
			_, _ = w.Write([]byte(body))
		})
	}
	answer("101", `{"item":{"id":"101","feedId":"`+allowed+`","chatType":"group","text":"q"},"attachments":[]}`)
	answer("102", `{"item":{"id":"102","feedId":"`+other+`","chatType":"group"}}`)
	answer("103", `{"item":{"id":"103","feedId":"`+person+`","chatType":"p2p"}}`)
	answer("104", `{"item":{"id":"101","feedId":"`+allowed+`"}}`)                      // another message's answer
	answer("105", `{"item":{"id":"105"}}`)                                             // no conversation
	answer("106", `{"item":{"id":"106","feedId":"`+allowed+`"`)                        // cut off
	answer("107", `{"item":{"id":"107","feedId":"`+allowed+`","chatId":"`+other+`"}}`) // two conversations
	answer("108", `{"item":{"id":"108","feedId":"`+allowed+`1"}}`)                     // allowed ID as a prefix only
	answer("112", `{"item":{"id":"112","feedId":"`+allowed+`"},"error":{"code":"PARTIAL"}}`)
	answer("113", `{"ok":false,"item":{"id":"113","feedId":"`+allowed+`"}}`)
	answer("114", `{"thread":{"id":"114","feedId":"`+allowed+`"}}`)
	answer("115", `{"item":{"id":"115","feedId":"`+allowed+`","conversationID":"`+other+`"}}`)
	answer("116", `{"item":{"id":"116","feedId":"`+allowed+`","feed":{"id":"`+other+`"}}}`)
	answer("109", `{"error":{"code":"MESSAGE_NOT_FOUND"},"feedId":"`+allowed+`"}`) // an error naming the conversation
	answer("117", `{"item":{"id":"117","messageID":"101","feedId":"`+allowed+`"}}`)
	answer("118", `{"item":{"id":"118","feedId":"`+allowed+`","Feed":{"ID":"`+other+`"}}}`)
	answer("119", `{"Error":{"code":"PARTIAL"},"item":{"id":"119","feedId":"`+allowed+`"}}`)
	mux.HandleFunc("/agent/v1/messages/120", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(`{"item":{"id":"120","feedId":"` + allowed + `"}}`))
	})
	mux.HandleFunc("/agent/v1/messages/110", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "{}", 500) })
	mux.HandleFunc("/agent/v1/messages/111", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }) // times out
	srv := httptest.NewServer(mux)
	defer srv.Close()

	policy := proto.CommandGatePolicy{
		FeishuAllowTargets:    &proto.FeishuAllowTargets{ConversationIDs: []proto.FeishuTargetID{allowed}},
		AllowRepliesPastRules: []string{"confirm-messages"},
		Rules: []proto.CommandGateRule{{
			Name:        "confirm-messages",
			Executables: []string{"ol", "ol.sh"},
			Regex:       `(?i)\bol\s+(?:POST|PUT|PATCH|DELETE)\s+['"]?/(?:messages|threads|conversations)\b`,
			Action:      proto.CommandGateActionConfirm,
		}},
	}
	connector := []proto.LarkRule{
		{Method: "POST", Path: "/messages/**", Action: "confirm"},
		{Method: "*", Path: "**", Action: "allow"},
	}
	check := func(t *testing.T, policy proto.CommandGatePolicy, mode, command string, rules []proto.LarkRule) (larkCheckOutcome, int, *Node) {
		t.Helper()
		n, fh := setupOLConfirmOverrideNode(t, policy, false, rules...)
		n.mu.Lock()
		n.larkCfg.Gates[0].BaseEnv = "OL_BASE"
		n.larkCfg.Gates[0].PathPrefix = "/agent/v1"
		n.larkCfg.Gates[0].Env = map[string]string{"OL_BASE": srv.URL}
		n.mu.Unlock()
		n.persistModes(testThread, mode, "")
		out, err := n.larkCheckOutcome(context.Background(), testThread, t.TempDir(), command,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		return out, len(fh.interactions()), n
	}

	for _, command := range []string{
		`ol POST /messages/101/replies '{"text":"done"}'`,
		`ol POST /messages/101/reply '{"text":"done"}'`,
		`timeout 60 ol POST /messages/101/replies '{"text":"done","replyMode":"thread"}'`,
		`ol POST "/messages/101/replies" '{"text":"@A done","mentions":[{"userId":"1","name":"A"}],"replyMode":"thread"}'`,
		`timeout 110 ol POST /messages/101/replies '{"text":"done"}' 2>&1 | head -c 600`,
		`ol POST /messages/101/replies '{"text":"done"}' 2>/dev/null | tail -n 5 | wc -c`,
		`ol POST /messages/101/replies '{"text":"it'\''s done"}' | jq '.id' -r`,
		`ol POST /messages/101/replies '{"text":"done"}' 2>&1 | jq -c '{id:(.message.id//.id//null), err:(.error//null)}' 2>/dev/null | cut -c1-300`,
	} {
		t.Run("allow/"+command, func(t *testing.T) {
			lookups = nil
			out, cards, n := check(t, policy, proto.ModeBypass, command, connector)
			if out.decision != "allow" || out.reasonCode != "allowed_conversation_reply" || cards != 0 || !slices.Equal(lookups, []string{"/agent/v1/messages/101"}) {
				t.Fatalf("out=%+v cards=%d lookups=%v, want one lookup and no card", out, cards, lookups)
			}
			gp := n.gates()
			gp.mu.Lock()
			grants := len(gp.grants)
			gp.mu.Unlock()
			if grants != 1 {
				t.Fatalf("grants=%d, want exactly the reply's", grants)
			}
		})
	}

	body := `'{"text":"hi"}'`
	for _, tc := range []struct{ name, command string }{
		{"another group", `ol POST /messages/102/replies ` + body},
		{"a person", `ol POST /messages/103/replies ` + body},
		{"answer about another message", `ol POST /messages/104/replies ` + body},
		{"answer without a conversation", `ol POST /messages/105/replies ` + body},
		{"answer cut off", `ol POST /messages/106/replies ` + body},
		{"answer with two conversations", `ol POST /messages/107/replies ` + body},
		{"conversation with the allowed one as prefix", `ol POST /messages/108/replies ` + body},
		{"answer with an error beside the message", `ol POST /messages/112/replies ` + body},
		{"answer that says it failed", `ol POST /messages/113/replies ` + body},
		{"a thread instead of the message", `ol POST /messages/114/replies ` + body},
		{"another conversation under another spelling", `ol POST /messages/115/replies ` + body},
		{"another conversation nested", `ol POST /messages/116/replies ` + body},
		{"another message under another spelling", `ol POST /messages/117/replies ` + body},
		{"another conversation nested under another spelling", `ol POST /messages/118/replies ` + body},
		{"an error under another spelling", `ol POST /messages/119/replies ` + body},
		{"a partial answer", `ol POST /messages/120/replies ` + body},
		{"jq on a directory", `ol POST /messages/101/replies ` + body + ` | jq ~`},
		{"error answer", `ol POST /messages/109/replies ` + body},
		{"lookup fails", `ol POST /messages/110/replies ` + body},
		{"lookup times out", `ol POST /messages/111/replies ` + body},
		{"made-up message", `ol POST /messages/999/replies ` + body},
		{"forward", `ol POST /messages/101/forward '{"to":["1"]}'`},
		{"recall", `ol POST /messages/101/recall`},
		{"group recall", `ol POST /messages/101/group-recall`},
		{"urgent", `ol POST /messages/101/urgent '{"type":"app"}'`},
		{"reaction", `ol POST /messages/101/reactions '{"key":"OK"}'`},
		{"edit", `ol PATCH /messages/101 ` + body},
		{"delete", `ol DELETE /messages/101`},
		{"longer path", `ol POST /messages/101/replies/forward ` + body},
		{"trailing slash", `ol POST /messages/101/replies/ ` + body},
		{"query", `ol POST "/messages/101/replies?feedId=2" ` + body},
		{"other method by flag", `ol POST /messages/101/replies ` + body + ` -X DELETE`},
		{"other account by header", `ol POST /messages/101/replies ` + body + ` -H "x-example-account: 2"`},
		{"body names another conversation", `ol POST /messages/101/replies '{"text":"hi","feedId":"` + other + `"}'`},
		{"body with a side effect", `ol POST /messages/101/replies '{"text":"hi","autoRecall":true}'`},
		{"body with a nested target", `ol POST /messages/101/replies '{"text":"hi","mentions":[{"userId":"1","feedId":"2"}]}'`},
		{"body with a field of another form", `ol POST /messages/101/replies '{"text":"hi","replyMode":{"feedId":"2"}}'`},
		{"body without text", `ol POST /messages/101/replies '{"replyMode":"thread"}'`},
		{"body field twice", `ol POST /messages/101/replies '{"text":"hi","text":"other"}'`},
		{"output to a file", `ol POST /messages/101/replies ` + body + ` > ./out.json`},
		{"output to xargs", `ol POST /messages/101/replies ` + body + ` | xargs echo`},
		{"errors to a file", `ol POST /messages/101/replies ` + body + ` 2> ./err`},
		{"output to /dev/null and a file", `ol POST /messages/101/replies ` + body + ` 2>/dev/null > ./out`},
		{"head on a file", `ol POST /messages/101/replies ` + body + ` | head -5 ./notes`},
		{"wc on a file", `ol POST /messages/101/replies ` + body + ` | wc -c ./notes`},
		{"cut on a file", `ol POST /messages/101/replies ` + body + ` | cut -c1-5 ./notes`},
		{"tail that follows", `ol POST /messages/101/replies ` + body + ` | tail -f`},
		{"tail that follows a file", `ol POST /messages/101/replies ` + body + ` | tail -n 5 --follow=name ./notes`},
		{"jq on a file", `ol POST /messages/101/replies ` + body + ` | jq . ./notes.json`},
		{"jq program file", `ol POST /messages/101/replies ` + body + ` | jq -f ./p.jq`},
		{"jq program file in a flag group", `ol POST /messages/101/replies ` + body + ` | jq -rf ./p.jq`},
		{"jq long program file", `ol POST /messages/101/replies ` + body + ` | jq --from-file ./p.jq`},
		{"jq rawfile", `ol POST /messages/101/replies ` + body + ` | jq --rawfile a ./notes .`},
		{"jq slurpfile", `ol POST /messages/101/replies ` + body + ` | jq --slurpfile a ./notes .`},
		{"jq module path", `ol POST /messages/101/replies ` + body + ` | jq -L ./lib .`},
		{"jq env", `ol POST /messages/101/replies ` + body + ` | jq env`},
		{"jq env in a string", `ol POST /messages/101/replies ` + body + ` | jq '"\\(env.HOME)"'`},
		{"jq $ENV", `ol POST /messages/101/replies ` + body + ` | jq '$ENV.HOME'`},
		{"jq import", `ol POST /messages/101/replies ` + body + ` | jq 'import "a" as a; .'`},
		{"jq include", `ol POST /messages/101/replies ` + body + ` | jq 'include "a"; .'`},
		{"two replies", `ol POST /messages/101/replies ` + body + `; ol POST /messages/101/replies ` + body},
		{"reply and a send elsewhere", `ol POST /messages/101/replies ` + body + ` && ol POST /conversations/2/messages ` + body},
	} {
		t.Run("ask/"+tc.name, func(t *testing.T) {
			if out, cards, _ := check(t, policy, proto.ModeBypass, tc.command, connector); out.decision != "deny" || cards != 1 {
				t.Fatalf("%q: out=%+v cards=%d, want one card", tc.command, out, cards)
			}
		})
	}
	// These are refused before any rule, or have never been a call the gate can read.
	for _, command := range []string{
		`ol POST /messages/101/../102/replies ` + body,
		`ol POST /messages/../messages/101/replies ` + body,
		`ol POST /messages/%2e%2e/replies ` + body,
		`ol POST /messages/101/replies/../forward ` + body,
		`ID=101; ol POST /messages/$ID/replies ` + body,
		`ol POST /messages/101/replies "$(cat ./body.json)"`,
		`ol POST /messages/$(echo 101)/replies ` + body,
		`cd /tmp && ol POST /messages/101/replies ` + body + ` && rm -rf ./x`,
		`ol POST /messages/101/replies ` + body + ` | cat`,
		`ol POST /messages/101/replies ` + body + ` | tee ./out`,
		`ol POST /messages/101/replies ` + body + ` | sh`,
		`bash -c "ol POST /messages/101/replies '{}'"`,
	} {
		t.Run("not allowed/"+command, func(t *testing.T) {
			lookups = nil
			if out, cards, _ := check(t, policy, proto.ModeBypass, command, connector); out.decision != "deny" || len(lookups) != 0 {
				t.Fatalf("out=%+v cards=%d lookups=%v, want a refusal or a card, and no lookup", out, cards, lookups)
			}
		})
	}
	// Reads and read-only compounds stay without a card: this switch adds none (allowlist_overrides_confirm_rules does).
	for _, command := range []string{
		`ol GET /messages/101`,
		`ol GET /messages/101 | head -c 300; echo ---; ol --help | head -5`,
		`ol GET /me; which ol; ls /tmp`,
	} {
		t.Run("read/"+command, func(t *testing.T) {
			if out, cards, _ := check(t, policy, proto.ModeBypass, command, connector); out.decision == "deny" || cards != 0 {
				t.Fatalf("out=%+v cards=%d, want no card", out, cards)
			}
		})
	}

	const reply = `ol POST /messages/101/replies '{"text":"done"}'`
	asks := func(name string, policy proto.CommandGatePolicy, mode string, rules []proto.LarkRule) {
		t.Run(name, func(t *testing.T) {
			if out, _, _ := check(t, policy, mode, reply, rules); out.decision != "deny" {
				t.Fatalf("out=%+v, want a card or a refusal", out)
			}
		})
	}
	off := policy.Clone()
	off.AllowRepliesPastRules = nil
	asks("switch off", off, proto.ModeBypass, connector)
	asks("outside Full access", policy, proto.ModeDefault, connector)
	empty := policy.Clone()
	empty.FeishuAllowTargets = nil
	asks("no allowed conversation", empty, proto.ModeBypass, connector)
	hold := policy.Clone()
	hold.Rules = append(hold.Rules, proto.CommandGateRule{Name: "any-done", Regex: `done`, Action: proto.CommandGateActionConfirm})
	asks("another confirm rule matches", hold, proto.ModeBypass, connector)
	asks("a rule in a list that names another", func() proto.CommandGatePolicy {
		p := policy.Clone()
		p.Rules = append(p.Rules, proto.CommandGateRule{Name: "other", Regex: `^never$`, Action: proto.CommandGateActionConfirm})
		p.AllowRepliesPastRules = []string{"other"}
		return p
	}(), proto.ModeBypass, connector)
	// A rule nobody named asks, whatever it looks at: a word or number of the text, what the text lacks, the route.
	const long = "7313812345678000001"
	answer(long, `{"item":{"id":"`+long+`","feedId":"`+allowed+`"}}`)
	for _, regex := range []string{`done`, `\d{17}[\dXx]`, `/messages/\d+.*1[3-9]\d{9}`, `/messages/\S+\s+'[^@]*'`, `^[^\p{Han}]*$`, `/replies '.{0,80}'`, `/messages/`, `\bol\s+POST\b`} {
		t.Run("a rule not named/"+regex, func(t *testing.T) {
			p := policy.Clone()
			p.Rules = append(p.Rules, proto.CommandGateRule{Name: "unnamed", Executables: []string{"ol"}, Regex: regex, Action: proto.CommandGateActionConfirm})
			if out, cards, _ := check(t, p, proto.ModeBypass, `ol POST /messages/`+long+`/replies '{"text":"done 11010519491231002X, 13912345678"}'`, connector); out.decision != "deny" || cards != 1 {
				t.Fatalf("out=%+v cards=%d, want one card", out, cards)
			}
		})
	}
	t.Run("a long message ID", func(t *testing.T) {
		if out, cards, _ := check(t, policy, proto.ModeBypass, `ol POST /messages/`+long+`/replies '{"text":"done 13912345678"}' 2>&1 | head -c 600`, connector); out.decision != "allow" || cards != 0 {
			t.Fatalf("out=%+v cards=%d, want no card", out, cards)
		}
	})
	t.Run("no rule asks, no lookup", func(t *testing.T) {
		free := policy.Clone()
		free.Rules, free.AllowRepliesPastRules = free.Rules[:1], []string{"confirm-messages"}
		free.Rules[0].Regex = `^never$`
		lookups = nil
		if out, cards, _ := check(t, free, proto.ModeBypass, `ol POST /messages/101/replies '{"text":"done"}'`, nil); out.decision != "allow" || cards != 0 || len(lookups) != 0 {
			t.Fatalf("out=%+v cards=%d lookups=%v, want what runs without the switch, and no lookup", out, cards, lookups)
		}
	})
	refuse := policy.Clone()
	refuse.AllowRepliesPastRules = append(refuse.AllowRepliesPastRules, "no-done") // naming a deny rule changes nothing
	refuse.Rules = append(refuse.Rules, proto.CommandGateRule{Name: "no-done", Regex: `done`, Action: proto.CommandGateActionDeny})
	asks("a deny rule matches", refuse, proto.ModeBypass, connector)
	asks("a connector deny behind its confirm", policy, proto.ModeBypass, []proto.LarkRule{
		{Method: "POST", Path: "/messages/**", Action: "confirm"},
		{Method: "POST", Path: "/messages/*/replies", Action: "deny"},
	})
	t.Run("a connector's confirm rule asks no more than without operator rules", func(t *testing.T) {
		none := policy.Clone()
		none.Rules, none.AllowRepliesPastRules = nil, nil
		if out, cards, _ := check(t, none, proto.ModeBypass, reply, connector); out.decision != "allow" || cards != 0 {
			t.Fatalf("out=%+v cards=%d, want Full access to let it through on its own", out, cards)
		}
	})
	asks("the lookup itself needs a confirmation", policy, proto.ModeBypass, []proto.LarkRule{
		{Method: "GET", Path: "/messages/**", Action: "confirm"},
		{Method: "*", Path: "**", Action: "allow"},
	})
}
