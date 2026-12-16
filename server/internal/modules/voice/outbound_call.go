package voice

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// modeCall is start.mode for an answered outbound proactive call (docs/assistant/urgent-call.md).
const modeCall = "call"

// outboundCallPacket is the reusable context packet passed in start.context_packet or fetched
// from GET /api/v1/assistant/calls/{id} when an outbound call enters a realtime duplex session.
type outboundCallPacket struct {
	Call            string `json:"call_id,omitempty"`
	Purpose         string `json:"purpose,omitempty"`
	Rule            string `json:"rule_id,omitempty"`
	RuleText        string `json:"rule_text,omitempty"`
	Title           string `json:"title,omitempty"`
	OpeningLine     string `json:"opening_line,omitempty"`
	Reason          string `json:"reason,omitempty"`
	Body            string `json:"body,omitempty"`
	Severity        string `json:"severity,omitempty"`
	FallbackAfterMS int    `json:"fallback_after_ms,omitempty"`
}

// outboundCallState tracks an outbound call's context packet inside a realtime voice conversation.
type outboundCallState struct {
	callRef string
	packet  *outboundCallPacket
	opened  bool
}

func (o *outboundCallState) promptData() *prompts.VoiceOutboundCall {
	if o == nil {
		return nil
	}
	p := o.packet
	if p == nil {
		return &prompts.VoiceOutboundCall{Ref: o.callRef}
	}
	return &prompts.VoiceOutboundCall{
		Ref:         firstNonEmpty(p.Call, o.callRef),
		Purpose:     p.Purpose,
		Title:       clipRunes(oneLine(p.Title), 80),
		OpeningLine: clipRunes(oneLine(p.OpeningLine), 240),
		Reason:      clipRunes(oneLine(p.Reason), 240),
		Body:        clipRunes(oneLine(p.Body), 400),
		Severity:    p.Severity,
	}
}

func (o *outboundCallState) openingLine() string {
	if o == nil || o.packet == nil {
		return ""
	}
	return strings.TrimSpace(o.packet.OpeningLine)
}

func outboundOpeningPrompt(l i18n.Lang, p *outboundCallPacket) words {
	line := ""
	if p != nil {
		line = strings.TrimSpace(p.OpeningLine)
		if line == "" {
			line = strings.TrimSpace(firstNonEmpty(p.Reason, p.Title))
		}
	}
	line = clipRunes(oneLine(line), 240)
	var text string
	switch l {
	case i18n.En:
		if line != "" {
			text = "The owner just answered your call. Open right now in 1 to 2 short spoken sentences explaining why you called: " + line
		} else {
			text = "The owner just answered your call. Open right now in 1 to 2 short spoken sentences explaining why you called."
		}
	case i18n.Ja:
		if line != "" {
			text = "オーナーが電話に出ました。今すぐ 1〜2 文で簡潔にかけた理由を伝えてください：" + line
		} else {
			text = "オーナーが電話に出ました。今すぐ 1〜2 文で簡潔にかけた理由を伝えてください。"
		}
	default:
		if line != "" {
			text = "用户刚刚接通了你的来电。立刻用一两句简短口语说明为什么打来：" + line
		} else {
			text = "用户刚刚接通了你的来电。立刻用一两句简短口语说明为什么打来。"
		}
	}
	return plainWords(text)
}

// urgentCall fetches an outbound call's context packet from the assistant via the hub.
func (h *hubClient) urgentCall(ctx context.Context, callRef string) (*outboundCallPacket, error) {
	var res struct {
		Title         string              `json:"title"`
		Happening     string              `json:"happening"`
		Body          string              `json:"body"`
		Why           string              `json:"why"`
		ContextPacket *outboundCallPacket `json:"context_packet"`
	}
	if err := h.call(ctx, "GET", "/api/v1/assistant/calls/"+url.PathEscape(callRef), nil, &res); err != nil {
		return nil, err
	}
	if res.ContextPacket != nil {
		p := *res.ContextPacket
		if p.Call == "" {
			p.Call = callRef
		}
		return &p, nil
	}
	reason := firstNonEmpty(res.Happening, res.Body)
	return &outboundCallPacket{
		Call:        callRef,
		Title:       res.Title,
		OpeningLine: firstNonEmpty(reason, res.Title),
		Reason:      reason,
		Body:        res.Body,
	}, nil
}

// ---- Three-tier spoken approval classification (mode: "call") ----

const (
	// tierHigh: delete, outward send, deploy, forms/secrets, or unknown/ambiguous -> strictly on-screen only.
	tierHigh = iota
	// tierMedium: non-destructive local plans or write/test permissions -> read back target + explicit "confirm".
	tierMedium
	// tierLow: read-only tools/permissions and ordinary questions -> run directly without confirm read-back.
	tierLow
)

var (
	highRiskToolRe = lazyre.New(`(?i)(?:^|_|\.)(?:mail_send|message_send|send_mail|send_message|post_message|reply|publish|broadcast|webhook|delete|remove|rm|drop|truncate|purge|destroy|wipe|deploy|release|rollout|terraform_apply|helm_upgrade|helm_uninstall|kubectl_apply|kubectl_delete|phone_messages|phone_call|feishu_post|lark_send)(?:$|_|\.)`)
	highRiskTextRe = lazyre.New(`(?i)(?:\brm\s+-[a-z]*[rf]|\brm\s+|\brmdir\b|\bdrop\s+(?:table|database)\b|\btruncate\s+table\b|\bdelete\b|\bpurge\b|\bdestroy\b|\bwipe\b|\bgit\s+push\s+.*--force|\bgit\s+reset\s+--hard\b|\bdeploy\b|\brollout\b|\bterraform\s+apply\b|\bkubectl\s+(?:apply|delete|rollout)\b|\bhelm\s+(?:upgrade|install|uninstall)\b|\bsend\s+(?:email|mail|message|reply|to\s+feishu|to\s+lark|to\s+slack)\b|\boutward\s+send\b|删除|删库|外发|发送消息|发邮件|部署|发布上线|削除|外部送信|デプロイ)`) // i18n-ignore
	readOnlyToolRe = lazyre.New(`(?i)^(?:read|grep|glob|ls|view|search|find|list_agents|agent_read|kb_search|kb_get|search_knowledge|todo_list|schedule_list|get_status|conversation_read)$`)
)

