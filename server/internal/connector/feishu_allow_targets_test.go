package connector

import (
	"encoding/json"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestConnectorGateFeishuAllowTargetsValidationAndIsolation(t *testing.T) {
	valid := []Rule{{
		Connector: Lark,
		Action:    "*",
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
	extracted := LarkFeishuAllowTargets(valid)
	if extracted == nil || len(extracted.ConversationIDs) != 1 || extracted.ConversationIDs[0] != "7704735334747082004" || !extracted.AllowDocsWrite {
		t.Fatalf("unexpected extracted targets: %+v", extracted)
	}

	// Reject invalid configurations fail-closed.
	badCases := [][]Rule{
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
		{Connector: "openlark", Action: "openlark_send_message", Match: map[string]any{"conversation_id": "oc_explicit_deny"}, Decision: Deny},
		{
			Connector: "openlark",
			Action:    "*",
			Decision:  Allow,
			FeishuAllowTargets: &proto.FeishuAllowTargets{
				ConversationIDs: []proto.FeishuTargetID{"7704735334747082004", "oc_explicit_deny"},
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
		{"allowed group", "openlark_send_message", `{"conversation_id":"7704735334747082004","text":"hi"}`},
		{"allowed open_id", "openlark_send_message", `{"open_id":"ou_self","text":"hi"}`},
		{"allowed bot_id", "openlark_send_message", `{"bot_id":"cli_bot_1","text":"hi"}`},
		{"allowed receive_id chat", "openlark_send_message", `{"receive_id_type":"chat_id","receive_id":"7704735334747082004","text":"hi"}`},
		{"allowed docs write", "openlark_docx_update", `{"doc_id":"d1","content":"hello"}`},
	}
	for _, tc := range allowed {
		if got := Decide(rules, m, "openlark", tc.action, json.RawMessage(tc.args)); got != Allow {
			t.Errorf("%s: got %q, want %q", tc.name, got, Allow)
		}
	}

	// Explicit deny takes precedence over allowlist.
	if got := Decide(rules, m, "openlark", "openlark_send_message", json.RawMessage(`{"conversation_id":"oc_explicit_deny","text":"hi"}`)); got != Deny {
		t.Fatalf("explicit deny must win, got %q", got)
	}

	blocked := []struct {
		name   string
		action string
		args   string
	}{
		{"stranger conversation", "openlark_send_message", `{"conversation_id":"9999999","text":"hi"}`},
		{"stranger open_id", "openlark_send_message", `{"open_id":"ou_stranger","text":"hi"}`},
		{"missing target", "openlark_send_message", `{"text":"hi"}`},
		{"variable expansion target", "openlark_send_message", `{"conversation_id":"$FID","text":"hi"}`},
		{"multi-target array", "openlark_send_message", `{"conversation_id":"7704735334747082004","conversation_ids":["7704735334747082004","999"]}`},
		{"conflicting targets", "openlark_send_message", `{"conversation_id":"7704735334747082004","open_id":"ou_stranger"}`},
		{"missing receive_id_type", "openlark_send_message", `{"receive_id":"7704735334747082004"}`},
		{"delete message", "openlark_delete_message", `{"conversation_id":"7704735334747082004","message_id":"om_1"}`},
		{"delete doc", "openlark_docx_delete", `{"doc_id":"d1"}`},
		{"create chat", "openlark_create_chat", `{"conversation_id":"7704735334747082004","name":"x"}`},
	}
	for _, tc := range blocked {
		if got := Decide(rules, m, "openlark", tc.action, json.RawMessage(tc.args)); got != Confirm {
			t.Errorf("%s: got %q, want %q (fail-closed)", tc.name, got, Confirm)
		}
	}
}
