package askround

import (
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/lazyre"
)

const (
	terminalName    = `([a-z0-9_.:-]+)`
	englishTarget   = `(?:(?:the |this )?(?:stopped )?(?:agent|session)(?: ` + terminalName + `)?|it|` + terminalName + `)`
	englishTerminal = `(?:(?:a|its|the|the agent['’]s) )?terminal(?: page)?`
	zhTarget        = `(?:(?:agent|会话)(?:\s+` + terminalName + `)?|它|` + terminalName + `)`         // i18n-ignore: stored option target
	jaTarget        = `(?:(?:エージェント|セッション|agent)(?:\s+` + terminalName + `)?|` + terminalName + `)` // i18n-ignore: stored option target
)

var terminalResumeInstructions = []*lazyre.Regexp{
	lazyre.New(`^(?:manually |use )?resume(?: ` + englishTarget + `)? (?:on|in|from|via) ` + englishTerminal + `$`),
	lazyre.New(`^(?:open ` + englishTerminal + ` (?:and|to) (?:click |press |use )?|use ` + englishTerminal + ` )resume(?: there| ` + englishTarget + `)?$`),
	lazyre.New(`^请?(?:(?:在|从|打开)\s*(?:(?:它|agent)\s*的\s*)?)?终端(?:页面|页)?(?:上|里|中)?\s*` + // i18n-ignore: stored terminal label
		`并?(?:手动|点击?|选择)?\s*[「“]?(?:恢复|resume)[」”]?(?:\s*` + zhTarget + `)?$`), // i18n-ignore: stored resume control
	lazyre.New(`^(?:エージェントの)?ターミナル(?:画面|ページ)?(?:で|から|の|を開いて)\s*(?:` + jaTarget + `\s*を\s*)?` + // i18n-ignore: stored terminal label
		`[「“]?(?:再開|resume)[」”]?(?:する|してください|\s*を(?:押す|選択|使ってください|選んでください))?$`), // i18n-ignore: stored resume control
}

// TerminalSessionMatches matches a session ID against its full ID or 8-character abbreviation.
func TerminalSessionMatches(session, name string) bool {
	return name != "" && (strings.EqualFold(session, name) || len(session) >= 8 && strings.EqualFold(session[:8], name))
}

// TerminalResumeInstruction reports whether label is a legacy manual terminal resume instruction.
func TerminalResumeInstruction(label string, agentSessions []string) (manual bool, name string) {
	label = strings.ToLower(OptionAnswerText(label))
	for _, instruction := range terminalResumeInstructions {
		parts := instruction.FindStringSubmatch(label)
		if parts == nil {
			continue
		}
		if parts[2] == "" {
			return true, parts[1]
		}
		bound := slices.ContainsFunc(agentSessions, func(sid string) bool { return TerminalSessionMatches(sid, parts[2]) })
		return bound, parts[2]
	}
	return false, ""
}

// DecisionPushLevel returns the push level for a decision by why_owner.
func DecisionPushLevel(why string) string {
	if why == "priority" {
		return assistantwire.LevelP1
	}
	return assistantwire.LevelP0
}

// OutsideKind normalizes an outside decision source kind, defaulting to app.
func OutsideKind(raw string) assistantwire.TodoDecisionOutsideKind {
	if k := assistantwire.TodoDecisionOutsideKind(raw); k.Valid() {
		return k
	}
	return assistantwire.TodoDecisionOutsideKindApp
}

// DecisionOriginShort returns a concise source title + date reference without quoting brief.Request.Text.
func DecisionOriginShort(l i18n.Lang, loc *time.Location, outsideID, outsideKindRaw, outsideSource string, from *assistantwire.TodoDecisionOrigin, clipWord func(string, int) string) string {
	if outsideID != "" {
		return i18n.T(l, "assistant-reports.decision_outside_source_"+string(OutsideKind(outsideKindRaw)), i18n.Args{"source": outsideSource})
	}
	if from == nil {
		return ""
	}
	where := i18n.T(l, "assistant-reports.decision_where_other")
	switch {
	case from.Main:
		where = i18n.T(l, "assistant-reports.decision_where_main")
	case from.Title != "":
		where = i18n.T(l, "assistant-reports.decision_where_named", i18n.Args{"title": clipWord(from.Title, 24)})
	}
	return i18n.T(l, "assistant-reports.decision_origin_short", i18n.Args{
		"where": where,
		"date":  from.At.In(loc).Format("2006-01-02"),
	})
}

// BackgroundText formats a decision's one-line background summary.
func BackgroundText(l i18n.Lang, loc *time.Location, outsideID, outsideKindRaw, outsideSource, outsideBg string, from *assistantwire.TodoDecisionOrigin, stands string) string {
	if outsideID != "" {
		line := i18n.T(l, "assistant-reports.decision_outside_source_"+string(OutsideKind(outsideKindRaw)), i18n.Args{"source": outsideSource})
		if outsideBg != "" {
			line += " · " + outsideBg
		}
		return line
	}
	if from == nil {
		return ""
	}
	where := i18n.T(l, "assistant-reports.decision_where_other")
	switch {
	case from.Main:
		where = i18n.T(l, "assistant-reports.decision_where_main")
	case from.Title != "":
		where = i18n.T(l, "assistant-reports.decision_where_named", i18n.Args{"title": from.Title})
	}
	args := i18n.Args{"where": where, "date": from.At.In(loc).Format("2006-01-02"), "message": from.Message}
	origin := "assistant-reports.decision_from_assistant"
	switch from.StartedBy {
	case "leader":
		origin = "assistant-reports.decision_from_leader"
	case "routine":
		origin = "assistant-reports.decision_from_routine"
	case "hub":
		origin = "assistant-reports.decision_from_hub"
	}
	line := i18n.T(l, origin, args)
	if !from.ByAssistant && from.Message != "" {
		line = i18n.T(l, "assistant-reports.decision_from_owner", args)
	}
	if stands != "" {
		line += " · " + i18n.T(l, "assistant-reports.decision_stands", i18n.Args{"stands": stands})
	}
	return line
}
