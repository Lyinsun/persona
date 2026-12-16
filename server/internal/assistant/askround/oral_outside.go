package askround

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/lazyre"
)

type oralContext struct{}

// IsOral carries verified main-chat provenance through the existing answer transaction.
func IsOral(ctx context.Context) bool { v, _ := ctx.Value(oralContext{}).(bool); return v }

// OralProof carries server-verified provenance for an owner's oral settlement in the main chat.
type OralProof struct {
	VerifiedOwner bool
	DirectOwner   bool
	AskedAt       time.Time
	QuoteAt       time.Time
	QuoteText     string
	Recommend     string
}

var oralURLRe = lazyre.New(`https?://[^\s<>()\[\]"'“”‘’「」『』，。！？；：]+`)

var oralPureNegations = []string{
	"不要",
	"别选",
	"别用",
	"别执行",
	"别发",
	"别做",
	"不选",
	"不同意",
	"不批准",
	"不通过",
	"先别",
	"先不要",
}

var oralSoftRefusalPhrases = []string{
	"暂缓",
	"取消",
}

// Matches all English negative contractions (don't, needn't, haven't, hasn't, couldn't, won't, etc.)
// after curly-apostrophe normalization, plus standalone English negation tokens on word boundaries.
var oralEnglishNegationRe = lazyre.New(`(?i)\b(?:[a-z]+n't|not|no|never|neither|nor|cannot|cant|dont|wont|without)\b`)

var oralEnglishSoftRefusals = []string{
	"reject",
	"cancel",
	"hold off",
}

var oralDeferralPhrases = []string{
	"待会看",
	"晚点看",
	"稍后看",
	"再看看",
	"再想想",
	"考虑一下",
	"回头看",
	"明天看",
	"我先看",
	"看一下",
	"will review",
	"after lunch",
	"later",
	"tomorrow",
	"maybe",
	"might",
	"consider",
	"think about",
	"let me check",
	"look at",
	"review ",
}

var oralDecisionVerbs = []string{
	"选",
	"按",
	"用",
	"走",
	"定",
	"批准",
	"同意",
	"执行",
	"就",
	"改成",
	"请",
	"please",
	"choose",
	"pick",
	"select",
	"go with",
	"use",
	"take",
	"let's",
	"lets",
	"do ",
	"approve",
	"hold",
	"proceed",
	"ship",
	"run",
	"confirm",
	"yes",
	"ok",
	"okay",
}

var oralRecommendRefs = []string{
	"按推荐",
	"用推荐",
	"走推荐",
	"就按推荐",
	"按这个",
	"就这个",
	"就这么办",
	"拍板",
	"recommended",
	"recommendation",
	"go with recommended",
	"use recommended",
	"take recommendation",
	"approve this",
	"go ahead with",
	"proceed with",
}

var oralStandaloneApprovalRe = lazyre.New(`(?i)^\s*(?:请|好|行)?\s*(?:同意|批准|通过|可以|好的?|没问题|行|确认|就这么办|按推荐(?:来|走|办|执行)?|ok|okay|yes|lgtm|approved?|go ahead|proceed|ship it|sounds good|do it)(?:[了啦呀咯喽呗哒啊吧]{1,2})?(?:[\s,，。.!！]*)(?:没问题|可以|好的?|thanks?|thx)?\s*[。.!！]?\s*$`)

// OralOutside preserves the legacy rejection until explicitly enabled by the owner and backed by a
// server-verified, direct, post-ask owner message in the main conversation that authorizes the option.
func OralOutside(ctx context.Context, id, self, option, said string, options []assistantwire.TodoDecisionOption, enabled, main bool, proof OralProof, commit func(context.Context, assistantwire.OutsideDecisionAnswer) (bool, error)) (string, error) {
	if !enabled {
		return "", fmt.Errorf("task %s is an outside decision: only its owner's Needs-you answer may settle it, not task_decided", id)
	}
	if !main {
		return "", errors.New("outside decision oral settlement requires the owner's main conversation")
	}
	if !proof.VerifiedOwner {
		return "", errors.New("outside decision oral settlement requires quote referencing a verified owner message")
	}
	if !proof.DirectOwner {
		return "", errors.New("outside decision oral settlement requires a direct owner message in the main conversation, not a relayed quote")
	}
	if strings.TrimSpace(said) == "" {
		return "", errors.New("task_decided needs the owner's words")
	}
	if !proof.AskedAt.IsZero() && (proof.QuoteAt.IsZero() || proof.QuoteAt.Before(proof.AskedAt)) {
		return "", errors.New("outside decision oral settlement requires an owner message sent after the decision was asked")
	}
	chosen, ok := matchOralOption(option, options)
	if !ok {
		return "", errors.New("option must match an outside decision option label or option_id")
	}
	if err := verifyOralAuthorization(proof.QuoteText, said, chosen, options, proof.Recommend); err != nil {
		return "", err
	}
	taken, err := commit(context.WithValue(ctx, oralContext{}, true), assistantwire.OutsideDecisionAnswer{
		Option:     chosen.Label,
		OptionID:   assistantwire.OutsideDecisionOptionID(chosen.ID),
		OralQuote:  said,
		AnsweredBy: assistantwire.OutsideAnswerOralOwnerMain,
	})
	if err != nil {
		return "", err
	}
	if !taken {
		return "", errors.New("outside decision already handled: nothing recorded")
	}
	return fmt.Sprintf("Recorded: the owner chose %q for task %s. The decision is answered and execution is in progress.", chosen.Label, id), nil
}

