package taskapp

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/fleetstate"
	todoruntime "github.com/nwverse/persona/server/internal/assistant/todo/runtime"
	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
	"github.com/nwverse/persona/server/internal/transcript"
)

var loopInspectionRequest = lazyre.New(`^/loop(?:\s|$)`)

func isTerminalStopCause(cause proto.StopCause) bool {
	switch cause {
	case proto.StopExit, proto.StopIdle, proto.StopTaskCompleted, proto.StopUser, proto.StopTimeout:
		return true
	}
	return false
}

// RecoverableStopCause reports whether cause indicates a recoverable/interrupted stop rather than
// terminal completion (usage limit, transient error, or restart).
func RecoverableStopCause(cause proto.StopCause) bool {
	switch cause {
	case proto.StopUsageLimit, proto.StopTransientError, proto.StopRestart:
		return true
	}
	return false
}

// SessionPendingWorkVeto reports whether c is starting or has queued input waiting to run.
func SessionPendingWorkVeto(c proto.Session) bool {
	return c.Starting || len(c.Queued) > 0 || c.QueuedRelayed > 0
}

// SessionSettleVeto reports whether c has an active compaction, pending interaction, future
// scheduled wake, or transient wait that must veto task settlement regardless of done reports.
func SessionSettleVeto(c proto.Session, now time.Time) bool {
	if c.Compaction.Running() || c.PendingInteractions > 0 || c.State == proto.StateNeedsYou {
		return true
	}
	if w := c.Work; w != nil {
		if w.InteractionID != "" {
			return true
		}
		if w.Phase == proto.WorkBlocked && w.On == proto.WaitTransient && !w.WakeAt.IsZero() {
			return true
		}
		if !w.WakeAt.IsZero() && (now.IsZero() || w.WakeAt.After(now)) {
			return true
		}
	}
	return false
}

// RequiresNativeTurnEnd reports whether c's runtime writes native turn-end markers (Claude Code or Codex).
func RequiresNativeTurnEnd(c proto.Session) bool {
	return c.Agent == "claude" || c.Agent == "codex" ||
		c.Launcher == "claude" || c.Launcher == "codex" ||
		c.SourceKind == "codex_app_server" || c.SourceKind == "codex_history"
}

// TurnEndInterrupted reports whether the latest turn boundary in items is a native interruption
// notice (such as Codex turn_aborted) rather than a clean turn_duration completion.
func TurnEndInterrupted(items []proto.Item) bool {
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		switch {
		case it.Kind == "turn_duration":
			return false
		case it.Kind == proto.KindNotice && it.Text == transcript.InterruptedNotice:
			return true
		case it.Kind == proto.KindText, it.Kind == proto.KindToolUse, it.Kind == proto.KindToolResult, it.Kind == proto.KindThinking,
			it.Kind == proto.KindImage, it.Role == "user", it.Wake, it.Task != nil, it.Injected != nil:
			return false
		}
	}
	return false
}

// ProvenStoppedRow reports whether c carries positive node/runtime evidence that the session is
// stopped, history-only, or archived and not running, waiting, or stopped for a recoverable cause.
// Bare offline, unknown, working, blocked, pane-attached, compacting, queued, or background-active
// rows return false. Callers still verify that its last transcript turn closed cleanly.
func ProvenStoppedRow(c proto.Session) bool {
	if c.Status != proto.StatusOffline || SessionSettleVeto(c, time.Time{}) || SessionPendingWorkVeto(c) ||
		c.TurnErrorResumes || (c.Capabilities != nil && RecoverableStopCause(c.Capabilities.StopCause)) ||
		c.AwaitsReply || c.Loop != nil || c.PaneID != "" ||
		c.BackgroundWorking || c.BackgroundWaiting || todoruntime.BackgroundRunning(c) {
		return false
	}
	if c.State == proto.StateWorking {
		return false
	}
	if c.SourceKind == "identity_conflict" {
		return false
	}
	if c.SourceKind == "codex_history" && (c.Capabilities == nil || !c.Capabilities.Send) {
		return !strings.Contains(c.ReadOnlyReason, "多个 app-server") // i18n-ignore: matches errCodexMultipleOwners
	}
	if c.Archived {
		return true
	}
	return c.Capabilities != nil && c.Capabilities.Read && !c.Capabilities.Send &&
		(c.Capabilities.Terminal || isTerminalStopCause(c.Capabilities.StopCause))
}

