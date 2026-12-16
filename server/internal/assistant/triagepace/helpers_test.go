package triagepace

import (
	"strconv"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// fakeClock is the tests' clock: it moves only when told, so no test sleeps or waits on a timer.
type fakeClock struct{ now time.Time }

func newClock() *fakeClock { return &fakeClock{now: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) Advance(d time.Duration) { c.now = c.now.Add(d) }
func (c *fakeClock) At(d time.Duration) time.Time {
	day := time.Date(c.now.Year(), c.now.Month(), c.now.Day(), 0, 0, 0, 0, time.UTC)
	return day.Add(d)
}

// fakeModel stands in for the triage model: it counts every call, by what asked, and fails while down.
type fakeModel struct {
	calls int
	by    map[string]int
	down  bool
}

// ask is one call; it answers tier, or fails (ok false) while the model is down.
func (m *fakeModel) ask(what, tier string) (string, bool) {
	m.calls++
	if m.by == nil {
		m.by = map[string]int{}
	}
	m.by[what]++
	if m.down {
		return "", false
	}
	return tier, true
}

// thread is one Inbox item as a triage pass sees it: its newest move, the position last sorted and its grade.
type thread struct {
	id, kind, text string
	lark           *assistantwire.InboxLark
	mailDirect     bool
	rule           string // the hub's rule tier for the item (ruleTier)
	answer         string // what the fake model answers about it
	pos            int    // its newest move's position
	sorted         int    // the position last sorted (0: never)
	tier           string
	context        string // the conversation's text, a line a move
}

func (t *thread) last() string { return strconv.Itoa(t.pos) }
func (t *thread) triaged() string {
	return map[bool]string{true: strconv.Itoa(t.sorted), false: ""}[t.sorted > 0]
}
func (t *thread) unsorted() bool { return t.pos > t.sorted }

// move adds a move with text to t; an @ of the owner marks the move as Lark's unread @ (at_me).
func (t *thread) move(text string, atMe bool) {
	t.pos++
	t.text = text
	t.context += text + "\n"
	if t.lark != nil && atMe {
		t.lark.AtMe, t.lark.MentionPosition = true, t.last()
	}
}

// pass is one triage pass over threads as the Inbox runs it (triageInbox): a thread with an unsorted move gets its
// Step; Asks call the model (and record Asked, as askTriage does), Keeps stamp the move sorted, Waits leave it. It
// returns the ids asked.
func pass(b *Book, model *fakeModel, threads []*thread, owner []string, cooldown time.Duration, now time.Time) []string {
	var asked []string
	for _, t := range threads {
		if !t.unsorted() {
			continue
		}
		step := b.Triage(t.id, t.sorted > 0, NewMove(t.kind, t.text, t.last(), t.triaged(), t.lark, t.mailDirect, t.rule),
			t.context, owner, cooldown, now)
		switch {
		case step.Keeps():
			t.sorted = t.pos
		case step.Asks():
			b.Asked(t.id, t.context, now)
			if tier, ok := model.ask("triage", t.answer); ok {
				t.tier, t.sorted = tier, t.pos
			}
			asked = append(asked, t.id)
		}
	}
	return asked
}
