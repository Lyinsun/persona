package triagepace

import (
	"strconv"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxcontext"
)

// chatMsg is a message of a conversation after a "Needs you" event, as the recheck reads it.
type chatMsg struct {
	pos                 int
	sender, text, reply string // reply: the id of the message it answers
	mine                bool
}

func (m chatMsg) settle() inboxcontext.SettleMessage {
	p := strconv.Itoa(m.pos)
	return inboxcontext.NewSettleMessage("m"+p, p, "", cmpText(m.sender, "Someone"), m.text, m.reply, "", m.mine)
}

// event is an open "Needs you" event and what the recheck last asked the model about (seen, its newest position).
type event struct {
	pos     int // the event's newest message
	group   bool
	msgs    []chatMsg
	seen    string
	checked time.Time // when the recheck last looked
}

// recheck is one look at e as the settle pass takes it (settleOne): nothing new since the model was last asked, no
// call; otherwise the old pass asked the model about any later message, the new one only when one concerns the owner.
// It returns whether the model was asked.
func (e *event) recheck(model *fakeModel, concernsOnly bool) bool {
	var in []inboxcontext.SettleMessage
	newest := ""
	for _, m := range e.msgs {
		in = append(in, m.settle())
		if m.pos > e.pos {
			newest = strconv.Itoa(m.pos)
		}
	}
	if newest == "" || newest == e.seen {
		return false
	}
	anchor := "m" + strconv.Itoa(e.pos)
	if concernsOnly && !inboxcontext.SettleConcernsOwner(anchor, "(id="+anchor+")", strconv.Itoa(e.pos), "", "", e.seen, e.group, in, Named(owner)) {
		return false
	}
	model.ask("recheck", "open")
	e.seen = newest
	return true
}

// The recheck asks the model only when a later message concerns the owner: in a group a reply to the event, a message
// of whoever wrote it, the owner's own or one naming the owner; in a direct chat any message. The group's own talk asks
// nothing.
func TestRecheckSkipsOrAsks(t *testing.T) {
	cases := []struct {
		name  string
		group bool
		later chatMsg
		asks  bool
	}{
		{"group chatter", true, chatMsg{pos: 101, text: "lunch at noon?"}, false},
		{"a reply to the event", true, chatMsg{pos: 101, text: "I can take it", reply: "m100"}, true},
		{"the event's writer follows up", true, chatMsg{pos: 101, sender: "Asker", text: "never mind, done"}, true},
		{"the owner's own message", true, chatMsg{pos: 101, text: "on it", mine: true}, true},
		{"a message naming an alias", true, chatMsg{pos: 101, text: "Lex is out today"}, true},
		{"a direct chat's message", false, chatMsg{pos: 101, text: "ok"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := &fakeModel{}
			e := &event{pos: 100, group: tc.group, msgs: []chatMsg{{pos: 100, sender: "Asker", text: "@Alex Example can you review?"}, tc.later}}
			if asked := e.recheck(model, true); asked != tc.asks || model.calls != map[bool]int{true: 1, false: 0}[tc.asks] {
				t.Fatalf("asked %v with %d call(s), want %v", asked, model.calls, tc.asks)
			}
			// The same messages again: never asked twice.
			e.recheck(model, true)
			if model.calls > 1 {
				t.Fatalf("asked again about the same messages")
			}
		})
	}
}

// Over three hours of group chatter with one reply to the event, the old recheck (every 20 minutes, any later message)
// asks nine times; the new one (every RecheckEvery, only what concerns the owner) asks once, at the first recheck after
// the reply, and not again for the chatter that follows it.
func TestRecheckIntervalAndRelevance(t *testing.T) {
	run := func(every time.Duration, concernsOnly bool) int {
		clock, model := newClock(), &fakeModel{}
		e := &event{pos: 100, group: true, msgs: []chatMsg{{pos: 100, sender: "Asker", text: "@Alex Example can you review?"}}}
		start := clock.Now()
		for step := range 180 { // a minute at a time; a message every ten
			if step%10 == 9 {
				m := chatMsg{pos: 101 + step/10, text: "unrelated chatter"}
				if step == 89 {
					m.text, m.reply = "I'll do the review instead", "m100"
				}
				e.msgs = append(e.msgs, m)
			}
			clock.Advance(time.Minute)
			if clock.Now().Sub(start) >= every && clock.Now().Sub(e.checked) >= every {
				e.checked = clock.Now()
				e.recheck(model, concernsOnly)
			}
		}
		return model.calls
	}
	old, cur := run(20*time.Minute, false), run(RecheckEvery(Settings{}), true)
	if old != 9 || cur != 1 {
		t.Fatalf("model calls: old recheck %d (want 9), new %d (want 1)", old, cur)
	}
}
