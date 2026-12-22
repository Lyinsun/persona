/*
================================================================================
MODULE CHARTER: Command Gate Policy Wire Validation & Value Semantics
================================================================================
1. Responsibilities & Boundaries:
   - Owns pure, side-effect-free validation, deep-cloning, equality comparison,
     zero-value detection, and POSIX path-glob matching for proto.CommandGatePolicy
     and proto.CommandGateRule.
   - Enforces fail-closed configuration invariants before any manager.json update
     is accepted into the assistant commandgate component or compiled on a node.
   - Explicit non-responsibilities: performs no filesystem I/O, no shell AST
     parsing, no network or RPC calls, and no user-facing i18n formatting.

2. Extension Points:
   - Designed to accommodate the upcoming unified command_gate mode field
     (e.g., default | connectors_only | off in a follow-up PR) by extending
     CommandGatePolicy.Validate, IsZero, Equal, and Clone in one cohesive place
     without breaking existing wire callers or legacy boolean flags.

3. Legacy Compatibility:
   - Preserves 100% wire compatibility with all existing boolean switches
     (allow_local_download_paths, relax_non_gated_bypass_scripts,
     allow_inbox_local_readonly_bash).
   - Implements IsZero() so AssistantLark.Policy (`json:"policy,omitzero"`)
     produces byte-for-byte identical "{}" payloads when no policy or an empty
     rules slice is configured, keeping rolling upgrades with older hubs/nodes
     transparent.

4. Failure Modes & Security Invariants:
   - Fail-closed validation rejects: more than 128 rules, invalid actions,
     empty-matcher rules (preventing accidental wildcard allow/deny), whitespace
     or shell/glob metacharacters in executable names, empty/oversized argv
     prefixes (>16 words), invalid path_glob syntax, oversized (>512 bytes) or
     invalid RE2 regular expressions, unknown permission modes, allow rules
     targeting "plan" mode, and allow rules targeting "lark-cli" (which must stay
     under connector_gate).
   - Deep-cloning prevents slice aliasing across concurrent reload and RPC reads.

5. Verification & Rollback:
   - Verified by gate_policy_test.go covering wire omitzero parity, validation
     boundary conditions, RE2 compilation, doublestar path_glob matching, and
     deep-clone/equality semantics.
   - Safe to roll back by clearing or removing assistant.command_gate.rules in
     manager.json; zero-value policy restores strict default behavior immediately.
================================================================================
*/

package proto

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

const (
	// MaxCommandGateRules bounds the number of custom command_gate rules to keep evaluation fast.
	MaxCommandGateRules = 128
	// MaxCommandGateRuleExecutables bounds the number of entries in CommandGateRule.Executables.
	MaxCommandGateRuleExecutables = 128
	// MaxCommandGateRulePrefixWords bounds the length of CommandGateRule.Prefix.
	MaxCommandGateRulePrefixWords = 16
	// MaxCommandGateRuleRegexBytes bounds the byte length of CommandGateRule.Regex.
	MaxCommandGateRuleRegexBytes = 512
	// MaxCommandGateRulePathGlobBytes bounds the byte length of CommandGateRule.PathGlob.
	MaxCommandGateRulePathGlobBytes = 512
	// MaxCommandGateRuleNameBytes bounds the byte length of CommandGateRule.Name.
	MaxCommandGateRuleNameBytes = 128
	// MaxCommandGateRuleReasonBytes bounds the byte length of CommandGateRule.Reason.
	MaxCommandGateRuleReasonBytes = 512
	// MaxFeishuAllowTargetIDs bounds each ID slice in FeishuAllowTargets.
	MaxFeishuAllowTargetIDs = 256
	// MaxFeishuAllowTargetIDBytes bounds the byte length of one Feishu target ID.
	MaxFeishuAllowTargetIDBytes = 128
	// MaxDisabledBuiltinRules bounds the number of entries in DisabledBuiltinRules.
	MaxDisabledBuiltinRules = 64
	// MaxDisabledBuiltinRuleBytes bounds the byte length of one built-in rule name.
	MaxDisabledBuiltinRuleBytes = 128
)

// IsZero reports whether t carries no target IDs and no docs write flag.
func (t *FeishuAllowTargets) IsZero() bool {
	if t == nil {
		return true
	}
	return len(t.ConversationIDs) == 0 &&
		len(t.OpenIDs) == 0 &&
		len(t.BotIDs) == 0 &&
		!t.AllowDocsWrite
}

