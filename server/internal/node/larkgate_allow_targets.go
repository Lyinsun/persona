/*
================================================================================
MODULE CHARTER: Node Feishu Target Allowlist Gate (Fail-Closed)
================================================================================
1. Responsibilities & Boundaries:
   - Evaluates structured proto.FeishuAllowTargets (merged from manager.json
     assistant.command_gate.feishu_allow_targets and connector_gate rules) on
     node-side Feishu/Lark commands (`ol`/HTTP command gate and `lark-cli`).
   - Auto-approves ONLY when EVERY confirmation-pending call in the command
     targets an explicitly allowlisted conversation_id, open_id, bot_id, or
     (when allow_docs_write is enabled) a non-destructive Feishu docs/wiki/
     sheets/drive/base write.
   - Explicit non-responsibilities: never overrides explicit deny rules,
     credential/secret denials, Space/Remote/Guest/Inbox/Plan boundaries, voice
     hard-blocks, deletions/recalls, or group-creation/member mutations.

2. Extension Points:
   - Extending supported send or docs routes updates extractFeishuAllowTarget
     or isFeishuNonDestructiveDocsWrite without touching larkCheckOutcome flow.

3. Legacy Compatibility:
   - Complete no-op when no FeishuAllowTargets are configured (default nil/empty).

4. Failure Modes & Security Invariants:
   - Strict Fail-Closed AST inspection (mvdan.cc/sh/v3/syntax): rejects any
     command that fails to parse or contains parameter expansions ($VAR, ${VAR}),
     command substitutions ($(...), backticks), process substitutions, arithmetic
     expansions, function declarations, or background/coproc execution.
     Single-quoted literal '$' inside message text remains valid because the
     shell AST represents it as *syntax.SglQuoted rather than *syntax.ParamExp.
   - Multi-target / mixed-target protection: ALL calls in `ask` must pass; a
     single non-allowlisted or unresolvable target forces the entire command to
     the confirmation card. Multiple target flags (e.g. --chat-id + --open-id)
     or conflicting JSON body target fields always fail closed.
   - Hard-blocked categories: DELETE method, larkDeletionCall, recall/remove/
     trash/destroy/purge, chat/group creation, membership/permission/public
     sharing changes, and replies lacking a statically provable conversation_id
     always stay behind confirmation cards.
   - Proxy grant minting: approved HTTP command-gate calls mint one-use proxy
     grants via Node.grantGateCalls so gateproxy enforces the exact bound call.

5. Verification & Rollback:
   - Verified by server/internal/node/larkgate_allow_targets_test.go covering
     positive allowlist matches (group/open_id/bot/docs), Fail-Closed anti-bypass
     (variable expansion, command substitution, multi-target mix, conflicting
     body targets, deletions, chat creation, Inbox/Space/Plan/deny precedence).
   - Safe to roll back by clearing feishu_allow_targets in manager.json.
================================================================================
*/

package node

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/nwverse/persona/server/internal/proto"
	"mvdan.cc/sh/v3/syntax"
)

// tryAllowFeishuTargets checks whether every confirmation-pending call in ask is strictly
// authorized by the merged Feishu target allowlist. If so, it mints proxy grants and returns
// an allow outcome; otherwise it fails closed (ok=false) so the normal confirmation card runs.
func (n *Node) tryAllowFeishuTargets(
	cfg proto.AssistantLark,
	effectivePolicy proto.CommandGatePolicy,
	session, mode, origin, command string,
	confirmWrites, hasGatewayTier2 bool,
	v larkVerdict,
	ask, covered, bypassed []larkCall,
) (larkCheckOutcome, bool) {
	targets := mergedFeishuAllowTargets(cfg, effectivePolicy, n.assistantLarkInvalid())
	if targets == nil || confirmWrites || origin == originInbox || mode == proto.ModePlan || hasGatewayTier2 {
		return larkCheckOutcome{}, false
	}
	if v.deny != "" || v.other || v.unparsed || v.unknown || v.unsure || v.dynamic || v.executableEnv || len(v.unread) > 0 || v.nonCallMentionsGateOrCLI {
		return larkCheckOutcome{}, false
	}
	if len(ask) == 0 || !commandHasStaticShellAST(command) {
		return larkCheckOutcome{}, false
	}
	for _, c := range ask {
		if !feishuCallAllowedByTargets(cfg, targets, c) {
			return larkCheckOutcome{}, false
		}
	}
	n.grantGateCalls(cfg, session, ask, proto.LarkLetThrough{Kind: proto.LarkThroughRule})
	n.grantGateCalls(cfg, session, bypassed, proto.LarkLetThrough{Kind: proto.LarkThroughBypass})
	n.grantGateCalls(cfg, session, covered, proto.LarkLetThrough{Kind: proto.LarkThroughAlways})
	return larkCheckOutcome{
		decision:   "allow",
		reason:     "Allowed by configured Feishu target allowlist.",
		reasonCode: "feishu_allow_targets",
	}, true
}

