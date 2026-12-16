package assistant

import (
	"slices"
	"strings"
	"unicode"

	"github.com/nwverse/persona/server/internal/lazyre"
)

/*
Module Charter: question_guard.go

Purpose:
  Classify free-text owner replies to native decision cards (`todo_*`) and
  outside-decision cards (`todo_od_*`) so that genuine clarifying questions or
  explanation requests keep the card alive (`stays = true`) instead of
  prematurely recording `AcceptedAt` and closing the card.

Boundaries & Non-Goals:
  - Pure function library only: zero I/O, zero locks, zero mutable global state,
    zero dependency on Service, DB, network, or LLM calls.
  - Does NOT decide whether the feature is enabled; callers gate invocation on
    the opt-in `preserve_question_replies` setting (default false).
  - Does NOT mutate cards, send relays, or localize user-facing copy.

Classification Precedence (deterministic, fail-safe toward option precision):
  1. Empty / whitespace-only reply -> not a question (`Reason: "empty"`).
  2. Verbatim / unquoted / whitespace-collapsed case-insensitive match against
     any displayed option label, option ID, or recommendation -> exact option
     (`IsQuestion: false`, `Reason: "exact_option"`). This runs BEFORE question
     marks and cues so an option whose own label contains `?` or a cue phrase
     (e.g. `"解释一下方案A"`) is never misclassified.
  3. Strip `http://` / `https://` URLs before scanning punctuation so URL query
     parameters (`?foo=bar`) do not trigger false positives.
  4. Explicit question mark (`?` or `？`) in URL-stripped text -> question
     (`IsQuestion: true`, `Reason: "question_mark"`). Notably, adding a trailing
     `？` to an option label that has no `？` (e.g. `"方案A？"`) is treated as a
     question rather than silent confirmation.
  5. Normalized punctuation/whitespace-insensitive match against displayed
     options or recommendation (including unambiguous single-letter option
     selectors like `"A"` / `"b"`) -> exact option (`IsQuestion: false`,
     `Reason: "exact_option"`).
  6. Chinese explanation-request phrases (`解释一下`, `说明清楚`, `文档呢`, etc.)
     -> question (`IsQuestion: true`, `Reason: "explain_request"`).
  7. Chinese interrogative cues (`啥`, `什么`, `为什么`, `为啥`, `哪里`, `在哪`,
     `哪一个`, `哪个`, `有没有`, `是不是`, `能不能`, `过了吗`, `测过吗`,
     `没看懂`, `看不懂`) or sentence-final `吗` -> question (`IsQuestion: true`,
     `Reason: "interrogative_cue"`).
  8. English interrogative / explanation leading phrases (`what `, `why `,
     `how `, `where `, `which `, `who `, `is this `, `can you `, `did you `,
     `explain `, etc.) -> question (`IsQuestion: true`,
     `Reason: "english_question"`).
  9. Everything else -> not a question (`IsQuestion: false`,
     `Reason: "not_question"`).
*/

// CardReplyClassification is the deterministic result of classifying an owner's
// free-text reply to a decision card.
type CardReplyClassification struct {
	IsQuestion    bool
	Ambiguous     bool
	MatchedOption string
	Reason        string
}

