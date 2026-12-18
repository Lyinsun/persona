package node

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/screen"
)

// Switching the model of a running Claude Code session from the app (issue #2434): the model picker in the composer
// sends {"model": id} with session.modes, and the node types `/model <id>` into the agent's box like a person would,
// through the same guards as a message (sendsafe.go): a dialog with the keyboard or a draft in the box refuses the
// switch with nothing typed. The screen is read again afterwards, so a rejected or unknown model is reported instead
// of claimed.
//
// Side effect to know: recent Claude Code saves the model a typed `/model <id>` picks as the default for new sessions
// too ("Set model to `Opus 5.5` and saved as your default for new sessions", seen in local transcripts); there is no
// session-only form of the command, and the popover says so.
//
// Only Claude Code's TUI sessions here. A Codex thread on its app-server switches through thread/settings/update
// (codex_effort.go), a Codex in a pane on the terminal route through Codex's own /model with arguments
// (codex_terminal_modes.go), a headless Persona conversation in its own chip; every other agent has no command to type.

// modelCommand is the line typed into Claude Code to switch the session to model: an id from the agent's own list
// (aliases such as opus, a full id, a bracketed variant like opus[1m], a gateway's provider/model) or one the user
// typed, held to the rule every model is (proto.ValidModelID, #1644). An empty model would open the picker, a model
// with spaces or a leading dash would be more than one word, so none of them is built.
func modelCommand(model string) (string, error) {
	model = strings.TrimSpace(model)
	if !proto.ValidModelID(model) {
		return "", fmt.Errorf("invalid model %q", model)
	}
	return "/model " + model, nil
}

// modelOutcome reads what Claude Code printed after `/model <model>`: "Set model to …" is the change; a refusal is
// returned with its words; anything else (the command still in the box, a picker) is not claimed as done.
func modelOutcome(screen, model string) error {
	flat := strings.Join(strings.Fields(screen), " ")
	// Only what follows the command we typed counts: an earlier switch's line stays on screen.
	if i := strings.LastIndex(flat, "/model "+model); i >= 0 {
		flat = flat[i:]
	}
	if strings.Contains(flat, "Set model to") {
		return nil
	}
	for _, bad := range []string{"not found", "Invalid model", "invalid model", "Unknown model", "not available", "does not exist"} {
		if strings.Contains(flat, bad) {
			return fmt.Errorf("Claude Code 没接受这个模型（%s），请在终端里确认", model)
		}
	}
	return modelUnconfirmed{model}
}

// modelUnconfirmed is modelOutcome's answer when the screen shows neither the change nor a refusal.
type modelUnconfirmed struct{ model string }

func (e modelUnconfirmed) Error() string {
	return fmt.Sprintf("模型可能没切到 %s，请在终端里确认", e.model)
}

// modelLook is the pause between two looks at the screen after typing (a test shortens it).
var modelLook = 200 * time.Millisecond

// modelRecordMost is how much of the transcript past the typing is read for the switch's record: more than that
// written since and the record is not looked for any more.
const modelRecordMost = 4 << 20

// modelRecorded: Claude Code wrote this switch into the transcript at path since offset: the command with its
// argument, then its output line "Set model to …", which it writes when it runs the command, whatever the screen
// shows. read is false when the transcript could not be read (looked at again), or holds more than modelRecordMost
// since offset.
func modelRecorded(path string, offset int64, model string) (recorded, read bool) {
	if path == "" {
		return false, false
	}
	f, err := os.Open(path)
	if err != nil {
		return false, false
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return false, false
	}
	added, err := io.ReadAll(io.LimitReader(f, modelRecordMost+1))
	if err != nil || len(added) > modelRecordMost {
		return false, false
	}
	return modelRecordIn(added, model), true
}

// modelRecordIn: added, what a transcript got since a `/model <model>` was typed, records that command as carried
// out. The argument ties the record to this switch, and the output must be that command's own: the first one after
// it, before any other command (a refused switch followed by another the user typed is not this one made).
func modelRecordIn(added []byte, model string) bool {
	i := bytes.LastIndex(added, []byte("<command-args>"+model+"</command-args>"))
	if i < 0 {
		return false
	}
	rest := added[i+1:]
	out := bytes.Index(rest, []byte("<local-command-std"))
	if out < 0 {
		return false
	}
	if next := bytes.Index(rest, []byte("<command-name>")); next >= 0 && next < out {
		return false
	}
	return bytes.HasPrefix(rest[out:], []byte("<local-command-stdout>Set model to"))
}

// modelPicker: Claude Code's /model picker is on screen (the command was taken as a bare /model, or a pick is open).
func modelPicker(screen string) bool {
	return strings.Contains(screen, "Select model") || (strings.Contains(screen, "Enter to confirm") && strings.Contains(screen, "Esc to exit"))
}

