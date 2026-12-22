package proto

// LarkRule is one rule of the assistant's Feishu write gate (node/larkgate.go): a Lark gateway agent API call matching
// Method ("*" for any), Path (segments; "*" one segment, "**" the rest) and, when set, the top-level fields of its
// JSON body, gets Action: "allow" (run it), "confirm" (the user approves it on the phone first) or "deny".
// hub.json's lark_gate rules come first, then the built-in ones; the first match decides.
type LarkRule struct {
	Method string         `json:"method"`
	Path   string         `json:"path"`
	Body   map[string]any `json:"body,omitempty"`
	Action string         `json:"action"`
}

// CommandGateAction is the verdict of an operator-defined assistant.command_gate rule.
type CommandGateAction string

const (
	CommandGateActionAllow   CommandGateAction = "allow"
	CommandGateActionConfirm CommandGateAction = "confirm"
	CommandGateActionDeny    CommandGateAction = "deny"
)

// Valid reports whether a is a supported CommandGateAction value.
func (a CommandGateAction) Valid() bool {
	switch a {
	case CommandGateActionAllow, CommandGateActionConfirm, CommandGateActionDeny:
		return true
	default:
		return false
	}
}

// CommandGateRule is one operator-defined Bash command rule in manager.json assistant.command_gate.rules.
// Rules are evaluated in order; the first matching rule wins. All specified match criteria within a rule
// are AND-combined.
type CommandGateRule struct {
	Name        string            `json:"name,omitempty"`
	Executable  string            `json:"executable,omitempty"`
	Executables []string          `json:"executables,omitempty"`
	Prefix      []string          `json:"prefix,omitempty"`
	PathGlob    string            `json:"path_glob,omitempty"`
	Regex       string            `json:"regex,omitempty"`
	Modes       []string          `json:"modes,omitempty"`
	Action      CommandGateAction `json:"action"`
	Reason      string            `json:"reason,omitempty"`
}

// FeishuTargetID is one exact Feishu/Lark conversation, user open_id, or bot identifier
// (no wildcards or shell metacharacters).
type FeishuTargetID string

// FeishuAllowTargets configures an explicit, fail-closed target allowlist for Feishu/Lark
// message sends and optional non-destructive document writes. Every configured ID is exact
// (no wildcards or shell metacharacters).
type FeishuAllowTargets struct {
	ConversationIDs []FeishuTargetID `json:"conversation_ids,omitempty"`
	OpenIDs         []FeishuTargetID `json:"open_ids,omitempty"`
	BotIDs          []FeishuTargetID `json:"bot_ids,omitempty"`
	AllowDocsWrite  bool             `json:"allow_docs_write,omitempty"`
}

// FeishuScopedAllowRule preserves a connector_gate allow rule's connector, action, and
// body match constraints alongside its structured FeishuAllowTargets so node-side gates
// never widen a scoped connector_gate rule into an unscoped ID union.
type FeishuScopedAllowRule struct {
	Connector string              `json:"connector,omitempty"`
	Action    string              `json:"action,omitempty"`
	Match     map[string]any      `json:"match,omitempty"`
	Targets   *FeishuAllowTargets `json:"targets,omitempty"`
}

// CommandGatePolicy holds opt-in, file-only operator overrides for the assistant's Bash command gate.
// Every flag defaults to false and Rules defaults to empty (strictest behavior). Hard redlines (outward writes,
// credential paths, explicit deny/confirm connector rules, and Inbox mutation/outbound boundaries) are never
// relaxed by custom allow rules. (Full access itself lets an owner's local, non-Inbox conversation through without
// cards, #25228; explicit custom deny/confirm entries in Rules still take precedence over Full access.)
type CommandGatePolicy struct {
	AllowLocalDownloadPaths     bool `json:"allow_local_download_paths,omitempty"`
	RelaxNonGatedBypassScripts  bool `json:"relax_non_gated_bypass_scripts,omitempty"`
	AllowInboxLocalReadOnlyBash bool `json:"allow_inbox_local_readonly_bash,omitempty"`
	// RelaxAmbiguousScriptGate relaxes conservative script_unknown confirmation cards for
	// AST-verified read-only probe/inspection scripts that merely mention gated command names
	// (such as `which ol lark-cli`) without executing any write or opaque interpreter. Default false.
	RelaxAmbiguousScriptGate bool `json:"relax_ambiguous_script_gate,omitempty"`
	// FeishuAllowTargets configures explicit Feishu/Lark allowlisted targets (conversation_ids,
	// open_ids, bot_ids) and optional non-destructive docs write allowlisting. Default nil (off).
	FeishuAllowTargets *FeishuAllowTargets `json:"feishu_allow_targets,omitempty"`
	// AllowlistOverridesConfirmRules allows strictly verified feishu_allow_targets and
	// lark_self_dm_auto_approve matches to penetrate Feishu-scoped confirm rules (both custom
	// command_gate confirm rules and connector-level confirm rules) without ever overriding
	// deny rules, non-Feishu confirm rules, destructive/hard-blocked writes, or isolation
	// boundaries. Default false (strictly preserves legacy confirm-first precedence).
	AllowlistOverridesConfirmRules bool `json:"allowlist_overrides_confirm_rules,omitempty"`
	// AllowRepliesPastRules names the confirm rules in Rules that one plain `<command> POST /messages/<id>/replies BODY` in
	// Full access may pass once a read-only lookup shows that the message belongs to a conversation listed in
	// feishu_allow_targets.conversation_ids: the path names only the message, so a rule cannot tell the conversation. A
	// reply that any rule not named here asks about still asks. Name rules about where a message goes, not about what it
	// says. Unlike AllowlistOverridesConfirmRules it adds no card anywhere. Default empty: no reply passes any rule.
	AllowRepliesPastRules []string `json:"allow_replies_past_rules,omitempty"`
	// DisableBuiltinRules disables non-redline built-in command gate heuristic rules so command
	// interception is controlled solely by manager.json's explicit rules. Hard security redlines
	// remain enforced. Default false.
	DisableBuiltinRules bool `json:"disable_builtin_rules,omitempty"`
	// DisabledBuiltinRules disables specific non-redline built-in rule IDs by name. Default empty.
	DisabledBuiltinRules []string `json:"disabled_builtin_rules,omitempty"`
	// Rules are ordered operator-defined rules for local Bash commands in owner, local, non-space, non-remote,
	// non-guest, non-Inbox Assistant conversations. Omitted on the wire when empty.
	Rules []CommandGateRule `json:"rules,omitempty"`
}

