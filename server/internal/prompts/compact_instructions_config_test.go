package prompts

import (
	"strings"
	"testing"
)

func TestConfiguredCompactInstructionsModes(t *testing.T) {
	const custom = "CUSTOM_COMPACT_RULES: preserve live switches."
	// The default mode with the historical 4 KB ceiling renders the shipped template verbatim.
	def := RenderConfiguredCompactInstructions(CompactInstructionsConfig{Language: "en", Mode: CompactModeDefault, MaxBytes: DefaultCompactMaxBytes})
	if !strings.Contains(def, "Write every compaction summary in English") || !strings.Contains(def, "(<=4 KB)") {
		t.Fatalf("default render lost the shipped wording/size clause:\n%s", def)
	}
	if got := RenderConfiguredCompactInstructions(CompactInstructionsConfig{Language: "en", Mode: "", MaxBytes: DefaultCompactMaxBytes}); got != def {
		t.Fatal("empty mode must normalize to default")
	}
	if got := RenderConfiguredCompactInstructions(CompactInstructionsConfig{Language: "en", Mode: CompactModeCustom, Custom: custom}); got != custom {
		t.Fatalf("custom mode must return the owner text verbatim, got %q", got)
	}
	if got := RenderConfiguredCompactInstructions(CompactInstructionsConfig{Language: "en", Mode: CompactModeNone}); got != "" {
		t.Fatalf("none mode must return no instruction, got %q", got)
	}
}

func TestCompactSizeClause(t *testing.T) {
	for _, tc := range []struct {
		lang, want0, want4k, want16k string
	}{
		{"en", "(no cap)", "(<=4 KB)", "(<=16 KB)"},
		{"", "（不设上限，勿改用英文）", "（≤4KB，勿改用英文）", "（≤16KB，勿改用英文）"},
		{"zh-Hans", "（不设上限，勿改用英文）", "（≤4KB，勿改用英文）", "（≤16KB，勿改用英文）"},
		{"ja", "（上限なし）", "（4KB以内）", "（16KB以内）"},
	} {
		if got := CompactSizeClause(tc.lang, 0); got != tc.want0 {
			t.Errorf("%s zero: got %q want %q", tc.lang, got, tc.want0)
		}
		if got := CompactSizeClause(tc.lang, 4096); got != tc.want4k {
			t.Errorf("%s 4096: got %q want %q", tc.lang, got, tc.want4k)
		}
		if got := CompactSizeClause(tc.lang, 16384); got != tc.want16k {
			t.Errorf("%s 16384: got %q want %q", tc.lang, got, tc.want16k)
		}
	}
}

func TestConfiguredCompactInstructionsZeroCapKeepsSections(t *testing.T) {
	// A zero ceiling changes only the size clause; the required sections stay.
	zh := RenderConfiguredCompactInstructions(CompactInstructionsConfig{Language: "zh-Hans", Mode: CompactModeDefault, MaxBytes: 0})
	for _, want := range []string{"（不设上限，勿改用英文）", "用户原话决定", "等用户"} {
		if !strings.Contains(zh, want) {
			t.Fatalf("zero-cap Chinese render missing %q:\n%s", want, zh)
		}
	}
}