// isActiveModelPicker strictly checks whether the live bottom dialog is Claude Code's bare
// /model picker ("Select model"), rejecting questions starting with "Select model ...", multi-select
// prompts, warnings, commands, or history prose so unrelated dialogs are never sent Esc.
func isActiveModelPicker(rawScreen string) bool {
	plain := screen.Plain(rawScreen)
	if !screen.Choosing(plain) {
		return false
	}
	if strings.TrimSpace(screen.DialogHead(plain)) != "Select model" {
		return false
	}
	d := screen.ParseDialog(plain)
	if d == nil || d.Command != "" || d.CommandCut || d.Warning != "" || d.Risk != "" ||
		d.Multi || d.Review || len(d.Steps) > 0 || d.Header != "" || d.Deadline != "" || len(d.Options) < 2 {
		return false
	}
	q := strings.TrimSpace(d.Question)
	if strings.ContainsAny(q, "?？") {
		return false
	}
	if q == "Select model" && strings.TrimSpace(d.Detail) == "" {
		return true
	}
	body := strings.ToLower(strings.Join(strings.Fields(d.Detail+" "+q), " "))
	return strings.Contains(body, "switch between claude models")
}

const switchModelYesPrefix = "yes, switch to"

// hasSwitchModelConfirmFooter checks that the live bottom rows of plain show a Claude Code
// "enter to confirm · esc to cancel" style footer (case-insensitive), without crossing into
// conversation history or Markdown blockquotes.
func hasSwitchModelConfirmFooter(plain string) bool {
	lines := strings.Split(strings.ReplaceAll(plain, "\r", ""), "\n")
	for i, seen := len(lines)-1, 0; i >= 0 && seen < 4; i-- {
		raw := lines[i]
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		seen++
		if strings.HasPrefix(t, "⏺") || strings.HasPrefix(t, "⎿") || strings.HasPrefix(t, "✻") {
			break
		}
		if strings.HasPrefix(t, ">") {
			continue
		}
		lower := strings.ToLower(t)
		if strings.Contains(lower, "enter to confirm") && strings.Contains(lower, "esc to cancel") {
			return true
		}
	}
	return false
}

func isSwitchModelCancelOption(o screen.Option) bool {
	if o.Kind != "" || strings.TrimSpace(o.Detail) != "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(o.Label)) {
	case "no, go back", "no, cancel", "cancel", "no":
		return true
	default:
		return false
	}
}

func hasSwitchModelYesPrefix(o screen.Option) (after string, ok bool) {
	if o.Kind != "" {
		return "", false
	}
	label := strings.TrimSpace(o.Label)
	lower := strings.ToLower(label)
	if lower == switchModelYesPrefix {
		return "", true
	}
	if strings.HasPrefix(lower, switchModelYesPrefix+" ") {
		return strings.TrimSpace(label[len(switchModelYesPrefix)+1:]), true
	}
	return "", false
}

func switchModelOptionMatchesTarget(o screen.Option, target string) bool {
	head, ok := hasSwitchModelYesPrefix(o)
	if !ok {
		return false
	}
	detail := strings.TrimSpace(o.Detail)
	if detail == "" {
		return head == target
	}
	// Wrapped onto detail line immediately after "Yes, switch to".
	if head == "" {
		return detail == target
	}
	// Hard-wrapped long model ID across narrow terminal rows: head has no whitespace,
	// and detail holds only the wrapped continuation chunks joined by single spaces.
	if strings.ContainsAny(head, " \t\r\n") || strings.ContainsAny(detail, "\r\n") {
		return false
	}
	parts := strings.Split(detail, " ")
	if len(parts) > 4 {
		return false
	}
	var b strings.Builder
	b.WriteString(head)
	for _, p := range parts {
		if p == "" {
			return false
		}
		b.WriteString(p)
	}
	return b.String() == target
}

// switchModelDetailValid checks that the dialog body matches Claude Code's cache-invalidation
// model-switch explanation, rejecting spoofed dialogs with arbitrary body prose.
func switchModelDetailValid(detail string) bool {
	flat := strings.ToLower(strings.Join(strings.Fields(detail), " "))
	if flat == "" {
		return false
	}
	return strings.Contains(flat, "cached") && strings.Contains(flat, "switching to ")
}

// hasTargetBoundary reports whether rest starts with target followed by end-of-string,
// whitespace, or sentence punctuation (comma/period) that itself ends the token.
// This rejects dotted model suffixes such as "opus.other" when target is "opus".
func hasTargetBoundary(rest, target string) bool {
	if !strings.HasPrefix(rest, target) {
		return false
	}
	after := rest[len(target):]
	if after == "" || after[0] == ' ' || after[0] == '\t' {
		return true
	}
	if (after[0] == '.' || after[0] == ',') && (len(after) == 1 || after[1] == ' ' || after[1] == '\t') {
		return true
	}
	return false
}