// SessionActiveWork reports whether c is actively running a turn, starting, compacting, or running
// foreground/background work.
func SessionActiveWork(c proto.Session) bool {
	return c.Starting || c.Compaction.Running() || c.Status == proto.StatusWorking ||
		c.State == proto.StateWorking || c.BackgroundWorking || todoruntime.BackgroundRunning(c)
}

// SessionSettleState returns a concise plain label describing why a session is or is not settled.
func SessionSettleState(c proto.Session) string {
	switch {
	case c.Compaction.Running():
		return "compacting"
	case c.PendingInteractions > 0 || c.State == proto.StateNeedsYou:
		return "needs_you"
	case c.Starting:
		return "starting"
	case c.Status == proto.StatusWorking || c.State == proto.StateWorking:
		if c.BackgroundWorking {
			return "background_working"
		}
		return "working"
	case c.BackgroundWorking || c.BackgroundWaiting || todoruntime.BackgroundRunning(c):
		return "background_working"
	case c.Status == proto.StatusBlocked:
		return "blocked"
	case c.Status == proto.StatusOffline:
		switch {
		case c.SourceKind == "codex_history":
			return "offline (codex_history)"
		case c.Archived:
			return "offline (archived)"
		case strings.TrimSpace(c.ReadOnlyReason) != "":
			return "offline (stopped)"
		default:
			return "offline"
		}
	case c.Status == proto.StatusUnknown:
		return "unknown"
	default:
		return cmp.Or(c.State, c.Status, "unknown")
	}
}

func shortSessionID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// FormatSettleHolders returns a deterministic comma-separated list of active linked agents that
// hold task settlement, each naming machine, title, and state. stateOverride, when non-empty,
// replaces the derived SessionSettleState (for example "usage_limit" or "rate_limited").
func FormatSettleHolders(
	count int,
	agentAt func(i int) (machine, sessionID, title string, listed, unreachable, settled bool, row proto.Session),
) string {
	return FormatSettleHoldersWithState(count, func(i int) (string, string, string, bool, bool, bool, string, proto.Session) {
		machine, sid, title, listed, unreachable, settled, row := agentAt(i)
		return machine, sid, title, listed, unreachable, settled, "", row
	})
}

// FormatSettleHoldersWithState is FormatSettleHolders with an optional per-agent state override.
func FormatSettleHoldersWithState(
	count int,
	agentAt func(i int) (machine, sessionID, title string, listed, unreachable, settled bool, stateOverride string, row proto.Session),
) string {
	var holders []string
	for i := range count {
		machine, sid, fallbackTitle, listed, unreachable, settled, override, row := agentAt(i)
		if settled && listed && !unreachable {
			continue
		}
		m := cmp.Or(strings.TrimSpace(row.MachineID), strings.TrimSpace(machine), "unknown-machine")
		title := textfmt.Clip(textfmt.OneLine(cmp.Or(strings.TrimSpace(row.Title), strings.TrimSpace(fallbackTitle), shortSessionID(sid))), 80)
		state := "missing"
		switch {
		case unreachable:
			state = "machine unreachable"
		case override != "":
			state = override
		case listed:
			state = SessionSettleState(row)
		}
		holders = append(holders, fmt.Sprintf("%s / %s (%s)", m, title, state))
	}
	if len(holders) == 0 {
		return ""
	}
	slices.Sort(holders)
	return strings.Join(holders, ", ")
}

// FormatResumedAcceptWait explains what a refused task_review(accepted) is waiting for when
// supervision.resumed_at still holds. Returns "" while an agent is actively running so callers keep
// the standard in-progress refusal wording.
func FormatResumedAcceptWait(
	count int,
	agentAt func(i int) (machine, sessionID, title string, listed, unreachable, settled, activeWork bool, row proto.Session),
) string {
	return FormatResumedAcceptWaitWithState(count, func(i int) (string, string, string, bool, bool, bool, bool, string, proto.Session) {
		machine, sid, title, listed, unreachable, settled, activeWork, row := agentAt(i)
		return machine, sid, title, listed, unreachable, settled, activeWork, "", row
	})
}

