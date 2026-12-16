package node

import (
	"slices"

	"github.com/nwverse/persona/server/internal/node/agyfulltext"
)

func (s *agyStep) truncatedText(field string) *string {
	switch field {
	case "content":
		return &s.Content
	case "thinking":
		return &s.Thinking
	case "error":
		return &s.Error
	default:
		return nil
	}
}

func agyNeedsFullText(step agyStep) bool {
	switch step.Type {
	case "PLANNER_RESPONSE", "GENERIC", "ERROR_MESSAGE", "CHECKPOINT":
	default:
		return false
	}
	for _, field := range step.TruncatedFields {
		if field == "tool_calls" && len(step.ToolCalls) > 0 {
			return true
		}
		if text := step.truncatedText(field); text != nil && (agytext.HasTruncation(*text) || agytext.HasTailTruncation(*text)) {
			return true
		}
	}
	return false
}

func agyTextCalls(calls []*agyToolCall) []agytext.ToolCall {
	out := make([]agytext.ToolCall, len(calls))
	for i, c := range calls {
		if c != nil {
			out[i] = agytext.NewToolCall(c.Name, c.Args)
		}
	}
	return out
}

// The compact export owns the sequence, identities, and branch. The full export
// can lag behind a rewind, so verify the record identity, both retained ends,
// and the omitted byte count before replacing text.
func restoreAgyFullText(steps, full []agyStep, memos []agyStepMemo) bool {
	restored := false
	for i, j := 0, 0; i < len(steps) && j < len(full); i++ {
		step := &steps[i]
		if !agyNeedsFullText(*step) {
			continue
		}
		for j < len(full) && full[j].seq < step.seq {
			j++
		}
		if j == len(full) {
			break
		}
		record := &full[j]
		if step.seq != record.seq || step.CreatedAt == "" || step.CreatedAt != record.CreatedAt ||
			step.Type != record.Type || step.Source != record.Source || step.Status != record.Status {
			continue
		}
		count := len(step.TruncatedFields)
		step.TruncatedFields = slices.DeleteFunc(step.TruncatedFields, func(field string) bool {
			if slices.Contains(record.TruncatedFields, field) {
				return false
			}
			if field == "tool_calls" {
				if !agytext.MatchingFullToolCalls(agyTextCalls(step.ToolCalls), agyTextCalls(record.ToolCalls)) {
					return false
				}
				step.ToolCalls = slices.Clone(record.ToolCalls)
				return true
			}
			preview, text := step.truncatedText(field), record.truncatedText(field)
			if preview == nil || !(agytext.MatchingFullText(*preview, *text) || agytext.MatchingTailTruncation(*preview, *text)) {
				return false
			}
			*preview = *text
			return true
		})
		if len(step.TruncatedFields) < count {
			restored = true
			step.rendered = step.renderedHash()
			memos[i].rendered = step.rendered
		}
	}
	return restored
}