// switchModelDetailMentionsTarget cross-checks that the dialog body's "Switching to <target>"
// clause names the exact target model (supporting narrow-terminal hard line wraps).
func switchModelDetailMentionsTarget(detail, target string) bool {
	flat := strings.Join(strings.Fields(detail), " ")
	lower := strings.ToLower(flat)
	idx := strings.Index(lower, "switching to ")
	if idx < 0 {
		return false
	}
	rest := flat[idx+len("switching to "):]
	if hasTargetBoundary(rest, target) {
		return true
	}
	// Support narrow-terminal hard wrap inside a long model ID: join up to 4 adjacent tokens.
	tokens := strings.Fields(rest)
	var b strings.Builder
	for i := 0; i < len(tokens) && i < 4; i++ {
		tok := tokens[i]
		// Strip sentence-ending punctuation only at the end of a token, never inside a dotted model id.
		trimmed := tok
		if strings.HasSuffix(trimmed, ".") || strings.HasSuffix(trimmed, ",") {
			trimmed = trimmed[:len(trimmed)-1]
		}
		if b.String()+trimmed == target {
			return true
		}
		b.WriteString(tok)
		if b.String() == target {
			return true
		}
		if !strings.HasPrefix(target, b.String()) {
			break
		}
	}
	return false
}

// classifySwitchModelDialog inspects the active bottom dialog of rawScreen during an active
// session.modes /model <target> switch. Anything other than Claude Code's exact "Switch model?"
// cache-invalidation confirmation prompt returns (false, false, "") (fail-closed, never touched).
func classifySwitchModelDialog(rawScreen, targetModel string) (isSwitchDialog, matched bool, rev string) {
	target := strings.TrimSpace(targetModel)
	if target == "" || !proto.ValidModelID(target) {
		return false, false, ""
	}
	plain := screen.Plain(rawScreen)
	if !screen.Choosing(plain) || !hasSwitchModelConfirmFooter(plain) {
		return false, false, ""
	}
	d := screen.ParseDialog(plain)
	if d == nil {
		return false, false, ""
	}
	if d.Command != "" || d.CommandCut || d.Warning != "" || d.Risk != "" ||
		d.Multi || d.Review || len(d.Steps) > 0 || d.Header != "" || d.Deadline != "" {
		return false, false, ""
	}
	if strings.TrimSpace(d.Question) != "Switch model?" {
		return false, false, ""
	}
	if !switchModelDetailValid(d.Detail) {
		return false, false, ""
	}
	if len(d.Options) != 2 || d.Options[0].Key != "1" || d.Options[1].Key != "2" {
		return false, false, ""
	}
	if !isSwitchModelCancelOption(d.Options[1]) {
		return false, false, ""
	}
	if _, ok := hasSwitchModelYesPrefix(d.Options[0]); !ok {
		return false, false, ""
	}
	if d.Cursor == "1" && switchModelOptionMatchesTarget(d.Options[0], target) && switchModelDetailMentionsTarget(d.Detail, target) {
		return true, true, d.Rev
	}
	return true, false, d.Rev
}

// setModelScreenBaseline captures whether an unconfirmed "/model <model>" command was already
// visible on screen before pressing Enter on "Switch model?".
type setModelScreenBaseline struct {
	hadVisibleCmd    bool
	afterCmdSetCount int
}

func snapshotSetModelScreen(rawScreen, model string) setModelScreenBaseline {
	plain := screen.Plain(rawScreen)
	flat := strings.Join(strings.Fields(plain), " ")
	if i := strings.LastIndex(flat, "/model "+model); i >= 0 {
		return setModelScreenBaseline{
			hadVisibleCmd:    true,
			afterCmdSetCount: strings.Count(flat[i:], "Set model to"),
		}
	}
	return setModelScreenBaseline{}
}

// modelOutcomeAfterConfirm checks whether rawScreen proves that model took effect after an
// auto-confirmed "Switch model?" dialog. Only a new "Set model to" anchored after a "/model <model>"
// command that was already visible with zero "Set model to" lines before Enter counts from the screen;
// if the command was not visibly anchored before Enter (or already had a historical confirmation),
// screen text fails closed as unconfirmed so callers rely on transcript incremental records (modelRecorded).
func modelOutcomeAfterConfirm(rawScreen, model string, base setModelScreenBaseline) error {
	plain := screen.Plain(rawScreen)
	flat := strings.Join(strings.Fields(plain), " ")
	cmdIdx := strings.LastIndex(flat, "/model "+model)
	scope := flat
	if cmdIdx >= 0 {
		scope = flat[cmdIdx:]
	}
	for _, bad := range []string{"not found", "Invalid model", "invalid model", "Unknown model", "not available", "does not exist"} {
		if strings.Contains(scope, bad) {
			return fmt.Errorf("Claude Code 没接受这个模型（%s），请在终端里确认", model)
		}
	}
	if base.hadVisibleCmd && base.afterCmdSetCount == 0 && cmdIdx >= 0 && strings.Contains(scope, "Set model to") {
		return nil
	}
	return modelUnconfirmed{model}
}

// modelRefusalOnly reports an explicit Claude Code model refusal from rawScreen, never claiming success.
func modelRefusalOnly(rawScreen, model string) error {
	err := modelOutcome(screen.Plain(rawScreen), model)
	if err == nil || errors.As(err, &modelUnconfirmed{}) {
		return nil
	}
	return err
}

