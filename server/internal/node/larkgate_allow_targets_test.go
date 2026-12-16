package node

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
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
		gen := n.larkCfgGen
		profile, digest := cliRuntimeGrantBinding(n.larkCfg, n.larkCfg.Policy)
		n.mu.Unlock()
		n.grantCLIRuntime(testThread, "CLI", "/im/+messages-send", gen, profile, digest, args)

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
			took = n.takeCLIRuntimeGrant(testThread, "CLI", "/im/+messages-send", args)
		}()
		close(start)
		wg.Wait()
		// After invalidation has completed, no grant may ever remain consumable.
		if n.takeCLIRuntimeGrant(testThread, "CLI", "/im/+messages-send", args) {
			t.Fatalf("iteration %d: grant remained consumable after invalidation (initial took=%v)", i, took)
		}
	}
}
