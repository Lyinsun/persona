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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/voicelint"
	"mvdan.cc/sh/v3/syntax"
)

const feishuReplyResolveTimeout = 2 * time.Second

type resolvedFeishuTarget struct {
	kind        string
	id          string
	relayDigest string
	ok          bool
}

// feishuResolveReplyConversationID resolves the owning conversation_id (and optional Hub relay
// route/credential digest for relayed gates) for a Feishu reply or thread message call via a
// bounded read-only lookup. Replaced in tests; always fail-closed.
var feishuResolveReplyConversationID = defaultResolveFeishuReplyConversationID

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

// assistantLarkSnapshot holds one immutable config + generation + validity + binding-digest view
// captured under n.mu so classification, external lookup, grant minting, and execution share one
// linearizable policy and routing identity.
type assistantLarkSnapshot struct {
	cfg     proto.AssistantLark
	gen     uint64
	invalid bool
	digest  string
}

func (n *Node) assistantLarkSnapshotLocked() assistantLarkSnapshot {
	if n == nil {
		return assistantLarkSnapshot{invalid: true}
	}
	if n.larkCfgInvalid {
		return assistantLarkSnapshot{cfg: n.larkCfg, gen: n.larkCfgGen, invalid: true}
	}
	return assistantLarkSnapshot{
		cfg:    n.larkCfg,
		gen:    n.larkCfgGen,
		digest: assistantLarkBindingDigest(n.larkCfg),
	}
}

