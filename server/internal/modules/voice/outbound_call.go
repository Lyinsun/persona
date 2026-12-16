package voice

import (
	"context"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// modeCall is start.mode for an answered outbound proactive call (docs/assistant/urgent-call.md).
const (
	modeCall        = "call"
	codeCallInvalid = "call_invalid"
)

const (
	// maxVoiceShellCommandRunes caps shell commands eligible for medium-risk spoken confirmation (M4).
	maxVoiceShellCommandRunes = 200
	// maxOutboundCallAnswerAge limits how old an answered call may be when opening mode "call" (S5).
	maxOutboundCallAnswerAge = 5 * time.Minute
)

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

func (o *outboundCallState) promptData(lang i18n.Lang) *prompts.VoiceOutboundCall {
	if o == nil {
		return nil
	}
	p := o.packet
	if p == nil {
		return &prompts.VoiceOutboundCall{Lang: string(lang), Ref: o.callRef}
	}
	return &prompts.VoiceOutboundCall{
		Lang:        string(lang),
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
	return plainWords(prompts.RenderVoiceCallOpening(prompts.VoiceCallOpening{
		Lang:        string(l),
		OpeningLine: line,
	}))
}

type urgentCallLookup struct {
	packet       *outboundCallPacket
	callState    string
	conversation string
	answeredAt   time.Time
}

// urgentCall fetches and verifies an outbound call's live record and context packet from the hub.
func (h *hubClient) urgentCall(ctx context.Context, callRef string) (urgentCallLookup, error) {
	var res struct {
		Title         string              `json:"title"`
		Happening     string              `json:"happening"`
		Body          string              `json:"body"`
		Why           string              `json:"why"`
		State         string              `json:"state"`
		Conversation  string              `json:"conversation_id"`
		AnsweredAt    string              `json:"answered_at"`
		ContextPacket *outboundCallPacket `json:"context_packet"`
	}
	if err := h.call(ctx, "GET", "/api/v1/assistant/calls/"+url.PathEscape(callRef), nil, &res); err != nil {
		return urgentCallLookup{}, err
	}
	var answeredAt time.Time
	if res.AnsweredAt != "" {
		answeredAt, _ = time.Parse(time.RFC3339, res.AnsweredAt)
	}
	var pkt *outboundCallPacket
	if res.ContextPacket != nil {
		cp := *res.ContextPacket
		if cp.Call == "" {
			cp.Call = callRef
		}
		pkt = &cp
	} else if res.Title != "" || res.Happening != "" || res.Body != "" {
		reason := firstNonEmpty(res.Happening, res.Body)
		pkt = &outboundCallPacket{
			Call:        callRef,
			Title:       res.Title,
			OpeningLine: firstNonEmpty(reason, res.Title),
			Reason:      reason,
			Body:        res.Body,
		}
	}
	return urgentCallLookup{
		packet:       pkt,
		callState:    strings.TrimSpace(res.State),
		conversation: strings.TrimSpace(res.Conversation),
		answeredAt:   answeredAt,
	}, nil
}

// ---- Three-tier spoken approval classification (mode: "call", strict whitelist) ----

const (
	// tierHigh: delete, outward send, deploy, forms/secrets, hub-classified owner decisions, or anything outside the strict whitelist -> strictly on-screen only.
	tierHigh = iota
	// tierMedium: strictly whitelisted workspace edits, non-destructive local plans, and strictly AST-verified local test/build commands -> verbatim target read-back + explicit "confirm".
	tierMedium
	// tierLow: ordinary questions and manager-verified read-only actions -> direct once the owner has engaged in the call.
	tierLow
)

var (
	highRiskPlanRe = lazyre.New(`(?i)(?:\bdelete\b|\brm\b|\bremove\b|\bdrop\b|\bclean\b|\bpurge\b|\bdestroy\b|\bwipe\b|\btruncate\b|\bpush\b|\bpublish\b|\bdeploy\b|\brollout\b|\brelease\b|\bmerge\b|\bsend\b|\bemail\b|\bmail\b|\bpost\b|\bwebhook\b|\bproduction\b|\bprod\b|\bmigrat)`)
	readOnlyToolRe = lazyre.New(`(?i)^(?:read|grep|glob|ls)$`)
)

// classifyCallApproval enforces a strict fail-closed whitelist for spoken approvals during an outbound call:
//   - tierHigh: any hub DecisionClass, Private, OwnerProposal, ApprovalBatchID, OutwardWrite, MessagePreview,
//     Secret, form fields, requiresScreenConfirm, or anything outside the explicit tierLow/tierMedium whitelists.
//   - tierLow: voiceAnswerable questions, manager-verified ReadOnlyCommand, or workspace-scoped Read/Grep/Glob/LS.
//   - tierMedium: workspace-scoped file edits (Edit/Write/MultiEdit/NotebookEdit), non-destructive local plans,
//     or strictly AST-parsed single local test/build commands (no &&, ;, |, redirects, or substitutions).
func classifyCallApproval(ix proto.Interaction) int {
	if requiresScreenConfirm(ix) || ix.OutwardWrite || ix.MessagePreview != nil || ix.Secret || len(ix.Fields) > 0 ||
		ix.DecisionClass.Valid() || ix.Private || ix.OwnerProposal || ix.ApprovalBatchID != "" {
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
		if strings.TrimSpace(ix.Plan) == "" || highRiskPlanRe.MatchString(ix.Plan) || highRiskPlanRe.MatchString(ix.Summary) {
			return tierHigh
		}
		return tierMedium
	case proto.IxPermission:
		tool := strings.ToLower(strings.TrimSpace(ix.ToolName))
		if ix.ReadOnlyCommand {
			return tierLow
		}
		if readOnlyToolRe.MatchString(tool) {
			if p := extractToolPath(ix.ToolInput); p != "" && !pathWithinWorkspace(ix.Cwd, p) {
				return tierHigh
			}
			return tierLow
		}
		switch tool {
		case "edit", "write", "notebookedit", "multiedit":
			p := extractToolPath(ix.ToolInput)
			if p == "" || !pathWithinWorkspace(ix.Cwd, p) {
				return tierHigh
			}
			return tierMedium
		case "bash", "shell", "exec", "command":
			cmd := extractToolCommand(ix.ToolInput)
			if isSafeLocalTestOrBuildCommand(cmd) {
				return tierMedium
			}
			return tierHigh
		default:
			// Fail closed: unknown tools and aliases always stay on-screen only.
			return tierHigh
		}
	default:
		return tierHigh
	}
}

func extractToolInputField(raw json.RawMessage, keys ...string) string {
	if len(raw) == 0 {
		return ""
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return ""
	}
	for _, k := range keys {
		if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func extractToolPath(raw json.RawMessage) string {
	return extractToolInputField(raw, "file_path", "path", "notebook_path")
}

func extractToolCommand(raw json.RawMessage) string {
	return extractToolInputField(raw, "command", "cmd")
}

// pathWithinWorkspace ensures a file path stays inside cwd without ".." traversal or escaping the workspace.
func pathWithinWorkspace(cwd, target string) bool {
	target = strings.TrimSpace(target)
	if target == "" || strings.ContainsRune(target, '\x00') {
		return false
	}
	cleanTarget := filepath.Clean(target)
	if cwd == "" {
		return !filepath.IsAbs(cleanTarget) && cleanTarget != ".." && !strings.HasPrefix(cleanTarget, ".."+string(filepath.Separator))
	}
	cleanCwd := filepath.Clean(cwd)
	resolved := cleanTarget
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(cleanCwd, resolved)
	}
	rel, err := filepath.Rel(cleanCwd, resolved)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// isSafeLocalTestOrBuildCommand parses cmd with the POSIX shell AST parser and allows ONLY
// a single simple command (no pipes, chains, redirects, subshells, or expansions) from a strict
// local test/build/lint whitelist.
func isSafeLocalTestOrBuildCommand(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || utf8.RuneCountInString(cmd) > maxVoiceShellCommandRunes {
		return false
	}
	if strings.ContainsAny(cmd, "\n\r;&|`><$()") {
		return false
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(cmd), "")
	if err != nil || len(file.Stmts) != 1 {
		return false
	}
	stmt := file.Stmts[0]
	if stmt.Background || stmt.Negated || len(stmt.Redirs) > 0 {
		return false
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) > 0 || len(call.Args) == 0 {
		return false
	}
	words := make([]string, 0, len(call.Args))
	for _, arg := range call.Args {
		lit, ok := staticShellWord(arg)
		if !ok {
			return false
		}
		words = append(words, lit)
	}
	return matchesLocalTestOrBuildArgv(words)
}

func staticShellWord(w *syntax.Word) (string, bool) {
	if w == nil || len(w.Parts) == 0 {
		return "", false
	}
	var b strings.Builder
	for _, p := range w.Parts {
		switch x := p.(type) {
		case *syntax.Lit:
			b.WriteString(x.Value)
		case *syntax.SglQuoted:
			b.WriteString(x.Value)
		case *syntax.DblQuoted:
			for _, dp := range x.Parts {
				lit, ok := dp.(*syntax.Lit)
				if !ok {
					return "", false
				}
				b.WriteString(lit.Value)
			}
		default:
			return "", false
		}
	}
	return b.String(), true
}

func matchesLocalTestOrBuildArgv(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	bin := argv[0]
	switch bin {
	case "go":
		if len(argv) < 2 {
			return false
		}
		switch argv[1] {
		case "test", "build", "vet":
			for _, a := range argv[2:] {
				if a == "-exec" || strings.HasPrefix(a, "-exec=") {
					return false
				}
			}
			return true
		}
	case "npm":
		if len(argv) == 2 && argv[1] == "test" {
			return true
		}
		if len(argv) >= 3 && argv[1] == "run" {
			switch argv[2] {
			case "test", "lint", "typecheck", "build", "check":
				return true
			}
		}
	case "npx":
		if len(argv) >= 2 {
			switch argv[1] {
			case "vitest", "jest", "tsc", "eslint":
				return true
			}
		}
	case "vitest", "jest", "pytest", "tsc", "eslint":
		return true
	case "python", "python3":
		if len(argv) >= 3 && argv[1] == "-m" {
			return argv[2] == "pytest" || argv[2] == "unittest"
		}
	case "cargo":
		if len(argv) >= 2 {
			switch argv[1] {
			case "test", "check", "build", "clippy":
				return true
			}
		}
	case "make":
		if len(argv) == 2 {
			switch argv[1] {
			case "test", "check", "lint", "build", "unit-test":
				return true
			}
		}
	case "swift":
		if len(argv) >= 2 && (argv[1] == "test" || argv[1] == "build") {
			return true
		}
	case "gradle", "./gradlew", "gradlew":
		if len(argv) >= 2 {
			switch argv[1] {
			case "test", "check", "lint", "assembleDebug", "compileDebugKotlin":
				return true
			}
		}
	}
	return false
}

// approvalTargetSummary builds a verbatim, server-generated target description from the actual tool input
// (never trusting the agent-written ix.Summary).
func approvalTargetSummary(ix proto.Interaction) string {
	if ix.Kind == proto.IxPlan {
		for _, line := range strings.Split(ix.Plan, "\n") {
			if t := strings.TrimSpace(strings.TrimLeft(line, "#*- ")); t != "" {
				return clipRunes(oneLine(t), maxVoiceShellCommandRunes)
			}
		}
		return "plan"
	}
	tool := firstNonEmpty(strings.TrimSpace(ix.ToolName), ix.Kind)
	if cmd := extractToolCommand(ix.ToolInput); cmd != "" {
		return clipRunes(oneLine(tool+": "+cmd), maxVoiceShellCommandRunes+20)
	}
	if p := extractToolPath(ix.ToolInput); p != "" {
		return clipRunes(oneLine(tool+": "+p), maxVoiceShellCommandRunes+20)
	}
	return clipRunes(oneLine(tool), 80)
}

const confirmTrimChars = ".,!?;:。，！？；：「」\"'" // i18n-ignore: spoken utterance punctuation

var (
	explicitConfirmWords = map[string]bool{
		"confirm":      true,
		"confirmed":    true,
		"i confirm":    true,
		"yes confirm":  true,
		"yes, confirm": true,
		"确认":           true, // i18n-ignore: spoken confirm match
		"我确认":          true, // i18n-ignore: spoken confirm match
		"确认执行":         true, // i18n-ignore: spoken confirm match
		"确认批准":         true, // i18n-ignore: spoken confirm match
		"確認":           true, // i18n-ignore: spoken confirm match
		"確認します":        true, // i18n-ignore: spoken confirm match
		"確認した":         true, // i18n-ignore: spoken confirm match
	}
	explicitDenyWords = map[string]bool{
		"cancel": true,
		"deny":   true,
		"reject": true,
		"no":     true,
		"stop":   true,
		"don't":  true,
		"do not": true,
		"取消":     true, // i18n-ignore: spoken deny match
		"拒绝":     true, // i18n-ignore: spoken deny match
		"不要":     true, // i18n-ignore: spoken deny match
		"不行":     true, // i18n-ignore: spoken deny match
		"别做":     true, // i18n-ignore: spoken deny match
		"キャンセル":  true, // i18n-ignore: spoken deny match
		"拒否":     true, // i18n-ignore: spoken deny match
		"やめて":    true, // i18n-ignore: spoken deny match
		"いいえ":    true, // i18n-ignore: spoken deny match
	}
)

// isExplicitConfirmWord reports whether text is an exact whole-utterance confirmation word (after trimming
// whitespace and punctuation). Questions, negations, and partial substring matches always return false.
func isExplicitConfirmWord(text string) bool {
	if strings.ContainsAny(text, "?？") { // i18n-ignore: question mark check
		return false
	}
	low := strings.ToLower(strings.TrimSpace(strings.Trim(strings.TrimSpace(text), confirmTrimChars)))
	low = strings.Join(strings.Fields(low), " ")
	if low == "" {
		return false
	}
	return explicitConfirmWords[low]
}

// isDenyWord reports whether text explicitly cancels or denies an approval card.
func isDenyWord(text string) bool {
	low := strings.ToLower(strings.TrimSpace(strings.Trim(strings.TrimSpace(text), confirmTrimChars)))
	low = strings.Join(strings.Fields(low), " ")
	if low == "" {
		return false
	}
	return explicitDenyWords[low]
}