// AssistantLark is what the assistant's machine needs to gate its skills' Feishu commands: the write gate's extra
// rules, lark-cli and the plugins' command gates. Sent by the hub to the assistant's node only; never written to disk
// or logs. (It no longer carries the Lark gateway's base and token: that is an extension's now, which supplies its own gate
// and credentials through Gates; an older hub's "account", "base" and "token" are unknown keys and ignored.)
type AssistantLark struct {
	Rules  []LarkRule `json:"rules,omitempty"`
	CLI    *LarkCLI   `json:"cli,omitempty"`    // lark-cli is configured (hub.json lark.cli, docs/plans/plan-lark-cli.md)
	Prefer string     `json:"prefer,omitempty"` // "cli", or the serving extension's own source: the primary one when both are there
	// Gates are the command gates of the assistant's skills (plugins' assistant.gate, docs/extensions/extensions.md "Assistant"):
	// a command calling an HTTP API as the user, its credentials and the rules its calls go by.
	Gates []CommandGate `json:"gates,omitempty"`
	// MCPServers are the extensions' MCP servers for the assistant (mcp_servers, docs/extensions/extensions.md "MCP servers").
	MCPServers []AssistantMCPServer `json:"mcp_servers,omitempty"`
	// Policy holds opt-in, file-only operator overrides from manager.json. Omitted on the wire when all flags are false.
	Policy CommandGatePolicy `json:"policy,omitzero"`
	// ApprovalInlinePreview controls whether outward message approval cards render an inline target and body
	// preview on the first screen. Nil defaults to true; false disables the preview.
	ApprovalInlinePreview *bool `json:"approval_inline_preview,omitempty"`
	// ApprovalInlinePreviewMaxChars caps the inline preview body length in runes. Zero uses the node default (8000).
	ApprovalInlinePreviewMaxChars int `json:"approval_inline_preview_max_chars,omitempty"`
	// LarkSelfDMAutoApprove enables opt-in auto-approval for strictly verified 1:1 Lark self-DM writes.
	LarkSelfDMAutoApprove bool `json:"lark_self_dm_auto_approve,omitempty"`
	// ConnectorFeishuAllowRules carries validated, scope-preserving FeishuAllowTargets rules
	// configured via connector_gate in rule declaration order.
	ConnectorFeishuAllowRules []FeishuScopedAllowRule `json:"connector_feishu_allow_rules,omitempty"`
}

// AssistantMCPServer is one extension's MCP server for the Claude assistant: a command line on its machine, its tools
// as mcp__<ID>__<tool> (node/assistant_mcp.go). Allow run without asking, Deny are never callable, the rest go by the
// conversation's permission mode.
type AssistantMCPServer struct {
	Plugin   string   `json:"plugin,omitempty"`
	ID       string   `json:"id"`
	Command  string   `json:"command"`
	Env      string   `json:"env,omitempty"`
	Args     []string `json:"args,omitempty"`
	Requires []string `json:"requires,omitempty"`
	Allow    []string `json:"allow,omitempty"`
	Deny     []string `json:"deny,omitempty"`
}