func mergedFeishuAllowTargets(cfg proto.AssistantLark, effectivePolicy proto.CommandGatePolicy, invalid bool) *proto.FeishuAllowTargets {
	if invalid {
		return nil
	}
	return proto.MergeFeishuAllowTargets(effectivePolicy.FeishuAllowTargets, cfg.ConnectorFeishuAllowTargets)
}

// commandHasStaticShellAST verifies that command parses cleanly and contains zero runtime
// shell expansions ($VAR, ${VAR}, $(...), backticks, <(...), $((...))), function declarations,
// or background/coproc clauses. Single-quoted literal '$' remains allowed.
func commandHasStaticShellAST(command string) bool {
	if strings.TrimSpace(command) == "" {
		return false
	}
	tree, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil || tree == nil || len(tree.Stmts) == 0 {
		return false
	}
	ok := true
	syntax.Walk(tree, func(node syntax.Node) bool {
		if !ok || node == nil {
			return false
		}
		switch x := node.(type) {
		case *syntax.ParamExp, *syntax.CmdSubst, *syntax.ProcSubst, *syntax.ArithmExp, *syntax.FuncDecl, *syntax.CoprocClause:
			ok = false
			return false
		case *syntax.Stmt:
			if x.Background || x.Coprocess {
				ok = false
				return false
			}
		case *syntax.SglQuoted:
			if x.Dollar {
				ok = false
				return false
			}
		case *syntax.DblQuoted:
			if x.Dollar {
				ok = false
				return false
			}
		}
		return true
	})
	return ok
}

func feishuCallAllowedByTargets(cfg proto.AssistantLark, targets *proto.FeishuAllowTargets, c larkCall) bool {
	if targets == nil || targets.Validate() != nil {
		return false
	}
	if larkDecision(cfg, c) == "deny" || larkCallHasVoiceHardBlocks(cfg, c) {
		return false
	}
	if c.unverified || c.queryUnknown || c.dataInQuery || c.fileBody || c.opaqueBody || c.relFile {
		return false
	}
	if isFeishuHardBlockedWrite(c) {
		return false
	}
	if targets.AllowDocsWrite && isFeishuNonDestructiveDocsWrite(c) {
		return true
	}
	kind, id, ok := extractFeishuAllowTarget(c)
	if !ok || id == "" {
		return false
	}
	return feishuTargetMatchesAllowlist(targets, kind, id)
}

// isFeishuHardBlockedWrite identifies destructive or structural mutations (deletions, recalls,
// group creation, membership/permission changes, batch sends) that must NEVER be auto-approved
// by feishu_allow_targets.
func isFeishuHardBlockedWrite(c larkCall) bool {
	if strings.EqualFold(c.Method, "DELETE") || larkDeletionCall(c) {
		return true
	}
	lowerPath := strings.ToLower(strings.TrimSpace(c.Path))
	for _, seg := range strings.Split(strings.Trim(lowerPath, "/"), "/") {
		for _, bad := range []string{
			"delete", "remove", "trash", "recall", "destroy", "purge",
			"batch", "members", "member", "permission", "permissions", "public", "transfer",
		} {
			if seg == bad || strings.Contains(seg, "+"+bad) || strings.Contains(seg, "-"+bad) || strings.Contains(seg, "_"+bad) || strings.HasPrefix(seg, bad+"-") || strings.HasPrefix(seg, bad+"_") {
				return true
			}
		}
		if seg == "+chat-create" || seg == "chat-create" || seg == "create-chat" || seg == "create_chat" {
			return true
		}
	}
	if !c.CLI && strings.EqualFold(c.Method, "POST") {
		clean := strings.Trim(lowerPath, "/")
		if clean == "conversations" || clean == "chats" || clean == "open-apis/im/v1/chats" {
			return true
		}
	}
	return false
}

