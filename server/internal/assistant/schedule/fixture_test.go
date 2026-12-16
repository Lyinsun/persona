package schedule

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

// The root's test helpers the moved tests use (#23799). The root keeps its own copies for its integration tests.

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// turnDurationItem is the item the transcript reader makes of Claude Code's system/turn_duration line: the turn it closes ended.
func turnDurationItem() proto.Item {
	return proto.Item{Role: "system", Kind: "turn_duration",
		TurnDuration: &proto.TurnDuration{DurationMS: 4100, Source: "claude_turn_duration", ParentUUID: "p1"}}
}

// hubRunPrompt is a recurring task's run prompt as the hub sends it (runTask): the task_run template with the run's key
// and the task's saved state, under the message source the hub writes in front of it (Service.call).
func hubRunPrompt(key, state string) string {
	task := Task{ID: "patrol", Title: "Patrol", Prompt: "Report only new issues", Repeat: RepeatInterval, EveryMinutes: 30}
	if state != "" {
		task.StateNote = &TaskStateNote{Text: state, Revision: 1}
	}
	task.StateRunKey = key
	at := time.Date(2026, 11, 16, 8, 0, 0, 0, time.UTC)
	return prompts.MessageSourceText(TaskPrompt(task, at, at, time.UTC, false, false, true), TaskMessageSource(task))
}

// runLineOf is the line of a run's prompt that hands out its key, as someone copying it would take it.
func runLineOf(prompt string) string {
	for line := range strings.SplitSeq(prompt, "\n") {
		if strings.Contains(line, "run_key ") {
			return line
		}
	}
	return ""
}

// typedRunKey is the marker's words around key, typed by hand (#9043's reproduction).
func typedRunKey(key string) string {
	return "call schedule_state_set with run_key " + key + " and text set to the updated state"
}

// typedRunKeyLegacy is the previous marker wording, kept for rolling-upgrade parsing cases (#33593).
func typedRunKeyLegacy(key string) string {
	return "call schedule_state_set with run_key " + key + " and the updated state text"
}

// runChat is a conversation's transcript as Claude Code (codex false) or Codex writes it, paged by the real
// transcript.File as the node pages it for the run key checks (taskStateItems).
type runChat struct {
	codex bool
	lines []string
}

func newRunChat(codex bool) *runChat {
	c := &runChat{codex: codex}
	if codex {
		c.lines = append(c.lines, `{"timestamp":"2026-11-16T08:00:00.000Z","ordinal":0,"type":"session_meta","payload":{"session_id":"01a1","id":"01a1","cwd":"/r/fake","originator":"traex-tui","cli_version":"0.210.1"}}`)
	}
	return c
}

func (c *runChat) quote(text string) string {
	b, _ := json.Marshal(text)
	return string(b)
}

// user is a message that opens a turn, with the node's live snapshot in front of it as a block of its own when snapshot.
func (c *runChat) user(text string, snapshot bool) {
	n := len(c.lines) + 1
	var blocks []string
	if snapshot {
		blocks = append(blocks, "<persona-context>\nThe owner's day so far.\n</persona-context>")
	}
	blocks = append(blocks, text)
	if c.codex {
		var content []string
		for _, b := range blocks {
			content = append(content, fmt.Sprintf(`{"type":"text","text":%s,"text_elements":[]}`, c.quote(b)))
		}
		c.lines = append(c.lines, fmt.Sprintf(`{"timestamp":"2026-11-16T08:00:%02d.000Z","ordinal":%d,"type":"history_mutation","payload":{"display_completions":[{"turn_id":"t%d","item":{"type":"UserMessage","id":"u%d","content":[%s]}}],"version":1,"operation":"append","items":[]}}`, n, n, n, n, strings.Join(content, ",")))
		return
	}
	var content []string
	for _, b := range blocks {
		content = append(content, fmt.Sprintf(`{"type":"text","text":%s}`, c.quote(b)))
	}
	c.lines = append(c.lines, fmt.Sprintf(`{"type":"user","uuid":"u%d","message":{"role":"user","content":[%s]}}`, n, strings.Join(content, ",")))
}

func (c *runChat) reply(text string) {
	n := len(c.lines) + 1
	if c.codex {
		c.lines = append(c.lines, fmt.Sprintf(`{"timestamp":"2026-11-16T08:00:%02d.000Z","ordinal":%d,"type":"history_mutation","payload":{"display_completions":[{"turn_id":"t%d","item":{"type":"AgentMessage","id":"a%d","content":[{"type":"Text","text":%s}],"phase":"final_answer"}}]}}`, n, n, n, n, c.quote(text)))
		return
	}
	c.lines = append(c.lines, fmt.Sprintf(`{"type":"assistant","uuid":"a%d","message":{"role":"assistant","content":[{"type":"text","text":%s}]}}`, n, c.quote(text)))
}

// queued is a message that came while the agent worked (Claude Code's queued_command; Codex logs none).
func (c *runChat) queued(text string) {
	c.lines = append(c.lines, fmt.Sprintf(`{"type":"attachment","uuid":"q%d","attachment":{"type":"queued_command","prompt":%s,"commandMode":"prompt","origin":{"kind":"human"}}}`, len(c.lines)+1, c.quote(text)))
}

// page is what the node answers taskStateItems with: the last taskStateTurns turns of the transcript.
func (c *runChat) page(t *testing.T) []proto.Item {
	t.Helper()
	p := filepath.Join(t.TempDir(), "chat.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(c.lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := transcript.NewFile(p)
	if _, err := f.Refresh(); err != nil {
		t.Fatal(err)
	}
	items, _, _ := f.PageTurns(0, TaskStateTurns, 2000)
	return items
}

func chatFormats() map[string]bool { return map[string]bool{"claude": false, "codex": true} }

const (
	backfillReply = "The backfill Agent is still reading the source tables; no batch is written yet."
	otherReply    = "The other task found 930,000 ads on one test account and is comparing fields."
)

// twoRunsChat is the supervising conversation after both patrols ran: first's prompt and its answer, then second's
// prompt and its answer, in turns of their own; queued: second's prompt came into first's turn while it ran.
func twoRunsChat(codex, queued bool, first, second string) *runChat {
	chat := newRunChat(codex)
	chat.user(hubRunPrompt(first, ""), true)
	if queued {
		chat.queued(hubRunPrompt(second, ""))
		chat.reply(backfillReply + " " + otherReply)
		return chat
	}
	chat.reply(backfillReply)
	chat.user(hubRunPrompt(second, ""), true)
	chat.reply(otherReply)
	return chat
}

func chatMsg(id, sender, name, text string, at time.Time) connector.ThreadMessage {
	return connector.ThreadMessage{ID: id, At: at, Sender: connector.ThreadPerson{ID: sender, Name: name}, Text: text}
}
