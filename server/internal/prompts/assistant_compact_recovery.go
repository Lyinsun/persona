package prompts

import (
	"strconv"
	"strings"
)

// Compact instruction delivery modes (#32648). These are the prompts-layer vocabulary; the assistant settings
// package keeps the persisted keys and validation with the same string values.
const (
	CompactModeDefault = "default" // the shipped Persona template
	CompactModeCustom  = "custom"  // the owner's own instruction text, verbatim
	CompactModeNone    = "none"    // no additional instruction: the runtime's built-in compact prompt
)

// DefaultCompactMaxBytes is the historical 4 KB ceiling in the shipped template.
const DefaultCompactMaxBytes = 4096

// CompactInstructionsConfig selects the additional compaction instruction.
type CompactInstructionsConfig struct {
	Language string
	Mode     string
	Custom   string
	// MaxBytes is the size ceiling rendered into the default template. 0 means no ceiling; callers normalize an
	// unset pointer to DefaultCompactMaxBytes before constructing the config.
	MaxBytes int
}

// RenderCompactInstructions follows the owner's configured language while preserving quoted source wording. It is the
// historical default render (shipped template, 4 KB ceiling) and stays for callers and tests that only need it.
func RenderCompactInstructions(language string) string {
	return RenderConfiguredCompactInstructions(CompactInstructionsConfig{
		Language: language, Mode: CompactModeDefault, MaxBytes: DefaultCompactMaxBytes,
	})
}

// RenderConfiguredCompactInstructions renders the owner-selected compact instruction.
//
//   - none returns "" so the node sends a bare "/compact" and runtimes use their built-in prompt;
//   - custom returns the owner text verbatim (it is data, never re-templated);
//   - default renders the shipped template with the configured size clause.
func RenderConfiguredCompactInstructions(c CompactInstructionsConfig) string {
	switch NormalizeCompactMode(c.Mode) {
	case CompactModeNone:
		return ""
	case CompactModeCustom:
		return c.Custom
	default:
		return render("assistant/compact_instructions", compactInstructionsData{
			Language:          c.Language,
			CompactSizeClause: CompactSizeClause(c.Language, c.MaxBytes),
		})
	}
}

// NormalizeCompactMode resolves an empty or unknown mode to the default template.
func NormalizeCompactMode(mode string) string {
	switch strings.TrimSpace(mode) {
	case CompactModeCustom:
		return CompactModeCustom
	case CompactModeNone:
		return CompactModeNone
	default:
		return CompactModeDefault
	}
}

type compactInstructionsData struct {
	Language          string
	CompactSizeClause string
}

// CompactSizeClause renders the language-specific size phrase for the template. MaxBytes <= 0 means no ceiling.
// The 4096-byte clause is byte-identical to the historical hard-coded phrase in each language:
// EN "(<=4 KB)", ZH "（≤4KB，勿改用英文）" (the language reminder ships inside the parenthesis), JA "（4KB以内）".
func CompactSizeClause(language string, maxBytes int) string {
	// answerLanguage maps zh-Hans to "" (the template's Chinese branch also matches an empty Language), so the
	// empty language must be treated as Chinese, matching compact_instructions.md's own if/else chain.
	lang := strings.ToLower(strings.TrimSpace(language))
	isJA := strings.HasPrefix(lang, "ja") || languageIs(language, "Japanese", "日本語")
	isZH := lang == "" || strings.HasPrefix(lang, "zh") || languageIs(language, "Chinese", "中文")
	if maxBytes <= 0 {
		switch {
		case isJA:
			return "（上限なし）"
		case isZH:
			return "（不设上限，勿改用英文）"
		default:
			return "(no cap)"
		}
	}
	switch {
	case isJA:
		return "（" + compactSizeText(maxBytes, false) + "以内）"
	case isZH:
		return "（≤" + compactSizeText(maxBytes, false) + "，勿改用英文）"
	default:
		return "(<=" + compactSizeText(maxBytes, true) + ")"
	}
}

func languageIs(language string, names ...string) bool {
	for _, n := range names {
		if language == n {
			return true
		}
	}
	return false
}

// compactSizeText formats a byte ceiling the way the historical prompt did: whole KB; the English clause separates
// number and unit ("4 KB"), the CJK clauses keep them together ("4KB").
func compactSizeText(maxBytes int, english bool) string {
	sep := ""
	if english {
		sep = " "
	}
	if maxBytes%1024 == 0 {
		return strconv.Itoa(maxBytes/1024) + sep + "KB"
	}
	return strconv.Itoa(maxBytes) + sep + "B"
}

// RecoveryEntry keeps a source reference and its exact text together under one byte budget.
type RecoveryEntry struct{ Source, Text string }
type CompactRecovery struct {
	WaitCount                              int // Before fitting entries, so truncation never implies an empty ledger.
	Language, ID, About, Unknown, Promises string
	Waits, Active, Legacy                  []RecoveryEntry
	More                                   [7]int
	State, Rules, Decisions, Pins          []RecoveryEntry
}

func RenderCompactRecovery(d CompactRecovery) string { return render("assistant/compact_recovery", d) }