// matchOralOption resolves exact displayed label first, then stable option_id, refusing ambiguity.
func matchOralOption(option string, options []assistantwire.TodoDecisionOption) (assistantwire.TodoDecisionOption, bool) {
	var matched assistantwire.TodoDecisionOption
	found := false
	for _, o := range options {
		if o.Label == option {
			if found && matched.Label != o.Label {
				return assistantwire.TodoDecisionOption{}, false
			}
			matched, found = o, true
		}
	}
	if found {
		return matched, true
	}
	for _, o := range options {
		if o.ID != "" && string(o.ID) == option {
			if found && matched.Label != o.Label {
				return assistantwire.TodoDecisionOption{}, false
			}
			matched, found = o, true
		}
	}
	return matched, found
}

func verifyOralAuthorization(quoteText, said string, chosen assistantwire.TodoDecisionOption, options []assistantwire.TodoDecisionOption, recommend string) error {
	// Always validate against the ENTIRE verified owner message (never just one split clause) so a
	// negation, question mark, deferral, or competing option in another sentence cannot be bypassed.
	fullMsg := strings.TrimSpace(quoteText)
	if fullMsg == "" {
		fullMsg = strings.TrimSpace(said)
	}
	if oralHasQuestionMark(said, chosen.Label) || oralHasQuestionMark(fullMsg, chosen.Label) {
		return errors.New("outside decision oral settlement cannot settle from a question")
	}
	if oralHasNegationOrRefusal(said, chosen) || oralHasNegationOrRefusal(fullMsg, chosen) {
		return errors.New("outside decision oral settlement refused: owner's words contain negation or refusal")
	}
	if oralHasDeferral(said, chosen) || oralHasDeferral(fullMsg, chosen) {
		return errors.New("outside decision oral settlement refused: owner's words defer or postpone rather than decide")
	}
	// Fail closed whenever the owner's message mentions any competing option (even with extra whitespace
	// in multi-word labels, e.g. "Choose  Plan   B  over  Approve").
	for _, other := range options {
		if other.Label != chosen.Label && (oralMentionsOption(said, other) || oralMentionsOption(fullMsg, other)) {
			return errors.New("outside decision oral settlement refused: owner's words mention another option ambiguously")
		}
	}
	if oralMentionsOption(said, chosen) || oralMentionsOption(fullMsg, chosen) {
		if oralIsBareOption(said, chosen) || oralIsBareOption(fullMsg, chosen) || oralHasDecisionVerb(said) || oralHasDecisionVerb(fullMsg) {
			return nil
		}
		return errors.New("outside decision oral settlement refused: owner's words mention the option without authorizing it")
	}
	if recommend != "" && chosen.Label == recommend {
		if oralHasRecommendRef(said) || oralHasRecommendRef(fullMsg) || oralStandaloneApprovalRe.MatchString(fullMsg) {
			return nil
		}
	}
	return errors.New("outside decision oral settlement refused: owner's quoted words do not authorize the chosen option")
}

func oralHasQuestionMark(text, chosenLabel string) bool {
	if strings.ContainsAny(chosenLabel, "?？") && strings.EqualFold(strings.TrimSpace(text), strings.TrimSpace(chosenLabel)) {
		return false
	}
	cleaned := oralURLRe.ReplaceAllStringFunc(text, func(u string) string {
		if strings.HasSuffix(u, "?") {
			return " ?"
		}
		return " "
	})
	return strings.ContainsAny(cleaned, "?？")
}