// Equal reports whether t and other represent the same FeishuAllowTargets.
// Nil and zero-value structs are treated as equivalent.
func (t *FeishuAllowTargets) Equal(other *FeishuAllowTargets) bool {
	if t.IsZero() && other.IsZero() {
		return true
	}
	if t == nil || other == nil {
		return false
	}
	return t.AllowDocsWrite == other.AllowDocsWrite &&
		slices.Equal(t.ConversationIDs, other.ConversationIDs) &&
		slices.Equal(t.OpenIDs, other.OpenIDs) &&
		slices.Equal(t.BotIDs, other.BotIDs)
}

// Clone returns a deep copy of t, or nil when t is zero.
func (t *FeishuAllowTargets) Clone() *FeishuAllowTargets {
	if t.IsZero() {
		return nil
	}
	out := &FeishuAllowTargets{AllowDocsWrite: t.AllowDocsWrite}
	if len(t.ConversationIDs) > 0 {
		out.ConversationIDs = slices.Clone(t.ConversationIDs)
	}
	if len(t.OpenIDs) > 0 {
		out.OpenIDs = slices.Clone(t.OpenIDs)
	}
	if len(t.BotIDs) > 0 {
		out.BotIDs = slices.Clone(t.BotIDs)
	}
	return out
}

// Validate enforces fail-closed exact-ID invariants for FeishuAllowTargets.
func (t *FeishuAllowTargets) Validate() error {
	if t == nil {
		return nil
	}
	for _, field := range []struct {
		name string
		ids  []FeishuTargetID
	}{
		{"conversation_ids", t.ConversationIDs},
		{"open_ids", t.OpenIDs},
		{"bot_ids", t.BotIDs},
	} {
		if len(field.ids) > MaxFeishuAllowTargetIDs {
			return fmt.Errorf("feishu_allow_targets.%s count %d exceeds maximum %d", field.name, len(field.ids), MaxFeishuAllowTargetIDs)
		}
		for i, id := range field.ids {
			if err := validateFeishuAllowTargetID(string(id)); err != nil {
				return fmt.Errorf("feishu_allow_targets.%s[%d]: %w", field.name, i, err)
			}
		}
	}
	return nil
}

// HasConversationID reports whether id is listed in ConversationIDs.
func (t *FeishuAllowTargets) HasConversationID(id string) bool {
	return t != nil && id != "" && slices.Contains(t.ConversationIDs, FeishuTargetID(id))
}

// HasOpenID reports whether id is listed in OpenIDs.
func (t *FeishuAllowTargets) HasOpenID(id string) bool {
	return t != nil && id != "" && slices.Contains(t.OpenIDs, FeishuTargetID(id))
}

// HasBotID reports whether id is listed in BotIDs.
func (t *FeishuAllowTargets) HasBotID(id string) bool {
	return t != nil && id != "" && slices.Contains(t.BotIDs, FeishuTargetID(id))
}

func validateFeishuAllowTargetID(id string) error {
	if id == "" || strings.TrimSpace(id) != id || len(id) > MaxFeishuAllowTargetIDBytes {
		return fmt.Errorf("%q must be a trimmed non-empty ID of at most %d bytes", id, MaxFeishuAllowTargetIDBytes)
	}
	for i := 0; i < len(id); i++ {
		ch := id[i]
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '-' || ch == '.') {
			return fmt.Errorf("%q contains disallowed character %q", id, ch)
		}
	}
	return nil
}

// Clone returns a deep copy of r.
func (r FeishuScopedAllowRule) Clone() FeishuScopedAllowRule {
	out := FeishuScopedAllowRule{
		Connector: r.Connector,
		Action:    r.Action,
		Targets:   r.Targets.Clone(),
	}
	if len(r.Match) > 0 {
		out.Match = cloneAnyMap(r.Match)
	}
	return out
}

// CloneFeishuScopedAllowRules returns a deep copy of rules.
func CloneFeishuScopedAllowRules(rules []FeishuScopedAllowRule) []FeishuScopedAllowRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]FeishuScopedAllowRule, len(rules))
	for i, r := range rules {
		out[i] = r.Clone()
	}
	return out
}

func cloneAnyMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = cloneAnyValue(v)
	}
	return out
}

func cloneAnyValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneAnyMap(x)
	case []any:
		cp := make([]any, len(x))
		for i, item := range x {
			cp[i] = cloneAnyValue(item)
		}
		return cp
	default:
		return x
	}
}

// MergeFeishuAllowTargets merges two optional FeishuAllowTargets into a deduplicated union.
// If either non-nil input is invalid or the merged result exceeds MaxFeishuAllowTargetIDs,
// it fails closed and returns nil.
func MergeFeishuAllowTargets(a, b *FeishuAllowTargets) *FeishuAllowTargets {
	if (a != nil && a.Validate() != nil) || (b != nil && b.Validate() != nil) {
		return nil
	}
	var out FeishuAllowTargets
	merge := func(src *FeishuAllowTargets) {
		if src.IsZero() {
			return
		}
		if src.AllowDocsWrite {
			out.AllowDocsWrite = true
		}
		out.ConversationIDs = appendUniqueFeishuIDs(out.ConversationIDs, src.ConversationIDs)
		out.OpenIDs = appendUniqueFeishuIDs(out.OpenIDs, src.OpenIDs)
		out.BotIDs = appendUniqueFeishuIDs(out.BotIDs, src.BotIDs)
	}
	merge(a)
	merge(b)
	if out.IsZero() || out.Validate() != nil {
		return nil
	}
	return &out
}

func appendUniqueFeishuIDs(dst, src []FeishuTargetID) []FeishuTargetID {
	for _, s := range src {
		if s != "" && !slices.Contains(dst, s) {
			dst = append(dst, s)
		}
	}
	return dst
}

// KnownDisabledBuiltinRules lists the supported non-redline built-in rule IDs that
// may be selectively disabled via CommandGatePolicy.DisabledBuiltinRules.
var KnownDisabledBuiltinRules = []string{
	"conservative_dynamic_path",
	"conservative_unparsed_exec",
}

// IsKnownDisabledBuiltinRule reports whether name is a recognized built-in rule ID.
func IsKnownDisabledBuiltinRule(name string) bool {
	return slices.Contains(KnownDisabledBuiltinRules, name)
}

// BuiltinRuleDisabled reports whether a non-redline built-in rule name is disabled by p.
func (p CommandGatePolicy) BuiltinRuleDisabled(name string) bool {
	if p.DisableBuiltinRules {
		return true
	}
	if name == "" || len(p.DisabledBuiltinRules) == 0 {
		return false
	}
	return slices.Contains(p.DisabledBuiltinRules, name)
}

// IsZero reports whether p carries no enabled flags and no custom rules.
// encoding/json's omitzero tag consults IsZero so both nil and empty Rules slices omit "policy" on the wire.
func (p CommandGatePolicy) IsZero() bool {
	return !p.AllowLocalDownloadPaths &&
		!p.RelaxNonGatedBypassScripts &&
		!p.AllowInboxLocalReadOnlyBash &&
		!p.RelaxAmbiguousScriptGate &&
		p.FeishuAllowTargets.IsZero() &&
		!p.AllowlistOverridesConfirmRules &&
		len(p.AllowRepliesPastRules) == 0 &&
		!p.DisableBuiltinRules &&
		len(p.DisabledBuiltinRules) == 0 &&
		len(p.Rules) == 0
}

// Equal reports whether p and other represent the same effective CommandGatePolicy.
// Nil and empty slices are treated as equivalent.
func (p CommandGatePolicy) Equal(other CommandGatePolicy) bool {
	if p.AllowLocalDownloadPaths != other.AllowLocalDownloadPaths ||
		p.RelaxNonGatedBypassScripts != other.RelaxNonGatedBypassScripts ||
		p.AllowInboxLocalReadOnlyBash != other.AllowInboxLocalReadOnlyBash ||
		p.RelaxAmbiguousScriptGate != other.RelaxAmbiguousScriptGate ||
		!p.FeishuAllowTargets.Equal(other.FeishuAllowTargets) ||
		p.AllowlistOverridesConfirmRules != other.AllowlistOverridesConfirmRules ||
		!slices.Equal(p.AllowRepliesPastRules, other.AllowRepliesPastRules) ||
		p.DisableBuiltinRules != other.DisableBuiltinRules ||
		!slices.Equal(p.DisabledBuiltinRules, other.DisabledBuiltinRules) ||
		len(p.Rules) != len(other.Rules) {
		return false
	}
	for i := range p.Rules {
		if !p.Rules[i].Equal(other.Rules[i]) {
			return false
		}
	}
	return true
}

