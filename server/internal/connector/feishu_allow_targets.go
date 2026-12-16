/*
================================================================================
MODULE CHARTER: Connector Gate Feishu Target Allowlist Matcher
================================================================================
1. Responsibilities & Boundaries:
   - Evaluates structured proto.FeishuAllowTargets attached to connector_gate
     allow rules (connector.Rule.FeishuAllowTargets) for MCP/connector tool calls
     and aggregates validated allowlists for node-side Lark command gates.
   - Enforces strict fail-closed semantics: missing targets, dynamic/non-string
     or variable-expansion values ($VAR, $(...)), multi-target/batch fields,
     conflicting target IDs, deletions, and group-creation/membership mutations
     never match an allowlist rule and always fall through to confirmation.
   - Explicit non-responsibilities: does not parse shell commands (owned by
     internal/node/larkgate_allow_targets.go) and never overrides explicit deny
     or confirm rules placed earlier in connector_gate.

2. Extension Points:
   - Adding a new Feishu/Lark target bucket or docs-action family extends
     matchFeishuAllowTargetsRule and proto.FeishuAllowTargets.Validate in lockstep.

3. Legacy Compatibility:
   - Zero behavioral change when Rule.FeishuAllowTargets is nil (default).
   - Rules with FeishuAllowTargets are deliberately excluded from bare
     LarkRules/GateRules conversion so they can never degrade into wildcard
     LarkRule allows on older paths.

4. Failure Modes & Security Invariants:
   - Any malformed FeishuAllowTargets fails ValidateRules at startup.
   - Any deletion/recall/remove/trash/chat-create/member-change action is
     hard-excluded from allowlisting.
   - Every target field present in the call arguments must be a clean, static,
     exact allowlisted ID in the corresponding bucket; a single unallowlisted or
     ambiguous target fails closed.

5. Verification & Rollback:
   - Verified by server/internal/connector/feishu_allow_targets_test.go.
   - Safe to roll back by removing feishu_allow_targets rules from manager.json.
================================================================================
*/

package connector

import (
	"strings"

	"github.com/nwverse/persona/server/internal/proto"
)

// LarkFeishuAllowTargets merges all validated, active FeishuAllowTargets declared
// on connector_gate allow rules targeting Lark connectors (lark, larkcli, openlark).
func LarkFeishuAllowTargets(rules []Rule) *proto.FeishuAllowTargets {
	var merged *proto.FeishuAllowTargets
	now := userRuleNow()
	for _, r := range rules {
		if r.Decision != Allow || r.FeishuAllowTargets.IsZero() {
			continue
		}
		if r.Connector != Lark && r.Connector != "larkcli" && r.Connector != "openlark" && r.Connector != "*" {
			continue
		}
		if !r.use.available(now) {
			continue
		}
		merged = proto.MergeFeishuAllowTargets(merged, r.FeishuAllowTargets)
	}
	return merged
}

// matchFeishuAllowTargetsRule evaluates whether an MCP/connector tool call (action name + top-level
// arguments fields) is strictly permitted by targets. Always fails closed on ambiguity, dynamic
// values, multi-target payloads, deletions, or chat-management mutations.
func matchFeishuAllowTargetsRule(targets *proto.FeishuAllowTargets, action string, fields map[string]any) bool {
	if targets.IsZero() || targets.Validate() != nil {
		return false
	}
	lowerAction := strings.ToLower(strings.TrimSpace(action))
	if lowerAction == "" {
		return false
	}
	// Never allowlist destructive, recall, group-creation, or membership/permission mutations.
	for _, forbidden := range []string{
		"delete", "remove", "trash", "recall", "destroy", "purge",
		"chat_create", "create_chat", "group_create", "create_group",
		"member", "permission", "public", "transfer_owner", "batch",
	} {
		if strings.Contains(lowerAction, forbidden) {
			return false
		}
	}
	if targets.AllowDocsWrite && isFeishuDocsWriteAction(lowerAction) {
		return true
	}
	if len(fields) == 0 {
		return false
	}
	// Reject any multi-target / batch keys anywhere in the arguments (case-insensitive).
	for k := range fields {
		lk := strings.ToLower(strings.TrimSpace(k))
		switch lk {
		case "conversation_ids", "chat_ids", "open_ids", "user_ids", "bot_ids", "receive_ids", "targets", "recipients", "emails", "union_ids", "email", "union_id":
			return false
		}
	}
	// Extract and verify every present single-target field; every present target must match.
	matchedTarget := false
	checkID := func(raw any, bucket string) bool {
		id, ok := raw.(string)
		if !ok {
			return false
		}
		id = strings.TrimSpace(id)
		if id == "" || strings.ContainsAny(id, "$` \t\n\r,;/\\*?[]{}()\"'") {
			return false
		}
		switch bucket {
		case "conversation":
			if targets.HasConversationID(id) || targets.HasBotID(id) {
				return true
			}
			if strings.HasPrefix(id, "ou_") && targets.HasOpenID(id) {
				return true
			}
			return false
		case "open_id":
			return targets.HasOpenID(id) || targets.HasBotID(id)
		case "bot_id":
			return targets.HasBotID(id)
		default:
			return false
		}
	}
	for k, v := range fields {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "conversation_id", "chat_id":
			if !checkID(v, "conversation") {
				return false
			}
			matchedTarget = true
		case "open_id", "user_id":
			if !checkID(v, "open_id") {
				return false
			}
			matchedTarget = true
		case "bot_id":
			if !checkID(v, "bot_id") {
				return false
			}
			matchedTarget = true
		case "receive_id":
			rtRaw, _, ok := lookupFieldAny(fields, "receive_id_type")
			rt, okStr := rtRaw.(string)
			if !ok || !okStr {
				return false
			}
			switch strings.ToLower(strings.TrimSpace(rt)) {
			case "chat_id":
				if !checkID(v, "conversation") {
					return false
				}
			case "open_id":
				if !checkID(v, "open_id") {
					return false
				}
			case "bot_id":
				if !checkID(v, "bot_id") {
					return false
				}
			default:
				return false
			}
			matchedTarget = true
		}
	}
	return matchedTarget
}

func isFeishuDocsWriteAction(lowerAction string) bool {
	for _, prefix := range []string{
		"lark_doc", "lark_docx", "lark_wiki", "lark_sheet", "lark_drive", "lark_base", "lark_bitable", "lark_markdown", "lark_slide", "lark_whiteboard", "lark_mindnote",
		"larkcli_doc", "larkcli_docx", "larkcli_wiki", "larkcli_sheet", "larkcli_drive", "larkcli_base", "larkcli_bitable", "larkcli_markdown", "larkcli_slide", "larkcli_whiteboard", "larkcli_mindnote",
		"openlark_doc", "openlark_docx", "openlark_wiki", "openlark_sheet", "openlark_drive", "openlark_base",
		"docs_", "docx_", "wiki_", "sheets_", "drive_", "base_",
	} {
		if strings.HasPrefix(lowerAction, prefix) {
			return true
		}
	}
	return false
}