const (
	cardReplyReasonEmpty            = "empty"
	cardReplyReasonExactOption      = "exact_option"
	cardReplyReasonAmbiguousOption  = "ambiguous_option"
	cardReplyReasonQuestionMark     = "question_mark"
	cardReplyReasonExplainRequest   = "explain_request"
	cardReplyReasonInterrogativeCue = "interrogative_cue"
	cardReplyReasonEnglishQuestion  = "english_question"
	cardReplyReasonNotQuestion      = "not_question"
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

// IsCardQuestionReply reports whether free-text reply text should be preserved
// as a clarifying question rather than settling the decision card.
func IsCardQuestionReply(text string, options []DecisionOption, recommend string) bool {
	return ClassifyCardReply(text, options, recommend).IsQuestion
}

// ClassifyCardReply classifies an owner's free-text reply against the card's
// preset options and recommendation according to the Module Charter precedence.
func ClassifyCardReply(text string, options []DecisionOption, recommend string) CardReplyClassification {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return CardReplyClassification{Reason: cardReplyReasonEmpty}
	}

	// Step 2: Verbatim / unquoted / whitespace-collapsed match against displayed
	// option labels, option IDs, or recommendation always wins; collisions report Ambiguous.
	if matched, ambiguous := matchVerbatimCardOption(trimmed, options, recommend); ambiguous {
		return CardReplyClassification{Ambiguous: true, Reason: cardReplyReasonAmbiguousOption}
	} else if matched != "" {
		return CardReplyClassification{MatchedOption: matched, Reason: cardReplyReasonExactOption}
	}

	// Step 3 & 4: Strip URLs before scanning for question marks.
	withoutURLs := stripURLsForQuestionScan(trimmed)
	if strings.ContainsAny(withoutURLs, "?？") {
		return CardReplyClassification{IsQuestion: true, Reason: cardReplyReasonQuestionMark}
	}

	// Step 5: Normalized option match (whitespace/punctuation-insensitive,
	// case-insensitive, plus single-letter A/B/C selectors) when no `?`/`？` was added.
	if matched, ambiguous := matchNormalizedCardOption(trimmed, options, recommend); ambiguous {
		return CardReplyClassification{Ambiguous: true, Reason: cardReplyReasonAmbiguousOption}
	} else if matched != "" {
		return CardReplyClassification{MatchedOption: matched, Reason: cardReplyReasonExactOption}
	}

	// Step 6: Chinese explanation requests.
	for _, cue := range cardExplainRequestCues {
		if strings.Contains(withoutURLs, cue) {
			return CardReplyClassification{IsQuestion: true, Reason: cardReplyReasonExplainRequest}
		}
	}

	// Step 7: Chinese interrogative cues and sentence-final "吗".
	for _, cue := range cardInterrogativeCues {
		if strings.Contains(withoutURLs, cue) {
			return CardReplyClassification{IsQuestion: true, Reason: cardReplyReasonInterrogativeCue}
		}
	}
	if endsWithChineseMa(withoutURLs) {
		return CardReplyClassification{IsQuestion: true, Reason: cardReplyReasonInterrogativeCue}
	}

	// Step 8: English interrogative / explanation cues (word-boundary anchored at start).
	if isEnglishQuestionText(withoutURLs) {
		return CardReplyClassification{IsQuestion: true, Reason: cardReplyReasonEnglishQuestion}
	}

	return CardReplyClassification{Reason: cardReplyReasonNotQuestion}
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

func matchVerbatimCardOption(trimmed string, options []DecisionOption, recommend string) (string, bool) {
	cand := collapseCardSpaces(unquoteOption(trimmed))
	if cand == "" {
		return "", false
	}
	// Pass 1: Match displayed option labels first so an earlier option's ID never shadows a later option's label.
	// If multiple distinct labels match case-insensitively (e.g. "OK" and "ok"), prefer exact case match;
	// otherwise report ambiguous so callers never misroute to a third option or passWords.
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
	// Pass 2: Fall back to option IDs only when no displayed label matched, refusing ambiguity.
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

func matchNormalizedCardOption(trimmed string, options []DecisionOption, recommend string) (string, bool) {
	key := normalizeCardOptionKey(trimmed)
	if key != "" {
		var matched string
		for _, opt := range options {
			if normalizeCardOptionKey(opt.Label) == key {
				if matched != "" && matched != opt.Label {
					return "", true // ambiguous
				}
				matched = opt.Label
			}
		}
		if matched != "" {
			return matched, false
		}
	}
	if exact := exactDecisionOption(trimmed, options); exact != "" {
		return exact, false
	}
	if key != "" && recommend != "" && normalizeCardOptionKey(recommend) == key {
		return recommend, false
	}
	return "", false
}

func stripURLsForQuestionScan(s string) string {
	// Mask only the URL substring so surrounding punctuation (e.g. `<https://example.org>？`)
	// and bare sentence-final ASCII `?` after a URL (e.g. `Use https://example.org?`) are preserved,
	// while query-string `?` inside URLs or Markdown links `[doc](https://a.com?x=1)` is ignored.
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
	lower := strings.ToLower(collapseCardSpaces(unquoteOption(s)))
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
