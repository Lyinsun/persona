package proto

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCommandGatePolicyWireOmitZeroAndRoundTrip(t *testing.T) {
	// Zero value and empty Rules slice must both marshal AssistantLark identically to "{}".
	for _, p := range []CommandGatePolicy{
		{},
		{Rules: []CommandGateRule{}},
	} {
		if !p.IsZero() {
			t.Fatalf("expected IsZero() == true for %+v", p)
		}
		raw, err := json.Marshal(AssistantLark{Policy: p})
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != "{}" {
			t.Fatalf("marshaled %s, want {}", raw)
		}
	}

	// Legacy flags alone marshal without a "rules" field.
	legacyOnly := AssistantLark{
		Policy: CommandGatePolicy{RelaxNonGatedBypassScripts: true},
	}
	raw, err := json.Marshal(legacyOnly)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"policy":{"relax_non_gated_bypass_scripts":true}}`; string(raw) != want {
		t.Fatalf("legacy flags marshaled as %s, want %s", raw, want)
	}

	// Policy with custom rules round-trips cleanly.
	withRules := AssistantLark{
		Policy: CommandGatePolicy{
			RelaxNonGatedBypassScripts:     true,
			AllowlistOverridesConfirmRules: true,
			Rules: []CommandGateRule{
				{
					Name:       "deny-force-push",
					Executable: "git",
					Prefix:     []string{"git", "push", "--force"},
					Action:     CommandGateActionDeny,
					Reason:     "Force push is blocked.",
				},
				{
					Name:        "allow-workspace-cli",
					Executables: []string{"mycli", "/usr/local/bin/rg"},
					PathGlob:    "/workspace/*/repo/**",
					Regex:       `mycli(\.js)?\b`,
					Modes:       []string{ModeBypass},
					Action:      CommandGateActionAllow,
				},
			},
		},
	}
	if withRules.Policy.IsZero() {
		t.Fatal("expected IsZero() == false when rules are present")
	}
	raw, err = json.Marshal(withRules)
	if err != nil {
		t.Fatal(err)
	}
	var decoded AssistantLark
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.Policy.Equal(withRules.Policy) {
		t.Fatalf("round-trip mismatch:\n got: %+v\nwant: %+v", decoded.Policy, withRules.Policy)
	}
}

func TestCommandGatePolicyCloneAndEqual(t *testing.T) {
	orig := CommandGatePolicy{
		RelaxNonGatedBypassScripts: true,
		Rules: []CommandGateRule{
			{
				Name:        "r1",
				Executables: []string{"rm", "dd"},
				Prefix:      []string{"git", "push", "--force"},
				Modes:       []string{ModeBypass},
				Action:      CommandGateActionDeny,
			},
		},
	}
	cloned := orig.Clone()
	if !orig.Equal(cloned) {
		t.Fatalf("cloned policy should equal original")
	}
	cloned.Rules[0].Executables[0] = "shred"
	cloned.Rules[0].Prefix[2] = "--force-with-lease"
	cloned.Rules[0].Modes[0] = ModeDefault
	if orig.Rules[0].Executables[0] != "rm" || orig.Rules[0].Prefix[2] != "--force" || orig.Rules[0].Modes[0] != ModeBypass {
		t.Fatalf("mutating clone affected original: %+v", orig)
	}
	if orig.Equal(cloned) {
		t.Fatalf("mutated clone should no longer equal original")
	}
	if !(CommandGatePolicy{}).Equal(CommandGatePolicy{Rules: []CommandGateRule{}}) {
		t.Fatalf("nil and empty Rules slice should compare equal")
	}
	overrideOnly := CommandGatePolicy{AllowlistOverridesConfirmRules: true}
	if overrideOnly.IsZero() {
		t.Fatalf("AllowlistOverridesConfirmRules=true must not be zero")
	}
	if overrideOnly.Equal(CommandGatePolicy{}) {
		t.Fatalf("AllowlistOverridesConfirmRules mismatch must not compare equal")
	}
	if !overrideOnly.Equal(overrideOnly.Clone()) {
		t.Fatalf("cloned AllowlistOverridesConfirmRules policy must compare equal")
	}
	repliesOnly := CommandGatePolicy{AllowRepliesPastRules: []string{"messages"}}
	if repliesOnly.IsZero() || repliesOnly.Equal(CommandGatePolicy{}) || !repliesOnly.Equal(repliesOnly.Clone()) {
		t.Fatalf("AllowRepliesPastRules must count in IsZero, Equal and Clone")
	}
	copied := repliesOnly.Clone()
	copied.AllowRepliesPastRules[0] = "other"
	if repliesOnly.AllowRepliesPastRules[0] != "messages" {
		t.Fatalf("Clone must not share AllowRepliesPastRules")
	}
	if err := repliesOnly.Validate(); err != nil {
		t.Fatalf("a name no rule has must not refuse the policy: %v", err)
	}
	if (CommandGatePolicy{AllowRepliesPastRules: []string{""}}).Validate() == nil { // an unnamed rule must not be reachable
		t.Fatalf("an empty name must not validate")
	}
}

func TestCommandGatePolicyValidate(t *testing.T) {
	validCases := []struct {
		name   string
		policy CommandGatePolicy
	}{
		{name: "zero", policy: CommandGatePolicy{}},
		{
			name: "executable_deny",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{
					{Name: "block-rm", Executable: "rm", Action: CommandGateActionDeny, Reason: "Destructive command"},
				},
			},
		},
		{
			name: "executables_tool_lists_allow_and_deny",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{
					{Name: "block-destructive", Executables: []string{"rm", "/bin/dd", "mkfs", "shred"}, Action: CommandGateActionDeny},
					{Name: "allow-dev-tools", Executables: []string{"git", "go", "rg", "/usr/local/bin/mycli"}, Action: CommandGateActionAllow},
					{Name: "deny-lark-cli-in-list", Executables: []string{"lark-cli", "rm"}, Action: CommandGateActionDeny},
				},
			},
		},
		{
			name: "executable_path_confirm",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{
					{Executable: "/usr/local/bin/deploy-tool", Action: CommandGateActionConfirm},
				},
			},
		},
		{
			name: "prefix_confirm_with_modes",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{
					{Prefix: []string{"kubectl", "apply"}, Modes: []string{ModeBypass, ModeDefault}, Action: CommandGateActionConfirm},
				},
			},
		},
		{
			name: "path_glob_and_regex_allow",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{
					{
						Name:     "allow-tool-loop",
						PathGlob: "/workspace/*/tools/**",
						Regex:    `mycli(\.js)?\b`,
						Modes:    []string{ModeBypass, ModeDefault, "acceptEdits", "auto"},
						Action:   CommandGateActionAllow,
					},
				},
			},
		},
		{
			name: "confirm_in_plan_mode_allowed",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{
					{Executable: "curl", Modes: []string{ModePlan}, Action: CommandGateActionConfirm},
				},
			},
		},
		{
			name: "deny_lark_cli_tightening_allowed",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{
					{Executable: "lark-cli", Action: CommandGateActionDeny},
				},
			},
		},
		{
			name: "max_rules_boundary",
			policy: func() CommandGatePolicy {
				rules := make([]CommandGateRule, MaxCommandGateRules)
				for i := range rules {
					rules[i] = CommandGateRule{Executable: "tool", Action: CommandGateActionConfirm}
				}
				return CommandGatePolicy{Rules: rules}
			}(),
		},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			if err := tc.policy.Validate(); err != nil {
				t.Fatalf("expected valid policy, got error: %v", err)
			}
		})
	}

	invalidCases := []struct {
		name    string
		policy  CommandGatePolicy
		wantSub string
	}{
		{
			name: "too_many_rules",
			policy: func() CommandGatePolicy {
				rules := make([]CommandGateRule, MaxCommandGateRules+1)
				for i := range rules {
					rules[i] = CommandGateRule{Executable: "tool", Action: CommandGateActionConfirm}
				}
				return CommandGatePolicy{Rules: rules}
			}(),
			wantSub: "exceeds maximum",
		},
		{
			name: "invalid_action",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Executable: "git", Action: "permit"}},
			},
			wantSub: "action",
		},
		{
			name: "empty_matchers",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Name: "catch-all", Action: CommandGateActionAllow}},
			},
			wantSub: "at least one of",
		},
		{
			name: "executable_with_whitespace",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Executable: "git push", Action: CommandGateActionDeny}},
			},
			wantSub: "executable",
		},
		{
			name: "executable_with_wildcard",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Executable: "git*", Action: CommandGateActionDeny}},
			},
			wantSub: "executable",
		},
		{
			name: "executable_with_dotdot",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Executable: "../bin/tool", Action: CommandGateActionAllow}},
			},
			wantSub: "executable",
		},
		{
			name: "allow_reserved_lark_cli_executable",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Executable: "/usr/local/bin/lark-cli", Action: CommandGateActionAllow}},
			},
			wantSub: "connector_gate",
		},
		{
			name: "allow_reserved_lark_cli_prefix",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Prefix: []string{"lark-cli", "im"}, Action: CommandGateActionAllow}},
			},
			wantSub: "connector_gate",
		},
		{
			name: "allow_reserved_lark_cli_in_executables",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Executables: []string{"git", "/usr/local/bin/lark-cli"}, Action: CommandGateActionAllow}},
			},
			wantSub: "connector_gate",
		},
		{
			name: "executables_too_many",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{
					Executables: make([]string, MaxCommandGateRuleExecutables+1),
					Action:      CommandGateActionDeny,
				}},
			},
			wantSub: "executables count",
		},
		{
			name: "executables_empty_entry",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Executables: []string{"rm", ""}, Action: CommandGateActionDeny}},
			},
			wantSub: "executables[1]",
		},
		{
			name: "executables_wildcard_entry",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Executables: []string{"rm", "dd*"}, Action: CommandGateActionDeny}},
			},
			wantSub: "executables[1]",
		},
		{
			name: "prefix_too_long",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{
					Prefix: make([]string, MaxCommandGateRulePrefixWords+1),
					Action: CommandGateActionDeny,
				}},
			},
			wantSub: "prefix length",
		},
		{
			name: "prefix_empty_word",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Prefix: []string{"git", "   "}, Action: CommandGateActionDeny}},
			},
			wantSub: "prefix[1]",
		},
		{
			name: "invalid_path_glob_bracket",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{PathGlob: "/workspace/[unclosed", Action: CommandGateActionDeny}},
			},
			wantSub: "path_glob",
		},
		{
			name: "invalid_path_glob_embedded_doublestar",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{PathGlob: "/workspace/foo**bar/*", Action: CommandGateActionDeny}},
			},
			wantSub: "path_glob",
		},
		{
			name: "invalid_regex_syntax",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Regex: "[unclosed(", Action: CommandGateActionDeny}},
			},
			wantSub: "regex",
		},
		{
			name: "regex_too_long",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Regex: strings.Repeat("a", MaxCommandGateRuleRegexBytes+1), Action: CommandGateActionDeny}},
			},
			wantSub: "regex length",
		},
		{
			name: "unknown_mode",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Executable: "git", Modes: []string{"superAdmin"}, Action: CommandGateActionDeny}},
			},
			wantSub: "permission mode",
		},
		{
			name: "allow_in_plan_mode_forbidden",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Executable: "mycli", Modes: []string{ModePlan}, Action: CommandGateActionAllow}},
			},
			wantSub: "not permitted with action allow",
		},
		{
			name: "name_control_chars",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Name: "bad\nname", Executable: "git", Action: CommandGateActionDeny}},
			},
			wantSub: "name",
		},
		{
			name: "name_ansi_escape_control_char",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Name: "bad\x1b[31mname", Executable: "git", Action: CommandGateActionDeny}},
			},
			wantSub: "control characters",
		},
		{
			name: "reason_c1_control_char",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Executable: "git", Action: CommandGateActionDeny, Reason: "blocked\u0085reason"}},
			},
			wantSub: "control characters",
		},
		{
			name: "executable_unicode_nbsp_space",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Executable: "git\u00a0push", Action: CommandGateActionDeny}},
			},
			wantSub: "whitespace",
		},
		{
			name: "executable_ideographic_space",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Executable: "git\u3000status", Action: CommandGateActionAllow}},
			},
			wantSub: "whitespace",
		},
		{
			name: "prefix_del_control_char",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{Prefix: []string{"git", "push\x7f"}, Action: CommandGateActionDeny}},
			},
			wantSub: "control characters",
		},
		{
			name: "path_glob_esc_control_char",
			policy: CommandGatePolicy{
				Rules: []CommandGateRule{{PathGlob: "/prod/\x1b*", Action: CommandGateActionDeny}},
			},
			wantSub: "control characters",
		},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			err := tc.policy.Validate()
			if err == nil {
				t.Fatalf("expected validation error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestMatchCommandGatePathGlob(t *testing.T) {
	cases := []struct {
		pattern string
		target  string
		want    bool
	}{
		{"/workspace/*/repo/**", "/workspace/alice/repo/sub/dir", true},
		{"/workspace/*/repo/**", "/workspace/alice/repo", true},
		{"/workspace/*/repo/**", "/workspace/alice/other/dir", false},
		{"/workspace/**/deploy/*.sh", "/workspace/a/b/deploy/run.sh", true},
		{"/workspace/**/deploy/*.sh", "/workspace/deploy/run.sh", true},
		{"/workspace/**/deploy/*.sh", "/workspace/deploy/run.py", false},
		{"/opt/tools/mycli.js", "/opt/tools/mycli.js", true},
		{"/opt/tools/mycli.js", "/opt/tools/other.js", false},
		{"scripts/*.sh", "scripts/build.sh", true},
		{"scripts/*.sh", "/scripts/build.sh", false},
		{"/workspace/[bad", "/workspace/a", false},
	}
	for _, tc := range cases {
		if got := MatchCommandGatePathGlob(tc.pattern, tc.target); got != tc.want {
			t.Errorf("MatchCommandGatePathGlob(%q, %q) = %v, want %v", tc.pattern, tc.target, got, tc.want)
		}
	}
}

func TestApprovalInlinePreviewSettings(t *testing.T) {
	if !ValidApprovalInlinePreviewMaxChars(nil) || ApprovalInlinePreviewMaxChars(nil) != 8000 || NormalizeApprovalInlinePreviewMaxChars(nil) != nil {
		t.Fatal("omitted settings must retain the default")
	}
	for _, tc := range []struct {
		value int
		valid bool
		want  int
	}{
		{-1, false, 8000}, {0, true, 8000}, {199, false, 8000},
		{200, true, 200}, {16000, true, 16000}, {16001, false, 8000},
	} {
		if ValidApprovalInlinePreviewMaxChars(&tc.value) != tc.valid || ApprovalInlinePreviewMaxChars(&tc.value) != tc.want {
			t.Fatalf("unexpected validation or effective cap for %d", tc.value)
		}
		if tc.valid {
			copied := NormalizeApprovalInlinePreviewMaxChars(&tc.value)
			if tc.value == 0 {
				if copied != nil {
					t.Fatal("zero must reset the persisted override")
				}
			} else if copied == nil || copied == &tc.value || *copied != tc.value {
				t.Fatal("a saved override must be copied")
			}
		}
	}
}

func TestAssistantLarkWithApprovalSettingsOverridesExtension(t *testing.T) {
	disabled, enabled := false, true
	cfg := AssistantLark{ApprovalInlinePreview: &enabled, ApprovalInlinePreviewMaxChars: 16000}
	got := cfg.WithApprovalSettings(CommandGatePolicy{AllowLocalDownloadPaths: true}, &disabled, nil, true)
	if got.ApprovalInlinePreview == nil || *got.ApprovalInlinePreview || got.ApprovalInlinePreviewMaxChars != 8000 || !got.Policy.AllowLocalDownloadPaths || !got.LarkSelfDMAutoApprove {
		t.Fatal("manager settings must override extension settings and supply the default cap")
	}
}

func TestCommandGatePolicyT82ExtensionsWireAndValidation(t *testing.T) {
	// Zero-value policy with empty nested structs/slices must still marshal as "{}" via omitzero.
	empty := AssistantLark{
		Policy: CommandGatePolicy{
			FeishuAllowTargets:   &FeishuAllowTargets{},
			DisabledBuiltinRules: []string{},
			Rules:                []CommandGateRule{},
		},
	}
	if !empty.Policy.IsZero() {
		t.Fatalf("expected zero policy for empty nested fields, got %+v", empty.Policy)
	}
	b, err := json.Marshal(empty)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{}` {
		t.Fatalf("empty T82 policy wire = %s, want {}", b)
	}

	valid := CommandGatePolicy{
		RelaxAmbiguousScriptGate: true,
		DisableBuiltinRules:      false,
		DisabledBuiltinRules:     []string{"conservative_dynamic_path"},
		FeishuAllowTargets: &FeishuAllowTargets{
			ConversationIDs: []FeishuTargetID{"7704735334747082004", "oc_team_1"},
			OpenIDs:         []FeishuTargetID{"ou_self_123"},
			BotIDs:          []FeishuTargetID{"cli_bot_1"},
			AllowDocsWrite:  true,
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid policy rejected: %v", err)
	}
	if valid.IsZero() {
		t.Fatal("non-empty policy reported IsZero")
	}
	cloned := valid.Clone()
	if !valid.Equal(cloned) {
		t.Fatalf("clone not equal: %+v vs %+v", valid, cloned)
	}
	cloned.FeishuAllowTargets.ConversationIDs[0] = "mutated"
	if valid.FeishuAllowTargets.ConversationIDs[0] == "mutated" {
		t.Fatal("Clone aliased FeishuAllowTargets.ConversationIDs")
	}
	if !valid.BuiltinRuleDisabled("conservative_dynamic_path") || valid.BuiltinRuleDisabled("other_rule") {
		t.Fatal("DisabledBuiltinRules selective lookup mismatch")
	}
	allOff := CommandGatePolicy{DisableBuiltinRules: true}
	if !allOff.BuiltinRuleDisabled("any_rule") {
		t.Fatal("DisableBuiltinRules=true must disable any non-redline rule")
	}

	// MergeFeishuAllowTargets unions valid lists and ignores invalid/nil ones.
	merged := MergeFeishuAllowTargets(
		&FeishuAllowTargets{ConversationIDs: []FeishuTargetID{"7704735334747082004"}},
		&FeishuAllowTargets{ConversationIDs: []FeishuTargetID{"7704735334747082004", "oc_2"}, OpenIDs: []FeishuTargetID{"ou_1"}, AllowDocsWrite: true},
	)
	if merged == nil || len(merged.ConversationIDs) != 2 || len(merged.OpenIDs) != 1 || !merged.AllowDocsWrite {
		t.Fatalf("unexpected merged allow targets: %+v", merged)
	}
	if got := MergeFeishuAllowTargets(&FeishuAllowTargets{ConversationIDs: []FeishuTargetID{"*"}}, nil); got != nil {
		t.Fatalf("invalid wildcard targets must be ignored fail-closed, got %+v", got)
	}
	// One valid + one invalid input must fail closed as a whole.
	if got := MergeFeishuAllowTargets(
		&FeishuAllowTargets{ConversationIDs: []FeishuTargetID{"7704735334747082004"}},
		&FeishuAllowTargets{ConversationIDs: []FeishuTargetID{"*"}},
	); got != nil {
		t.Fatalf("one valid + one invalid input must fail closed to nil, got %+v", got)
	}
	// Overflow across merged sets (> MaxFeishuAllowTargetIDs) fails closed to nil.
	halfA := make([]FeishuTargetID, 200)
	halfB := make([]FeishuTargetID, 200)
	for i := range halfA {
		halfA[i] = FeishuTargetID("oc_a_" + string(rune('a'+(i%26))) + "_" + string(rune('0'+(i/26))))
		halfB[i] = FeishuTargetID("oc_b_" + string(rune('a'+(i%26))) + "_" + string(rune('0'+(i/26))))
	}
	if got := MergeFeishuAllowTargets(&FeishuAllowTargets{ConversationIDs: halfA}, &FeishuAllowTargets{ConversationIDs: halfB}); got != nil {
		t.Fatalf("merged targets exceeding MaxFeishuAllowTargetIDs must fail closed, got %d IDs", len(got.ConversationIDs))
	}

	// FeishuScopedAllowRule deep-clones Match and Targets without aliasing.
	scoped := []FeishuScopedAllowRule{{
		Connector: "lark",
		Action:    "POST /conversations/*/messages",
		Match:     map[string]any{"tag": "ok"},
		Targets:   &FeishuAllowTargets{ConversationIDs: []FeishuTargetID{"7704735334747082004"}},
	}}
	scopedClone := CloneFeishuScopedAllowRules(scoped)
	scopedClone[0].Match["tag"] = "mutated"
	scopedClone[0].Targets.ConversationIDs[0] = "mutated"
	if scoped[0].Match["tag"] != "ok" || scoped[0].Targets.ConversationIDs[0] != "7704735334747082004" {
		t.Fatal("CloneFeishuScopedAllowRules aliased Match or Targets")
	}

	// Fail-closed validation rejects wildcards, shell chars, spaces, bad/unknown disabled rule names.
	invalidPolicies := []struct {
		name string
		p    CommandGatePolicy
	}{
		{"wildcard conversation", CommandGatePolicy{FeishuAllowTargets: &FeishuAllowTargets{ConversationIDs: []FeishuTargetID{"*"}}}},
		{"var expansion id", CommandGatePolicy{FeishuAllowTargets: &FeishuAllowTargets{ConversationIDs: []FeishuTargetID{"$FID"}}}},
		{"slash in id", CommandGatePolicy{FeishuAllowTargets: &FeishuAllowTargets{OpenIDs: []FeishuTargetID{"ou_1/../../x"}}}},
		{"whitespace in id", CommandGatePolicy{FeishuAllowTargets: &FeishuAllowTargets{BotIDs: []FeishuTargetID{" bot_1 "}}}},
		{"empty id", CommandGatePolicy{FeishuAllowTargets: &FeishuAllowTargets{ConversationIDs: []FeishuTargetID{""}}}},
		{"bad disabled rule whitespace", CommandGatePolicy{DisabledBuiltinRules: []string{"bad rule"}}},
		{"unknown disabled rule id", CommandGatePolicy{DisabledBuiltinRules: []string{"nonexistent_rule_typo"}}},
		{"empty disabled rule", CommandGatePolicy{DisabledBuiltinRules: []string{""}}},
	}
	for _, tc := range invalidPolicies {
		if err := tc.p.Validate(); err == nil {
			t.Errorf("%s: expected validation error, got nil", tc.name)
		}
	}
}
