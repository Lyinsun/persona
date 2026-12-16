package askround

import (
	"strings"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
)

// FormatDecisionOptionLine formats one numbered decision option line for card display.
func FormatDecisionOptionLine(l i18n.Lang, idx int, label, leadsTo string, recommended bool) string {
	if leadsTo == "" {
		if recommended {
			return i18n.T(l, "assistant-reports.decision_option_recommended_short", i18n.Args{"n": idx + 1, "label": label})
		}
		return i18n.T(l, "assistant-reports.decision_option_short", i18n.Args{"n": idx + 1, "label": label})
	}
	if recommended {
		return i18n.T(l, "assistant-reports.decision_option_recommended", i18n.Args{"n": idx + 1, "label": label, "leads_to": leadsTo})
	}
	return i18n.T(l, "assistant-reports.decision_option", i18n.Args{"n": idx + 1, "label": label, "leads_to": leadsTo})
}

// FitDecisionOptions formats a decision's options to fit strictly within budget runes without cutting
// mid-word, returning (block, trimmed).
func FitDecisionOptions(
	l i18n.Lang,
	options []assistantwire.TodoDecisionOption,
	recommend string,
	budget, leadsMaxRunes, minLeadsRunes int,
	oneLineFn func(string) string,
	clipWordFn func(string, int) string,
	clipMultiFn func(string, int) string,
) (string, bool) {
	if len(options) == 0 {
		return "", false
	}
	if budget <= 0 {
		return "", true
	}
	n := len(options)
	rawLabels := make([]string, n)
	leads := make([]string, n)
	recs := make([]bool, n)
	leadsPreCapped := false
	for i, o := range options {
		rawLabels[i] = oneLineFn(o.Label)
		recs[i] = i == 0 && recommend != "" && o.Label == recommend
		lt := oneLineFn(o.LeadsTo)
		if utf8.RuneCountInString(lt) > leadsMaxRunes {
			lt = clipWordFn(lt, leadsMaxRunes)
			leadsPreCapped = true
		}
		leads[i] = lt
	}

	fullLines := make([]string, n)
	for i := range options {
		fullLines[i] = FormatDecisionOptionLine(l, i, rawLabels[i], leads[i], recs[i])
	}
	if full := strings.Join(fullLines, "\n"); utf8.RuneCountInString(full) <= budget {
		return full, leadsPreCapped
	}

	var smallestShort string
	for _, labelCap := range []int{0, 48, 36, 28, 24, 18, 14, 10, 6} {
		labels := make([]string, n)
		shortLines := make([]string, n)
		for i := range options {
			lbl := rawLabels[i]
			if labelCap > 0 && utf8.RuneCountInString(lbl) > labelCap {
				lbl = clipWordFn(lbl, labelCap)
			}
			labels[i] = lbl
			shortLines[i] = FormatDecisionOptionLine(l, i, lbl, "", recs[i])
		}
		shortJoined := strings.Join(shortLines, "\n")
		smallestShort = shortJoined
		shortRunes := utf8.RuneCountInString(shortJoined)
		if shortRunes > budget {
			continue
		}

		if withLeads, ok := fitOptionLeadsWaterFill(l, labels, leads, recs, shortLines, budget-shortRunes, budget, minLeadsRunes, clipWordFn); ok {
			return withLeads, true
		}
		return shortJoined, true
	}

	return clipMultiFn(smallestShort, budget), true
}

func fitOptionLeadsWaterFill(
	l i18n.Lang,
	labels, leads []string,
	recs []bool,
	shortLines []string,
	avail, totalBudget, minLeadsRunes int,
	clipWordFn func(string, int) string,
) (string, bool) {
	n := len(labels)
	want := make([]int, n)
	totalSep := 0
	remCount := 0
	for i := range labels {
		if leads[i] == "" {
			continue
		}
		want[i] = utf8.RuneCountInString(leads[i])
		sep := utf8.RuneCountInString(FormatDecisionOptionLine(l, i, labels[i], "x", recs[i])) - utf8.RuneCountInString(shortLines[i]) - 1
		if sep > 0 {
			totalSep += sep
		}
		remCount++
	}
	if remCount == 0 {
		return "", false
	}
	remPool := avail - totalSep
	if remPool <= 0 {
		return "", false
	}

	alloc := make([]int, n)
	done := make([]bool, n)
	for i := range labels {
		if want[i] == 0 {
			done[i] = true
		}
	}
	for remCount > 0 && remPool > 0 {
		share := remPool / remCount
		progressed := false
		for i := range labels {
			if done[i] {
				continue
			}
			if want[i] <= share {
				alloc[i] = want[i]
				done[i] = true
				remPool -= want[i]
				remCount--
				progressed = true
			}
		}
		if !progressed {
			rem := remPool % remCount
			remIdx := 0
			for i := range labels {
				if done[i] {
					continue
				}
				quota := share
				if remIdx < rem {
					quota++
				}
				remIdx++
				alloc[i] = quota
				done[i] = true
			}
			break
		}
	}

	for i := range labels {
		if want[i] == 0 {
			continue
		}
		if alloc[i] < want[i] && alloc[i] < minLeadsRunes {
			return "", false
		}
	}

	lines := make([]string, n)
	for i := range labels {
		lt := leads[i]
		if want[i] > 0 && alloc[i] < want[i] {
			lt = clipWordFn(lt, alloc[i])
		}
		lines[i] = FormatDecisionOptionLine(l, i, labels[i], lt, recs[i])
	}
	joined := strings.Join(lines, "\n")
	if utf8.RuneCountInString(joined) > totalBudget {
		return "", false
	}
	return joined, true
}
