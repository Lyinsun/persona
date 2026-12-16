// Package supervisepure recognizes recommendations and progress in supervisor inputs.
//
//persona:layer library
package supervisepure

import (
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/lazyre"
)

// Recognize explicit recommendation labels. Prose is advisory evidence and never blocks acceptance.
var nextStepLine = lazyre.New(`(?i)^(?:suggested next steps?|recommended next steps?|next steps?|recommendations?|next|建议(?:的)?下一步|下一步(?:建议)?|建议|次のステップ|提案)(?:[[:space:]]*[:：][[:space:]]*(.*))?$`) // i18n-ignore: labels found in agent reports
var recommendationLine = lazyre.New(`(?i)(?:^|[。！？][[:space:]]*|[.!?][[:space:]]+)(?:I recommend[[:space:]]+|建议[[:space:]]*)([^。！？]+)`)                                                             // i18n-ignore: recommendation wording in agent reports
var recommendationBullet = lazyre.New(`^(?:[-*]|[0-9]+[.)])[[:space:]]+(.+)$`)

func ReviewRecommendations(texts []string) []string {
	var actions []string
	for _, text := range texts {
		inSection := false
		for _, raw := range strings.Split(text, "\n") {
			line := strings.TrimSpace(raw)
			bullet := recommendationBullet.FindStringSubmatch(line)
			if len(bullet) != 0 {
				line = bullet[1]
			}
			line = strings.TrimLeft(strings.ReplaceAll(line, "**", ""), "# ")
			action := ""
			label, prose := nextStepLine.FindStringSubmatch(line), recommendationLine.FindStringSubmatch(line)
			switch {
			case len(label) != 0:
				action = label[1]
				inSection = strings.TrimSpace(action) == ""
			case len(prose) != 0:
				action = prose[1]
			case line == "":
				continue
			case inSection && len(bullet) != 0:
				action = line
			default:
				inSection = false
			}
			action = strings.Trim(action, " \t*。.") // i18n-ignore: punctuation in source recommendations
			if action != "" && !slices.Contains(actions, action) {
				actions = append(actions, action)
			}
		}
	}
	return actions
}
