package voice

import (
	"context"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strconv"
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
	// tierHigh: delete, outward send, deploy, all file writes (hub cannot verify node symlink realpaths), all plans,
	// forms/secrets, hub-classified owner decisions, or anything outside the narrow whitelists -> strictly on-screen only.
	tierHigh = iota
	// tierMedium: strictly whitelisted local test commands -> verbatim target read-back + explicit "confirm" after reply-end.
	tierMedium
	// tierLow: ordinary questions and manager-verified read-only actions -> direct once the owner has engaged in the call.
	tierLow
)

var readOnlyToolRe = lazyre.New(`(?i)^(?:read|grep|glob|ls)$`)

// classifyCallApproval enforces a strict fail-closed whitelist for spoken approvals during an outbound call:
//   - tierHigh: any hub DecisionClass, Private, OwnerProposal, ApprovalBatchID, OutwardWrite, MessagePreview,
//     Secret, form fields, requiresScreenConfirm, all plans (IxPlan), all file-write tools (hub cannot verify
//     node-side symlink realpaths), or any command outside the exact local-test argv whitelist.
//   - tierLow: voiceAnswerable questions, manager-verified ReadOnlyCommand, or workspace-scoped Read/Grep/Glob/LS.
//   - tierMedium: strictly AST-parsed exact local test commands (`go test` with safe flags + in-workspace package paths,
//     or zero-argument `npm test` / `make test` / `cargo test`).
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
	case proto.IxScreen, proto.IxElicitation, proto.IxPlan:
		return tierHigh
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
			// All file writes stay on screen: the hub cannot verify node-side symlink realpaths,
			// and spoken read-back only names the path without the file contents.
			return tierHigh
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

// isSafeWorkspaceWritePath rejects workspace escapes, any dot-prefixed path segment
// (.git, .claude, .codex, .cursor, .vscode, .idea, .husky, .github, .envrc, .npmrc, .pypirc, etc.),
// and build/task control files (Makefile, package.json, build.rs, *.gradle, Package.swift).
func isSafeWorkspaceWritePath(cwd, target string) bool {
	if !pathWithinWorkspace(cwd, target) {
		return false
	}
	cleanTarget := filepath.Clean(strings.TrimSpace(target))
	rel := cleanTarget
	if cwd != "" {
		cleanCwd := filepath.Clean(cwd)
		resolved := cleanTarget
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(cleanCwd, resolved)
		}
		var err error
		rel, err = filepath.Rel(cleanCwd, resolved)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return false
		}
	}
	slash := filepath.ToSlash(rel)
	for _, seg := range strings.Split(slash, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
			return false
		}
	}
	base := strings.ToLower(filepath.Base(slash))
	switch base {
	case "makefile", "gnumakefile", "package.json", "build.rs", "package.swift":
		return false
	}
	if strings.HasSuffix(base, ".gradle") || strings.HasSuffix(base, ".gradle.kts") {
		return false
	}
	return true
}

// isSafeLocalTestOrBuildCommand parses cmd with the POSIX shell AST parser and allows ONLY
// a single simple command (no pipes, chains, redirects, subshells, or expansions) from a strict
// exact-argv local test whitelist.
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

// matchesLocalTestOrBuildArgv allows ONLY:
//   - `go test` with in-workspace package paths and the tiny safe flag set (-run, -count, -v, -race, -short, -timeout, -cover),
//     rejecting all double-dash flags (--...), all path-bearing flag values, and all other flags (-toolexec, -exec, -vettool, -overlay, -o, ...);
//   - zero-argument `npm test`, `make test`, `cargo test`.
func matchesLocalTestOrBuildArgv(argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	switch argv[0] {
	case "npm", "make", "cargo":
		return len(argv) == 2 && argv[1] == "test"
	case "go":
		if argv[1] != "test" {
			return false
		}
		return matchGoTestArgs(argv[2:])
	default:
		return false
	}
}

func matchGoTestArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" {
			return false
		}
		if strings.HasPrefix(a, "--") {
			return false
		}
		if strings.HasPrefix(a, "-") {
			name, val, hasEq := strings.Cut(a, "=")
			switch name {
			case "-v", "-race", "-short", "-cover":
				if hasEq {
					return false
				}
			case "-run", "-count", "-timeout":
				if !hasEq {
					if i+1 >= len(args) {
						return false
					}
					i++
					val = args[i]
				}
				if !validGoTestFlagValue(name, val) {
					return false
				}
			default:
				return false
			}
			continue
		}
		if !isSafeGoTestPackageArg(a) {
			return false
		}
	}
	return true
}

func validGoTestFlagValue(name, val string) bool {
	if val == "" || strings.ContainsAny(val, "/\\\x00\n\r") || strings.Contains(val, "..") {
		return false
	}
	switch name {
	case "-count":
		n, err := strconv.Atoi(val)
		return err == nil && n >= 1 && n <= 100
	case "-timeout":
		d, err := time.ParseDuration(val)
		return err == nil && d > 0 && d <= time.Hour
	case "-run":
		return !strings.HasPrefix(val, "-")
	default:
		return false
	}
}

func isSafeGoTestPackageArg(pkg string) bool {
	if pkg == "" || strings.ContainsAny(pkg, "\\\x00\n\r") || strings.HasPrefix(pkg, "/") || strings.HasPrefix(pkg, "~") || filepath.IsAbs(pkg) {
		return false
	}
	if pkg == "." || pkg == "..." || pkg == "./..." {
		return true
	}
	trimmed := strings.TrimPrefix(pkg, "./")
	if trimmed == "" || strings.HasPrefix(trimmed, "/") {
		return false
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		if seg == "..." {
			continue
		}
		if strings.HasPrefix(seg, ".") {
			return false
		}
	}
	return true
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
