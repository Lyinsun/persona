package larkcli

import (
	"encoding/json"
	"testing"

	"github.com/nwverse/persona/server/internal/connectorwire"
	adapter "github.com/nwverse/persona/server/internal/modules/lark/larkcli"
)

func TestCardOncallSignalExtraction(t *testing.T) {
	t.Run("structured header P0 tag and ticket field", func(t *testing.T) {
		card := map[string]any{
			"header": map[string]any{
				"title": map[string]any{"tag": "plain_text", "content": "[P0] IndexService Oncall Alert"},
			},
			"elements": []any{
				map[string]any{"tag": "markdown", "content": "Ticket: INC-9021\nOn-call: @Alex"},
			},
		}
		raw, _ := json.Marshal(card)
		msg := adapter.Message{MsgType: "interactive", Content: raw}
		sig := cardOncallSignal(msg, "IndexService Oncall Notice", true, false)
		if sig == nil {
			t.Fatal("expected structured P0 oncall signal, got nil")
		}
		if sig.Severity != connectorwire.OncallSeverityP0 || sig.TicketRef != "INC-9021" || !sig.Assigned || sig.Mentioned {
			t.Fatalf("unexpected signal: %+v", sig)
		}
	})

	t.Run("structured Chinese severity field P1", func(t *testing.T) {
		card := map[string]any{
			"elements": []any{
				map[string]any{"tag": "div", "text": map[string]any{"tag": "lark_md", "content": "**告警级别**：P1\n**工单号**：ONC-77"}},
			},
		}
		raw, _ := json.Marshal(card)
		msg := adapter.Message{MsgType: "interactive", Content: raw}
		sig := cardOncallSignal(msg, "Oncall Notice", false, true)
		if sig == nil || sig.Severity != connectorwire.OncallSeverityP1 || sig.TicketRef != "ONC-77" || !sig.Mentioned {
			t.Fatalf("unexpected signal: %+v", sig)
		}
	})

	t.Run("plain free-text message never guesses severity", func(t *testing.T) {
		raw, _ := json.Marshal(map[string]string{"text": "P0 incident in IndexService please look"})
		msg := adapter.Message{MsgType: "text", Content: raw}
		if sig := cardOncallSignal(msg, "Oncall Notice", true, true); sig != nil {
			t.Fatalf("free text must not produce oncall signal, got %+v", sig)
		}
	})

	t.Run("interactive card without structured severity returns nil", func(t *testing.T) {
		card := map[string]any{
			"header":   map[string]any{"title": map[string]any{"content": "IndexService Notice"}},
			"elements": []any{map[string]any{"tag": "markdown", "content": "Looks urgent, maybe P0?"}},
		}
		raw, _ := json.Marshal(card)
		msg := adapter.Message{MsgType: "interactive", Content: raw}
		if sig := cardOncallSignal(msg, "Oncall Notice", true, true); sig != nil {
			t.Fatalf("unstructured card prose must not produce oncall signal, got %+v", sig)
		}
	})

	t.Run("P2 card is ignored", func(t *testing.T) {
		card := map[string]any{
			"elements": []any{map[string]any{"tag": "markdown", "content": "Severity: P2"}},
		}
		raw, _ := json.Marshal(card)
		msg := adapter.Message{MsgType: "interactive", Content: raw}
		if sig := cardOncallSignal(msg, "Oncall Notice", true, true); sig != nil {
			t.Fatalf("P2 should not produce P0/P1 signal, got %+v", sig)
		}
	})

	t.Run("unaddressed card returns nil", func(t *testing.T) {
		card := map[string]any{
			"header": map[string]any{"title": map[string]any{"content": "[P0] IndexService"}},
		}
		raw, _ := json.Marshal(card)
		msg := adapter.Message{MsgType: "interactive", Content: raw}
		if sig := cardOncallSignal(msg, "Oncall Notice", false, false); sig != nil {
			t.Fatalf("unaddressed card must return nil, got %+v", sig)
		}
	})
}
