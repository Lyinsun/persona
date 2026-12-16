package memorycontrols

import (
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// The legacy environment switches that predate the saved settings document. Each strategy package owns its gate
// expression; this package mirrors those expressions so a GET without a document can report the effective snapshot
// instead of an all-false one. memorycontrols cannot import the strategy packages (they import it), so the mirror is
// kept here and pinned by tests. Each line keeps the exact spelling its own gate accepts.
const (
	envMemoryLab                = "PERSONA_MEMORYLAB"
	envQualityReport            = "PERSONA_MEMORYLAB_EVAL"
	envTaskOutcomeEvidence      = "PERSONA_MEMORYLAB_TASK_LOOP"
	envPreferenceSourceEvidence = "PERSONA_MEMORYLAB_PREFERENCE_EVIDENCE"
	envWeightedLexicalRanking   = "PERSONA_MEMORYLAB_SCORE_V2"
	envUniqueProjectAlias       = "PERSONA_MEMORYLAB_PROJECT_ALIAS"
	envRepeatMemoryCooldown     = "PERSONA_MEMORYLAB_TURN_FATIGUE"
	envStyleRegressionGate      = "PERSONA_MEMORYLAB_REGRESSION_GATE"
	envBudgetFairness           = "PERSONA_MEMORYLAB_BUDGET_V2"
)

// legacySettingsFromEnv reports every switch the legacy gates would enable on their own. It is the snapshot GET serves
// while no settings document exists, so the client echoes exactly what the strategies resolve and a later full PUT does
// not overwrite an environment-enabled switch with false. A nil getenv means no environment and therefore all off.
func legacySettingsFromEnv(getenv func(string) string) assistantwire.MemoryQualitySettings {
	if getenv == nil {
		return assistantwire.MemoryQualitySettings{}
	}
	memoryLab := getenv(envMemoryLab) == "1"
	return assistantwire.MemoryQualitySettings{
		QualityReport:            memoryLab && getenv(envQualityReport) == "1",
		TaskOutcomeEvidence:      memoryLab && getenv(envTaskOutcomeEvidence) == "1",
		PreferenceSourceEvidence: memoryLab && getenv(envPreferenceSourceEvidence) == "1",
		// memrecall's recall gate accepts 1/true/on/yes for both switches, unlike the exact "1" gates above.
		WeightedLexicalRanking: recallGateOn(getenv, envMemoryLab) && recallGateOn(getenv, envWeightedLexicalRanking),
		UniqueProjectAlias:     memoryLab && getenv(envUniqueProjectAlias) == "1",
		// The turn-fatigue gate trims whitespace before comparing, so " 1 " enables it.
		RepeatMemoryCooldown: strings.TrimSpace(getenv(envMemoryLab)) == "1" &&
			strings.TrimSpace(getenv(envRepeatMemoryCooldown)) == "1",
		StyleRegressionGate: memoryLab && getenv(envStyleRegressionGate) == "1",
		BudgetFairness:      memoryLab && getenv(envBudgetFairness) == "1",
	}
}

// recallGateOn mirrors memrecall.recallEnvEnabled: a case-insensitive 1/true/on/yes after trimming.
func recallGateOn(getenv func(string) string, key string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv(key))) {
	case "1", "true", "on", "yes":
		return true
	default:
		return false
	}
}