// classifyCallApproval assigns an interaction to one of the three spoken approval tiers:
//   - tierLow: read-only questions and verified read-only tool permissions run directly;
//   - tierMedium: non-destructive local plans and local edit/test permissions require target read-back + "confirm";
//   - tierHigh: delete, outward send, deploy, forms, secrets, and ambiguous cards stay strictly on-screen only.
func classifyCallApproval(ix proto.Interaction) int {
	if requiresScreenConfirm(ix) || ix.OutwardWrite || ix.MessagePreview != nil || ix.Secret || len(ix.Fields) > 0 {
		return tierHigh
	}
	switch ix.Kind {
	case proto.IxQuestion:
		if voiceAnswerable(ix) {
			return tierLow
		}
		return tierHigh
	case proto.IxScreen, proto.IxElicitation:
		return tierHigh
	case proto.IxPlan:
		if highRiskTextRe.MatchString(ix.Plan) || highRiskTextRe.MatchString(ix.Summary) {
			return tierHigh
		}
		return tierMedium
	case proto.IxPermission:
		if highRiskToolRe.MatchString(ix.ToolName) {
			return tierHigh
		}
		if ix.ReadOnlyCommand || readOnlyToolRe.MatchString(strings.TrimSpace(ix.ToolName)) {
			return tierLow
		}
		combined := interactionApprovalText(ix)
		if highRiskTextRe.MatchString(combined) {
			return tierHigh
		}
		switch strings.ToLower(strings.TrimSpace(ix.ToolName)) {
		case "edit", "write", "notebookedit", "multiedit", "bash", "shell", "exec", "command":
			return tierMedium
		default:
			// Fail closed: unknown tools stay on-screen only.
			return tierHigh
		}
	default:
		return tierHigh
	}
}

func interactionApprovalText(ix proto.Interaction) string {
	var parts []string
	if ix.ToolName != "" {
		parts = append(parts, ix.ToolName)
	}
	if ix.Summary != "" {
		parts = append(parts, ix.Summary)
	}
	if ix.Plan != "" {
		parts = append(parts, ix.Plan)
	}
	if len(ix.ToolInput) > 0 {
		var obj map[string]any
		if json.Unmarshal(ix.ToolInput, &obj) == nil {
			for _, k := range []string{"command", "cmd", "path", "file_path", "target", "action", "recipient", "to"} {
				if s, ok := obj[k].(string); ok && s != "" {
					parts = append(parts, s)
				}
			}
		} else {
			parts = append(parts, string(ix.ToolInput))
		}
	}
	return strings.Join(parts, " ")
}

// approvalTargetSummary builds a concise, privacy-safe target description for medium-risk read-back.
func approvalTargetSummary(ix proto.Interaction) string {
	if s := strings.TrimSpace(ix.Summary); s != "" {
		return clipRunes(oneLine(s), 120)
	}
	if ix.Kind == proto.IxPlan {
		for _, line := range strings.Split(ix.Plan, "\n") {
			if t := strings.TrimSpace(strings.TrimLeft(line, "#*- ")); t != "" {
				return clipRunes(oneLine(t), 120)
			}
		}
		return "this plan"
	}
	var obj map[string]any
	if len(ix.ToolInput) > 0 && json.Unmarshal(ix.ToolInput, &obj) == nil {
		for _, k := range []string{"file_path", "path", "command", "cmd"} {
			if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
				return clipRunes(oneLine(ix.ToolName+": "+s), 120)
			}
		}
	}
	return clipRunes(oneLine(firstNonEmpty(ix.ToolName, ix.Kind)), 80)
}

var (
	explicitConfirmWords = []string{
		"confirm", "confirmed", "i confirm", "yes confirm", "confirm it",
		"确认", "我确认", "确认执行", "确认批准", "確認", "確認します", "確認した", // i18n-ignore
	}
	explicitDenyWords = []string{
		"cancel", "deny", "reject", "no", "stop", "don't", "do not",
		"取消", "拒绝", "不要", "不行", "别做", "キャンセル", "拒否", "やめて", "いいえ", // i18n-ignore
	}
)

// isExplicitConfirmWord reports whether text contains an explicit "confirm" word (not a casual "ok"/"yeah").
func isExplicitConfirmWord(text string) bool {
	low := strings.ToLower(strings.TrimSpace(strings.Trim(text, ".,!?;:。，！？；：「」\"'")))
	if low == "" {
		return false
	}
	for _, w := range explicitConfirmWords {
		if low == w || strings.Contains(low, w) {
			return true
		}
	}
	return false
}

// isDenyWord reports whether text explicitly cancels or denies an approval card.
func isDenyWord(text string) bool {
	low := strings.ToLower(strings.TrimSpace(strings.Trim(text, ".,!?;:。，！？；：「」\"'")))
	if low == "" {
		return false
	}
	for _, w := range explicitDenyWords {
		if low == w {
			return true
		}
	}
	return false
}
