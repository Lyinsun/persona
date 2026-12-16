/*
================================================================================
MODULE CHARTER: Connector Gate Feishu Target Allowlist Matcher
================================================================================
1. Responsibilities & Boundaries:
   - Evaluates structured proto.FeishuAllowTargets attached to connector_gate
     allow rules (connector.Rule.FeishuAllowTargets) for MCP/connector tool calls
     and exports scope-preserving proto.FeishuScopedAllowRule entries for
     node-side Lark command gates.
   - Enforces strict fail-closed semantics:
     * Only explicitly allowlisted Feishu message send/reply actions or (when
       allow_docs_write is enabled) non-destructive document content-write
       actions may match; unknown actions never match.
     * Strict bucket isolation: conversation_ids only match conversation/chat
       targets, open_ids only match open_id/user_id targets, bot_ids only match
       bot_id targets.
     * Single unambiguous target: every message call must specify exactly one
       clean, static, allowlisted target field; multiple target fields (even if
       each is individually allowlisted) or batch/plural fields always fail closed.
   - Explicit non-responsibilities: does not parse shell commands (owned by
     internal/node/larkgate_allow_targets.go) and never overrides explicit deny
     or confirm rules placed earlier in connector_gate.

2. Extension Points:
   - Adding a new Feishu/Lark action or target bucket extends the explicit
     positive action sets here and proto.FeishuAllowTargets.Validate in lockstep.

3. Legacy Compatibility:
   - Zero behavioral change when Rule.FeishuAllowTargets is nil (default).
   - Rules with FeishuAllowTargets are deliberately excluded from bare
     LarkRules/GateRules conversion so they can never degrade into wildcard
     LarkRule allows on older paths.

4. Failure Modes & Security Invariants:
   - Any malformed FeishuAllowTargets fails ValidateRules at startup.
   - Destructive, recall, chat-create, membership, permission, public-sharing,
     and unknown actions are hard-excluded from allowlisting.
   - Scoped rules exported to nodes retain Connector, Action, Match, and rule
     ordering so a rule scoped to one connector/action/body never widens to others.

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

// isFeishuConnectorID reports whether id names a Feishu/Lark connector.
func isFeishuConnectorID(id string) bool {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case Lark, "larkcli", "openlark", "feishu":
		return true
	default:
		return false
	}
}

// LarkFeishuAllowRules exports all validated, active FeishuAllowTargets rules
// targeting Lark connectors (lark, larkcli, openlark, feishu, *) while preserving each
// rule's Connector, Action, Match, and declaration order.
func LarkFeishuAllowRules(rules []Rule) []proto.FeishuScopedAllowRule {
	var out []proto.FeishuScopedAllowRule
	now := userRuleNow()
	for _, r := range rules {
		if r.Decision != Allow || r.FeishuAllowTargets.IsZero() || r.FeishuAllowTargets.Validate() != nil {
			continue
		}
		if r.Connector != "*" && !isFeishuConnectorID(r.Connector) {
			continue
		}
		if !r.use.available(now) {
			continue
		}
		out = append(out, proto.FeishuScopedAllowRule{
			Connector: r.Connector,
			Action:    r.Action,
			Match:     r.Match,
			Targets:   r.FeishuAllowTargets,
		}.Clone())
	}
	return out
}

var feishuAllowedMessageActions = map[string]bool{
	"lark_send_message":      true,
	"lark_reply_message":     true,
	"openlark_send_message":  true,
	"openlark_reply_message": true,
	"larkcli_send_message":   true,
	"larkcli_reply_message":  true,
	"im_send_message":        true,
	"im_reply_message":       true,
	"send_message":           true,
	"reply_message":          true,
}

var feishuAllowedNonDestructiveDocsActions = map[string]bool{
	"lark_doc_create":         true,
	"lark_doc_update":         true,
	"lark_doc_write":          true,
	"lark_doc_append":         true,
	"lark_docx_create":        true,
	"lark_docx_update":        true,
	"lark_docx_write":         true,
	"lark_docx_append":        true,
	"lark_wiki_create":        true,
	"lark_wiki_update":        true,
	"lark_sheets_create":      true,
	"lark_sheets_write":       true,
	"lark_sheets_update":      true,
	"lark_sheets_append":      true,
	"lark_base_record_create": true,
	"lark_base_record_update": true,
	"lark_markdown_create":    true,
	"lark_markdown_update":    true,
	"lark_markdown_write":     true,
	"lark_slides_create":      true,
	"lark_slides_update":      true,
	"openlark_doc_create":     true,
	"openlark_doc_update":     true,
	"openlark_doc_write":      true,
	"openlark_docx_create":    true,
	"openlark_docx_update":    true,
	"openlark_wiki_create":    true,
	"openlark_wiki_update":    true,
	"openlark_sheets_write":   true,
	"openlark_sheets_update":  true,
	"docs_create":             true,
	"docs_update":             true,
	"docs_write":              true,
	"docs_append":             true,
	"docx_create":             true,
	"docx_update":             true,
	"wiki_create":             true,
	"wiki_update":             true,
	"sheets_write":            true,
	"sheets_update":           true,
	"base_record_create":      true,
	"base_record_update":      true,
}

// matchFeishuAllowTargetsRule evaluates whether an MCP/connector tool call (connector ID + action
// name + top-level arguments fields) is strictly permitted by targets. Always fails closed on
// non-Feishu connectors, unknown actions, ambiguity, dynamic values, cross-bucket targets,
// multi-target payloads, deletions, or mutations.
func matchFeishuAllowTargetsRule(connectorID string, targets *proto.FeishuAllowTargets, action string, fields map[string]any) bool {
	if !isFeishuConnectorID(connectorID) {
		return false
	}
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
	if targets.AllowDocsWrite && feishuAllowedNonDestructiveDocsActions[lowerAction] {
		// Reject any payload attempting to mutate sharing/permissions/visibility via field flags.
		for k := range fields {
			lk := strings.ToLower(strings.TrimSpace(k))
			if strings.Contains(lk, "permission") || strings.Contains(lk, "public") || strings.Contains(lk, "external_access") || strings.Contains(lk, "delete") {
				return false
			}
		}
		return true
	}
	if !feishuAllowedMessageActions[lowerAction] {
		return false
	}
	if len(fields) == 0 {
		return false
	}
	// Reject any multi-target / batch / unsupported-ID keys anywhere in the arguments.
	for k := range fields {
		lk := strings.ToLower(strings.TrimSpace(k))
		switch lk {
		case "conversation_ids", "chat_ids", "open_ids", "user_ids", "bot_ids", "receive_ids", "targets", "recipients", "emails", "union_ids", "email", "union_id":
			return false
		}
	}
	// Strict bucket isolation + single unambiguous target count (must be exactly 1).
	targetCount := 0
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
			return targets.HasConversationID(id)
		case "open_id":
			return targets.HasOpenID(id)
		case "bot_id":
			return targets.HasBotID(id)
		default:
			return false
		}
	}
	for k, v := range fields {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "conversation_id", "chat_id":
			targetCount++
			if !checkID(v, "conversation") {
				return false
			}
		case "open_id", "user_id":
			targetCount++
			if !checkID(v, "open_id") {
				return false
			}
		case "bot_id":
			targetCount++
			if !checkID(v, "bot_id") {
				return false
			}
		case "receive_id":
			targetCount++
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
		}
	}
	return targetCount == 1
}