// FormatResumedAcceptWaitWithState is FormatResumedAcceptWait with an optional per-agent state override.
func FormatResumedAcceptWaitWithState(
	count int,
	agentAt func(i int) (machine, sessionID, title string, listed, unreachable, settled, activeWork bool, stateOverride string, row proto.Session),
) string {
	unconfirmed := false
	for i := range count {
		_, _, _, listed, unreachable, _, activeWork, _, _ := agentAt(i)
		if listed && !unreachable && activeWork {
			return ""
		}
		if unreachable || !listed {
			unconfirmed = true
		}
	}
	holders := FormatSettleHoldersWithState(count, func(i int) (string, string, string, bool, bool, bool, string, proto.Session) {
		machine, sid, title, listed, unreachable, settled, _, override, row := agentAt(i)
		return machine, sid, title, listed, unreachable, settled, override, row
	})
	if holders != "" {
		if unconfirmed {
			return "waiting to confirm agent status; settle held by " + holders
		}
		return "all agents have stopped; waiting on settle held by " + holders
	}
	return "all agents have stopped; waiting for completion judgment on the latest round"
}

// SelectRepresentativeSession picks the most recently updated session from sessions, preferring
// sessions for which preferred returns true (for example, a live settled primary session over a
// proven-stopped spawned sub-agent).
func SelectRepresentativeSession(sessions []proto.Session, preferred func(proto.Session) bool) (proto.Session, bool) {
	var best proto.Session
	bestPref := false
	found := false
	for _, c := range sessions {
		pref := preferred == nil || preferred(c)
		if !found || (pref && !bestPref) || (pref == bestPref && c.UpdatedAt.After(best.UpdatedAt)) {
			best, bestPref, found = c, pref, true
		}
	}
	return best, found
}

// StaleUnknownSession identifies an indeterminate row with no sign of execution or pending
// interaction.
func StaleUnknownSession(c proto.Session) bool {
	return c.Status == proto.StatusUnknown && (c.State == "" || c.State == proto.StateUnknown) &&
		c.PaneID == "" && c.Host == "" && !c.Starting && c.PendingInteractions == 0 && !todoruntime.BackgroundRunning(c)
}

// TaskTurnAwaitingAnswer reports whether a turn stopped between tool output and the next model
// response, so earlier assistant words cannot finish that still-open exchange.
func TaskTurnAwaitingAnswer(items []proto.Item) bool {
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		switch it.Kind {
		case "turn_duration":
			return false
		case proto.KindText:
			return it.Role != "assistant"
		case proto.KindToolUse, proto.KindToolResult, proto.KindThinking:
			return true
		}
	}
	return false
}

// AllStoppedSince reports when c stopped with no observed activity or scheduled resumption.
// Offline rows require separate transcript proof (AllStoppedSinceProven) so unproven history or
// bare offline rows never suppress orphanSignal.
func AllStoppedSince(c proto.Session, now time.Time) (time.Time, bool) {
	return AllStoppedSinceProven(c, now, false)
}

// AllStoppedSinceProven is AllStoppedSince, allowing a ProvenStoppedRow when provenClosed confirms
// its transcript closed cleanly.
func AllStoppedSinceProven(c proto.Session, now time.Time, provenClosed bool) (time.Time, bool) {
	background := c.BackgroundWorking || c.BackgroundWaiting || todoruntime.BackgroundRunning(c)
	provenStopped := provenClosed && ProvenStoppedRow(c)
	if !provenStopped && (c.State != proto.StateIdle && c.State != proto.StateUnread && !(c.State == proto.StateWorking && background) ||
		c.Status != proto.StatusIdle && c.Status != proto.StatusDone) || c.Starting ||
		c.PendingInteractions > 0 || c.AwaitsReply || len(c.Queued) > 0 || c.Loop != nil ||
		c.TurnErrorResumes {
		return time.Time{}, false
	}
	since, waiting := AllStoppedBackground(c, now)
	if waiting {
		return time.Time{}, false
	}
	advance := func(at time.Time) {
		if at.After(since) {
			since = at
		}
	}
	advance(c.StateSince)
	if c.ActivityAt != nil {
		advance(*c.ActivityAt)
	}
	if w := c.Work; w != nil {
		if w.InteractionID != "" || !w.WakeAt.IsZero() && w.WakeAt.After(now) {
			return time.Time{}, false
		}
		advance(w.TurnAt)
		if !w.WakeAt.IsZero() {
			advance(w.WakeAt) // a missed wake must also be overdue for the full interval
		}
	}
	return since, !since.IsZero() && !since.After(now)
}