// verifySwitchModelReady re-checks pane identity, idle agent state, and live screen revision
// immediately before sending Enter to narrow the TOCTOU window as tightly as the host protocol
// allows (herdr/orca/tmux expose separate read and send-keys calls with no server-side CAS).
func (n *Node) verifySwitchModelReady(ctx context.Context, id, pane, model, expectedRev string) (verified bool, err error) {
	curPane, err := n.paneFor(ctx, id)
	if err != nil {
		return false, err
	}
	if curPane != pane {
		return false, nil
	}
	if a, ok := n.agent(id); ok {
		if (a.Agent != "" && a.Agent != "claude") || a.AgentStatus == proto.StatusWorking || a.AgentStatus == proto.StatusBlocked {
			return false, nil
		}
	}
	if c, ok := n.outsideClaude(id); ok && (c.Status == "busy" || c.Status == "waiting") {
		return false, nil
	}
	fresh, err := n.readPane(ctx, pane, "visible", 60)
	if err != nil {
		return false, err
	}
	isDialog, matched, rev := classifySwitchModelDialog(fresh, model)
	return isDialog && matched && rev != "" && rev == expectedRev, nil
}

// confirmSwitchModelEnter serializes against remote terminal input/control via the per-pane
// input lock, refuses auto-confirm when remote terminal control is active or remote terminal input
// arrived during this switch, re-verifies pane/agent/screen revision, performs a final atomic n.mu
// commit check against acquireRemoteControlForInput, and writes Enter under the per-pane lock.
func (n *Node) confirmSwitchModelEnter(ctx context.Context, id, pane, model, expectedRev string, startTermInputSeq uint64) (sent, remoteBlocked, verifyChanged bool, err error) {
	unlock := n.lockPaneInput(pane)
	defer unlock()
	if n.hasRemoteControlOrInput(id, pane, startTermInputSeq) {
		return false, true, false, nil
	}
	okReady, verr := n.verifySwitchModelReady(ctx, id, pane, model, expectedRev)
	if verr != nil {
		return false, false, false, verr
	}
	if !okReady {
		return false, false, true, nil
	}
	// Final atomic commit gate under n.mu after readPane: any remote input registered while
	// verifySwitchModelReady read the screen aborts Enter before writing.
	if n.hasRemoteControlOrInput(id, pane, startTermInputSeq) {
		return false, true, false, nil
	}
	if err := n.sendKeys(ctx, pane, "enter"); err != nil {
		return true, false, false, err
	}
	return true, false, false, nil
}

// cancelSwitchModelDialog uses a bounded cleanup context to re-read the live pane, send Esc
// only if the active dialog is still Claude Code's "Switch model?" prompt (and no remote
// terminal control is active or remote input occurred during this switch), and verify by
// re-reading that the dialog actually closed. It never claims closure unless verified.
func (n *Node) cancelSwitchModelDialog(id, pane, model string, startTermInputSeq uint64) (closed bool, note string) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	unlock := n.lockPaneInput(pane)
	if n.hasRemoteControlOrInput(id, pane, startTermInputSeq) {
		unlock()
		return false, "本次切换期间存在远程终端控制或输入，未发送取消按键，请在终端里处理"
	}
	curPane, err := n.paneFor(cleanupCtx, id)
	if err != nil || curPane != pane {
		unlock()
		return false, "无法确认终端会话状态，弹窗可能仍处于打开状态，请在终端里确认"
	}
	fresh, err := n.readPane(cleanupCtx, pane, "visible", 60)
	if err != nil {
		unlock()
		return false, "无法读取终端屏幕，弹窗状态未知，请在终端里确认"
	}
	isDialog, _, _ := classifySwitchModelDialog(fresh, model)
	if !isDialog {
		unlock()
		if !screen.Choosing(screen.Plain(fresh)) {
			return true, ""
		}
		return false, "终端当前为其他对话框，未发送取消按键，请在终端里处理"
	}
	if n.hasRemoteControlOrInput(id, pane, startTermInputSeq) {
		unlock()
		return false, "本次切换期间存在远程终端控制或输入，未发送取消按键，请在终端里处理"
	}
	if err := n.sendKeys(cleanupCtx, pane, "esc"); err != nil {
		unlock()
		return false, fmt.Sprintf("发送取消按键失败（%v），弹窗可能仍处于打开状态，请在终端里确认", err)
	}
	unlock()
	for range 5 {
		if !sleepCtx(cleanupCtx, modelLook) {
			break
		}
		after, err := n.readPane(cleanupCtx, pane, "visible", 60)
		if err != nil {
			continue
		}
		if !screen.Choosing(screen.Plain(after)) {
			return true, ""
		}
	}
	return false, "已尝试发送 Esc 但未能确认弹窗关闭，请在终端里处理"
}

