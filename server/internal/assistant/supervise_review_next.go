package assistant

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/supervisepure"
)

func (s *Service) reviewNextStepAdvisory(ctx context.Context, parent Todo, note, reason, scope, followUpID string) string {
	texts := []string{note, reason}
	if a := lastAgent(parent); a.SessionID != "" && a.ReleasedAt == nil && a.DismissedAt == nil {
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		answer := s.lastTurnAnswer(readCtx, a.MachineID, a.SessionID)
		cancel()
		if answer == "" {
			if c, ok := s.nodeSession(a.MachineID, a.SessionID); ok {
				answer = c.LastText
			}
		}
		texts = append(texts, answer)
	}
	recommendations := supervisepure.ReviewRecommendations(texts)

	if len(recommendations) == 0 {
		return ""
	}
	followUps := s.treeTodos()
	dispositions := strings.Split(strings.ToLower(note+"\n"+reason), "\n")
	var missing []string
	for _, recommendation := range recommendations {
		action := strings.ToLower(oneLine(recommendation))
		if slices.ContainsFunc(dispositions, func(line string) bool {
			line = strings.TrimLeft(strings.TrimSpace(line), "-* ")
			return (strings.HasPrefix(line, "no follow-up:") || strings.HasPrefix(line, "不做：") || strings.HasPrefix(line, "不做:")) && strings.Contains(oneLine(line), action) // i18n-ignore: explicit supervisor dispositions
		}) {
			continue
		}
		if !slices.ContainsFunc(followUps, func(t listedTodo) bool {
			if t.ID == parent.ID || t.DoneAt != nil || t.Cancelled() || (t.PartOf != parent.ID && !slices.Contains(t.After, parent.ID)) {
				return false
			}
			covered := t.Title + "\n" + t.Notes
			if t.ID == followUpID {
				covered += "\n" + scope
			}
			return strings.Contains(strings.ToLower(oneLine(covered)), action)
		}) {
			missing = append(missing, clip(recommendation, 160))
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return " Follow-up needed for suggested next steps: " + clip(strings.Join(missing, "; "), 600) +
		". Link each open to-do via part_of or after and record deferred_scope with follow_up_todo_id, or explicitly record No follow-up: <action>."
}
