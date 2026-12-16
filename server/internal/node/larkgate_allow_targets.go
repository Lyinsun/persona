/*
================================================================================
MODULE CHARTER: Node Feishu Target Allowlist Gate (Fail-Closed)
================================================================================
1. Responsibilities & Boundaries:
   - Evaluates structured proto.FeishuAllowTargets from manager.json
     assistant.command_gate.feishu_allow_targets and scope-preserving
     proto.FeishuScopedAllowRule entries from connector_gate on node-side
     Feishu/Lark commands (`ol`/HTTP Feishu command gates and `lark-cli`).
   - Auto-approves ONLY when EVERY confirmation-pending call in the command:
     * Belongs to a verified Feishu/Lark gate or `lark-cli` (non-Feishu command
       gates such as github/mail never match);
     * Does not hit any explicit `deny` or explicit non-catchall `confirm` rule;
     * Passes strict bucket-isolated target matching (conversation_ids only
       match conversations/chats, open_ids only match open_id/user_id, bot_ids
       only match bot_id) with a single unambiguous target AND verified message
       body passing voicelint hard-block checks; OR (when allow_docs_write is
       enabled) matches an explicit positive allowlist of non-destructive
       Feishu document/wiki/sheets/base content-write routes.
   - Supports one-use static-proof CLI runtime grant minting so prepared CLI
     runtime shim sessions enforce the exact same static shell AST and
     whole-command constraints as direct shell inspection.
   - Explicit non-responsibilities: never overrides explicit deny or explicit
     confirm rules, credential/secret denials, Space/Remote/Guest/Inbox/Plan
     boundaries, voice hard-blocks, deletions/recalls, or group/permission
     mutations.

2. Extension Points:
   - Adding a supported Feishu send route or non-destructive docs content-write
     route extends extractFeishuAllowTarget or the positive allowlists below
     without changing larkCheckOutcome control flow.

3. Legacy Compatibility:
   - Complete no-op when neither command_gate.feishu_allow_targets nor
     connector_gate feishu_allow_targets rules are configured (default nil/empty).

4. Failure Modes & Security Invariants:
   - Strict Fail-Closed AST inspection (mvdan.cc/sh/v3/syntax): rejects any
     command that fails to parse or contains parameter expansions ($VAR, ${VAR}),
     command substitutions ($(...), backticks), process substitutions, arithmetic
     expansions, function declarations, or background/coproc execution.
   - Closed-loop message body verification: any message send/reply whose body
     cannot be unambiguously extracted, is empty, or triggers voicelint hard
     blocks fails closed to confirmation.
   - Valid audit ledger records: every approved HTTP command-gate call mints a
     proxy grant carrying an explicit allow proto.LarkRule{Method, Path, Action}
     so extmgr.RecordNodeSent records the exact authorized write cleanly.

5. Verification & Rollback:
   - Verified by server/internal/node/larkgate_allow_targets_test.go covering
     positive allowlist matches, strict bucket isolation, scoped connector_gate
     rules, explicit confirm precedence, CLI runtime shim parity, audit ledger
     let_through validity, voice hard-block closure, and Fail-Closed anti-bypass.
   - Safe to roll back by clearing feishu_allow_targets in manager.json.
================================================================================
*/

package node

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/voicelint"
	"mvdan.cc/sh/v3/syntax"
)

type cliRuntimeGrant struct {
	session      string
	method       string
	path         string
	args         []string
	cfgGen       uint64
	profile      string
	policyDigest string
	until        time.Time
}

