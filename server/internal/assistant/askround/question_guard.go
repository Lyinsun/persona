package askround

import (
	"slices"
	"strings"
	"unicode"

	"github.com/nwverse/persona/server/internal/assistant/askround/askroundwire"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/lazyre"
)

// CardReplyClassification is the deterministic result of classifying an owner's
// free-text reply to a decision card.
type CardReplyClassification = askroundwire.CardReplyClassification

const (
	CardReplyReasonEmpty            = "empty"
	CardReplyReasonExactOption      = "exact_option"
	CardReplyReasonAmbiguousOption  = "ambiguous_option"
	CardReplyReasonQuestionMark     = "question_mark"
	CardReplyReasonExplainRequest   = "explain_request"
	CardReplyReasonInterrogativeCue = "interrogative_cue"
	CardReplyReasonEnglishQuestion  = "english_question"
	CardReplyReasonNotQuestion      = "not_question"
)

var urlMaskRe = lazyre.New(`https?://[^\s<>()\[\]"'“”‘’「」『』，。！？；：]+`)

var cardExplainRequestCues = []string{
	"解释一下",
	"解释下",
	"请解释",
	"说明清楚",
	"说明一下",
	"说明下",
	"文档呢",
}

var cardInterrogativeCues = []string{
	"啥",
	"什么",
	"为什么",
	"为啥",
	"哪里",
	"在哪",
	"哪一个",
	"哪个",
	"有没有",
	"是不是",
	"能不能",
	"过了吗",
	"测过吗",
	"没看懂",
	"看不懂",
	"怎么办",
	"怎么回事",
}

var cardEnglishQuestionExact = []string{
	"what",
	"why",
	"how",
	"where",
	"which",
	"who",
	"explain",
	"clarify",
}

var cardEnglishQuestionPrefixes = []string{
	"what ",
	"what's ",
	"whats ",
	"why ",
	"how ",
	"where ",
	"which ",
	"who ",
	"whose ",
	"when ",
	"is this ",
	"is it ",
	"is that ",
	"are these ",
	"are we ",
	"can i ",
	"can we ",
	"can you ",
	"could i ",
	"could we ",
	"could you ",
	"may i ",
	"may we ",
	"shall i ",
	"shall we ",
	"should we ",
	"should i ",
	"should this ",
	"will this ",
	"will it ",
	"will we ",
	"would i ",
	"would we ",
	"would this ",
	"would you ",
	"are you ",
	"do you ",
	"did you ",
	"have you ",
	"do we ",
	"does this ",
	"does it ",
	"is it possible",
	"is there ",
	"are there ",
	"tell me why",
	"tell me what",
	"tell me how",
	"explain ",
	"please explain",
	"clarify ",
	"please clarify",
}

// UnquoteOption removes one pair of quotation marks around a whole answer.
func UnquoteOption(s string) string {
	for _, quotes := range [][2]string{{"\"", "\""}, {"'", "'"}, {"“", "”"}, {"‘", "’"}, {"「", "」"}, {"『", "』"}} { // i18n-ignore: quotation marks
		inner, ok := strings.CutPrefix(s, quotes[0])
		if ok {
			if inner, ok = strings.CutSuffix(inner, quotes[1]); ok {
				return strings.TrimSpace(inner)
			}
		}
	}
	return s
}

// OptionAnswerText normalizes whitespace, quotes, and sentence-ending punctuation for option matching.
func OptionAnswerText(text string) string {
	const stops = ".!?。！？" // i18n-ignore: matches sentence punctuation
	text = UnquoteOption(strings.TrimRight(strings.TrimSpace(text), stops))
	return strings.Join(strings.Fields(strings.TrimRight(text, stops)), " ")
}

// ExactDecisionOption matches a reply by displayed option letter or normalized label.
func ExactDecisionOption(text string, options []assistantwire.TodoDecisionOption) string {
	return MatchDecisionOption(text, options, true)
}

// MatchDecisionOption matches a reply by normalized label and optionally by displayed A/B/C letter.
func MatchDecisionOption(text string, options []assistantwire.TodoDecisionOption, allowLetters bool) string {
	normalize := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) || unicode.IsPunct(r) {
				return -1
			}
			return r
		}, s)
	}
	answer := normalize(text)
	if answer == "" {
		return ""
	}
	chosen := -1
	if allowLetters && len(answer) == 1 {
		c := answer[0]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if c >= 'A' && int(c-'A') < len(options) {
			chosen = int(c - 'A')
		}
	}
	for i, option := range options {
		if normalize(option.Label) == answer {
			if chosen >= 0 && chosen != i {
				return ""
			}
			chosen = i
		}
	}
	if chosen < 0 {
		return ""
	}
	return options[chosen].Label
}

// IsCardQuestionReply reports whether free-text reply text should be preserved
// as a clarifying question rather than settling the decision card.
func IsCardQuestionReply(text string, options []assistantwire.TodoDecisionOption, recommend string) bool {
	return ClassifyCardReply(text, options, recommend).IsQuestion
}

