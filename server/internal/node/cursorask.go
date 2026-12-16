package node

// Cursor CLI approvals as cards (docs/integrations/launchers.md "Work agents"). A Cursor pane that is not in Allow all
// stops at Cursor's own approval box when a command is not in its allowlist (screen.ReadCursorApproval). The node
// lists that box as a permission card beside Codex's (codex.interactions, syncCodexCards), so the manager shows it
// instead of an unreadable screen card, and answers it with the box's own keys: y (run once), tab (add to the
// allowlist), n (skip). An answer is pressed only after the screen is read again and still shows the same box, and
// counts once the box is gone. The command comes from the pane's beforeShellExecution hook when it is the one on
// screen (the box cuts long ones), else from the box.

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/host"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/screen"
)

// cursorApprovalPrefix starts the id of a Cursor approval card; codex.answer tells it from the others by it.
const cursorApprovalPrefix = "cra_"

// cursorApprovalWait bounds how long a pressed answer may take to close the box before it is reported as not taken.
var cursorApprovalWait = 5 * time.Second

// cursorAsks keeps each open card's first sighting, so its CreatedAt (the occurrence the manager pins) stays put.
type cursorAsks struct {
	mu    sync.Mutex
	first map[string]time.Time
}

func (c *cursorAsks) createdAt(id string, now time.Time) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.first == nil {
		c.first = map[string]time.Time{}
	}
	if at, ok := c.first[id]; ok {
		return at
	}
	c.first[id] = now
	return now
}

// keep forgets the cards not in open.
func (c *cursorAsks) keep(open map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.DeleteFunc(c.first, func(id string, _ time.Time) bool { return !open[id] })
}

func (c *cursorAsks) seen(id string) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	at, ok := c.first[id]
	return at, ok
}

func cursorApprovalID(session, rev string) string {
	return cursorApprovalPrefix + shortHash(session+"\x00"+rev)
}

// cursorApprovalOn reads the approval box a Cursor pane shows, nil when none.
func (n *Node) cursorApprovalOn(ctx context.Context, pane string) (*screen.CursorApproval, error) {
	text, err := n.readPane(ctx, pane, "visible", 60)
	if err != nil {
		return nil, err
	}
	return screen.ReadCursorApproval(text), nil
}

// cursorApprovalCards are the cards of the approvals the blocked Cursor panes show now.
func (n *Node) cursorApprovalCards(ctx context.Context) []proto.Interaction {
	n.mu.Lock()
	agents := make(map[string]host.Agent, len(n.agents))
	for id, a := range n.agents {
		if a.Agent == cursorAgent {
			agents[id] = a
		}
	}
	n.mu.Unlock()
	now := time.Now()
	open := map[string]bool{}
	var out []proto.Interaction
	for id, a := range agents {
		if n.liveStatus(id, a, now) != proto.StatusBlocked {
			continue
		}
		d, err := n.cursorApprovalOn(ctx, a.PaneID)
		if err != nil || d == nil {
			continue
		}
		ix := n.cursorApprovalCard(ctx, id, a, d, now)
		open[ix.ID] = true
		out = append(out, ix)
	}
	n.cursorAsk.keep(open)
	return out
}

// cursorApprovalCard is the permission card of a box: what it asks about, its reason, and what its allowlist option
// would add.
func (n *Node) cursorApprovalCard(ctx context.Context, session string, a host.Agent, d *screen.CursorApproval, now time.Time) proto.Interaction {
	lang := i18n.From(ctx)
	command := d.Command()
	if hooked := n.cursorPaneCommand(a.PaneID, now); hooked != "" && cursorSameCommand(hooked, d.Command()) {
		command = hooked
	}
	tool := "Cursor"
	switch d.Kind() {
	case "shell":
		tool = "Bash"
	case "write":
		tool = "Write"
	case "mcp":
		tool = "MCP"
	}
	summary := command
	if summary == "" {
		summary = d.Question()
	}
	input, _ := json.Marshal(map[string]string{"title": d.Question(), "command": command, "detail": d.Detail()})
	id := cursorApprovalID(session, d.Rev())
	ix := proto.Interaction{
		ID: id, SessionID: session, SessionTitle: a.Title, Cwd: a.Cwd, Kind: proto.IxPermission,
		CreatedAt: n.cursorAsk.createdAt(id, now).UTC(), ExpiresAt: now.Add(24 * time.Hour).UTC(),
		ToolName: tool, ToolInput: input, Summary: summary, Reason: d.Detail(), Agent: cursorAgent,
	}
	if _, _, ok := d.Option(screen.CursorAlways); ok {
		ix.AlwaysLabel = i18n.T(lang, "node-cursor.approval_always")
	}
	return ix
}

// cursorSameCommand: the hook's command is the one the box shows, which may be cut short or wrapped.
func cursorSameCommand(hooked, shown string) bool {
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	h, s := norm(hooked), norm(strings.TrimSuffix(strings.TrimSpace(shown), "…"))
	return s != "" && strings.HasPrefix(h, s)
}

// cursorAnswer answers a Cursor approval card from the phone: the box is read again and must be the card's; then its
// key is pressed and the answer counts once the box is gone. A decline with a message types the message once Cursor
// asks what to do instead.
func (n *Node) cursorAnswer(ctx context.Context, session, id string, createdAt time.Time, r proto.Resolution) error {
	lang := i18n.From(ctx)
	changed := func() error { return refusal(screen.PromptChanged, i18n.T(lang, "node-cursor.approval_changed"), nil) }
	if r.Dismiss {
		n.cx.dismiss(session, id)
		return nil
	}
	if r.Allow == nil {
		return refusal("answer_invalid", i18n.T(lang, "node-cursor.approval_no_choice"), nil)
	}
	defer n.execution().Writes().Take(session)()
	a, ok := n.agent(session)
	if !ok || a.Agent != cursorAgent {
		return changed()
	}
	if at, ok := n.cursorAsk.seen(id); !createdAt.IsZero() && (!ok || !at.Equal(createdAt)) {
		return changed()
	}
	d, err := n.cursorApprovalOn(ctx, a.PaneID)
	if err != nil {
		return err
	}
	if d == nil || cursorApprovalID(session, d.Rev()) != id {
		return changed()
	}
	role := screen.CursorDecline
	switch {
	case *r.Allow && r.Always:
		role = screen.CursorAlways
		if _, _, ok := d.Option(role); !ok {
			role = screen.CursorAllow
		}
	case *r.Allow:
		role = screen.CursorAllow
	}
	key, label, ok := d.Option(role)
	if !ok {
		return refusal("answer_invalid", i18n.T(lang, "node-cursor.approval_no_option"), nil)
	}
	if err := n.sendKeys(ctx, a.PaneID, key); err != nil {
		return err
	}
	gone := false
	for deadline := time.Now().Add(cursorApprovalWait); time.Now().Before(deadline); {
		time.Sleep(codexStep)
		if now, err := n.cursorApprovalOn(ctx, a.PaneID); err == nil && (now == nil || now.Rev() != d.Rev()) {
			gone = true
			break
		}
	}
	if !gone {
		return uncertain(refusal("answer_not_taken", i18n.T(lang, "node-cursor.approval_still_open", i18n.Args{"option": label}), nil))
	}
	n.cx.hold(session, id)
	if role == screen.CursorDecline && strings.TrimSpace(r.Message) != "" {
		time.Sleep(codexStep)
		if err := n.hostPrompt(ctx, a.PaneID, strings.TrimSpace(r.Message)); err != nil {
			return err
		}
		n.workSent.mark(a.PaneID, time.Now())
	}
	n.notifySessionsSoon()
	return nil
}