// grantCLIRuntime atomically records one single-use, exact-argv runtime approval grant under n.mu,
// verifying that the node's config is still valid and at the same generation as when verified.
func (n *Node) grantCLIRuntime(session, method, path string, cfgGen uint64, profile, policyDigest string, args []string) {
	if n == nil || session == "" || len(args) == 0 || policyDigest == "" {
		return
	}
	now := time.Now()
	g := cliRuntimeGrant{
		session:      session,
		method:       strings.ToUpper(method),
		path:         path,
		args:         slices.Clone(args),
		cfgGen:       cfgGen,
		profile:      profile,
		policyDigest: policyDigest,
		until:        now.Add(gateGrantFor),
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.larkCfgInvalid || n.larkCfgGen != cfgGen {
		return
	}
	n.cliGrants = slices.DeleteFunc(n.cliGrants, func(x cliRuntimeGrant) bool {
		return now.After(x.until) || x.cfgGen != n.larkCfgGen
	})
	n.cliGrants = append(n.cliGrants, g)
	if len(n.cliGrants) > gateGrantsMax {
		n.cliGrants = n.cliGrants[len(n.cliGrants)-gateGrantsMax:]
	}
}

// takeCLIRuntimeGrant atomically verifies config validity, generation, CLI profile, and policy
// digest under n.mu and consumes one matching unexpired exact-argv grant. Because n.mu also
// guards invalidateAssistantLarkLocked, concurrent invalidation and consumption are strictly linearizable.
func (n *Node) takeCLIRuntimeGrant(session, method, path string, args []string) bool {
	if n == nil || session == "" || len(args) == 0 {
		return false
	}
	method = strings.ToUpper(method)
	now := time.Now()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.larkCfgInvalid {
		n.cliGrants = nil
		return false
	}
	gen := n.larkCfgGen
	profile, policyDigest := cliRuntimeGrantBinding(n.larkCfg, n.larkCfg.Policy)
	if policyDigest == "" {
		return false
	}
	n.cliGrants = slices.DeleteFunc(n.cliGrants, func(g cliRuntimeGrant) bool {
		return now.After(g.until) || g.cfgGen != gen
	})
	for i, g := range n.cliGrants {
		if g.session == session && g.method == method && g.path == path &&
			g.cfgGen == gen && g.profile == profile && g.policyDigest == policyDigest &&
			slices.Equal(g.args, args) {
			n.cliGrants = slices.Delete(n.cliGrants, i, i+1)
			return true
		}
	}
	return false
}

// tryAllowFeishuTargets checks whether every confirmation-pending call in ask is strictly
// authorized by operator command_gate.feishu_allow_targets or scope-matching connector_gate
// rules. If so, it mints audit-valid proxy grants and returns an allow outcome; otherwise it
// fails closed (ok=false) so the normal confirmation card runs.
func (n *Node) tryAllowFeishuTargets(
	cfg proto.AssistantLark,
	effectivePolicy proto.CommandGatePolicy,
	session, mode, origin, command string,
	confirmWrites, hasGatewayTier2 bool,
	v larkVerdict,
	ask, covered, bypassed []larkCall,
) (larkCheckOutcome, bool) {
	if !hasAnyFeishuAllowTargets(cfg, effectivePolicy, n.assistantLarkInvalid()) ||
		confirmWrites || origin == originInbox || mode == proto.ModePlan || hasGatewayTier2 {
		return larkCheckOutcome{}, false
	}
	if v.deny != "" || v.other || v.unparsed || v.unknown || v.unsure || v.dynamic || v.executableEnv || len(v.unread) > 0 || v.nonCallMentionsGateOrCLI {
		return larkCheckOutcome{}, false
	}
	if len(ask) == 0 || !commandHasStaticShellAST(command) {
		return larkCheckOutcome{}, false
	}
	for _, c := range ask {
		if !feishuCallAllowedByPolicyOrRules(cfg, effectivePolicy, c) {
			return larkCheckOutcome{}, false
		}
	}
	for _, c := range ask {
		n.grantGateCalls(cfg, session, []larkCall{c}, proto.LarkLetThrough{
			Kind: proto.LarkThroughRule,
			Rule: &proto.LarkRule{
				Method: strings.ToUpper(c.Method),
				Path:   c.Path,
				Action: "allow",
			},
		})
	}
	n.grantGateCalls(cfg, session, bypassed, proto.LarkLetThrough{Kind: proto.LarkThroughBypass})
	n.grantGateCalls(cfg, session, covered, proto.LarkLetThrough{Kind: proto.LarkThroughAlways})
	return larkCheckOutcome{
		decision:   "allow",
		reason:     "Allowed by configured Feishu target allowlist.",
		reasonCode: "feishu_allow_targets",
	}, true
}

// tryMintCLIRuntimeGrants verifies a prepared CLI-only command against the full static shell AST
// and whole-command verdict before larkCheckOutcome defers execution to the runtime argv shim.
// When verified, it mints one-use exact-argv grants consumed by serveLarkCLIApproval.
func (n *Node) tryMintCLIRuntimeGrants(
	ctx context.Context,
	cfg proto.AssistantLark,
	effectivePolicy proto.CommandGatePolicy,
	session, mode, origin, command string,
	confirmWrites, guest, hasGatewayTier2 bool,
	v larkVerdict,
) {
	if n.assistantLarkInvalid() || confirmWrites || guest || origin == originInbox || mode == proto.ModePlan || hasGatewayTier2 {
		return
	}
	if v.deny != "" || v.other || v.unparsed || v.unknown || v.unsure || v.dynamic || v.executableEnv || len(v.unread) > 0 || v.nonCallMentionsGateOrCLI {
		return
	}
	if len(v.calls) == 0 || !commandHasStaticShellAST(command) {
		return
	}
	var ask []larkCall
	for _, c := range v.calls {
		if !c.CLI {
			return
		}
		decision := larkDecision(cfg, c)
		if decision == "deny" {
			return
		}
		if decision != "allow" {
			ask = append(ask, c)
		}
	}
	if len(ask) == 0 {
		return
	}
	if hasAnyFeishuAllowTargets(cfg, effectivePolicy, false) {
		allAllowed := true
		for _, c := range ask {
			if !feishuCallAllowedByPolicyOrRules(cfg, effectivePolicy, c) {
				allAllowed = false
				break
			}
		}
		if allAllowed {
			gen := n.assistantLarkGen()
			profile, digest := cliRuntimeGrantBinding(cfg, effectivePolicy)
			for _, c := range ask {
				n.grantCLIRuntime(session, c.Method, c.Path, gen, profile, digest, c.Args)
			}
			return
		}
	}
	if cfg.LarkSelfDMAutoApprove && len(v.calls) == 1 && len(ask) == 1 {
		genBefore := n.assistantLarkGen()
		if n.verifyStandaloneLarkSelfDM(ctx, cfg, mode, origin, command, confirmWrites, hasGatewayTier2, v, ask, nil, nil) {
			profile, digest := cliRuntimeGrantBinding(cfg, effectivePolicy)
			n.grantCLIRuntime(session, ask[0].Method, ask[0].Path, genBefore, profile, digest, ask[0].Args)
		}
	}
}

func cliRuntimeGrantBinding(cfg proto.AssistantLark, effectivePolicy proto.CommandGatePolicy) (profile, digest string) {
	if cfg.CLI != nil {
		profile = cfg.CLI.Profile
	}
	raw, err := json.Marshal(struct {
		Profile string                        `json:"profile"`
		SelfDM  bool                          `json:"self_dm"`
		Targets *proto.FeishuAllowTargets     `json:"targets"`
		Rules   []proto.FeishuScopedAllowRule `json:"rules"`
	}{
		Profile: profile,
		SelfDM:  cfg.LarkSelfDMAutoApprove,
		Targets: effectivePolicy.FeishuAllowTargets,
		Rules:   cfg.ConnectorFeishuAllowRules,
	})
	if err != nil {
		return profile, ""
	}
	return profile, string(raw)
}

func hasAnyFeishuAllowTargets(cfg proto.AssistantLark, effectivePolicy proto.CommandGatePolicy, invalid bool) bool {
	if invalid {
		return false
	}
	if !effectivePolicy.FeishuAllowTargets.IsZero() {
		return true
	}
	for _, r := range cfg.ConnectorFeishuAllowRules {
		if !r.Targets.IsZero() {
			return true
		}
	}
	return false
}

// larkExplicitConfirm reports whether c matches an explicit (non-catchall) confirm rule in
// cfg.Rules (for CLI) or the gate's Rules (for HTTP). Explicit confirm rules must never be
// overridden by feishu_allow_targets or lark_self_dm_auto_approve.
func larkExplicitConfirm(cfg proto.AssistantLark, c larkCall) bool {
	var rules []proto.LarkRule
	if c.CLI {
		rules = cfg.Rules
	} else if c.Gate >= 0 && c.Gate < len(cfg.Gates) {
		rules = cfg.Gates[c.Gate].Rules
	} else {
		return false
	}
	rule, ok := firstLark(rules, c)
	if !ok || rule.Action != "confirm" {
		return false
	}
	// A bare catch-all "* /**" confirm with no body filter is the default fallback, not a targeted explicit confirm.
	if rule.Method == "*" && strings.Trim(rule.Path, "/") == "**" && len(rule.Body) == 0 {
		return false
	}
	return true
}

// isFeishuCommandGate verifies that an HTTP CommandGate actually belongs to a Feishu/Lark connector.
func isFeishuCommandGate(g proto.CommandGate) bool {
	plugin := strings.ToLower(strings.TrimSpace(g.Plugin))
	if plugin != "" {
		switch plugin {
		case "lark", "openlark", "feishu", "larkcli":
			return true
		default:
			return false
		}
	}
	switch strings.ToLower(strings.TrimSpace(g.Command)) {
	case "ol", "openlark", "lark", "feishu":
		return true
	default:
		return false
	}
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
		case *syntax.ParamExp, *syntax.CmdSubst, *syntax.ArithmExp, *syntax.ProcSubst, *syntax.FuncDecl, *syntax.CoprocClause:
			ok = false
			return false
		case *syntax.Stmt:
			if x.Background || x.Coprocess {
				ok = false
				return false
			}
		}
		return true
	})
	return ok
}