// AllStoppedBackground returns the latest observed background/session activity timestamp and
// whether a future wake or open interaction still holds c.
func AllStoppedBackground(c proto.Session, now time.Time) (latest time.Time, waiting bool) {
	latest = c.UpdatedAt
	advance := func(at time.Time) {
		if at.After(latest) {
			latest = at
		}
	}
	advance(c.StateSince)
	if c.Work != nil {
		advance(c.Work.TurnAt)
	}
	if c.ActivityAt != nil {
		advance(*c.ActivityAt)
	}
	for b := range c.BlockingBackground() {
		if b.Kind == "monitor" && b.ExpiresAt != nil && b.ExpiresAt.After(now) {
			return latest, true
		}
		advance(b.StartedAt)
	}
	for _, a := range c.Subagents {
		if a.Running {
			advance(a.StartedAt)
			advance(a.UpdatedAt)
		}
	}
	for _, w := range c.Workflows {
		if w.Running || w.Status == proto.WorkflowRunning {
			at := w.StartedAt
			if w.UpdatedAt.After(at) {
				at = w.UpdatedAt
			}
			for _, a := range w.Agents {
				if a.StartedAt.After(at) {
					at = a.StartedAt
				}
				if a.UpdatedAt.After(at) {
					at = a.UpdatedAt
				}
			}
			advance(at)
		}
	}
	if w := c.Work; w != nil && (w.InteractionID != "" || !w.WakeAt.IsZero() && w.WakeAt.After(now)) {
		return latest, true
	}
	return latest, false
}

// BackgroundLeftOver reports whether a finished turn left only shells that no longer hold up the
// task (#16418). Daemons never count as leftover shells.
func BackgroundLeftOver(c proto.Session, reportedDone bool, reportAt time.Time) bool {
	if c.State == proto.StateWorking && !c.BackgroundWorking {
		return false
	}
	if fleetstate.BackgroundStalledShellOnly(c) {
		return true
	}
	if !reportedDone || fleetstate.BackgroundIsWork(c) {
		return false
	}
	leftOver := false
	for b := range c.BlockingBackground() {
		if b.Kind != proto.BackgroundTaskKindShell {
			return false
		}
		if !reportAt.IsZero() && !b.StartedAt.IsZero() && b.StartedAt.After(reportAt) {
			return false
		}
		if !b.MovedFromForeground && !c.BackgroundWaiting && c.BackgroundStalledSince == 0 {
			return false
		}
		leftOver = true
	}
	return leftOver
}

// SupersededAgents identifies active links taken over by a later live link (#6483).
func SupersededAgents(
	agentCount int,
	agentAt func(i int) (machine, session string, active bool, linkedAt time.Time),
	sessions []proto.Session,
) map[[2]string]bool {
	listed := make(map[[2]string]proto.Session, len(sessions))
	for _, c := range sessions {
		listed[[2]string{c.MachineID, c.SessionID}] = c
	}
	var latest time.Time
	for i := range agentCount {
		machine, session, active, linkedAt := agentAt(i)
		if !active || !linkedAt.After(latest) {
			continue
		}
		c, ok := listed[[2]string{machine, session}]
		if ok && c.Status != proto.StatusOffline && c.State != proto.StateOffline && !StaleUnknownSession(c) {
			latest = linkedAt
		}
	}
	var gone map[[2]string]bool
	for i := range agentCount {
		machine, session, active, linkedAt := agentAt(i)
		if !active || !linkedAt.Before(latest) {
			continue
		}
		key := [2]string{machine, session}
		c, ok := listed[key]
		if !ok || c.Status == proto.StatusOffline || c.State == proto.StateOffline ||
			StaleUnknownSession(c) && !c.UpdatedAt.After(latest) {
			if gone == nil {
				gone = map[[2]string]bool{}
			}
			gone[key] = true
		}
	}
	return gone
}

