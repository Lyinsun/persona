package connector

import (
	"encoding/json"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestConnectorGateFeishuAllowTargetsValidationAndIsolation(t *testing.T) {
	valid := []Rule{{
		Connector: Lark,
		Action:    "POST /conversations/*/messages",
		Match:     map[string]any{"msg_type": "text"},
		Decision:  Allow,
		FeishuAllowTargets: &proto.FeishuAllowTargets{
			ConversationIDs: []proto.FeishuTargetID{"7704735334747082004"},
			OpenIDs:         []proto.FeishuTargetID{"ou_owner_1"},
			BotIDs:          []proto.FeishuTargetID{"cli_bot_1"},
			AllowDocsWrite:  true,
		},
	}}
	if err := ValidateRules(valid); err != nil {
		t.Fatalf("valid feishu_allow_targets rule rejected: %v", err)
	}
	// Structured allowlist rule must NEVER flatten into a bare wildcard LarkRule.
	if lr := LarkRules(valid, nil); len(lr) != 0 {
		t.Fatalf("feishu_allow_targets rule leaked into bare LarkRules: %+v", lr)
	}
	if gr := GateRules(valid, Lark); len(gr) != 0 {
		t.Fatalf("feishu_allow_targets rule leaked into bare GateRules: %+v", gr)
	}
	extracted := LarkFeishuAllowRules(valid)
	if len(extracted) != 1 || extracted[0].Connector != Lark || extracted[0].Action != "POST /conversations/*/messages" ||
		extracted[0].Match["msg_type"] != "text" || extracted[0].Targets == nil ||
		len(extracted[0].Targets.ConversationIDs) != 1 || extracted[0].Targets.ConversationIDs[0] != "7704735334747082004" {
		t.Fatalf("unexpected extracted scoped rules: %+v", extracted)
	}

	// Reject invalid configurations fail-closed.
	badCases := [][]Rule{
		{{Connector: "github", Action: "*", Decision: Allow, FeishuAllowTargets: &proto.FeishuAllowTargets{ConversationIDs: []proto.FeishuTargetID{"oc_1"}}}},
		{{Connector: Lark, Action: "*", Decision: Deny, FeishuAllowTargets: &proto.FeishuAllowTargets{ConversationIDs: []proto.FeishuTargetID{"oc_1"}}}},
		{{Connector: Lark, Action: "*", Decision: Allow, FeishuAllowTargets: &proto.FeishuAllowTargets{}}},
		{{Connector: Lark, Action: "*", Decision: Allow, FeishuAllowTargets: &proto.FeishuAllowTargets{ConversationIDs: []proto.FeishuTargetID{"*"}}}},
	}
	for i, rules := range badCases {
		if err := ValidateRules(rules); err == nil {
			t.Errorf("case %d: expected validation error, got nil", i)
		}
	}
}

func TestConnectorGateFeishuAllowTargetsDecide(t *testing.T) {
	rules := []Rule{
		{Connector: "feishu", Action: "lark_send_message", Match: map[string]any{"conversation_id": "oc_explicit_deny"}, Decision: Deny},
		{Connector: "feishu", Action: "lark_send_message", Match: map[string]any{"conversation_id": "oc_explicit_confirm"}, Decision: Confirm},
		{
			Connector: "feishu",
			Action:    "*",
			Decision:  Allow,
			FeishuAllowTargets: &proto.FeishuAllowTargets{
				ConversationIDs: []proto.FeishuTargetID{"7704735334747082004", "oc_explicit_deny", "oc_explicit_confirm"},
				OpenIDs:         []proto.FeishuTargetID{"ou_self"},
				BotIDs:          []proto.FeishuTargetID{"cli_bot_1"},
				AllowDocsWrite:  true,
			},
		},
	}
	m := Manifest{}

	allowed := []struct {
		name   string
		action string
		args   string
	}{
		{"allowed group", "lark_send_message", `{"conversation_id":"7704735334747082004","text":"hi"}`},
		{"allowed open_id", "lark_send_message", `{"open_id":"ou_self","text":"hi"}`},
		{"allowed bot_id", "lark_send_message", `{"bot_id":"cli_bot_1","text":"hi"}`},
		{"allowed receive_id chat", "lark_send_message", `{"receive_id_type":"chat_id","receive_id":"7704735334747082004","text":"hi"}`},
		{"allowed docs update", "lark_doc_update", `{"doc_id":"doc_1","markdown":"# hello"}`},
	}
	for _, tc := range allowed {
		got := Decide(rules, m, "feishu", tc.action, json.RawMessage(tc.args))
		if got != Allow {
			t.Errorf("%s: got %q, want %q", tc.name, got, Allow)
		}
	}

	// Fail-closed negative cases: unknown targets, cross-bucket, two allowlisted targets,
	// unknown actions, variable expansions, batch keys, deletions, chat creation, permission changes.
	notAllowed := []struct {
		name   string
		action string
		args   string
		want   string
	}{
		{"explicit deny wins", "lark_send_message", `{"conversation_id":"oc_explicit_deny","text":"hi"}`, Deny},
		{"explicit confirm wins over allowlist", "lark_send_message", `{"conversation_id":"oc_explicit_confirm","text":"hi"}`, Confirm},
		{"stranger group", "lark_send_message", `{"conversation_id":"999999999999","text":"hi"}`, Confirm},
		{"stranger DM", "lark_send_message", `{"open_id":"ou_stranger","text":"hi"}`, Confirm},
		{"cross-bucket bot_id in conversation_id", "lark_send_message", `{"conversation_id":"cli_bot_1","text":"hi"}`, Confirm},
		{"cross-bucket open_id in conversation_id", "lark_send_message", `{"conversation_id":"ou_self","text":"hi"}`, Confirm},
		{"cross-bucket bot_id in open_id", "lark_send_message", `{"open_id":"cli_bot_1","text":"hi"}`, Confirm},
		{"two allowlisted targets in one call", "lark_send_message", `{"conversation_id":"7704735334747082004","open_id":"ou_self","text":"hi"}`, Confirm},
		{"unknown connector action with allowlisted target", "lark_custom_admin_action", `{"conversation_id":"7704735334747082004"}`, Confirm},
		{"docs action with permission field", "lark_doc_update", `{"doc_id":"doc_1","public_permission":"anyone"}`, Confirm},
		{"variable expansion target", "lark_send_message", `{"conversation_id":"$FID","text":"hi"}`, Confirm},
		{"command subst target", "lark_send_message", `{"conversation_id":"$(cat id)","text":"hi"}`, Confirm},
		{"multi-target batch", "lark_send_message", `{"conversation_id":"7704735334747082004","conversation_ids":["7704735334747082004","999"]}`, Confirm},
		{"conflicting targets", "lark_send_message", `{"conversation_id":"7704735334747082004","open_id":"ou_stranger"}`, Confirm},
		{"missing target", "lark_send_message", `{"text":"hi"}`, Confirm},
		{"delete message", "lark_delete_message", `{"conversation_id":"7704735334747082004","message_id":"om_1"}`, Confirm},
		{"create chat", "lark_create_chat", `{"conversation_id":"7704735334747082004","name":"g"}`, Confirm},
		{"doc delete despite allow_docs_write", "lark_doc_delete", `{"doc_id":"doc_1"}`, Confirm},
		{"doc permission mutation", "lark_doc_permission_update", `{"doc_id":"doc_1"}`, Confirm},
	}
	for _, tc := range notAllowed {
		got := Decide(rules, m, "feishu", tc.action, json.RawMessage(tc.args))
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	// Explicit deny and confirm rules must still override feishu_allow_targets even when declared AFTER it.
	allowFirstRules := []Rule{
		{
			Connector: "feishu",
			Action:    "*",
			Decision:  Allow,
			FeishuAllowTargets: &proto.FeishuAllowTargets{
				ConversationIDs: []proto.FeishuTargetID{"7704735334747082004", "oc_explicit_deny", "oc_explicit_confirm"},
			},
		},
		{Connector: "feishu", Action: "lark_send_message", Match: map[string]any{"conversation_id": "oc_explicit_confirm"}, Decision: Confirm},
		{Connector: "feishu", Action: "lark_send_message", Match: map[string]any{"conversation_id": "oc_explicit_deny"}, Decision: Deny},
		{Connector: "feishu", Action: "lark_send_message", Match: map[string]any{"conversation_id": "oc_explicit_confirm"}, Decision: Deny},
	}
	if got := Decide(allowFirstRules, m, "feishu", "lark_send_message", json.RawMessage(`{"conversation_id":"oc_explicit_deny","text":"hi"}`)); got != Deny {
		t.Errorf("allow-first later deny: got %q, want %q", got, Deny)
	}
	if got := Decide(allowFirstRules, m, "feishu", "lark_send_message", json.RawMessage(`{"conversation_id":"oc_explicit_confirm","text":"hi"}`)); got != Deny {
		t.Errorf("allow-first later deny beats earlier confirm: got %q, want %q", got, Deny)
	}
	allowThenConfirmOnly := allowFirstRules[:2]
	if got := Decide(allowThenConfirmOnly, m, "feishu", "lark_send_message", json.RawMessage(`{"conversation_id":"oc_explicit_confirm","text":"hi"}`)); got != Confirm {
		t.Errorf("allow-first later confirm: got %q, want %q", got, Confirm)
	}
	if got := Decide(allowFirstRules, m, "feishu", "lark_send_message", json.RawMessage(`{"conversation_id":"7704735334747082004","text":"hi"}`)); got != Allow {
		t.Errorf("allow-first unrestricted allowlisted target: got %q, want %q", got, Allow)
	}

	// Wildcard connector rule with feishu_allow_targets must NEVER match non-Feishu connectors (P1-R4-01).
	wildcardRules := []Rule{{
		Connector: "*",
		Action:    "*",
		Decision:  Allow,
		FeishuAllowTargets: &proto.FeishuAllowTargets{
			ConversationIDs: []proto.FeishuTargetID{"7704735334747082004"},
			AllowDocsWrite:  true,
		},
	}}
	if err := ValidateRules(wildcardRules); err != nil {
		t.Fatalf("wildcard feishu_allow_targets rule rejected: %v", err)
	}
	for _, tc := range []struct {
		connector string
		action    string
		args      string
	}{
		{"slack", "send_message", `{"conversation_id":"7704735334747082004","text":"hi"}`},
		{"mail", "reply_message", `{"conversation_id":"7704735334747082004","text":"hi"}`},
		{"notion", "docs_update", `{"doc_id":"doc_1","markdown":"# hi"}`},
	} {
		if got := Decide(wildcardRules, m, tc.connector, tc.action, json.RawMessage(tc.args)); got != Confirm {
			t.Errorf("wildcard feishu_allow_targets matched non-Feishu connector %s/%s: got %q, want %q", tc.connector, tc.action, got, Confirm)
		}
	}
}