// Clone returns a deep copy of p with independent slice backing arrays.
func (p CommandGatePolicy) Clone() CommandGatePolicy {
	out := p
	out.FeishuAllowTargets = p.FeishuAllowTargets.Clone()
	out.AllowRepliesPastRules = slices.Clone(p.AllowRepliesPastRules)
	if len(p.DisabledBuiltinRules) > 0 {
		out.DisabledBuiltinRules = slices.Clone(p.DisabledBuiltinRules)
	} else {
		out.DisabledBuiltinRules = nil
	}
	if len(p.Rules) == 0 {
		out.Rules = nil
		return out
	}
	out.Rules = make([]CommandGateRule, len(p.Rules))
	for i := range p.Rules {
		out.Rules[i] = p.Rules[i].Clone()
	}
	return out
}

// Equal reports whether r and other represent the same CommandGateRule.
func (r CommandGateRule) Equal(other CommandGateRule) bool {
	return r.Name == other.Name &&
		r.Executable == other.Executable &&
		slices.Equal(r.Executables, other.Executables) &&
		slices.Equal(r.Prefix, other.Prefix) &&
		r.PathGlob == other.PathGlob &&
		r.Regex == other.Regex &&
		slices.Equal(r.Modes, other.Modes) &&
		r.Action == other.Action &&
		r.Reason == other.Reason
}

// Clone returns a deep copy of r with independent Executables, Prefix, and Modes slices.
func (r CommandGateRule) Clone() CommandGateRule {
	out := r
	if len(r.Executables) > 0 {
		out.Executables = slices.Clone(r.Executables)
	} else {
		out.Executables = nil
	}
	if len(r.Prefix) > 0 {
		out.Prefix = slices.Clone(r.Prefix)
	} else {
		out.Prefix = nil
	}
	if len(r.Modes) > 0 {
		out.Modes = slices.Clone(r.Modes)
	} else {
		out.Modes = nil
	}
	return out
}

// Validate checks p against fail-closed configuration invariants.
// An invalid policy must be rejected by config loaders so the last known valid policy stays in effect.
func (p CommandGatePolicy) Validate() error {
	if err := p.FeishuAllowTargets.Validate(); err != nil {
		return err
	}
	if len(p.DisabledBuiltinRules) > MaxDisabledBuiltinRules {
		return fmt.Errorf("disabled_builtin_rules count %d exceeds maximum %d", len(p.DisabledBuiltinRules), MaxDisabledBuiltinRules)
	}
	for i, name := range p.DisabledBuiltinRules {
		if name == "" || strings.TrimSpace(name) != name || hasSpaceRune(name) || hasControlRune(name) || len(name) > MaxDisabledBuiltinRuleBytes {
			return fmt.Errorf("disabled_builtin_rules[%d] %q must be a non-empty identifier without whitespace or control characters", i, name)
		}
		if !IsKnownDisabledBuiltinRule(name) {
			return fmt.Errorf("disabled_builtin_rules[%d] %q is not a recognized built-in rule ID", i, name)
		}
	}
	if len(p.AllowRepliesPastRules) > MaxCommandGateRules {
		return fmt.Errorf("allow_replies_past_rules count %d exceeds maximum %d", len(p.AllowRepliesPastRules), MaxCommandGateRules)
	}
	for i, name := range p.AllowRepliesPastRules {
		// A name no rule has is no error: a renamed rule then asks again, where a refused policy would stop the manager.
		if name == "" || len(name) > MaxCommandGateRuleNameBytes || hasControlRune(name) {
			return fmt.Errorf("allow_replies_past_rules[%d] %q must be the name of a rule", i, name)
		}
	}
	if len(p.Rules) > MaxCommandGateRules {
		return fmt.Errorf("rules count %d exceeds maximum %d", len(p.Rules), MaxCommandGateRules)
	}
	for i, r := range p.Rules {
		if err := r.Validate(); err != nil {
			if r.Name != "" {
				return fmt.Errorf("rules[%d] (%q): %w", i, r.Name, err)
			}
			return fmt.Errorf("rules[%d]: %w", i, err)
		}
	}
	return nil
}