// cancelActiveModelPicker applies the same per-pane serialization, remote terminal control
// and input epoch commit gate, and pre-Esc screen re-verification as cancelSwitchModelDialog before pressing Esc.
func (n *Node) cancelActiveModelPicker(id, pane string, startTermInputSeq uint64) (closed bool, note string) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	unlock := n.lockPaneInput(pane)
	if n.hasRemoteControlOrInput(id, pane, startTermInputSeq) {
		unlock()
		return false, "本次切换期间存在远程终端控制或输入，未发送取消按键，请在终端里处理"
	}
	curPane, err := n.paneFor(cleanupCtx, id)
	if err != nil || curPane != pane {
		unlock()
		return false, "无法确认终端会话状态，未发送取消按键，请在终端里处理"
	}
	fresh, err := n.readPane(cleanupCtx, pane, "visible", 60)
	if err != nil {
		unlock()
		return false, "无法读取终端屏幕，未发送取消按键，请在终端里处理"
	}
	if !isActiveModelPicker(fresh) {
		unlock()
		if !screen.Choosing(screen.Plain(fresh)) {
			return true, ""
		}
		return false, "终端当前已切换为其他对话框，未发送取消按键，请在终端里处理"
	}
	if n.hasRemoteControlOrInput(id, pane, startTermInputSeq) {
		unlock()
		return false, "本次切换期间存在远程终端控制或输入，未发送取消按键，请在终端里处理"
	}
	if err := n.sendKeys(cleanupCtx, pane, "esc"); err != nil {
		unlock()
		return false, fmt.Sprintf("发送取消按键失败（%v），请在终端里处理", err)
	}
	unlock()
	for range 5 {
		if !sleepCtx(cleanupCtx, modelLook) {
			break
		}
		after, err := n.readPane(cleanupCtx, pane, "visible", 60)
		if err != nil {
			continue
		}
		if !screen.Choosing(screen.Plain(after)) {
			return true, ""
		}
	}
	return false, "已尝试发送 Esc 但未能确认关闭，请在终端里处理"
}

// pendingModel is a model the app switched to and the transcript has not shown yet.
type pendingModel struct {
	Model string
	// From is the model the transcript showed when it was switched: while it still shows that one, no reply has been
	// written since, so the app's pick stands.
	From string
	At   time.Time
}

// pendingModelTTL bounds how long a pick stands in for the transcript (a switch followed by no reply at all).
const pendingModelTTL = time.Hour

// awaitedModel is a switch typed into Claude Code that the wait after typing did not confirm. Claude Code can take
// longer than that wait to run a typed command (twelve seconds were seen on a long session, #10810): the switch is
// reported as unconfirmed, as before, and when Claude Code's own record of it shows in the transcript it is noted as
// the pick it is, so the app shows the model the session really runs.
type awaitedModel struct {
	Model, From string
	Path        string // the transcript
	Offset      int64  // where it ended when the command was typed: only what follows is this command's record
	Checked     int64  // its size at the last look: looked at again only once it grew
	At          time.Time
}

// awaitedModelTTL is how long a typed switch is still looked for.
const awaitedModelTTL = 5 * time.Minute

func (n *Node) awaitModel(id string, a awaitedModel) {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.modes[id]
	m.Awaited = &a
	n.modes[id] = m
}