func feishuTargetMatchesAllowlist(targets *proto.FeishuAllowTargets, kind, id string) bool {
	if !safeGatePathID(id) || strings.ContainsAny(id, "$` \t\n\r,;/\\*?[]{}()\"'") {
		return false
	}
	switch kind {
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

// extractFeishuAllowTarget extracts a single, unambiguous, static message target from c.
// Returns ok=false for multi-target calls, conflicting targets, dynamic values, replies
// without a static conversation_id, or non-message endpoints.
func extractFeishuAllowTarget(c larkCall) (kind, id string, ok bool) {
	if c.CLI {
		switch c.Path {
		case "/im/+messages-send":
			return extractCLISendAllowTarget(c.Args)
		default:
			if strings.EqualFold(c.Method, "POST") {
				return extractOpenAPISendAllowTarget(c.Path, c.Query, c.Body)
			}
			return "", "", false
		}
	}
	if !strings.EqualFold(c.Method, "POST") {
		return "", "", false
	}
	clean := "/" + strings.Trim(c.Path, "/")
	if clean == "/open-apis/im/v1/messages" {
		return extractOpenAPISendAllowTarget(clean, c.Query, c.Body)
	}
	// OpenLark / agent API: POST /conversations/<id>/messages or POST /conversations/<id>/messages/<mid>/replies
	segs := strings.Split(strings.Trim(clean, "/"), "/")
	if len(segs) == 3 && segs[0] == "conversations" && segs[2] == "messages" {
		cid := segs[1]
		if !safeGatePathID(cid) || strings.ContainsAny(cid, "$`") {
			return "", "", false
		}
		if !httpMessageBodyConsistentWithTarget(c.Body, cid) {
			return "", "", false
		}
		return "conversation", cid, true
	}
	if len(segs) == 5 && segs[0] == "conversations" && segs[2] == "messages" && segs[4] == "replies" {
		cid, mid := segs[1], segs[3]
		if !safeGatePathID(cid) || !safeGatePathID(mid) || strings.ContainsAny(cid+mid, "$`") {
			return "", "", false
		}
		if !httpMessageBodyConsistentWithTarget(c.Body, cid) {
			return "", "", false
		}
		return "conversation", cid, true
	}
	return "", "", false
}

// httpMessageBodyConsistentWithTarget rejects JSON bodies that specify conflicting target IDs
// or multi-target/batch fields alongside a path-addressed send.
func httpMessageBodyConsistentWithTarget(body, pathChatID string) bool {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return true
	}
	if !inspectableJSONObject([]byte(trimmed)) {
		return false
	}
	var obj map[string]any
	if json.Unmarshal([]byte(trimmed), &obj) != nil {
		return false
	}
	for k, v := range obj {
		lk := strings.ToLower(strings.TrimSpace(k))
		switch lk {
		case "conversation_ids", "chat_ids", "open_ids", "user_ids", "bot_ids", "receive_ids", "targets", "recipients":
			return false
		case "conversation_id", "chat_id", "receive_id", "open_id", "user_id", "bot_id":
			s, ok := v.(string)
			if !ok || strings.TrimSpace(s) != pathChatID {
				return false
			}
		}
	}
	return true
}

func extractOpenAPISendAllowTarget(rawPath, query, body string) (kind, id string, ok bool) {
	clean := "/" + strings.Trim(rawPath, "/")
	if clean != "/open-apis/im/v1/messages" {
		return "", "", false
	}
	q, err := url.ParseQuery(query)
	if err != nil {
		return "", "", false
	}
	rtValues := q["receive_id_type"]
	if len(rtValues) != 1 {
		return "", "", false
	}
	switch rtValues[0] {
	case "chat_id":
		kind = "conversation"
	case "open_id":
		kind = "open_id"
	case "bot_id":
		kind = "bot_id"
	default:
		return "", "", false
	}
	if !inspectableJSONObject([]byte(body)) {
		return "", "", false
	}
	var obj map[string]any
	if json.Unmarshal([]byte(body), &obj) != nil {
		return "", "", false
	}
	for k := range obj {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "conversation_ids", "chat_ids", "open_ids", "user_ids", "bot_ids", "receive_ids", "targets", "recipients":
			return "", "", false
		}
	}
	rid, okStr := obj["receive_id"].(string)
	if !okStr || !safeGatePathID(rid) || strings.ContainsAny(rid, "$`") {
		return "", "", false
	}
	return kind, rid, true
}