// Validate checks one CommandGateRule against fail-closed invariants.
func (r CommandGateRule) Validate() error {
	if !r.Action.Valid() {
		return fmt.Errorf("action %q must be one of allow, confirm, deny", r.Action)
	}
	if len(r.Name) > MaxCommandGateRuleNameBytes {
		return fmt.Errorf("name length %d exceeds maximum %d bytes", len(r.Name), MaxCommandGateRuleNameBytes)
	}
	if hasControlRune(r.Name) {
		return fmt.Errorf("name must not contain control characters")
	}
	if len(r.Reason) > MaxCommandGateRuleReasonBytes {
		return fmt.Errorf("reason length %d exceeds maximum %d bytes", len(r.Reason), MaxCommandGateRuleReasonBytes)
	}
	if hasControlRune(r.Reason) {
		return fmt.Errorf("reason must not contain control characters")
	}
	if r.Executable == "" && len(r.Executables) == 0 && len(r.Prefix) == 0 && r.PathGlob == "" && r.Regex == "" {
		return fmt.Errorf("rule must specify at least one of executable, executables, prefix, path_glob, or regex")
	}
	if r.Executable != "" {
		if err := validateRuleExecutable(r.Executable); err != nil {
			return fmt.Errorf("executable: %w", err)
		}
		if r.Action == CommandGateActionAllow && isReservedLarkCLIExecutable(r.Executable) {
			return fmt.Errorf("executable %q cannot use action allow in command_gate rules; use connector_gate instead", r.Executable)
		}
	}
	if len(r.Executables) > 0 {
		if len(r.Executables) > MaxCommandGateRuleExecutables {
			return fmt.Errorf("executables count %d exceeds maximum %d", len(r.Executables), MaxCommandGateRuleExecutables)
		}
		for idx, exec := range r.Executables {
			if err := validateRuleExecutable(exec); err != nil {
				return fmt.Errorf("executables[%d]: %w", idx, err)
			}
			if r.Action == CommandGateActionAllow && isReservedLarkCLIExecutable(exec) {
				return fmt.Errorf("executables[%d] %q cannot use action allow in command_gate rules; use connector_gate instead", idx, exec)
			}
		}
	}
	if len(r.Prefix) > 0 {
		if len(r.Prefix) > MaxCommandGateRulePrefixWords {
			return fmt.Errorf("prefix length %d exceeds maximum %d words", len(r.Prefix), MaxCommandGateRulePrefixWords)
		}
		for idx, w := range r.Prefix {
			if strings.TrimSpace(w) == "" {
				return fmt.Errorf("prefix[%d] must be non-empty", idx)
			}
			if hasControlRune(w) {
				return fmt.Errorf("prefix[%d] must not contain control characters", idx)
			}
		}
		if err := validateRuleExecutable(r.Prefix[0]); err != nil {
			return fmt.Errorf("prefix[0]: %w", err)
		}
		if r.Action == CommandGateActionAllow && isReservedLarkCLIExecutable(r.Prefix[0]) {
			return fmt.Errorf("prefix[0] %q cannot use action allow in command_gate rules; use connector_gate instead", r.Prefix[0])
		}
	}
	if r.PathGlob != "" {
		if err := ValidateCommandGatePathGlob(r.PathGlob); err != nil {
			return fmt.Errorf("path_glob: %w", err)
		}
	}
	if r.Regex != "" {
		if len(r.Regex) > MaxCommandGateRuleRegexBytes {
			return fmt.Errorf("regex length %d exceeds maximum %d bytes", len(r.Regex), MaxCommandGateRuleRegexBytes)
		}
		if _, err := regexp.Compile(r.Regex); err != nil {
			return fmt.Errorf("regex compile failed: %w", err)
		}
	}
	for idx, m := range r.Modes {
		if !slices.Contains(PermissionModes, m) {
			return fmt.Errorf("modes[%d] %q is not a recognized permission mode", idx, m)
		}
		if r.Action == CommandGateActionAllow && m == ModePlan {
			return fmt.Errorf("modes[%d] %q is not permitted with action allow", idx, m)
		}
	}
	return nil
}

