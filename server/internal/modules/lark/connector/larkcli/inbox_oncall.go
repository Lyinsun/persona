package larkcli

import (
	"encoding/json"
	"strings"

	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/lazyre"
	adapter "github.com/nwverse/persona/server/internal/modules/lark/larkcli"
)

// Structured oncall card extraction: only reads explicit Feishu interactive card structure
// (header tags and labeled severity fields), never guessing P0/P1 from arbitrary free text.
var (
	// Structured labeled severity fields inside interactive card elements (English and Chinese labels).
	oncallSeverityFieldRe = lazyre.New(`(?i)^(?:severity|priority|alert[- ]?level|incident[- ]?level|level|告警级别|故障等级|事件等级|严重程度|优先级|级别|等级)\s*[:：]\s*(?:【|\[)?\s*(P[01]|SEV[- ]?[01]|S[01])\b`) // i18n-ignore
	// Explicit bracketed severity tag in an interactive card header title, e.g. "[P0] ..." or "【P1】...".
	oncallHeaderSeverityRe = lazyre.New(`(?i)(?:^|\s)(?:\[|【)\s*(P[01]|SEV[- ]?[01])\s*(?:\]|】)`) // i18n-ignore
	// Ticket or incident reference field inside an interactive card.
	oncallTicketFieldRe = lazyre.New(`(?i)^(?:ticket|incident|case|oncall(?:\s+id)?|工单(?:号|编号)?|事件编号)\s*[:：]\s*([A-Za-z0-9#_-]{2,48})\b`) // i18n-ignore
)

// cardOncallSignal extracts structured oncall alert metadata from a Feishu interactive card.
// It returns nil for non-interactive messages or cards without an explicit structured P0/P1 severity signal.
func cardOncallSignal(message adapter.Message, chatName string, assigned, mentioned bool) *connectorwire.OncallSignal {
	if message.MsgType != "interactive" || (!assigned && !mentioned) {
		return nil
	}
	var root any
	if json.Unmarshal(message.Content, &root) != nil {
		return nil
	}
	if text, ok := root.(string); ok {
		if json.Unmarshal([]byte(text), &root) != nil {
			return nil
		}
	}
	sev, ticket := parseInteractiveCardOncall(root)
	if !sev.Known() {
		return nil
	}
	return &connectorwire.OncallSignal{
		Severity:  sev,
		ChatName:  strings.TrimSpace(chatName),
		TicketRef: ticket,
		Assigned:  assigned,
		Mentioned: mentioned,
	}
}

func normalizeOncallSeverity(raw string) connectorwire.OncallSeverity {
	u := strings.ToUpper(strings.TrimSpace(raw))
	u = strings.ReplaceAll(u, "-", "")
	u = strings.ReplaceAll(u, " ", "")
	switch u {
	case "P0", "SEV0", "S0":
		return connectorwire.OncallSeverityP0
	case "P1", "SEV1", "S1":
		return connectorwire.OncallSeverityP1
	default:
		return ""
	}
}

func parseInteractiveCardOncall(root any) (connectorwire.OncallSeverity, string) {
	m, ok := root.(map[string]any)
	if !ok {
		return "", ""
	}
	var sev connectorwire.OncallSeverity
	var ticket string

	// 1. Check explicit bracketed severity tag in interactive card header title.
	if header, ok := m["header"].(map[string]any); ok {
		if title := cardStringValue(header["title"]); title != "" {
			if match := oncallHeaderSeverityRe.FindStringSubmatch(title); len(match) == 2 {
				sev = normalizeOncallSeverity(match[1])
			}
		}
	}

	// 2. Walk structured card elements for labeled severity and ticket fields.
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for _, key := range []string{"content", "text"} {
				if s, ok := x[key].(string); ok {
					scanStructuredCardLines(s, &sev, &ticket)
				}
			}
			for k, child := range x {
				if k == "header" {
					continue
				}
				walk(child)
			}
		case []any:
			for _, item := range x {
				walk(item)
			}
		}
	}
	walk(m["elements"])
	if body, ok := m["body"]; ok {
		walk(body)
	}
	return sev, ticket
}

func cardStringValue(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case map[string]any:
		for _, k := range []string{"content", "text"} {
			if s, ok := x[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func scanStructuredCardLines(text string, sev *connectorwire.OncallSeverity, ticket *string) {
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.ReplaceAll(raw, "**", ""))
		if line == "" {
			continue
		}
		if *sev == "" {
			if match := oncallSeverityFieldRe.FindStringSubmatch(line); len(match) == 2 {
				*sev = normalizeOncallSeverity(match[1])
			}
		}
		if *ticket == "" {
			if match := oncallTicketFieldRe.FindStringSubmatch(line); len(match) == 2 {
				*ticket = strings.TrimSpace(match[1])
			}
		}
	}
}