func feishuCallAllowedByPolicyOrRules(cfg proto.AssistantLark, effectivePolicy proto.CommandGatePolicy, c larkCall) bool {
	if !c.CLI {
		if c.Gate < 0 || c.Gate >= len(cfg.Gates) || !isFeishuCommandGate(cfg.Gates[c.Gate]) {
			return false
		}
	}
	if larkDecision(cfg, c) == "deny" || larkExplicitConfirm(cfg, c) {
		return false
	}
	if c.unverified || c.queryUnknown || c.dataInQuery || c.fileBody || c.opaqueBody || c.relFile {
		return false
	}
	if isFeishuHardBlockedWrite(c) {
		return false
	}
	if !effectivePolicy.FeishuAllowTargets.IsZero() && feishuCallAllowedByTargets(effectivePolicy.FeishuAllowTargets, c) {
		return true
	}
	for _, r := range cfg.ConnectorFeishuAllowRules {
		if !scopedFeishuRuleMatchesCall(cfg, r, c) {
			continue
		}
		if feishuCallAllowedByTargets(r.Targets, c) {
			return true
		}
	}
	return false
}

func scopedFeishuRuleMatchesCall(cfg proto.AssistantLark, r proto.FeishuScopedAllowRule, c larkCall) bool {
	if r.Targets.IsZero() || r.Targets.Validate() != nil {
		return false
	}
	conn := strings.ToLower(strings.TrimSpace(r.Connector))
	if c.CLI {
		if conn != "*" && conn != "lark" && conn != "larkcli" {
			return false
		}
	} else {
		if c.Gate < 0 || c.Gate >= len(cfg.Gates) {
			return false
		}
		g := cfg.Gates[c.Gate]
		plugin := strings.ToLower(strings.TrimSpace(g.Plugin))
		if plugin == "" {
			plugin = strings.ToLower(strings.TrimSpace(g.Command))
			if plugin == "ol" {
				plugin = "openlark"
			}
		}
		if conn != "*" && conn != plugin {
			// "lark" connector rules apply to "lark" and "openlark" Feishu plugin gates only when explicitly matching.
			if !(conn == "lark" && plugin == "lark") {
				return false
			}
		}
	}
	action := strings.TrimSpace(r.Action)
	if action != "" && action != "*" {
		method, pat, ok := strings.Cut(action, " ")
		if !ok {
			return false
		}
		pat = strings.TrimSpace(pat)
		if !strings.EqualFold(method, "*") && !strings.EqualFold(method, c.Method) {
			return false
		}
		if !pathMatches(pat, c.Path) {
			return false
		}
	}
	if len(r.Match) > 0 {
		lr := proto.LarkRule{Method: "*", Path: "**", Body: r.Match, Action: "allow"}
		if _, ok := matchLark([]proto.LarkRule{lr}, c); !ok {
			return false
		}
	}
	return true
}