// assistantLarkGrantState atomically snapshots the node's live config generation, validity flag,
// and authorization policy digest under n.mu.
func (n *Node) assistantLarkGrantState() (gen uint64, invalid bool, digest string) {
	if n == nil {
		return 0, true, ""
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	snap := n.assistantLarkSnapshotLocked()
	return snap.gen, snap.invalid, snap.digest
}

// grantBoundGateCalls atomically verifies live config state against snap under n.mu and mints
// single-use HTTP proxy grants bound to (snap.gen, snap.digest) inside the same lock domain.
// Lock hierarchy is strictly n.mu -> gateProxy.mu (never inverted).
func (n *Node) grantBoundGateCalls(snap assistantLarkSnapshot, session string, calls []larkCall, through proto.LarkLetThrough) bool {
	return n.grantBoundGateCallsWith(snap, session, calls, func(int, larkCall) (proto.LarkLetThrough, string) { return through, "" })
}

func (n *Node) grantBoundGateCallsWith(snap assistantLarkSnapshot, session string, calls []larkCall, metaFor func(int, larkCall) (proto.LarkLetThrough, string)) bool {
	if n == nil || snap.invalid || snap.digest == "" {
		return false
	}
	var gp *gateProxy
	for _, c := range calls {
		if !c.queryUnknown && !c.CLI && c.Gate >= 0 && c.Gate < len(snap.cfg.Gates) && snap.cfg.Gates[c.Gate].Auth != nil {
			gp = n.gates()
			break
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	cur := n.assistantLarkSnapshotLocked()
	if cur.invalid || cur.gen != snap.gen || cur.digest != snap.digest {
		return false
	}
	if gp != nil {
		type pendingGrant struct {
			command     string
			call        larkCall
			through     proto.LarkLetThrough
			relayDigest string
		}
		var pending []pendingGrant
		for i, c := range calls {
			if c.queryUnknown {
				continue
			}
			if !c.CLI && c.Gate >= 0 && c.Gate < len(snap.cfg.Gates) && snap.cfg.Gates[c.Gate].Auth != nil {
				gate := snap.cfg.Gates[c.Gate]
				through, relayDigest := metaFor(i, c)
				if gate.Relay {
					if gate.RelayRouteDigest == "" {
						return false
					}
					if relayDigest != "" && relayDigest != gate.RelayRouteDigest {
						return false
					}
					relayDigest = gate.RelayRouteDigest
				}
				pending = append(pending, pendingGrant{
					command:     gate.Command,
					call:        c,
					through:     through,
					relayDigest: relayDigest,
				})
			}
		}
		for _, pg := range pending {
			gp.grantBound(pg.command, session, pg.call, pg.through, snap.gen, snap.digest, pg.relayDigest)
		}
	}
	return true
}

// takeGateProxyGrant atomically checks live config state against the ServeHTTP snapshot under n.mu
// and consumes a matching grant from gp under the same n.mu -> gp.mu lock hierarchy. If the node's
// live config became invalid OR advanced to a new generation/digest since ServeHTTP captured snap,
// no grant (bound or unbound) is consumed and liveChanged is returned true so ServeHTTP never
// forwards or evaluates rules against a stale snapshot.
func (n *Node) takeGateProxyGrant(gp *gateProxy, gk gateKey, method, path, query, account string, body []byte, isJSON bool, snap assistantLarkSnapshot) (gr gateGrant, ok, liveInvalid, liveChanged bool) {
	if n == nil || gp == nil {
		return gateGrant{}, false, true, false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	cur := n.assistantLarkSnapshotLocked()
	if cur.invalid {
		return gateGrant{}, false, true, false
	}
	if snap.invalid || cur.gen != snap.gen || cur.digest != snap.digest {
		gp.pruneBoundGrantsExcept(cur.gen, cur.digest)
		return gateGrant{}, false, false, true
	}
	gr, ok = gp.takeWithState(gk, method, path, query, account, body, isJSON, false, snap.gen, snap.digest)
	return gr, ok, false, false
}

// grantCLIRuntimeBatch atomically records all single-use, exact-argv runtime approval grants under
// one n.mu acquisition, verifying that the node's live config still matches snap.
func (n *Node) grantCLIRuntimeBatch(snap assistantLarkSnapshot, session string, calls []larkCall) bool {
	if n == nil || session == "" || len(calls) == 0 || snap.invalid || snap.digest == "" {
		return false
	}
	profile := ""
	if snap.cfg.CLI != nil {
		profile = snap.cfg.CLI.Profile
	}
	now := time.Now()
	batch := make([]cliRuntimeGrant, 0, len(calls))
	for _, c := range calls {
		if len(c.Args) == 0 {
			return false
		}
		batch = append(batch, cliRuntimeGrant{
			session:      session,
			method:       strings.ToUpper(c.Method),
			path:         c.Path,
			args:         slices.Clone(c.Args),
			cfgGen:       snap.gen,
			profile:      profile,
			policyDigest: snap.digest,
			until:        now.Add(gateGrantFor),
		})
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	cur := n.assistantLarkSnapshotLocked()
	if cur.invalid || cur.gen != snap.gen || cur.digest != snap.digest {
		return false
	}
	n.cliGrants = slices.DeleteFunc(n.cliGrants, func(x cliRuntimeGrant) bool {
		return now.After(x.until) || x.cfgGen != cur.gen || x.policyDigest != cur.digest
	})
	n.cliGrants = append(n.cliGrants, batch...)
	if len(n.cliGrants) > gateGrantsMax {
		n.cliGrants = n.cliGrants[len(n.cliGrants)-gateGrantsMax:]
	}
	return true
}

// takeCLIRuntimeGrant atomically verifies live config validity, generation, CLI profile, and full
// binding digest against expected under n.mu and consumes one matching unexpired exact-argv grant,
// returning the verified snapshot whose CLI binary/profile will be executed.
func (n *Node) takeCLIRuntimeGrant(session, method, path string, args []string, expected assistantLarkSnapshot) (assistantLarkSnapshot, bool) {
	if n == nil || session == "" || len(args) == 0 || expected.invalid || expected.digest == "" {
		return assistantLarkSnapshot{}, false
	}
	method = strings.ToUpper(method)
	now := time.Now()
	n.mu.Lock()
	defer n.mu.Unlock()
	cur := n.assistantLarkSnapshotLocked()
	if cur.invalid {
		n.cliGrants = nil
		return assistantLarkSnapshot{}, false
	}
	if cur.gen != expected.gen || cur.digest != expected.digest {
		return assistantLarkSnapshot{}, false
	}
	profile := ""
	if cur.cfg.CLI != nil {
		profile = cur.cfg.CLI.Profile
	}
	n.cliGrants = slices.DeleteFunc(n.cliGrants, func(g cliRuntimeGrant) bool {
		return now.After(g.until) || g.cfgGen != cur.gen || g.policyDigest != cur.digest
	})
	for i, g := range n.cliGrants {
		if g.session == session && g.method == method && g.path == path &&
			g.cfgGen == cur.gen && g.profile == profile && g.policyDigest == cur.digest &&
			slices.Equal(g.args, args) {
			n.cliGrants = slices.Delete(n.cliGrants, i, i+1)
			return cur, true
		}
	}
	return assistantLarkSnapshot{}, false
}

// tryAllowFeishuTargets checks whether every confirmation-pending call in ask is strictly
// authorized by operator command_gate.feishu_allow_targets or scope-matching connector_gate
// rules. If so, it mints audit-valid proxy grants and returns an allow outcome; otherwise it
// fails closed (ok=false) so the normal confirmation card runs.
func (n *Node) tryAllowFeishuTargets(
	ctx context.Context,
	snap assistantLarkSnapshot,
	effectivePolicy proto.CommandGatePolicy,
	session, mode, origin, command string,
	confirmWrites, hasGatewayTier2, overridingCustomConfirm bool,
	liveRuleCheck func(proto.AssistantLark) bool,
	v larkVerdict,
	ask, covered, bypassed []larkCall,
) (larkCheckOutcome, bool) {
	cfg := snap.cfg
	if snap.invalid || snap.digest == "" ||
		!hasAnyFeishuAllowTargets(cfg, effectivePolicy, snap.invalid) ||
		confirmWrites || origin == originInbox || mode == proto.ModePlan || hasGatewayTier2 {
		return larkCheckOutcome{}, false
	}
	if v.deny != "" || v.other || v.unparsed || v.unknown || v.unsure || v.dynamic || v.executableEnv || len(v.unread) > 0 || v.nonCallMentionsGateOrCLI {
		return larkCheckOutcome{}, false
	}
	if len(ask) == 0 || !commandHasStaticShellAST(command) {
		return larkCheckOutcome{}, false
	}
	allowOverrideConfirm := effectivePolicy.AllowlistOverridesConfirmRules
	resolved := make([]resolvedFeishuTarget, len(ask))
	didAsyncLookup := false
	for i, c := range ask {
		if !feishuCallPrecheck(cfg, c, allowOverrideConfirm) {
			return larkCheckOutcome{}, false
		}
		// Skip remote reply lookup if the call already qualifies as a static target or non-destructive docs write.
		if t, ok := extractFeishuAllowTargetStruct(c); ok {
			resolved[i] = t
		} else if !feishuCallAllowedByDocsWrite(cfg, effectivePolicy, c) {
			t, lookedUp := n.resolveFeishuReplyTarget(ctx, cfg, c)
			if lookedUp {
				didAsyncLookup = true
			}
			resolved[i] = t
		}
		if !feishuCallAllowedByPolicyOrRulesWithResolved(cfg, effectivePolicy, c, resolved[i], allowOverrideConfirm) {
			return larkCheckOutcome{}, false
		}
	}
	// Re-check live settings and config snapshot after any external read-only lookup to prevent
	// TOCTOU if the operator concurrently tightened rules, changed routing/auth, or disabled switches.
	if didAsyncLookup && n != nil {
		liveSnap := n.assistantLarkSnapshot(ctx)
		if liveSnap.invalid || liveSnap.gen != snap.gen || liveSnap.digest != snap.digest {
			return larkCheckOutcome{}, false
		}
		liveCfg := liveSnap.cfg
		livePolicy := liveCfg.Policy
		if overridingCustomConfirm && !livePolicy.AllowlistOverridesConfirmRules {
			return larkCheckOutcome{}, false
		}
		if liveRuleCheck != nil && !liveRuleCheck(liveCfg) {
			return larkCheckOutcome{}, false
		}
		for i, c := range ask {
			if !feishuCallAllowedByPolicyOrRulesWithResolved(liveCfg, livePolicy, c, resolved[i], livePolicy.AllowlistOverridesConfirmRules) {
				return larkCheckOutcome{}, false
			}
		}
	}
	if !n.grantBoundGateCallsWith(snap, session, ask, func(i int, c larkCall) (proto.LarkLetThrough, string) {
		return proto.LarkLetThrough{
			Kind: proto.LarkThroughRule,
			Rule: &proto.LarkRule{
				Method: strings.ToUpper(c.Method),
				Path:   c.Path,
				Action: "allow",
			},
		}, resolved[i].relayDigest
	}) {
		return larkCheckOutcome{}, false
	}
	if (len(bypassed) > 0 && !n.grantBoundGateCalls(snap, session, bypassed, proto.LarkLetThrough{Kind: proto.LarkThroughBypass})) ||
		(len(covered) > 0 && !n.grantBoundGateCalls(snap, session, covered, proto.LarkLetThrough{Kind: proto.LarkThroughAlways})) {
		return larkCheckOutcome{}, false
	}
	return larkCheckOutcome{
		decision:   "allow",
		reason:     "Allowed by configured Feishu target allowlist.",
		reasonCode: "feishu_allow_targets",
	}, true
}

// tryMintCLIRuntimeGrants verifies a prepared CLI-only command against the full static shell AST
// and whole-command verdict before larkCheckOutcome defers execution to the runtime argv shim.
// When verified, it mints one-use exact-argv grants consumed by serveLarkCLIApproval and reports
// whether all confirmation-pending calls were authorized and minted.
func (n *Node) tryMintCLIRuntimeGrants(
	ctx context.Context,
	snap assistantLarkSnapshot,
	effectivePolicy proto.CommandGatePolicy,
	session, mode, origin, command string,
	confirmWrites, guest, hasGatewayTier2, overridingCustomConfirm bool,
	liveRuleCheck func(proto.AssistantLark) bool,
	v larkVerdict,
) bool {
	cfg := snap.cfg
	if snap.invalid || snap.digest == "" || confirmWrites || guest || origin == originInbox || mode == proto.ModePlan || hasGatewayTier2 {
		return false
	}
	if v.deny != "" || v.other || v.unparsed || v.unknown || v.unsure || v.dynamic || v.executableEnv || len(v.unread) > 0 || v.nonCallMentionsGateOrCLI {
		return false
	}
	if len(v.calls) == 0 || !commandHasStaticShellAST(command) {
		return false
	}
	var ask []larkCall
	for _, c := range v.calls {
		if !c.CLI {
			return false
		}
		decision := larkDecision(cfg, c)
		if decision == "deny" || larkHasAnyConnectorDeny(cfg, c) {
			return false
		}
		if decision != "allow" || (overridingCustomConfirm && !larkCallRead(cfg.Gates, c)) {
			ask = append(ask, c)
		}
	}
	if len(ask) == 0 {
		return false
	}
	allowOverrideConfirm := effectivePolicy.AllowlistOverridesConfirmRules
	if hasAnyFeishuAllowTargets(cfg, effectivePolicy, false) {
		resolved := make([]resolvedFeishuTarget, len(ask))
		didAsyncLookup := false
		allAllowed := true
		for i, c := range ask {
			if !feishuCallPrecheck(cfg, c, allowOverrideConfirm) {
				allAllowed = false
				break
			}
			if t, ok := extractFeishuAllowTargetStruct(c); ok {
				resolved[i] = t
			} else if !feishuCallAllowedByDocsWrite(cfg, effectivePolicy, c) {
				t, lookedUp := n.resolveFeishuReplyTarget(ctx, cfg, c)
				if lookedUp {
					didAsyncLookup = true
				}
				resolved[i] = t
			}
			if !feishuCallAllowedByPolicyOrRulesWithResolved(cfg, effectivePolicy, c, resolved[i], allowOverrideConfirm) {
				allAllowed = false
				break
			}
		}
		if allAllowed && didAsyncLookup && n != nil {
			liveSnap := n.assistantLarkSnapshot(ctx)
			if liveSnap.invalid || liveSnap.gen != snap.gen || liveSnap.digest != snap.digest {
				allAllowed = false
			} else {
				liveCfg := liveSnap.cfg
				livePolicy := liveCfg.Policy
				if (overridingCustomConfirm && !livePolicy.AllowlistOverridesConfirmRules) || (liveRuleCheck != nil && !liveRuleCheck(liveCfg)) {
					allAllowed = false
				} else {
					for i, c := range ask {
						if !feishuCallAllowedByPolicyOrRulesWithResolved(liveCfg, livePolicy, c, resolved[i], livePolicy.AllowlistOverridesConfirmRules) {
							allAllowed = false
							break
						}
					}
				}
			}
		}
		if allAllowed {
			return n.grantCLIRuntimeBatch(snap, session, ask)
		}
	}
	if cfg.LarkSelfDMAutoApprove && len(v.calls) == 1 && len(ask) == 1 {
		if n.verifyStandaloneLarkSelfDM(ctx, snap, allowOverrideConfirm, liveRuleCheck, mode, origin, command, confirmWrites, hasGatewayTier2, v, ask, nil, nil) {
			return n.grantCLIRuntimeBatch(snap, session, ask)
		}
	}
	return false
}

// gateRoutingAuthDigest returns a SHA-256 hex digest of a single CommandGate's upstream routing,
// path prefix, account headers, relay mode, and auth credentials (independent of slice position
// or rule order) so hot-reloading rules/reordering gates stays safe while changing a gate's
// upstream or credentials invalidates pending edit approvals.
func gateRoutingAuthDigest(g proto.CommandGate) string {
	raw, err := json.Marshal(struct {
		Plugin           string            `json:"plugin,omitempty"`
		Connector        string            `json:"connector,omitempty"`
		Command          string            `json:"command"`
		BaseEnv          string            `json:"base_env,omitempty"`
		Env              map[string]string `json:"env,omitempty"`
		AllowedEnv       []string          `json:"allowed_env,omitempty"`
		Headers          []string          `json:"headers,omitempty"`
		PathPrefix       string            `json:"path_prefix,omitempty"`
		Relay            bool              `json:"relay,omitempty"`
		SocketEnv        string            `json:"socket_env,omitempty"`
		RelayRouteDigest string            `json:"relay_route_digest,omitempty"`
		Auth             *proto.GateAuth   `json:"auth,omitempty"`
	}{
		Plugin:           g.Plugin,
		Connector:        g.Connector,
		Command:          g.Command,
		BaseEnv:          g.BaseEnv,
		Env:              g.Env,
		AllowedEnv:       g.AllowedEnv,
		Headers:          g.Headers,
		PathPrefix:       g.PathPrefix,
		Relay:            g.Relay,
		SocketEnv:        g.SocketEnv,
		RelayRouteDigest: g.RelayRouteDigest,
		Auth:             g.Auth,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// assistantLarkBindingDigest returns a deterministic SHA-256 hex digest covering all policy,
// rule, CLI identity, and HTTP gate routing/auth/account fields so any policy or routing/credential
// change invalidates prior bound grants without storing raw credentials inside grant records.
func assistantLarkBindingDigest(cfg proto.AssistantLark) string {
	type gateBinding struct {
		Plugin           string            `json:"plugin,omitempty"`
		Connector        string            `json:"connector,omitempty"`
		Command          string            `json:"command"`
		BaseEnv          string            `json:"base_env,omitempty"`
		Env              map[string]string `json:"env,omitempty"`
		AllowedEnv       []string          `json:"allowed_env,omitempty"`
		Headers          []string          `json:"headers,omitempty"`
		PathPrefix       string            `json:"path_prefix,omitempty"`
		Relay            bool              `json:"relay,omitempty"`
		SocketEnv        string            `json:"socket_env,omitempty"`
		RelayRouteDigest string            `json:"relay_route_digest,omitempty"`
		Auth             *proto.GateAuth   `json:"auth,omitempty"`
		Rules            []proto.LarkRule  `json:"rules,omitempty"`
	}
	gates := make([]gateBinding, len(cfg.Gates))
	for i, g := range cfg.Gates {
		gates[i] = gateBinding{
			Plugin:           g.Plugin,
			Connector:        g.Connector,
			Command:          g.Command,
			BaseEnv:          g.BaseEnv,
			Env:              g.Env,
			AllowedEnv:       g.AllowedEnv,
			Headers:          g.Headers,
			PathPrefix:       g.PathPrefix,
			Relay:            g.Relay,
			SocketEnv:        g.SocketEnv,
			RelayRouteDigest: g.RelayRouteDigest,
			Auth:             g.Auth,
			Rules:            g.Rules,
		}
	}
	raw, err := json.Marshal(struct {
		CLI       *proto.LarkCLI                `json:"cli,omitempty"`
		Prefer    string                        `json:"prefer,omitempty"`
		SelfDM    bool                          `json:"self_dm"`
		Policy    proto.CommandGatePolicy       `json:"policy"`
		AllowList []proto.FeishuScopedAllowRule `json:"allow_list,omitempty"`
		CLIRules  []proto.LarkRule              `json:"cli_rules,omitempty"`
		Gates     []gateBinding                 `json:"gates,omitempty"`
	}{
		CLI:       cfg.CLI,
		Prefer:    cfg.Prefer,
		SelfDM:    cfg.LarkSelfDMAutoApprove,
		Policy:    cfg.Policy,
		AllowList: cfg.ConnectorFeishuAllowRules,
		CLIRules:  cfg.Rules,
		Gates:     gates,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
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
// cfg.Rules (for CLI) or the gate's Rules (for HTTP).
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

// larkHasProtectedConnectorConfirm reports whether c is governed by any non-catchall connector
// confirm rule (including body-scoped confirm rules that opaque, file, query-moved, or ambiguous
// bodies cannot safely exclude) when not already allowed by an earlier rule.
func larkHasProtectedConnectorConfirm(cfg proto.AssistantLark, c larkCall) bool {
	if larkDecision(cfg, c) == "allow" {
		return false
	}
	if larkExplicitConfirm(cfg, c) {
		return true
	}
	var (
		rules []proto.LarkRule
		g     proto.CommandGate
	)
	if c.CLI {
		rules = cfg.Rules
	} else if c.Gate >= 0 && c.Gate < len(cfg.Gates) {
		g = cfg.Gates[c.Gate]
		rules = g.Rules
	} else {
		return false
	}
	ambiguous := c.opaqueBody || c.fileBody || c.dataInQuery
	if !c.CLI && !ambiguous {
		ambiguous = hasAmbiguousOrOpaqueRuleBody(g, c)
	}
	for _, r := range rules {
		if r.Action != "confirm" {
			continue
		}
		if r.Method == "*" && strings.Trim(r.Path, "/") == "**" && len(r.Body) == 0 {
			continue
		}
		if (r.Method != "*" && !strings.EqualFold(r.Method, c.Method)) || !pathMatches(r.Path, c.Path) {
			continue
		}
		if len(r.Body) == 0 || ambiguous || bodyMatches(r.Body, c.Body) {
			return true
		}
	}
	return false
}

func hasAnyExplicitConfirmRule(rules []proto.LarkRule) bool {
	for _, r := range rules {
		if r.Action == "confirm" && !(r.Method == "*" && strings.Trim(r.Path, "/") == "**" && len(r.Body) == 0) {
			return true
		}
	}
	return false
}

func larkVerdictHasProtectedConnectorConfirm(cfg proto.AssistantLark, v larkVerdict, write bool) bool {
	for _, c := range v.calls {
		if larkHasProtectedConnectorConfirm(cfg, c) {
			return true
		}
	}
	if v.cliWrite || v.unknown {
		if hasAnyExplicitConfirmRule(cfg.Rules) {
			return true
		}
	}
	if write || v.unknown {
		for _, g := range cfg.Gates {
			if hasAnyExplicitConfirmRule(g.Rules) {
				return true
			}
		}
	}
	return false
}

// isFeishuCommandGate verifies that an HTTP CommandGate actually belongs to a Feishu/Lark connector.
func isFeishuCommandGate(g proto.CommandGate) bool {
	if conn := strings.ToLower(strings.TrimSpace(g.Connector)); conn != "" {
		return conn == "lark" || conn == "feishu" || conn == "larkcli"
	}
	plugin := strings.ToLower(strings.TrimSpace(g.Plugin))
	if plugin != "" {
		switch plugin {
		case "lark", "feishu", "larkcli":
			return true
		default:
			return false
		}
	}
	switch strings.ToLower(strings.TrimSpace(g.Command)) {
	case "ol", "lark", "feishu":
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

func feishuCallPrecheck(cfg proto.AssistantLark, c larkCall, allowOverrideConfirm bool) bool {
	if !c.CLI {
		if c.Gate < 0 || c.Gate >= len(cfg.Gates) || !isFeishuCommandGate(cfg.Gates[c.Gate]) {
			return false
		}
	}
	if larkDecision(cfg, c) == "deny" || larkHasAnyConnectorDeny(cfg, c) || (!allowOverrideConfirm && larkHasProtectedConnectorConfirm(cfg, c)) {
		return false
	}
	if c.unverified || c.queryUnknown || c.dataInQuery || c.fileBody || c.opaqueBody || c.relFile {
		return false
	}
	return !isFeishuHardBlockedWrite(c)
}

func feishuCallAllowedByDocsWrite(cfg proto.AssistantLark, effectivePolicy proto.CommandGatePolicy, c larkCall) bool {
	if isFeishuHardBlockedWrite(c) || !isFeishuNonDestructiveDocsWrite(c) {
		return false
	}
	if !effectivePolicy.FeishuAllowTargets.IsZero() && effectivePolicy.FeishuAllowTargets.Validate() == nil && effectivePolicy.FeishuAllowTargets.AllowDocsWrite {
		return true
	}
	for _, r := range cfg.ConnectorFeishuAllowRules {
		if !scopedFeishuRuleMatchesCall(cfg, r, c) {
			continue
		}
		if r.Targets.AllowDocsWrite {
			return true
		}
	}
	return false
}

func feishuCallAllowedByPolicyOrRules(cfg proto.AssistantLark, effectivePolicy proto.CommandGatePolicy, c larkCall) bool {
	resolved, _ := extractFeishuAllowTargetStruct(c)
	return feishuCallAllowedByPolicyOrRulesWithResolved(cfg, effectivePolicy, c, resolved, effectivePolicy.AllowlistOverridesConfirmRules)
}

func feishuCallAllowedByPolicyOrRulesWithResolved(cfg proto.AssistantLark, effectivePolicy proto.CommandGatePolicy, c larkCall, resolved resolvedFeishuTarget, allowOverrideConfirm bool) bool {
	if !feishuCallPrecheck(cfg, c, allowOverrideConfirm) {
		return false
	}
	if !effectivePolicy.FeishuAllowTargets.IsZero() && feishuCallAllowedByTargets(effectivePolicy.FeishuAllowTargets, c, resolved) {
		return true
	}
	for _, r := range cfg.ConnectorFeishuAllowRules {
		if !scopedFeishuRuleMatchesCall(cfg, r, c) {
			continue
		}
		if feishuCallAllowedByTargets(r.Targets, c, resolved) {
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
		if strings.EqualFold(strings.TrimSpace(g.Connector), proto.GateConnectorUnverified) {
			return false
		}
		plugin := strings.ToLower(strings.TrimSpace(g.Connector))
		if plugin == "" {
			plugin = strings.ToLower(strings.TrimSpace(g.Plugin))
		}
		if plugin == "" {
			plugin = strings.ToLower(strings.TrimSpace(g.Command))
			if plugin == "ol" {
				plugin = "lark"
			}
		}
		if conn != "*" && conn != plugin {
			// "lark" connector rules apply only when explicitly matching the "lark" plugin gate.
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

func feishuCallAllowedByTargets(targets *proto.FeishuAllowTargets, c larkCall, resolved resolvedFeishuTarget) bool {
	if targets.IsZero() || targets.Validate() != nil {
		return false
	}
	if isFeishuHardBlockedWrite(c) {
		return false
	}
	if targets.AllowDocsWrite && isFeishuNonDestructiveDocsWrite(c) {
		return true
	}
	if !resolved.ok || resolved.id == "" {
		return false
	}
	if !feishuTargetMatchesAllowlist(targets, resolved.kind, resolved.id) {
		return false
	}
	// Closed-loop message body check: message sends/replies must have an unambiguously extractable,
	// non-empty body that passes voicelint hard-block checks.
	return feishuMessageBodyPassesVoiceHardBlocks(c)
}

func extractFeishuAllowTargetStruct(c larkCall) (resolvedFeishuTarget, bool) {
	kind, id, ok := extractFeishuAllowTarget(c)
	if !ok || id == "" {
		return resolvedFeishuTarget{}, false
	}
	return resolvedFeishuTarget{kind: kind, id: id, ok: true}, true
}

func (n *Node) resolveFeishuReplyTarget(ctx context.Context, cfg proto.AssistantLark, c larkCall) (resolvedFeishuTarget, bool) {
	resource, targetID, needsBodyCheck, ok := extractFeishuReplyLookup(c)
	if !ok {
		return resolvedFeishuTarget{}, false
	}
	if feishuResolveReplyConversationID == nil {
		return resolvedFeishuTarget{}, true
	}
	convID, relayDigest, err := feishuResolveReplyConversationID(ctx, n, cfg, c, resource, targetID)
	if err != nil || !safeGatePathID(convID) || strings.ContainsAny(convID, "$` \t\n\r,;/\\*?[]{}()\"'") {
		return resolvedFeishuTarget{}, true
	}
	if needsBodyCheck && !httpMessageBodyConsistentWithTarget(c.Body, convID) {
		return resolvedFeishuTarget{}, true
	}
	return resolvedFeishuTarget{kind: "conversation", id: convID, relayDigest: relayDigest, ok: true}, true
}

func extractFeishuReplyLookup(c larkCall) (resource, targetID string, needsBodyCheck, ok bool) {
	if c.CLI {
		switch c.Path {
		case "/im/+messages-reply":
			mid, valid := extractCLIReplyMessageID(c.Args)
			if !valid {
				return "", "", false, false
			}
			return "messages", mid, false, true
		default:
			if strings.EqualFold(c.Method, "POST") {
				clean := "/" + strings.Trim(c.Path, "/")
				if mid, okReply := extractOpenAPIReplyMessageID(clean); okReply {
					return "messages", mid, true, true
				}
			}
			return "", "", false, false
		}
	}
	if !strings.EqualFold(c.Method, "POST") {
		return "", "", false, false
	}
	clean := "/" + strings.Trim(c.Path, "/")
	if mid, okReply := extractOpenAPIReplyMessageID(clean); okReply {
		return "messages", mid, true, true
	}
	segs := strings.Split(strings.Trim(clean, "/"), "/")
	if len(segs) == 3 && segs[0] == "messages" && (segs[2] == "replies" || segs[2] == "reply") {
		mid := segs[1]
		if !safeGatePathID(mid) || strings.ContainsAny(mid, "$`") {
			return "", "", false, false
		}
		return "messages", mid, true, true
	}
	if len(segs) == 3 && segs[0] == "threads" && (segs[2] == "messages" || segs[2] == "replies") {
		tid := segs[1]
		if !safeGatePathID(tid) || strings.ContainsAny(tid, "$`") {
			return "", "", false, false
		}
		return "threads", tid, true, true
	}
	return "", "", false, false
}

func extractOpenAPIReplyMessageID(cleanPath string) (string, bool) {
	if !strings.HasPrefix(cleanPath, "/open-apis/im/v1/messages/") || !strings.HasSuffix(cleanPath, "/reply") {
		return "", false
	}
	rest := strings.TrimPrefix(cleanPath, "/open-apis/im/v1/messages/")
	mid := strings.TrimSuffix(rest, "/reply")
	if strings.Contains(mid, "/") || !safeGatePathID(mid) || !strings.HasPrefix(mid, "om_") || strings.ContainsAny(mid, "$`") {
		return "", false
	}
	return mid, true
}

func extractCLIReplyMessageID(args []string) (string, bool) {
	msgCount := 0
	var mid string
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
		case "--chat-id", "--open-id", "--user-id", "--bot-id", "--email", "--union-id",
			"--chat-ids", "--open-ids", "--user-ids", "--receive-ids", "--bot-ids",
			"--message-ids", "--targets", "--recipients", "--file":
			return "", false
		case "--message-id":
			if !hasEq {
				if i+1 >= len(args) {
					return "", false
				}
				i++
				val = args[i]
			}
			val = strings.TrimSpace(val)
			if val == "" || strings.HasPrefix(val, "@") || strings.ContainsAny(val, "$`, \t\n\r") || !safeGatePathID(val) || !strings.HasPrefix(val, "om_") {
				return "", false
			}
			msgCount++
			mid = val
		}
	}
	if msgCount != 1 {
		return "", false
	}
	return mid, true
}

func defaultResolveFeishuReplyConversationID(ctx context.Context, n *Node, cfg proto.AssistantLark, c larkCall, resource, targetID string) (string, string, error) {
	if !safeGatePathID(targetID) || strings.ContainsAny(targetID, "$` \t\n\r,;/\\*?[]{}()\"'") {
		return "", "", errors.New("invalid reply target id")
	}
	resolveCtx, cancel := context.WithTimeout(ctx, feishuReplyResolveTimeout)
	defer cancel()

	cleanPath := "/" + strings.Trim(c.Path, "/")
	if c.CLI {
		if resource != "messages" || !strings.HasPrefix(targetID, "om_") {
			return "", "", errors.New("unsupported CLI reply target")
		}
		readCall := larkCall{CLI: true, Gate: -1, Method: http.MethodGet, Path: "/open-apis/im/v1/messages/" + targetID, Risk: "read"}
		if larkDecision(cfg, readCall) != "allow" || larkHasAnyConnectorDeny(cfg, readCall) || larkDeletionCall(readCall) {
			return "", "", errors.New("reply target read-only lookup not allowed by gate rules")
		}
		verifier := larkSelfDMNewVerifier(n, cfg)
		if verifier == nil {
			return "", "", errors.New("no lark verifier available")
		}
		chatID, err := verifier.GetMessageChatID(resolveCtx, targetID)
		if err != nil {
			return "", "", err
		}
		chatID = strings.TrimSpace(chatID)
		if !safeGatePathID(chatID) || strings.ContainsAny(chatID, "$` \t\n\r,;/\\*?[]{}()\"'") {
			return "", "", errors.New("invalid resolved chat_id")
		}
		return chatID, "", nil
	}
	if c.Gate < 0 || c.Gate >= len(cfg.Gates) || !isFeishuCommandGate(cfg.Gates[c.Gate]) {
		return "", "", errors.New("call does not belong to a Feishu command gate")
	}
	g := cfg.Gates[c.Gate]
	if !g.Relay && g.Auth == nil {
		return "", "", errors.New("gate has neither relay nor authenticated proxy for read-only lookup")
	}
	if isOpenAPIMessagePath(cleanPath) {
		if resource != "messages" || !strings.HasPrefix(targetID, "om_") {
			return "", "", errors.New("unsupported OpenAPI reply target")
		}
		logicalPath := "/open-apis/im/v1/messages/" + targetID
		escapedPath := "/open-apis/im/v1/messages/" + url.PathEscape(targetID)
		readCall := larkCall{Gate: c.Gate, Method: http.MethodGet, Path: logicalPath, Account: c.Account}
		if larkDecision(cfg, readCall) != "allow" || larkHasAnyConnectorDeny(cfg, readCall) || larkDeletionCall(readCall) {
			return "", "", errors.New("reply target read-only lookup not allowed by gate rules")
		}
		data, routeDigest, ok := gateContextReadPathWithAccountDigest(resolveCtx, n, g, logicalPath, escapedPath, c.Account)
		if !ok || (g.Relay && routeDigest == "") {
			return "", "", errors.New("reply target read-only lookup failed or missing relay route binding")
		}
		chatID, err := decodeLarkSelfDMMessageChatID(data, targetID)
		if err != nil {
			return "", "", err
		}
		chatID = strings.TrimSpace(chatID)
		if !safeGatePathID(chatID) || strings.ContainsAny(chatID, "$` \t\n\r,;/\\*?[]{}()\"'") {
			return "", "", errors.New("invalid resolved chat_id")
		}
		return chatID, routeDigest, nil
	}
	if resource != "messages" && resource != "threads" {
		return "", "", errors.New("unsupported gate reply resource")
	}
	readCall := larkCall{Gate: c.Gate, Method: http.MethodGet, Path: "/" + resource + "/" + targetID, Account: c.Account}
	if larkDecision(cfg, readCall) != "allow" || larkHasAnyConnectorDeny(cfg, readCall) || larkDeletionCall(readCall) {
		return "", "", errors.New("reply target read-only lookup not allowed by gate rules")
	}
	data, routeDigest, ok := gateContextReadWithAccountDigest(resolveCtx, n, g, resource, targetID, c.Account)
	if !ok || (g.Relay && routeDigest == "") {
		return "", "", errors.New("reply target read-only lookup failed or missing relay route binding")
	}
	convID, err := parseAuthoritativeGateConversationID(data, resource, targetID)
	if err != nil {
		return "", "", err
	}
	return convID, routeDigest, nil
}

func parseAuthoritativeGateConversationID(data []byte, resource, targetID string) (string, error) {
	if !validateStrictJSONNoDuplicateKeys(data) {
		return "", errors.New("invalid or duplicate-key lookup JSON")
	}
	root, ok := decodeStrictJSONObject(string(data))
	if !ok || root == nil {
		return "", errors.New("invalid or duplicate-key lookup JSON")
	}
	// Field names count in any spelling (messageID, message_id): one that names something else is a contradiction.
	fold := func(k string) string { return strings.ReplaceAll(strings.ToLower(k), "_", "") }
	for k, raw := range root {
		if value := strings.TrimSpace(string(raw)); fold(k) == "error" && value != "null" || fold(k) == "ok" && value == "false" {
			return "", errors.New("lookup response reports a failure")
		}
	}
	if _, exists := root["thread"]; exists && resource == "messages" {
		return "", errors.New("thread in the answer to a message lookup")
	}
	// Reject ambiguous multi-envelope payloads (e.g., both "item" and "message" present).
	var (
		obj          map[string]json.RawMessage
		envelopeName string
	)
	for _, key := range []string{"item", "message", "thread", "data"} {
		raw, exists := root[key]
		if !exists {
			continue
		}
		if strings.TrimSpace(string(raw)) == "null" {
			return "", errors.New("null envelope object in lookup response")
		}
		sub, subOK := decodeStrictJSONObject(string(raw))
		if !subOK || sub == nil {
			return "", errors.New("invalid envelope object in lookup response")
		}
		if envelopeName != "" {
			return "", errors.New("ambiguous multiple envelopes in lookup response")
		}
		envelopeName = key
		obj = sub
	}
	if obj == nil {
		obj = root
	}
	// Require at least one explicit non-empty resource ID matching targetID on the selected object,
	// and reject any null, non-string, empty, or mismatched ID field on either inner or outer object.
	idKeys := []string{"id", "messageid"}
	if resource == "threads" {
		idKeys = []string{"id", "threadid"}
	}
	checkIDs := func(m map[string]json.RawMessage, requireOne bool) error {
		matchedID := false
		for k, raw := range m {
			if !slices.Contains(idKeys, fold(k)) {
				continue
			}
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return errors.New("non-string resource id in lookup response")
			}
			s = strings.TrimSpace(s)
			if s == "" || s != targetID {
				return errors.New("lookup response resource id missing or mismatch")
			}
			matchedID = true
		}
		if requireOne && !matchedID {
			return errors.New("lookup response missing required resource id")
		}
		return nil
	}
	if err := checkIDs(obj, true); err != nil {
		return "", err
	}
	if envelopeName != "" {
		if err := checkIDs(root, false); err != nil {
			return "", err
		}
	}
	var convID string
	recordConvRaw := func(raw json.RawMessage) error {
		if strings.TrimSpace(string(raw)) == "null" {
			return nil
		}
		var candidate string
		if err := json.Unmarshal(raw, &candidate); err != nil {
			return errors.New("non-string conversation id in lookup response")
		}
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			return nil
		}
		if convID != "" && convID != candidate {
			return errors.New("conflicting conversation ids in lookup response")
		}
		convID = candidate
		return nil
	}
	collectConvFields := func(m map[string]json.RawMessage) error {
		names := func(fields map[string]json.RawMessage) error {
			for k, raw := range fields {
				if slices.Contains([]string{"conversationid", "chatid", "feedid"}, fold(k)) {
					if err := recordConvRaw(raw); err != nil {
						return err
					}
				}
			}
			return nil
		}
		if err := names(m); err != nil {
			return err
		}
		for nested, raw := range m {
			if !slices.Contains([]string{"conversation", "chat", "feed"}, fold(nested)) || strings.TrimSpace(string(raw)) == "null" {
				continue
			}
			sub, subOK := decodeStrictJSONObject(string(raw))
			if !subOK || sub == nil {
				return errors.New("invalid nested conversation object in lookup response")
			}
			if err := names(sub); err != nil {
				return err
			}
			for k, idRaw := range sub {
				if fold(k) != "id" {
					continue
				}
				if err := recordConvRaw(idRaw); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := collectConvFields(obj); err != nil {
		return "", err
	}
	if envelopeName != "" {
		if err := collectConvFields(root); err != nil {
			return "", err
		}
	}
	if !safeGatePathID(convID) || strings.ContainsAny(convID, "$` \t\n\r,;/\\*?[]{}()\"'") {
		return "", errors.New("conversation id missing or invalid in lookup response")
	}
	return convID, nil
}

// isFeishuExecutableToken reports whether tok names lark-cli or a Feishu command-gate binary.
func isFeishuExecutableToken(cfg proto.AssistantLark, tok string) bool {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(strings.TrimSpace(tok), "\\", "/")))
	if base == "" {
		return false
	}
	switch base {
	case "lark-cli", "ol", "ol.sh", "lark", "feishu":
		return true
	}
	for _, g := range cfg.Gates {
		if !isFeishuCommandGate(g) {
			continue
		}
		if g.Command != "" && strings.EqualFold(strings.TrimSpace(g.Command), base) {
			return true
		}
		if g.Script != "" && strings.EqualFold(filepath.Base(strings.TrimSpace(g.Script)), base) {
			return true
		}
	}
	return false
}

// isFeishuConfirmCommandGateRule reports whether rule is a confirm rule whose matcher scope is
// explicitly restricted to Feishu/Lark executables (never a generic regex-only rule, path_glob
// rule, or non-Feishu executable rule such as dd/mkfs).
func isFeishuConfirmCommandGateRule(cfg proto.AssistantLark, rule proto.CommandGateRule) bool {
	if rule.Action != proto.CommandGateActionConfirm || strings.TrimSpace(rule.PathGlob) != "" {
		return false
	}
	hasScope := false
	if rule.Executable != "" {
		hasScope = true
		if !isFeishuExecutableToken(cfg, rule.Executable) {
			return false
		}
	}
	if len(rule.Executables) > 0 {
		hasScope = true
		for _, ex := range rule.Executables {
			if !isFeishuExecutableToken(cfg, ex) {
				return false
			}
		}
	}
	if len(rule.Prefix) > 0 {
		hasScope = true
		if !isFeishuExecutableToken(cfg, rule.Prefix[0]) {
			return false
		}
	}
	return hasScope
}

// evaluateCustomConfirmOverrideRules inspects ALL tightening custom rules in policy.Rules for req.
// It returns:
//   - denyRule != nil when any matching custom rule has action "deny" (must deny immediately);
//   - canOverride == true ONLY when at least one tightening rule matched, zero deny rules matched,
//     and EVERY matching confirm rule is strictly Feishu-scoped.
func evaluateCustomConfirmOverrideRules(cfg proto.AssistantLark, rules []proto.CommandGateRule, req commandGateRuleRequest) (denyRule *proto.CommandGateRule, canOverride bool) {
	matched, ok := matchAllTighteningCommandGateRules(rules, req)
	if !ok || len(matched) == 0 {
		return nil, false
	}
	for i := range matched {
		if matched[i].action == proto.CommandGateActionDeny {
			r := matched[i].rule
			return &r, false
		}
	}
	for i := range matched {
		if !isFeishuConfirmCommandGateRule(cfg, matched[i].rule) {
			return nil, false
		}
	}
	return nil, true
}

func makeLiveConfirmOverrideRuleCheck(ruleReq commandGateRuleRequest) func(proto.AssistantLark) bool {
	return func(liveCfg proto.AssistantLark) bool {
		if !liveCfg.Policy.AllowlistOverridesConfirmRules {
			return false
		}
		liveReq := ruleReq
		liveReq.disableDynamicPathGuard = liveCfg.Policy.BuiltinRuleDisabled(BuiltinRuleConservativeDynamicPath)
		liveReq.disableUnparsedExecGuard = liveCfg.Policy.BuiltinRuleDisabled(BuiltinRuleConservativeUnparsedExec)
		matched, ok := matchAllTighteningCommandGateRules(liveCfg.Policy.Rules, liveReq)
		if !ok {
			return false
		}
		for i := range matched {
			if matched[i].action == proto.CommandGateActionDeny || !isFeishuConfirmCommandGateRule(liveCfg, matched[i].rule) {
				return false
			}
		}
		return true
	}
}

// tryOverrideConfirmRuleWithFeishuAllowlist attempts to resolve a matched custom confirm rule
// when assistant.command_gate.allowlist_overrides_confirm_rules is explicitly enabled.
// It returns (outcome, true) when either:
//   - a later custom deny rule matched (outcome.decision == "deny"), OR
//   - EVERY confirmation-pending Feishu call in the command strictly passed lark_self_dm_auto_approve
//     or feishu_allow_targets (outcome.decision == "allow").
//
// Otherwise it returns (zero, false) so the caller fails closed to confirmCustomRule.
func (n *Node) tryOverrideConfirmRuleWithFeishuAllowlist(
	ctx context.Context,
	snap assistantLarkSnapshot,
	effectivePolicy proto.CommandGatePolicy,
	ruleReq commandGateRuleRequest,
	session, mode, origin, command string,
	confirmWrites, guest, hasGatewayTier2 bool,
	v larkVerdict,
) (larkCheckOutcome, bool) {
	cfg := snap.cfg
	if !effectivePolicy.AllowlistOverridesConfirmRules {
		return larkCheckOutcome{}, false
	}
	denyRule, canOverride := evaluateCustomConfirmOverrideRules(cfg, effectivePolicy.Rules, ruleReq)
	if denyRule != nil {
		return larkCheckOutcome{
			decision:   "deny",
			reason:     formatCustomRuleDenyReason(i18n.From(ctx), *denyRule),
			reasonCode: "custom_rule_denied",
		}, true
	}
	if !canOverride || confirmWrites || guest || origin == originInbox || mode == proto.ModePlan || hasGatewayTier2 || snap.invalid || snap.digest == "" {
		return larkCheckOutcome{}, false
	}
	if v.deny != "" || v.other || v.unparsed || v.unknown || v.unsure || v.dynamic || v.executableEnv || len(v.unread) > 0 || v.nonCallMentionsGateOrCLI || len(v.calls) == 0 {
		return larkCheckOutcome{}, false
	}
	if !commandHasStaticShellAST(command) {
		return larkCheckOutcome{}, false
	}
	var needVerify []larkCall
	for _, c := range v.calls {
		if !c.CLI && (c.Gate < 0 || c.Gate >= len(cfg.Gates) || !isFeishuCommandGate(cfg.Gates[c.Gate])) {
			return larkCheckOutcome{}, false
		}
		decision := larkDecision(cfg, c)
		if decision == "deny" || larkHasAnyConnectorDeny(cfg, c) {
			return larkCheckOutcome{}, false
		}
		if decision != "allow" || !larkCallRead(cfg.Gates, c) {
			needVerify = append(needVerify, c)
		}
	}
	if len(needVerify) == 0 {
		return larkCheckOutcome{}, false
	}
	liveRuleCheck := makeLiveConfirmOverrideRuleCheck(ruleReq)
	if outcome, ok := n.tryAutoApproveLarkSelfDM(ctx, snap, effectivePolicy, liveRuleCheck, session, mode, origin, command, confirmWrites, hasGatewayTier2, v, needVerify, nil, nil); ok {
		return outcome, true
	}
	if outcome, ok := n.tryAllowFeishuTargets(ctx, snap, effectivePolicy, session, mode, origin, command, confirmWrites, hasGatewayTier2, true, liveRuleCheck, v, needVerify, nil, nil); ok {
		return outcome, true
	}
	return larkCheckOutcome{}, false
}

// plainReplyBody: the JSON holds only the fields that shape the reply itself, each of its documented form. Any other field
// asks, nested ones too: it may add a side effect (autoRecall) or name another target.
func plainReplyBody(body string) bool {
	if !validateStrictJSONNoDuplicateKeys([]byte(body)) {
		return false
	}
	dec := json.NewDecoder(strings.NewReader(body))
	dec.DisallowUnknownFields()
	var reply struct {
		Text             string `json:"text"`
		EditorType       string `json:"editorType"`
		Title            string `json:"title"`
		ClientID         string `json:"clientId"`
		ExpectedSenderID string `json:"expectedSenderId"`
		ReplyMode        string `json:"replyMode"`
		Mentions         []struct {
			UserID  string `json:"userId"`
			Name    string `json:"name"`
			IsOuter bool   `json:"isOuter"`
		} `json:"mentions"`
		Emojis []struct {
			Key   string `json:"key"`
			Label string `json:"label"`
		} `json:"emojis"`
		PartialReply *struct {
			Position string `json:"position"`
			Text     string `json:"text"`
		} `json:"partialReply"`
	}
	return dec.Decode(&reply) == nil && slices.Contains([]string{"", "direct", "thread"}, reply.ReplyMode)
}

// tryAllowReplyInAllowedConversation lets one reply past the confirm rules named in command_gate.allow_replies_past_rules:
// `ol POST /messages/<id>/replies` names a message, not its conversation, so a rule about messages asks even in a
// conversation the owner has allowed. Any other rule the reply matches still asks. The caller has established an owner's
// local, non-Inbox Full access conversation. The message's conversation is read through the call's own gate and
// account; a failed, late or incomplete lookup, any other conversation, and anything but one plain reply still asks.
func (n *Node) tryAllowReplyInAllowedConversation(ctx context.Context, snap assistantLarkSnapshot, ruleReq commandGateRuleRequest, session, command string, v larkVerdict) (larkCheckOutcome, bool) {
	cfg := snap.cfg
	if snap.invalid || snap.digest == "" || !hasAnyFeishuAllowTargets(cfg, cfg.Policy, false) {
		return larkCheckOutcome{}, false
	}
	// The checks below then also see a connector deny that an earlier confirm shadows (larkHasAnyConnectorDeny).
	// A connector's confirm rule does not count: Full access lets it through with no operator rule in the way (#25228), and
	// allowlist_overrides_confirm_rules, which makes it ask, lets an allowed conversation past it as well.
	cfg.Policy.AllowlistOverridesConfirmRules = true
	matched, valid := matchAllTighteningCommandGateRules(cfg.Policy.Rules, ruleReq)
	if !valid || len(matched) == 0 || slices.ContainsFunc(matched, func(m customRuleVerdict) bool {
		return m.action != proto.CommandGateActionConfirm || !slices.Contains(cfg.Policy.AllowRepliesPastRules, m.rule.Name)
	}) {
		return larkCheckOutcome{}, false // with no rule asking there is nothing to look up
	}
	if v.deny != "" || v.other || v.unparsed || v.unknown || v.unsure || v.dynamic || v.executableEnv || len(v.unread) > 0 ||
		v.nonCallMentionsGateOrCLI || len(v.calls) != 1 {
		return larkCheckOutcome{}, false
	}
	c := v.calls[0]
	if c.CLI || c.Gate < 0 || c.Gate >= len(cfg.Gates) || !isPlainReplyCommand(command, cfg.Gates[c.Gate].Command, c) ||
		!feishuCallPrecheck(cfg, c, true) {
		return larkCheckOutcome{}, false
	}
	if !plainReplyBody(c.Body) {
		return larkCheckOutcome{}, false
	}
	target, _ := n.resolveFeishuReplyTarget(ctx, cfg, c)
	if !feishuCallAllowedByPolicyOrRulesWithResolved(cfg, cfg.Policy, c, target, true) {
		return larkCheckOutcome{}, false
	}
	// The grant is refused when the policy, the rules or the gate's route changed during the lookup.
	if live := n.assistantLarkSnapshot(ctx); live.invalid || live.gen != snap.gen || live.digest != snap.digest {
		return larkCheckOutcome{}, false
	}
	if mode, _ := n.modesOf(session); mode != proto.ModeBypass { // the owner took Full access away meanwhile
		return larkCheckOutcome{}, false
	}
	if !n.grantBoundGateCallsWith(snap, session, v.calls, func(int, larkCall) (proto.LarkLetThrough, string) {
		return proto.LarkLetThrough{
			Kind: proto.LarkThroughRule,
			Rule: &proto.LarkRule{Method: http.MethodPost, Path: c.Path, Action: "allow"},
		}, target.relayDigest
	}) {
		return larkCheckOutcome{}, false
	}
	return larkCheckOutcome{
		decision:   "allow",
		reason:     "Reply in a conversation allowed by the configured Feishu target allowlist.",
		reasonCode: "allowed_conversation_reply",
	}, true
}

// isPlainReplyCommand: command is exactly `<name> POST /messages/<id>/replies BODY` (or /reply), at most under
// `timeout <duration>`, every word written out, and it is the call c. Its output may pass through filters that only read
// the pipe (replyOutputFilter), its errors to the output or /dev/null; nothing else is redirected, joined, assigned or
// passed on as a curl flag.
func isPlainReplyCommand(command, name string, c larkCall) bool {
	tree, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil || len(tree.Stmts) != 1 {
		return false
	}
	pipeline := larkPipeline(tree.Stmts[0])
	if len(pipeline) == 0 {
		return false
	}
	words, ok := replyPipelineWords(pipeline[0])
	if !ok {
		return false
	}
	for _, stmt := range pipeline[1:] {
		if filter, ok := replyPipelineWords(stmt); !ok || !replyOutputFilter(filter) {
			return false
		}
	}
	if len(words) == 6 && words[0] == "timeout" && timeoutArg.MatchString(words[1]) {
		words = words[2:]
	}
	if len(words) != 4 || name == "" || words[0] != name || words[1] != http.MethodPost {
		return false
	}
	id, ok := strings.CutPrefix(words[2], "/messages/")
	if !ok {
		return false
	}
	id, action, _ := strings.Cut(id, "/")
	return plainMessageID(id) && (action == "replies" || action == "reply") &&
		c.Method == http.MethodPost && c.Path == words[2] && c.Query == "" && c.Body == words[3]
}

// replyPipelineWords are the literal words of one simple command of a reply's pipeline, with no assignment and no
// redirect but 2>&1 and 2>/dev/null.
func replyPipelineWords(stmt *syntax.Stmt) ([]string, bool) {
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || stmt.Background || stmt.Coprocess || stmt.Negated || len(call.Assigns) != 0 || len(call.Args) == 0 {
		return nil, false
	}
	for _, r := range stmt.Redirs {
		target, dynamic := "", true
		if r.Word != nil {
			target, dynamic = executionWord(r.Word)
		}
		if dynamic || r.N == nil || r.N.Value != "2" || !(r.Op == syntax.DplOut && target == "1" || r.Op == syntax.RdrOut && target == "/dev/null") {
			return nil, false
		}
	}
	words := make([]string, len(call.Args))
	for i, arg := range call.Args {
		if wordHasDynamicOrGlobOrBrace(arg) {
			return nil, false
		}
		if lit, ok := arg.Parts[0].(*syntax.Lit); ok && strings.HasPrefix(lit.Value, "~") { // the shell makes it a directory
			return nil, false
		}
		words[i], _ = executionWord(arg)
	}
	return words, true
}

var (
	replyCountArg = lazyre.New(`^(?:-[0-9]+|-[nc][+-]?[0-9]+|--(?:lines|bytes)=[+-]?[0-9]+)$`)
	replyCountNum = lazyre.New(`^[+-]?[0-9]+$`)
	replyWCArg    = lazyre.New(`^-[clmwL]+$`)
	replyCutArg   = lazyre.New(`^(?:-[cbf][0-9,-]+|-d.|-s)$`)
	replyCutList  = lazyre.New(`^[0-9,-]+$`)
	replyJQFlags  = lazyre.New(`^(?:-[acejrsCMS]+|--(?:raw|compact)-output)$`)
	replyJQUnsafe = lazyre.New(`(?i)\benv\b|\bimport\b|\binclude\b|\binput_filename\b|\bget_search_list\b|\bmodulemeta\b|\$__`)
)

// replyOutputFilter: head, tail, wc, cut or jq reading only the pipe, by an allowlist of their arguments. No file
// operand, tail -f, or jq option or builtin that reads a file, a module or the environment.
func replyOutputFilter(words []string) bool {
	args := words[1:]
	switch words[0] {
	case "head", "tail":
		for i := 0; i < len(args); i++ {
			if (args[i] == "-n" || args[i] == "-c") && i+1 < len(args) && replyCountNum.MatchString(args[i+1]) {
				i++
			} else if !replyCountArg.MatchString(args[i]) {
				return false
			}
		}
		return true
	case "wc":
		return !slices.ContainsFunc(args, func(a string) bool { return !replyWCArg.MatchString(a) })
	case "cut":
		for i := 0; i < len(args); i++ {
			switch {
			case (args[i] == "-c" || args[i] == "-b" || args[i] == "-f") && i+1 < len(args) && replyCutList.MatchString(args[i+1]),
				args[i] == "-d" && i+1 < len(args) && len(args[i+1]) == 1:
				i++
			case !replyCutArg.MatchString(args[i]):
				return false
			}
		}
		return len(args) > 0
	case "jq":
		filters := slices.DeleteFunc(slices.Clone(args), replyJQFlags.MatchString)
		return len(filters) == 1 && !strings.HasPrefix(filters[0], "-") && !replyJQUnsafe.MatchString(filters[0])
	}
	return false
}

func plainMessageID(id string) bool {
	return id != "" && len(id) <= 128 && strings.Trim(id, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_-") == ""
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
	// Agent Lark HTTP API: POST /conversations/<id>/messages or POST /conversations/<id>/messages/<mid>/replies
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
	if len(segs) == 5 && segs[0] == "conversations" && segs[2] == "messages" && (segs[4] == "replies" || segs[4] == "reply") {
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
// multi-target/batch fields, cross-bucket target keys, or conflicting conversation_id/chat_id values
// (covering both snake_case and camelCase field spellings).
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
		nk := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(k)), "_", "")
		switch nk {
		case "conversationids", "chatids", "feedids", "openids", "userids", "botids", "receiveids", "targets", "recipients", "emails", "unionids",
			"openid", "userid", "botid", "receiveid", "email", "unionid":
			return false
		case "conversationid", "chatid", "feedid":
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
	// Agent Lark docs endpoints:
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