// takeAwaitedModel notes an awaited switch as made once Claude Code recorded it, and lets go of one too old.
func (n *Node) takeAwaitedModel(id string) {
	n.mu.Lock()
	a := n.modes[id].Awaited
	n.mu.Unlock()
	if a == nil {
		return
	}
	recorded, size := false, a.Checked
	expired := time.Since(a.At) > awaitedModelTTL
	if !expired {
		st, err := os.Stat(a.Path)
		if err != nil || st.Size() == a.Checked {
			return
		}
		read := false
		if recorded, read = modelRecorded(a.Path, a.Offset, a.Model); !read {
			if st.Size()-a.Offset <= modelRecordMost {
				return // not read this time: looked at again
			}
			expired = true // too much written since: its record is not looked for any more
		}
		size = st.Size()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.modes[id]
	if m.Awaited != a { // another switch since
		return
	}
	switch {
	case recorded:
		m.Awaited, m.Model = nil, &pendingModel{Model: a.Model, From: a.From, At: time.Now()}
	case expired:
		m.Awaited = nil
	default:
		next := *a
		next.Checked = size
		m.Awaited = &next
	}
	n.modes[id] = m
}

// shownModel is the model the session list shows: the app's pick while the transcript has not moved on from the model
// it had at the switch.
func (n *Node) shownModel(id, fromTranscript string) string {
	n.takeAwaitedModel(id)
	n.mu.Lock()
	m, ok := n.modes[id]
	n.mu.Unlock()
	if !ok || m.Model == nil {
		return fromTranscript
	}
	if fromTranscript != m.Model.From || time.Since(m.Model.At) > pendingModelTTL {
		return fromTranscript
	}
	if n.metaOf(id).modelAt.After(m.Model.At) {
		return fromTranscript
	}
	return m.Model.Model
}

// transcriptModel is the model the session's transcript last shows, "" when there is none.
func (n *Node) transcriptModel(id string) string {
	p := n.transcriptPath(id)
	if p == "" {
		return ""
	}
	st, err := os.Stat(p)
	if err != nil {
		return ""
	}
	return n.meta(p, st).model
}

// pickedModel is the model last picked in the app for session id while this node runs (model_switch.go's /model, a
// launcher switch's model; ranExecution brings a session back on it too), "" when none was.
func (n *Node) pickedModel(id string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if m, ok := n.modes[id]; ok && m.Model != nil {
		return m.Model.Model
	}
	return ""
}

func (n *Node) noteModel(id, model, from string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.modes[id]
	m.Model, m.Awaited = &pendingModel{Model: model, From: from, At: time.Now()}, nil
	n.modes[id] = m
}

// setModel switches a running Claude Code session to model.
func (n *Node) setModel(ctx context.Context, id, model string) error {
	if err := n.awaitStateLoaded(ctx); err != nil {
		return err
	}
	if isGuest, _, _, _, _ := n.guestSessionInfo(id, ""); isGuest {
		return fmt.Errorf("guest sessions cannot switch models")
	}
	if n.state != nil {
		if st, ok := n.state.get(id); ok && strings.TrimSpace(model) != "" {
			// A tier alias on a gateway provider is its model for that tier (#10365); one it names none for is left out as a
			// start leaves out its --model: `/model default` puts the session back on the provider's default, and no alias
			// reaches the gateway as a model's name.
			model = cmp.Or(n.claudeModelArg(st.Launcher, strings.TrimSpace(model)), "default")
		}
	}
	cmd, err := modelCommand(model)
	if err != nil {
		return err
	}
	model = strings.TrimSpace(model)
	if n.isAssistantSession(id) {
		return fmt.Errorf("Persona 对话的模型在对话上方的芯片里换")
	}
	if n.externalCodex(id) || n.codexPath(id) != "" || n.traexPath(id) != "" {
		return fmt.Errorf("Codex / TRAE CLI 的会话不支持在手机上切换模型")
	}
	if err := n.switchingRefusal(id); err != nil { // a launcher switch, maybe on the last connection's Node
		return err
	}
	// Outside / Claude Desktop sessions without a terminal pane switch session-only model via Persona's Claude plugin.
	if handled, err := n.ccPluginSetSettings(ctx, id, model, ""); handled {
		if err != nil {
			return err
		}
		n.noteModel(id, model, n.transcriptModel(id))
		n.notifySessions()
		return nil
	}
	// One at a time with the messages: a send in flight is typing into the same box.
	defer n.typing.lock(id)()
	pane, err := n.paneFor(ctx, id)
	if err != nil {
		return n.noPaneForModes(id)
	}
	if a, ok := n.agent(id); ok {
		if a.Agent != "" && a.Agent != "claude" {
			return fmt.Errorf("这个 Agent 不支持在手机上切换模型")
		}
		if a.AgentStatus == proto.StatusWorking || a.AgentStatus == proto.StatusBlocked {
			return fmt.Errorf("Agent 正在工作，这一轮结束后再切换模型")
		}
	}
	if c, ok := n.outsideClaude(id); ok && (c.Status == "busy" || c.Status == "waiting") {
		return fmt.Errorf("Agent 正在工作，这一轮结束后再切换模型")
	}
	autoConfirm := n.autoConfirmModelSwitch.Load()
	startTermInputSeq := n.remoteTerminalInputEpoch(id, pane)
	// The same checks as a message: a dialog with the keyboard or a draft in the box refuses, nothing typed. On a
	// plain screen (Orca) text in the box is probed: Claude's grey suggestion lets the command in (#17042, #19340).
	if err := n.checkPaneFor(ctx, pane, "claude", sendOpts{}); err != nil {
		return err
	}
	// The transcript as it is now: its model, and where it ends. What Claude Code writes after this is its record of
	// the command typed below.
	record, from, recordFrom := n.transcriptPath(id), "", int64(0)
	if st, err := os.Stat(record); record != "" && err == nil {
		from, recordFrom = n.meta(record, st).model, st.Size()
	} else {
		record = ""
	}
	var promptErr error
	if autoConfirm {
		unlock := n.lockPaneInput(pane)
		promptErr = n.prompt(ctx, pane, cmd)
		unlock()
	} else {
		promptErr = n.prompt(ctx, pane, cmd)
	}
	if promptErr != nil {
		if r := deliveryRefusal(promptErr); r != nil {
			return r
		}
		return uncertain(promptErr)
	}
	n.typing.typed(pane, cmd)
	var last string
	recorded, confirmed := false, false
	autoConfirmed := false
	sawSwitchDialog := false
	var beforeSnap setModelScreenBaseline
	const (
		initialModelPolls = 15
		confirmModelPolls = 15
	)
poll:
	for remaining := initialModelPolls; remaining > 0; remaining-- {
		if ctx.Err() != nil {
			break
		}
		if !sleepCtx(ctx, modelLook) {
			break
		}
		if recorded, _ = modelRecorded(record, recordFrom, model); recorded {
			break // Claude Code's own word, whatever the screen shows by now
		}
		s, err := n.readPane(ctx, pane, "visible", 60)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			continue
		}
		last = s
		if autoConfirm {
			if isSwitchDialog, matched, rev := classifySwitchModelDialog(s, model); isSwitchDialog {
				sawSwitchDialog = true
				if matched {
					if !autoConfirmed {
						beforeSnap = snapshotSetModelScreen(s, model)
						sent, remoteBlocked, verifyChanged, cerr := n.confirmSwitchModelEnter(ctx, id, pane, model, rev, startTermInputSeq)
						if remoteBlocked {
							return fmt.Errorf("会话终端正处于远程控制中，已跳过自动确认模型切换（%s），请在终端里处理", model)
						}
						if verifyChanged {
							// Screen, cursor, pane, or agent state changed before Enter: fail closed.
							continue
						}
						if cerr != nil {
							if ctx.Err() != nil {
								break poll
							}
							if !sent {
								// Pre-Enter verification read failed before any key was written; retry within poll budget.
								continue
							}
							if recorded, _ = modelRecorded(record, recordFrom, model); recorded {
								break poll
							}
							closed, note := n.cancelSwitchModelDialog(id, pane, model, startTermInputSeq)
							if closed {
								return fmt.Errorf("自动确认模型切换发送按键结果不确定（%s）：%v；弹窗已确认关闭，请在终端里核对当前模型", model, cerr)
							}
							return fmt.Errorf("自动确认模型切换发送按键结果不确定（%s）：%v；%s", model, cerr, note)
						}
						n.logf("session %s: auto-confirmed Switch model? dialog for %s", id, model)
						autoConfirmed = true
						remaining = confirmModelPolls + 1
					}
					continue
				}
				if !autoConfirmed {
					closed, note := n.cancelSwitchModelDialog(id, pane, model, startTermInputSeq)
					if closed {
						return fmt.Errorf("模型切换确认框目标不匹配（期望 %s），已取消", model)
					}
					return fmt.Errorf("模型切换确认框目标不匹配（期望 %s），%s", model, note)
				}
				continue
			}
			if screen.Choosing(screen.Plain(s)) {
				// Only cancel a live /model picker in the active bottom area; never send Esc to
				// unrelated permission/command/trust dialogs or a remotely controlled terminal.
				if isActiveModelPicker(s) {
					closed, note := n.cancelActiveModelPicker(id, pane, startTermInputSeq)
					if closed {
						return fmt.Errorf("Claude Code 打开了模型选择器而没有直接切换，已取消")
					}
					return fmt.Errorf("Claude Code 打开了模型选择器而没有直接切换，%s", note)
				}
				continue
			}
		} else if modelPicker(s) { // taken as a bare /model: leave it as we found it
			_ = n.sendKeys(ctx, pane, "esc")
			return fmt.Errorf("Claude Code 打开了模型选择器而没有直接切换，已取消")
		}
		if autoConfirmed {
			if modelOutcomeAfterConfirm(s, model, beforeSnap) == nil {
				confirmed = true
				break
			}
			continue
		}
		if autoConfirm && sawSwitchDialog {
			// Once Switch model? was observed without us pressing Enter, never fall back to
			// loose screen-wide modelOutcome (the dialog may have been canceled, exposing stale history);
			// only transcript incremental evidence (modelRecorded above) may confirm success.
			continue
		}
		if modelOutcome(s, model) == nil {
			confirmed = true
			break
		}
	}
	if !recorded && !confirmed && ctx.Err() != nil {
		if recorded, _ = modelRecorded(record, recordFrom, model); !recorded {
			canceledDialog := false
			var cleanupNote string
			if autoConfirm && sawSwitchDialog {
				canceledDialog, cleanupNote = n.cancelSwitchModelDialog(id, pane, model, startTermInputSeq)
			}
			if !canceledDialog && record != "" {
				// Typed, and Claude Code may yet run it: its record, when it comes, is taken up (takeAwaitedModel).
				n.awaitModel(id, awaitedModel{Model: model, From: from, Path: record, Offset: recordFrom, Checked: recordFrom, At: time.Now()})
			}
			if !canceledDialog && cleanupNote != "" {
				return fmt.Errorf("%w（%s）", ctx.Err(), cleanupNote)
			}
			return ctx.Err()
		}
	}
	if !recorded && !confirmed {
		if autoConfirm {
			if sawSwitchDialog {
				timeoutPrefix := "自动确认模型切换超时"
				if !autoConfirmed {
					timeoutPrefix = "模型切换确认前复核超时"
				}
				if fresh, err := n.readPane(ctx, pane, "visible", 60); err == nil {
					last = fresh
					if isSwitchDialog, _, _ := classifySwitchModelDialog(fresh, model); isSwitchDialog {
						closed, note := n.cancelSwitchModelDialog(id, pane, model, startTermInputSeq)
						if closed {
							return fmt.Errorf("%s（%s），已取消弹窗，请在终端里确认", timeoutPrefix, model)
						}
						return fmt.Errorf("%s（%s），%s", timeoutPrefix, model, note)
					}
				} else {
					closed, note := n.cancelSwitchModelDialog(id, pane, model, startTermInputSeq)
					if closed {
						return fmt.Errorf("%s（%s），已取消弹窗，请在终端里确认", timeoutPrefix, model)
					}
					return fmt.Errorf("%s（%s），%s", timeoutPrefix, model, note)
				}
			}
			if screen.Choosing(screen.Plain(last)) {
				return modelUnconfirmed{model}
			}
			if autoConfirmed {
				if err := modelOutcomeAfterConfirm(last, model, beforeSnap); err != nil {
					if errors.As(err, &modelUnconfirmed{}) && record != "" {
						n.awaitModel(id, awaitedModel{Model: model, From: from, Path: record, Offset: recordFrom, Checked: recordFrom, At: time.Now()})
					}
					return err
				}
				confirmed = true
			} else if sawSwitchDialog {
				// Saw Switch model?, never sent Enter, and dialog later disappeared without transcript proof:
				// never fall back to loose screen-wide modelOutcome.
				if err := modelRefusalOnly(last, model); err != nil {
					return err
				}
				if record != "" {
					n.awaitModel(id, awaitedModel{Model: model, From: from, Path: record, Offset: recordFrom, Checked: recordFrom, At: time.Now()})
				}
				return modelUnconfirmed{model}
			}
		}
		if !confirmed {
			if err := modelOutcome(last, model); err != nil {
				if errors.As(err, &modelUnconfirmed{}) && record != "" {
					// Typed, and Claude Code may yet run it: its record, when it comes, is taken up (takeAwaitedModel).
					n.awaitModel(id, awaitedModel{Model: model, From: from, Path: record, Offset: recordFrom, Checked: recordFrom, At: time.Now()})
				}
				return err
			}
		}
	}
	n.noteModel(id, model, from)
	n.notifySessions()
	return nil
}

