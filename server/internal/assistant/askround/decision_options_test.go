package askround_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/assistant/askround"
	"github.com/nwverse/persona/server/internal/assistant/decisionformat"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
)

func testOneLine(s string) string { return strings.Join(strings.Fields(strings.TrimSpace(s)), " ") }

func fitTestOptions(opts []assistantwire.TodoDecisionOption, recommend string, budget int) (string, bool) {
	return askround.FitDecisionOptions(
		i18n.En, opts, recommend, budget, 80, decisionformat.OptionMinLeadsRunes,
		testOneLine, decisionformat.ClipWordSafe, decisionformat.ClipMultilineWordSafe,
	)
}

func TestFitDecisionOptionsWaterFillAndEdgeCases(t *testing.T) {
	t.Run("water-filling preserves short leads_to and allocates spare runes to long leads_to", func(t *testing.T) {
		shortLeads := "Stays paused."
		longLeads1 := "Activates daily 13:17 cluster-b schedule and notifies reviewers on service-alpha."
		longLeads2 := "Runs shadow verification on cluster-b staging tables before promoting changes."
		opts := []assistantwire.TodoDecisionOption{
			{Label: "Enable all", LeadsTo: longLeads1},
			{Label: "Shadow run", LeadsTo: longLeads2},
			{Label: "Hold", LeadsTo: shortLeads},
		}
		block, trimmed := fitTestOptions(opts, "Enable all", 190)
		if !trimmed || utf8.RuneCountInString(block) > 190 {
			t.Fatalf("expected trimmed <= 190, got trimmed=%v len=%d:\n%s", trimmed, utf8.RuneCountInString(block), block)
		}
		if !strings.Contains(block, "3. Hold: "+shortLeads) {
			t.Errorf("short option should remain intact:\n%s", block)
		}
		for _, lbl := range []string{"Enable all", "Shadow run", "Hold"} {
			if !strings.Contains(block, lbl) {
				t.Errorf("full label %q truncated:\n%s", lbl, block)
			}
		}
		lines := strings.Split(block, "\n")
		if len(lines) != 3 || utf8.RuneCountInString(lines[0]) < 60 || utf8.RuneCountInString(lines[1]) < 50 {
			t.Errorf("unexpected water-fill lines:\n%s", block)
		}
	})

	t.Run("readability floor omits tiny fragments instead of shredding leads_to", func(t *testing.T) {
		opts := []assistantwire.TodoDecisionOption{
			{Label: "Option Alpha full descriptive label", LeadsTo: "Long consequence explaining what choosing option alpha triggers on cluster-b."},
			{Label: "Option Beta full descriptive label", LeadsTo: "Long consequence explaining what choosing option beta triggers on cluster-b."},
			{Label: "Option Gamma full descriptive label", LeadsTo: "Long consequence explaining what choosing option gamma triggers on cluster-b."},
		}
		block, trimmed := fitTestOptions(opts, opts[0].Label, 165)
		if !trimmed || utf8.RuneCountInString(block) > 165 {
			t.Fatalf("expected trimmed <= 165, got trimmed=%v len=%d", trimmed, utf8.RuneCountInString(block))
		}
		if strings.Contains(block, "—") || strings.Contains(block, "Long con") {
			t.Errorf("should omit shredded leads_to fragments:\n%s", block)
		}
		for _, o := range opts {
			if !strings.Contains(block, o.Label) {
				t.Errorf("full label %q missing:\n%s", o.Label, block)
			}
		}
	})

	t.Run("legacy >80-rune leads_to caps cleanly and marks trimmed", func(t *testing.T) {
		legacyLong := "Starts the automated daily 13:17 schedule across cluster-b shards, notifies service-alpha reviewers, and opens the post-cutover verification audit checklist."
		opts := []assistantwire.TodoDecisionOption{
			{Label: "Approve", LeadsTo: legacyLong},
			{Label: "Hold", LeadsTo: "Stays paused."},
		}
		block, trimmed := fitTestOptions(opts, "Approve", decisionformat.CardOptionsMaxRunes)
		if !trimmed || strings.Contains(block, "post-cutover verification audit checklist") {
			t.Fatalf("legacy >80-rune leads_to not capped: trimmed=%v\n%s", trimmed, block)
		}
	})

	t.Run("10-option stress input stays strictly within budget", func(t *testing.T) {
		opts := make([]assistantwire.TodoDecisionOption, 10)
		for i := range opts {
			opts[i] = assistantwire.TodoDecisionOption{
				Label:   "Rollout strategy variant for regional cluster deployment path",
				LeadsTo: "Applies the chosen rollout schedule and verification hooks across service-alpha.",
			}
		}
		block, trimmed := fitTestOptions(opts, opts[0].Label, decisionformat.CardOptionsMaxRunes)
		if !trimmed || utf8.RuneCountInString(block) > decisionformat.CardOptionsMaxRunes {
			t.Fatalf("10-option block trimmed=%v len=%d", trimmed, utf8.RuneCountInString(block))
		}
	})

	t.Run("non-positive budget reports trimmed when options exist", func(t *testing.T) {
		opts := []assistantwire.TodoDecisionOption{{Label: "Approve", LeadsTo: "Ships."}}
		if block, trimmed := fitTestOptions(opts, "Approve", 0); block != "" || !trimmed {
			t.Fatalf("fitTestOptions(budget=0) = (%q, %v), want (\"\", true)", block, trimmed)
		}
		if block, trimmed := fitTestOptions(nil, "", 0); block != "" || trimmed {
			t.Fatalf("fitTestOptions(empty, budget=0) = (%q, %v), want (\"\", false)", block, trimmed)
		}
	})
}