// ClassifyCardReply classifies an owner's free-text reply against the card's
// preset options and recommendation.
func ClassifyCardReply(text string, options []assistantwire.TodoDecisionOption, recommend string) CardReplyClassification {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return CardReplyClassification{Reason: CardReplyReasonEmpty}
	}

	if matched, ambiguous := matchVerbatimCardOption(trimmed, options, recommend); ambiguous {
		return CardReplyClassification{Ambiguous: true, Reason: CardReplyReasonAmbiguousOption}
	} else if matched != "" {
		return CardReplyClassification{MatchedOption: matched, Reason: CardReplyReasonExactOption}
	}

	withoutURLs := stripURLsForQuestionScan(trimmed)
	if strings.ContainsAny(withoutURLs, "?？") {
		return CardReplyClassification{IsQuestion: true, Reason: CardReplyReasonQuestionMark}
	}

	if matched, ambiguous := matchNormalizedCardOption(trimmed, options, recommend); ambiguous {
		return CardReplyClassification{Ambiguous: true, Reason: CardReplyReasonAmbiguousOption}
	} else if matched != "" {
		return CardReplyClassification{MatchedOption: matched, Reason: CardReplyReasonExactOption}
	}

	for _, cue := range cardExplainRequestCues {
		if strings.Contains(withoutURLs, cue) {
			return CardReplyClassification{IsQuestion: true, Reason: CardReplyReasonExplainRequest}
		}
	}

	for _, cue := range cardInterrogativeCues {
		if strings.Contains(withoutURLs, cue) {
			return CardReplyClassification{IsQuestion: true, Reason: CardReplyReasonInterrogativeCue}
		}
	}
	if endsWithChineseMa(withoutURLs) {
		return CardReplyClassification{IsQuestion: true, Reason: CardReplyReasonInterrogativeCue}
	}

	if isEnglishQuestionText(withoutURLs) {
		return CardReplyClassification{IsQuestion: true, Reason: CardReplyReasonEnglishQuestion}
	}

	return CardReplyClassification{Reason: CardReplyReasonNotQuestion}
}

func collapseCardSpaces(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func normalizeCardOptionKey(s string) string {
	return strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsPunct(r) {
			return -1
		}
		return r
	}, s))
}

func matchVerbatimCardOption(trimmed string, options []assistantwire.TodoDecisionOption, recommend string) (string, bool) {
	cand := collapseCardSpaces(UnquoteOption(trimmed))
	if cand == "" {
		return "", false
	}
	var labelMatches []string
	for _, opt := range options {
		label := collapseCardSpaces(opt.Label)
		if label != "" && strings.EqualFold(cand, label) {
			if !slices.Contains(labelMatches, opt.Label) {
				labelMatches = append(labelMatches, opt.Label)
			}
		}
	}
	if len(labelMatches) == 1 {
		return labelMatches[0], false
	}
	if len(labelMatches) > 1 {
		for _, m := range labelMatches {
			if collapseCardSpaces(m) == cand {
				return m, false
			}
		}
		return "", true
	}
	var idMatches []string
	for _, opt := range options {
		id := strings.TrimSpace(string(opt.ID))
		if id != "" && strings.EqualFold(cand, id) {
			if !slices.Contains(idMatches, opt.Label) {
				idMatches = append(idMatches, opt.Label)
			}
		}
	}
	if len(idMatches) == 1 {
		return idMatches[0], false
	}
	if len(idMatches) > 1 {
		return "", true
	}
	rec := collapseCardSpaces(recommend)
	if rec != "" && strings.EqualFold(cand, rec) {
		return recommend, false
	}
	return "", false
}

func matchNormalizedCardOption(trimmed string, options []assistantwire.TodoDecisionOption, recommend string) (string, bool) {
	key := normalizeCardOptionKey(trimmed)
	if key != "" {
		var matched string
		for _, opt := range options {
			if normalizeCardOptionKey(opt.Label) == key {
				if matched != "" && matched != opt.Label {
					return "", true
				}
				matched = opt.Label
			}
		}
		if matched != "" {
			return matched, false
		}
	}
	if exact := ExactDecisionOption(trimmed, options); exact != "" {
		return exact, false
	}
	if key != "" && recommend != "" && normalizeCardOptionKey(recommend) == key {
		return recommend, false
	}
	return "", false
}

func stripURLsForQuestionScan(s string) string {
	return strings.TrimSpace(urlMaskRe.ReplaceAllStringFunc(s, func(u string) string {
		if strings.HasSuffix(u, "?") {
			return " ?"
		}
		return " "
	}))
}

func endsWithChineseMa(s string) bool {
	trimmed := strings.TrimRightFunc(strings.TrimSpace(s), func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r)
	})
	return strings.HasSuffix(trimmed, "吗")
}

func isEnglishQuestionText(s string) bool {
	lower := strings.ToLower(collapseCardSpaces(UnquoteOption(s)))
	if lower == "" {
		return false
	}
	trimmedStop := strings.TrimRight(lower, ".!。！")
	if slices.Contains(cardEnglishQuestionExact, trimmedStop) {
		return true
	}
	for _, p := range cardEnglishQuestionPrefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}