// setModelAndModes applies a request of session.modes: the model first (the efforts a model takes depend on it),
// then the mode and effort.
func (n *Node) setModelAndModes(ctx context.Context, id, model, mode, effort string, queueEffort bool) (pending, changed bool, applied string, err error) {
	if err := n.awaitStateLoaded(ctx); err != nil {
		return false, false, "", err
	}
	isGuest, _, _, _, _ := n.guestSessionInfo(id, "")
	if isGuest && strings.TrimSpace(model) != "" {
		return false, false, "", fmt.Errorf("guest sessions cannot switch models")
	}
	if !n.isAssistantSession(id) && !isGuest {
		if c, t, ok := n.codexEffortThread(id); ok {
			if err := n.switchingRefusal(id); err != nil {
				return false, false, "", err
			}
			if mode != "" {
				return false, false, "", refusal(proto.CodeModesUnsupported, "Codex 的会话在手机上只能改思考强度和模型，权限模式要在电脑上改", map[string]any{"delivered": "none"})
			}
			if err := n.setCodexSettings(ctx, id, c, t, model, effort); err != nil {
				return false, false, "", err
			}
			return false, strings.TrimSpace(model) != "" || strings.TrimSpace(effort) != "", "", nil
		}
		if src, found := n.codexSource(id); found && codexDesktopChat(src) {
			if err := n.switchingRefusal(id); err != nil {
				return false, false, "", err
			}
			if err := n.codexDesktopModes(ctx, id, src, model, mode, effort); err != nil {
				return false, false, "", err
			}
			return false, strings.TrimSpace(model) != "" || strings.TrimSpace(effort) != "", "", nil
		}
		// A Codex in a pane on the terminal route: Codex's own /model, typed into its box (codex_terminal_modes.go).
		if t, why, ok := n.codexOnTerminalCtx(ctx, id, true); ok {
			if err := n.switchingRefusal(id); err != nil {
				return false, false, "", err
			}
			if mode != "" {
				return false, false, "", refusal(proto.CodeModesUnsupported, "Codex 的会话在手机上只能改思考强度和模型，权限模式要在电脑上改", map[string]any{"delivered": "none"})
			}
			if strings.TrimSpace(model) == "" && strings.TrimSpace(effort) == "" {
				return false, false, "", nil
			}
			if why != nil {
				return false, false, "", why
			}
			changed, err := n.setCodexTerminalSettings(ctx, id, t, model, effort)
			return false, changed, "", err
		}
		if mode == "" && (model != "" || effort != "") {
			m := strings.TrimSpace(model)
			if m != "" {
				if n.state != nil {
					if st, ok := n.state.get(id); ok {
						m = cmp.Or(n.claudeModelArg(st.Launcher, m), "default")
					}
				}
				if _, err := modelCommand(m); err != nil {
					return false, false, "", err
				}
			}
			if err := validModes("", effort); err != nil {
				return false, false, "", err
			}
			if err := n.switchingRefusal(id); err != nil {
				return false, false, "", err
			}
			if handled, err := n.ccPluginSetSettings(ctx, id, m, effort); handled {
				if err != nil {
					return false, false, "", err
				}
				if m != "" {
					n.noteModel(id, m, n.transcriptModel(id))
				}
				if effort != "" {
					n.noteModes(id, "", effort)
				}
				n.notifySessions()
				return false, true, "", nil
			}
		}
	}
	if model != "" {
		if err := n.setModel(ctx, id, model); err != nil {
			return false, false, "", err
		}
		changed = true
	}
	if mode == "" && effort == "" {
		return false, changed, "", nil
	}
	var pendingPtr *bool
	if queueEffort {
		pendingPtr = &pending
	}
	var modesChanged bool
	err = n.updateModes(ctx, id, mode, effort, pendingPtr, &modesChanged, &applied)
	if err != nil && changed {
		return pending, true, applied, partialModesErr(err)
	}
	return pending, changed || modesChanged, applied, err
}