func extractCLISendAllowTarget(args []string) (kind, id string, ok bool) {
	targetCount := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			continue
		}
		key, val, hasEq := strings.Cut(a, "=")
		switch key {
		case "--email", "--union-id", "--chat-ids", "--open-ids", "--user-ids", "--receive-ids", "--bot-ids", "--targets", "--recipients", "--file":
			return "", "", false
		case "--chat-id", "--open-id", "--user-id", "--bot-id":
			if !hasEq {
				if i+1 >= len(args) {
					return "", "", false
				}
				i++
				val = args[i]
			}
			val = strings.TrimSpace(val)
			if val == "" || strings.HasPrefix(val, "@") || strings.ContainsAny(val, "$`, \t\n\r") || !safeGatePathID(val) {
				return "", "", false
			}
			targetCount++
			switch key {
			case "--chat-id":
				kind = "conversation"
			case "--open-id", "--user-id":
				kind = "open_id"
			case "--bot-id":
				kind = "bot_id"
			}
			id = val
		}
	}
	if targetCount != 1 {
		return "", "", false
	}
	return kind, id, true
}

// isFeishuNonDestructiveDocsWrite reports whether c is a non-destructive Feishu document/wiki/
// sheets/drive/base/markdown/slides/whiteboard/mindnotes content write. Deletions, recalls,
// and permission/sharing mutations are already rejected by isFeishuHardBlockedWrite.
func isFeishuNonDestructiveDocsWrite(c larkCall) bool {
	if isFeishuHardBlockedWrite(c) {
		return false
	}
	clean := "/" + strings.Trim(strings.ToLower(c.Path), "/")
	if c.CLI {
		if c.Method == "CLI" {
			for _, prefix := range []string{
				"/docs/", "/docx/", "/wiki/", "/sheets/", "/drive/", "/base/",
				"/markdown/", "/slides/", "/whiteboard/", "/mindnotes/",
			} {
				if strings.HasPrefix(clean, prefix) {
					return true
				}
			}
			return false
		}
		if !isDocsWriteHTTPMethod(c.Method) {
			return false
		}
		return isFeishuDocsHTTPPath(clean)
	}
	if !isDocsWriteHTTPMethod(c.Method) {
		return false
	}
	return isFeishuDocsHTTPPath(clean)
}

func isDocsWriteHTTPMethod(method string) bool {
	switch strings.ToUpper(method) {
	case "POST", "PUT", "PATCH":
		return true
	default:
		return false
	}
}

func isFeishuDocsHTTPPath(cleanLowerPath string) bool {
	for _, prefix := range []string{
		"/docs/", "/docx/", "/wiki/", "/sheets/", "/drive/", "/base/", "/bitable/",
		"/markdown/", "/slides/", "/whiteboard/", "/mindnotes/",
		"/open-apis/docx/", "/open-apis/doc/", "/open-apis/wiki/",
		"/open-apis/sheets/", "/open-apis/drive/", "/open-apis/bitable/",
		"/open-apis/board/", "/open-apis/slides/",
	} {
		if strings.HasPrefix(cleanLowerPath, prefix) {
			return true
		}
	}
	return false
}