func hasControlRune(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasSpaceRune(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

func validateRuleExecutable(exec string) error {
	if exec == "" || strings.TrimSpace(exec) != exec || hasSpaceRune(exec) || hasControlRune(exec) {
		return fmt.Errorf("%q must not be empty or contain whitespace or control characters", exec)
	}
	if strings.ContainsAny(exec, "*?[]{}()$`|;&<>\"'\\") {
		return fmt.Errorf("%q must not contain wildcards or shell metacharacters", exec)
	}
	if strings.HasSuffix(exec, "/") {
		return fmt.Errorf("%q must not end with a slash", exec)
	}
	for _, seg := range strings.Split(exec, "/") {
		if seg == ".." {
			return fmt.Errorf("%q must not contain '..' segments", exec)
		}
	}
	base := path.Base(exec)
	if base == "" || base == "." || base == "/" {
		return fmt.Errorf("%q is not a valid executable name or path", exec)
	}
	return nil
}

func isReservedLarkCLIExecutable(exec string) bool {
	return strings.EqualFold(path.Base(strings.ReplaceAll(exec, "\\", "/")), "lark-cli")
}

// ValidateCommandGatePathGlob validates a POSIX slash-delimited path glob that supports standard path.Match
// wildcards (*, ?, [...]) within segments and "**" as a standalone multi-segment wildcard.
func ValidateCommandGatePathGlob(pattern string) error {
	if len(pattern) > MaxCommandGateRulePathGlobBytes {
		return fmt.Errorf("length %d exceeds maximum %d bytes", len(pattern), MaxCommandGateRulePathGlobBytes)
	}
	if strings.TrimSpace(pattern) == "" {
		return fmt.Errorf("must not be empty or whitespace")
	}
	if hasControlRune(pattern) {
		return fmt.Errorf("must not contain control characters")
	}
	normalized := strings.ReplaceAll(pattern, "\\", "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == "" || seg == "**" {
			continue
		}
		if strings.Contains(seg, "**") {
			return fmt.Errorf("double-star '**' must occupy an entire path segment in %q", pattern)
		}
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("invalid glob segment %q in %q: %w", seg, pattern, err)
		}
	}
	return nil
}

// MatchCommandGatePathGlob reports whether target matches a validated path_glob pattern.
// Both pattern and target are normalized to forward slashes before segment matching.
func MatchCommandGatePathGlob(pattern, target string) bool {
	if pattern == "" || target == "" {
		return false
	}
	if ValidateCommandGatePathGlob(pattern) != nil {
		return false
	}
	normPat := cleanGlobPattern(pattern)
	normTarget := path.Clean(strings.ReplaceAll(target, "\\", "/"))
	patAbs := strings.HasPrefix(normPat, "/")
	targetAbs := strings.HasPrefix(normTarget, "/")
	if patAbs != targetAbs {
		return false
	}
	patSegs := splitNonEmptySegments(normPat)
	targetSegs := splitNonEmptySegments(normTarget)
	return matchGlobSegments(patSegs, targetSegs)
}

func cleanGlobPattern(pattern string) string {
	s := strings.ReplaceAll(pattern, "\\", "/")
	abs := strings.HasPrefix(s, "/")
	raw := strings.Split(s, "/")
	out := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg == "" || seg == "." {
			continue
		}
		if seg == "**" && len(out) > 0 && out[len(out)-1] == "**" {
			continue
		}
		out = append(out, seg)
	}
	joined := strings.Join(out, "/")
	if abs {
		return "/" + joined
	}
	return joined
}

func splitNonEmptySegments(p string) []string {
	raw := strings.Split(p, "/")
	out := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg != "" && seg != "." {
			out = append(out, seg)
		}
	}
	return out
}

// matchGlobSegments matches glob segments with "**" support in O(len(pat)*len(target)) time via DP,
// preventing exponential backtracking on repeated "**" segments.
func matchGlobSegments(pat, target []string) bool {
	m, n := len(pat), len(target)
	dp := make([]bool, n+1)
	dp[0] = true
	for i := 0; i < m; i++ {
		next := make([]bool, n+1)
		if pat[i] == "**" {
			next[0] = dp[0]
			for j := 1; j <= n; j++ {
				next[j] = dp[j] || next[j-1]
			}
		} else {
			for j := 1; j <= n; j++ {
				if dp[j-1] {
					if ok, err := path.Match(pat[i], target[j-1]); err == nil && ok {
						next[j] = true
					}
				}
			}
		}
		dp = next
	}
	return dp[n]
}