func feishuCallAllowedByTargets(targets *proto.FeishuAllowTargets, c larkCall) bool {
	if targets.IsZero() || targets.Validate() != nil {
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
	if !feishuTargetMatchesAllowlist(targets, kind, id) {
		return false
	}
	// Closed-loop message body check: message sends/replies must have an unambiguously extractable,
	// non-empty body that passes voicelint hard-block checks.
	return feishuMessageBodyPassesVoiceHardBlocks(c)
}

func feishuMessageBodyPassesVoiceHardBlocks(c larkCall) bool {
	text, ok := extractLarkMessageText(c)
	if !ok || strings.TrimSpace(text) == "" {
		return false
	}
	return len(voicelint.LintMessage(text, voicelint.WithHardBlocksOnly()).HardBlocks) == 0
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

// feishuTargetMatchesAllowlist enforces strict bucket isolation:
// conversation targets match ONLY ConversationIDs, open_id matches ONLY OpenIDs, bot_id matches ONLY BotIDs.
func feishuTargetMatchesAllowlist(targets *proto.FeishuAllowTargets, kind, id string) bool {
	if !safeGatePathID(id) || strings.ContainsAny(id, "$` \t\n\r,;/\\*?[]{}()\"'") {
		return false
	}
	switch kind {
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

// extractFeishuAllowTarget extracts a single, unambiguous, static message target from c.
// Returns ok=false for multi-target calls, conflicting targets, cross-bucket keys, dynamic
// values, replies without a static conversation_id, or non-message endpoints.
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

// httpMessageBodyConsistentWithTarget requires a valid JSON object body and rejects
// multi-target/batch fields, cross-bucket target keys, or conflicting conversation_id/chat_id values.
func httpMessageBodyConsistentWithTarget(body, pathChatID string) bool {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" || !inspectableJSONObject([]byte(trimmed)) {
		return false
	}
	var obj map[string]any
	if json.Unmarshal([]byte(trimmed), &obj) != nil {
		return false
	}
	for k, v := range obj {
		lk := strings.ToLower(strings.TrimSpace(k))
		switch lk {
		case "conversation_ids", "chat_ids", "open_ids", "user_ids", "bot_ids", "receive_ids", "targets", "recipients", "emails", "union_ids",
			"open_id", "user_id", "bot_id", "receive_id", "email", "union_id":
			return false
		case "conversation_id", "chat_id":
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
		case "conversation_ids", "chat_ids", "open_ids", "user_ids", "bot_ids", "receive_ids", "targets", "recipients", "emails", "union_ids",
			"conversation_id", "chat_id", "open_id", "user_id", "bot_id", "email", "union_id":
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

// feishuAllowedNonDestructiveDocsCLIPaths is a strict positive allowlist of non-destructive
// Feishu content-write CLI commands (must also carry Risk == "write").
var feishuAllowedNonDestructiveDocsCLIPaths = map[string]bool{
	"/docs/+create":        true,
	"/docs/+update":        true,
	"/docs/+write":         true,
	"/docs/+append":        true,
	"/docx/+create":        true,
	"/docx/+update":        true,
	"/docx/+write":         true,
	"/docx/+append":        true,
	"/wiki/+create":        true,
	"/wiki/+update":        true,
	"/sheets/+create":      true,
	"/sheets/+write":       true,
	"/sheets/+update":      true,
	"/sheets/+append":      true,
	"/base/+record-create": true,
	"/base/+record-update": true,
	"/markdown/+create":    true,
	"/markdown/+update":    true,
	"/markdown/+write":     true,
	"/slides/+create":      true,
	"/slides/+update":      true,
}

// isFeishuNonDestructiveDocsWrite reports whether c matches a strict positive allowlist of
// non-destructive Feishu document/wiki/sheets/base content-write routes.
func isFeishuNonDestructiveDocsWrite(c larkCall) bool {
	if isFeishuHardBlockedWrite(c) {
		return false
	}
	clean := "/" + strings.Trim(strings.ToLower(c.Path), "/")
	if c.CLI && c.Method == "CLI" {
		if c.Risk != "write" {
			return false
		}
		return feishuAllowedNonDestructiveDocsCLIPaths[clean]
	}
	if !isDocsWriteHTTPMethod(c.Method) {
		return false
	}
	if !isFeishuDocsHTTPContentPath(clean) {
		return false
	}
	// Reject any body attempting to toggle sharing/permissions/visibility/deletion.
	if trimmed := strings.TrimSpace(c.Body); trimmed != "" {
		if !inspectableJSONObject([]byte(trimmed)) {
			return false
		}
		var obj map[string]any
		if json.Unmarshal([]byte(trimmed), &obj) != nil {
			return false
		}
		for k := range obj {
			lk := strings.ToLower(strings.TrimSpace(k))
			if strings.Contains(lk, "permission") || strings.Contains(lk, "public") || strings.Contains(lk, "external_access") || strings.Contains(lk, "delete") {
				return false
			}
		}
	}
	return true
}

func isDocsWriteHTTPMethod(method string) bool {
	switch strings.ToUpper(method) {
	case "POST", "PUT", "PATCH":
		return true
	default:
		return false
	}
}

// isFeishuDocsHTTPContentPath matches only exact non-destructive document content-write routes
// (never blanket /drive/ or /docs/ prefixes that could include permissions, moves, or uploads).
func isFeishuDocsHTTPContentPath(cleanLowerPath string) bool {
	segs := strings.Split(strings.Trim(cleanLowerPath, "/"), "/")
	if len(segs) == 0 {
		return false
	}
	// OpenLark / agent docs endpoints:
	//   POST /docs, PATCH/PUT /docs/<id>, POST/PATCH/PUT /docs/<id>/blocks, /docx/...
	if (segs[0] == "docs" || segs[0] == "docx") && len(segs) <= 3 {
		if len(segs) == 1 {
			return true
		}
		if !safeGatePathID(segs[1]) {
			return false
		}
		return len(segs) == 2 || segs[2] == "blocks" || segs[2] == "content"
	}
	// Feishu OpenAPI docx content writes:
	//   /open-apis/docx/v1/documents
	//   /open-apis/docx/v1/documents/<doc_id>/blocks/<block_id>
	//   /open-apis/docx/v1/documents/<doc_id>/blocks/<block_id>/children
	if len(segs) >= 4 && segs[0] == "open-apis" && segs[1] == "docx" && segs[2] == "v1" && segs[3] == "documents" {
		if len(segs) == 4 {
			return true
		}
		if !safeGatePathID(segs[4]) {
			return false
		}
		if len(segs) == 7 && segs[5] == "blocks" && safeGatePathID(segs[6]) {
			return true
		}
		if len(segs) == 8 && segs[5] == "blocks" && safeGatePathID(segs[6]) && segs[7] == "children" {
			return true
		}
		return false
	}
	// Feishu OpenAPI sheets values writes:
	//   /open-apis/sheets/v2/spreadsheets/<id>/values(_append|_prepend)
	if len(segs) == 6 && segs[0] == "open-apis" && segs[1] == "sheets" && segs[2] == "v2" && segs[3] == "spreadsheets" && safeGatePathID(segs[4]) {
		return segs[5] == "values" || segs[5] == "values_append" || segs[5] == "values_prepend"
	}
	// Feishu OpenAPI bitable single-record create/update:
	//   /open-apis/bitable/v1/apps/<app>/tables/<table>/records[/{record_id}]
	if (len(segs) == 8 || len(segs) == 9) && segs[0] == "open-apis" && segs[1] == "bitable" && segs[2] == "v1" &&
		segs[3] == "apps" && safeGatePathID(segs[4]) && segs[5] == "tables" && safeGatePathID(segs[6]) && segs[7] == "records" {
		return len(segs) == 8 || safeGatePathID(segs[8])
	}
	return false
}