// CurrentTaskAgents filters out superseded sessions listed in gone.
func CurrentTaskAgents(agents []proto.Session, gone map[[2]string]bool) []proto.Session {
	if len(gone) == 0 {
		return agents
	}
	out := make([]proto.Session, 0, len(agents))
	for _, c := range agents {
		if !gone[[2]string{c.MachineID, c.SessionID}] {
			out = append(out, c)
		}
	}
	return out
}

// SessionBlocksResumedRecovery reports whether a settled-looking session still has live input,
// pending interaction, rate-limit/usage-limit continuation, or a transient wake that must keep
// recovery from judging its round.
func SessionBlocksResumedRecovery(c proto.Session, pendingInput, limitWaiting, rateLimited, endHeld bool) bool {
	return c.Starting || len(c.Queued) > 0 || c.QueuedRelayed > 0 || pendingInput ||
		limitWaiting || rateLimited || endHeld ||
		c.Work != nil && c.Work.Phase == proto.WorkBlocked && (c.Work.InteractionID != "" || c.Work.On == proto.WaitTransient && !c.Work.WakeAt.IsZero())
}

// ConnectedTaskComponents builds connected task-ID groups across persisted worker links and
// supervisor session ownership without touching external IO.
func ConnectedTaskComponents(
	taskCount int,
	taskAt func(i int) (id string, open bool, supervisor string, agentCount int, agentAt func(j int) (machine, session, source, via string, active bool)),
) map[string][]string {
	openTasks := map[string]bool{}
	owners := map[string]string{}
	owner := func(ref, id string) {
		if previous, exists := owners[ref]; exists && previous != id {
			owners[ref] = ""
		} else {
			owners[ref] = id
		}
	}
	for i := range taskCount {
		id, open, _, agentCount, agentAt := taskAt(i)
		if !open {
			continue
		}
		openTasks[id] = true
		for j := range agentCount {
			machine, session, _, _, active := agentAt(j)
			if active {
				owner(machine+"/"+session, id)
				owner(session, id)
			}
		}
	}
	edges := map[string][]string{}
	link := func(child, parent string) {
		if !openTasks[parent] || child == parent {
			return
		}
		edges[child] = append(edges[child], parent)
		edges[parent] = append(edges[parent], child)
	}
	for i := range taskCount {
		id, open, supervisor, agentCount, agentAt := taskAt(i)
		if !open {
			continue
		}
		for j := range agentCount {
			_, _, source, via, active := agentAt(j)
			if active && source == "worker" && via != "" {
				link(id, via)
			}
		}
		if supervisor != "" {
			link(id, owners[supervisor])
		}
	}
	groups := map[string][]string{}
	seen := map[string]bool{}
	for root := range openTasks {
		if seen[root] {
			continue
		}
		seen[root] = true
		queue := []string{root}
		var group []string
		for len(queue) > 0 {
			id := queue[0]
			queue = queue[1:]
			group = append(group, id)
			for _, next := range edges[id] {
				if !seen[next] {
					seen[next] = true
					queue = append(queue, next)
				}
			}
		}
		for _, id := range group {
			groups[id] = group
		}
	}
	return groups
}

// TaskTurnSource classifies whether items belong to a side exchange rather than the task's own work.
func TaskTurnSource(
	supervisor string,
	items []proto.Item,
	ownInput func(proto.Item, *proto.MessageSource) bool,
) (from, source string) {
	for _, it := range items {
		if it.Kind != proto.KindText && it.Kind != proto.KindNotice {
			continue
		}
		if it.Role != "user" && !(it.Role == "system" && it.Kind == proto.KindNotice) {
			continue
		}
		if f := strings.TrimSpace(it.From); f != "" {
			from = f
			if f != "Persona" && (supervisor == "" || f != supervisor) {
				return f, "peer"
			}
		}
		if src := prompts.ItemSource(it); src != nil && src.Kind == proto.SourceConversation {
			if !ownInput(it, src) {
				return src.ConversationID, "side-conversation"
			}
		} else if src != nil && src.Kind == proto.SourceMeeting {
			return from, "meeting"
		}
		text := strings.TrimSpace(it.Text)
		if it.Role == "user" && it.Kind == proto.KindText && loopInspectionRequest.MatchString(text) {
			return from, "inspection"
		}
		if prompts.IsSideConversation(text) {
			return from, "side-conversation"
		}
		if strings.Contains(text, "<cross-session-message") || strings.Contains(text, "<teammate-message") {
			return from, "peer"
		}
		injected := it.Injected
		if injected == nil {
			injected = prompts.ParseInjected(text)
		}
		if injected != nil {
			if injected.Kind == proto.InjectedFollowup && prompts.ContinuesOwnWork(injected) {
				continue
			}
			return from, "injected"
		}
	}
	return from, ""
}