var oralApostropheReplacer = strings.NewReplacer("\u2019", "'", "\u2018", "'", "\u02bc", "'", "\uff07", "'")

func oralHasNegationOrRefusal(text string, chosen assistantwire.TodoDecisionOption) bool {
	collapsed := strings.Join(strings.Fields(oralApostropheReplacer.Replace(text)), " ")
	if collapsed == "" {
		return false
	}
	lower := strings.ToLower(collapsed)
	// Pure negations (all English *n't contractions, not/no/never/neither/nor/cannot/without,
	// and Chinese 不要/别选/不选/不同意 etc.) ALWAYS reject, even for Hold/Cancel options.
	for _, p := range oralPureNegations {
		if strings.Contains(collapsed, p) {
			return true
		}
	}
	if oralEnglishNegationRe.MatchString(lower) {
		return true
	}
	// Soft refusal words ("cancel", "reject", "hold off", "取消", "暂缓") reject unless the chosen
	// option itself literally names that action.
	optLower := strings.ToLower(strings.Join(strings.Fields(chosen.Label+" "+string(chosen.ID)), " "))
	for _, p := range oralSoftRefusalPhrases {
		if strings.Contains(optLower, p) {
			continue
		}
		if strings.Contains(collapsed, p) {
			return true
		}
	}
	for _, w := range oralEnglishSoftRefusals {
		if oralContainsPhrase(optLower, w) {
			continue
		}
		if oralContainsPhrase(lower, w) {
			return true
		}
	}
	return false
}

func oralHasDeferral(text string, chosen assistantwire.TodoDecisionOption) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	optLower := strings.ToLower(strings.TrimSpace(chosen.Label + " " + string(chosen.ID)))
	for _, p := range oralDeferralPhrases {
		if strings.Contains(optLower, strings.TrimSpace(p)) {
			continue
		}
		if strings.HasSuffix(p, " ") {
			if strings.HasPrefix(lower, p) || strings.Contains(lower, " "+p) {
				return true
			}
			continue
		}
		if oralContainsPhrase(lower, p) {
			return true
		}
	}
	return false
}

func oralIsBareOption(text string, o assistantwire.TodoDecisionOption) bool {
	norm := strings.ToLower(strings.Trim(strings.Join(strings.Fields(text), " "), " \t\n\r\"'“”‘’「」『』。.!！"))
	if norm == "" {
		return false
	}
	label := strings.ToLower(strings.Join(strings.Fields(o.Label), " "))
	if label != "" && norm == label {
		return true
	}
	id := strings.ToLower(strings.TrimSpace(string(o.ID)))
	return id != "" && norm == id
}

func oralHasDecisionVerb(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	for _, v := range oralDecisionVerbs {
		if strings.HasSuffix(v, " ") {
			if strings.HasPrefix(lower, v) || strings.Contains(lower, " "+v) {
				return true
			}
			continue
		}
		if oralContainsPhrase(lower, v) {
			return true
		}
	}
	return false
}

func oralHasRecommendRef(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	for _, r := range oralRecommendRefs {
		if oralContainsPhrase(lower, r) {
			return true
		}
	}
	return false
}

func oralMentionsOption(text string, o assistantwire.TodoDecisionOption) bool {
	lower := strings.ToLower(strings.Join(strings.Fields(text), " "))
	if lower == "" {
		return false
	}
	label := strings.ToLower(strings.Join(strings.Fields(o.Label), " "))
	if label != "" && oralContainsPhrase(lower, label) {
		return true
	}
	id := strings.ToLower(strings.Join(strings.Fields(string(o.ID)), " "))
	if id != "" && oralContainsPhrase(lower, id) {
		return true
	}
	return false
}

func oralContainsPhrase(haystack, needle string) bool {
	if needle == "" {
		return false
	}
	if isASCIIAlphaNum(needle) {
		return oralContainsToken(haystack, needle)
	}
	return strings.Contains(haystack, needle)
}

func isASCIIAlphaNum(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return false
		}
	}
	return true
}

func oralContainsToken(haystack, needle string) bool {
	if needle == "" {
		return false
	}
	start := 0
	for {
		idx := strings.Index(haystack[start:], needle)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(needle)
		leftOK := pos == 0 || !isWordChar(rune(haystack[pos-1]))
		rightOK := end == len(haystack) || !isWordChar(rune(haystack[end]))
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
}

func isWordChar(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
}