// CommandGate is one skill command that calls an HTTP API as the user (`<command> METHOD PATH [BODY] [curl flags]`),
// as the assistant's machine gates it (node/larkgate.go): the command on the assistant's PATH runs the skill's
// script with Env; every Bash call of it is read, and its calls go by Rules (the first match; none matching is
// confirmed on the phone). With Auth the credentials stay in the node: BaseEnv points at its proxy, which adds them
// and holds every request to Rules (node/gateproxy.go, #1317).
// GateConnectorUnverified marks a CommandGate whose declared connector failed manifest or registry ownership
// verification, preventing nodes from falling back to Plugin or Command name heuristics.
const GateConnectorUnverified = "_unverified"

type CommandGate struct {
	Plugin    string `json:"plugin,omitempty"`
	Connector string `json:"connector,omitempty"`
	Command   string `json:"command"` // the name on the assistant's PATH
	Script    string `json:"script"`  // the script it runs, relative to the skills directory ("<skill>/scripts/x.sh")
	Title     string `json:"title"`   // what the phone card says it acts on ("on <Title>…", in Chinese)
	// Env is put into the assistant's process; BaseEnv names the one holding the API's base URL (curl / wget at its
	// host is refused); Secret are names the assistant may never mention (the token); AllowedEnv may be set before
	// the command (VAR=x cmd …).
	Env        map[string]string `json:"env,omitempty"`
	BaseEnv    string            `json:"base_env,omitempty"`
	Secret     []string          `json:"secret,omitempty"`
	AllowedEnv []string          `json:"allowed_env,omitempty"`
	Headers    []string          `json:"headers,omitempty"`     // -H headers the command may be given (lowercase)
	PathPrefix string            `json:"path_prefix,omitempty"` // dropped from a call's path ("/agent/v1")
	Rules      []LarkRule        `json:"rules,omitempty"`
	// Actions name what a call does on the phone card: the first whose pattern (a regexp over "METHOD /path")
	// matches.
	Actions []GateAction `json:"actions,omitempty"`
	// Tool is the command as a tool for an assistant on a runtime without Bash ({args: [words after the command]}).
	Tool *GateTool `json:"tool,omitempty"`
	// Auth is how the node's proxy puts the credentials on a request; nil: Env goes into the assistant's process
	// whole, Secret included (a gate whose script needs its secret itself, or a hub from before #1317).
	Auth *GateAuth `json:"auth,omitempty"`
	// Relay: the API is the extension's unix socket on the manager's machine, named by SocketEnv (#12904). The hub
	// gives such a gate no Auth, so a node from before keeps putting Env (socket and token) into the process; a node
	// that knows Relay proxies it as a gate with Auth, giving the process its proxy address in BaseEnv and neither
	// the socket nor Secret, and sends each call to the manager (MethodGateRelay), which adds the credentials.
	Relay     bool   `json:"relay,omitempty"`
	SocketEnv string `json:"socket_env,omitempty"`
	// RelayRouteDigest is a Hub-computed SHA-256 hex digest binding a relayed gate's resolved extension,
	// contribution, unix socket path, and auth credentials (never carrying raw secrets) so Node-side config
	// digests, edit approvals, detached fingerprints, and relayed writes bind to the exact Hub route/auth.
	RelayRouteDigest string `json:"relay_route_digest,omitempty"`
}

// GateAuth is a command gate's credentials as its API takes them: the header Header set to Value, each ${NAME} in it
// replaced by that one of the gate's Env.
type GateAuth struct {
	Header string `json:"header"`
	Value  string `json:"value"`
}

// GateAction names a kind of call for the phone card.
type GateAction struct {
	Pattern string `json:"pattern"`
	What    string `json:"what"`
}

// GateTool is a command gate's tool for runtimes.
type GateTool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// LarkCLI is how the assistant's machine runs lark-cli.
type LarkCLI struct {
	Bin     string `json:"bin,omitempty"`
	Profile string `json:"profile,omitempty"`
}

// ApprovalInlinePreviewMaxChars returns the effective preview body cap; unset or invalid settings use 8000 runes.
func ApprovalInlinePreviewMaxChars(value *int) int {
	if value != nil && *value >= 200 && *value <= 16000 {
		return *value
	}
	return 8000
}

// ValidApprovalInlinePreviewMaxChars accepts an omitted value, a default reset, or a supported body cap.
func ValidApprovalInlinePreviewMaxChars(value *int) bool {
	return value == nil || *value == 0 || (*value >= 200 && *value <= 16000)
}

// NormalizeApprovalInlinePreviewMaxChars copies a supplied cap, representing a default reset as nil.
func NormalizeApprovalInlinePreviewMaxChars(value *int) *int {
	if value == nil || *value == 0 {
		return nil
	}
	n := *value
	return &n
}

// WithApprovalSettings applies the manager's authoritative gate, preview, and self-DM settings to a node configuration.
func (cfg AssistantLark) WithApprovalSettings(policy CommandGatePolicy, preview *bool, maxChars *int, selfDM bool) AssistantLark {
	cfg.Policy = policy
	cfg.ApprovalInlinePreview = preview
	cfg.ApprovalInlinePreviewMaxChars = ApprovalInlinePreviewMaxChars(maxChars)
	cfg.LarkSelfDMAutoApprove = selfDM
	return cfg
}