// FreshTaskDoneReport verifies that a side turn still submitted a fresh, successful, task-scoped
// report_to_supervisor(kind="done") matching the live progress record and current criteria.
func FreshTaskDoneReport(
	title, notes string,
	createdAt time.Time,
	reopenedAt *time.Time,
	supUpdatedAt time.Time,
	doneWhen []string,
	progressKind, progressText string,
	progressAt time.Time,
	items []proto.Item,
	since time.Time,
	reportArgs func(proto.Item) json.RawMessage,
) (text string, evidence []string, ok bool) {
	turnKnown := !since.IsZero()
	if createdAt.After(since) {
		since = createdAt
	}
	if reopenedAt != nil && reopenedAt.After(since) {
		since = *reopenedAt
	}
	if supUpdatedAt.After(since) {
		since = supUpdatedAt
	}
	for _, it := range items {
		if (it.Role == "user" || it.Wake || it.Task != nil) && (it.Kind == proto.KindText || it.Kind == proto.KindNotice) && !it.TS.IsZero() {
			turnKnown = true
			if it.TS.After(since) {
				since = it.TS
			}
		}
	}
	if !turnKnown || progressKind != "done" || progressAt.IsZero() || progressAt.Before(since) {
		return "", nil, false
	}
	criteria := append([]string{title, notes}, doneWhen...)
	for i, it := range items {
		if it.Kind != proto.KindToolUse || it.Role != "assistant" || it.ToolUseID == "" || it.TS.IsZero() || it.TS.Before(since) {
			continue
		}
		var report struct {
			Kind     string   `json:"kind"`
			Text     string   `json:"text"`
			Evidence []string `json:"evidence"`
		}
		if json.Unmarshal(reportArgs(it), &report) != nil || report.Kind != "done" || strings.TrimSpace(report.Text) == "" ||
			progressText != textfmt.Clip(textfmt.OneLine(textfmt.Clip(strings.TrimSpace(report.Text), 2000)), 200) {
			continue
		}
		related := false
		for _, e := range report.Evidence {
			for _, criterion := range criteria {
				if c := strings.TrimSpace(criterion); c != "" && strings.Contains(e, c) {
					related = true
				}
			}
		}
		if !related {
			continue
		}
		for _, result := range items[i+1:] {
			if result.Kind == proto.KindToolResult && result.ToolUseID == it.ToolUseID {
				if !result.IsError {
					return report.Text, report.Evidence, true
				}
				break
			}
		}
	}
	return "", nil, false
}

// AllStoppedSummary evaluates whether all members in members (and any runtime child sessions in
// sessions) have been stopped for at least after at now, returning sorted dedup key, detail lines,
// and elapsed minutes.
func AllStoppedSummary(
	members map[[2]string]proto.Session,
	sessions []proto.Session,
	now time.Time,
	after time.Duration,
	extraLine string,
	proven map[[2]string]bool,
) (key, detail string, minutes int, ok bool) {
	var keys, lines []string
	var latest time.Time
	for mkey, c := range members {
		since, stopped := AllStoppedSinceProven(c, now, proven[mkey])
		if !stopped {
			return "", "", 0, false
		}
		for _, child := range sessions {
			if child.MachineID != mkey[0] || child.ParentSessionID != mkey[1] && child.RootSessionID != mkey[1] {
				continue
			}
			if child.Starting || len(child.Queued) > 0 ||
				child.PendingInteractions > 0 || child.State == proto.StateNeedsYou || child.AwaitsReply ||
				child.Loop != nil || child.TurnErrorResumes || child.Work != nil &&
				(child.Work.InteractionID != "" || !child.Work.WakeAt.IsZero() && child.Work.WakeAt.After(now)) {
				return "", "", 0, false
			}
			if child.State == proto.StateWorking || child.Status == proto.StatusWorking ||
				child.BackgroundWorking || child.BackgroundWaiting || todoruntime.BackgroundRunning(child) {
				at, waiting := AllStoppedBackground(child, now)
				if waiting || at.IsZero() || now.Sub(at) < after {
					return "", "", 0, false
				}
				if at.After(since) {
					since = at
				}
			}
		}
		if since.After(latest) {
			latest = since
		}
		ref := mkey[0] + "/" + mkey[1]
		keys = append(keys, ref+"@"+since.UTC().Format(time.RFC3339Nano))
		last := cmp.Or(strings.TrimSpace(c.Activity), strings.TrimSpace(c.LastText), "No last statement recorded")
		if w := c.Work; w != nil && (w.Wait != "" || w.Line != "") {
			last = cmp.Or(strings.TrimSpace(w.Wait), strings.TrimSpace(w.Line))
			if w.On != "" {
				last = w.On + ": " + last
			}
		}
		lines = append(lines, ref+": "+textfmt.Clip(textfmt.OneLine(last), 600))
	}
	if len(keys) == 0 || now.Sub(latest) < after {
		return "", "", 0, false
	}
	slices.Sort(keys)
	slices.Sort(lines)
	if extraLine != "" {
		lines = append(lines, extraLine)
	}
	return strings.Join(keys, "|"), strings.Join(lines, "\n"), int(now.Sub(latest).Minutes()), true
}

// TurnOpenItemID returns the opening user item ID of a paged turn, or "" if absent.
func TurnOpenItemID(items []proto.Item) string {
	if len(items) == 0 || items[0].Role != "user" {
		return ""
	}
	return items[0].ID
}

// SameUnnamedTurn reports whether a newly named closed turn matches a prior unnamed ledger entry.
func SameUnnamedTurn(
	entryKey, entryState, entryMachine, entrySession, entryOpen string,
	entryRev int64,
	entrySeen time.Time,
	c proto.Session,
	items []proto.Item,
	endKey string,
	endAt time.Time,
) bool {
	if entryKey != "" || endKey == "" || entryState == "before" || entryMachine != c.MachineID || entrySession != c.SessionID {
		return false
	}
	if open := TurnOpenItemID(items); entryOpen != "" && open != "" {
		return entryOpen == open
	}
	if entryRev != 0 && entryRev == c.Rev {
		return true
	}
	began := endAt
	if len(items) > 0 && !items[0].TS.IsZero() {
		began = items[0].TS
	}
	return !began.IsZero() && !entrySeen.IsZero() && !began.After(entrySeen)
}

// TurnReceiptID computes the deterministic feed ID for a named turn receipt.
func TurnReceiptID(todo, machine, session, key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(todo + "\x00" + machine + "\x00" + session + "\x00" + key))
	return "feed_turn_" + hex.EncodeToString(sum[:10])
}

// TurnRetryBackoff returns the exponential backoff for the n-th failed recovery attempt.
func TurnRetryBackoff(n int, base, maxDelay time.Duration) time.Duration {
	if n <= 1 {
		return 0
	}
	d := base
	for i := 2; i < n && d < maxDelay; i++ {
		d *= 2
	}
	return min(d, maxDelay)
}

// JudgmentRetryDue reports whether a failed/outage turn judgment is due for retry at now.
func JudgmentRetryDue(retryAt, judgedAt time.Time, judgedErr string, judgeDown bool, recoveryInterval time.Duration, now time.Time) bool {
	if !retryAt.IsZero() {
		return !now.Before(retryAt)
	}
	return judgedErr != "" && judgeDown && !now.Before(judgedAt.Add(recoveryInterval))
}

// TurnSignalMatches reports whether a stored turn signal matches an incoming supervision signal,
// including legacy nanosecond-precision ordinary review keys.
func TurnSignalMatches(sigKind, sigKey, sigRecipient, gKind, gKey, gRecipient, gTo string) bool {
	if sigKind != gKind || sigRecipient != gRecipient {
		return false
	}
	if sigKey == gKey {
		return true
	}
	if gKind != "review" || gRecipient != "" || gTo != "" {
		return false
	}
	old, stored := sigKey, gKey
	if len(old) < len(stored) {
		old, stored = stored, old
	}
	raw, ok := strings.CutPrefix(old, "review@")
	if !ok {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, raw)
	return err == nil && "review@"+at.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano) == stored
}
