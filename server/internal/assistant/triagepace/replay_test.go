package triagepace

import (
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxcontext"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

// A synthetic day of an owner's Inbox, replayed twice over the same messages: once as the Inbox asked the triage model
// before (every change sorted again at the next round, the recheck every 20 minutes about any later message, a failed
// admission asked every round, a failed routing event retried every minute) and once with the pacing (the cooldown,
// the owner's immediate paths, group chatter kept by rule, the hourly recheck that asks only about what concerns the
// owner, and the backoffs). Model calls must drop, and nothing aimed at the owner may wait.

// replaySpec is one conversation of the day: how many messages an hour from when to when, and how often a message
// @s the owner, names them, answers the "Needs you" event or is the owner's own.
type replaySpec struct {
	id, kind               string
	lark, group, mailDir   bool
	rule, answer           string
	perHour                float64
	from, to               int // hours
	atMe, named, reply, me float64
	reviewRequests         int // connector moves its rules aim at the owner (a review requested)
}

var replayDay = []replaySpec{
	{id: "lark:team", kind: "group", lark: true, group: true, answer: tierFYI, perHour: 12, from: 9, to: 20, atMe: 0.03, named: 0.02, reply: 0.05, me: 0.03},
	{id: "lark:project", kind: "group", lark: true, group: true, answer: tierFYI, perHour: 8, from: 9, to: 19, atMe: 0.03, named: 0.02, reply: 0.05, me: 0.03},
	{id: "lark:oncall", kind: "group", lark: true, group: true, answer: tierFYI, perHour: 6, from: 0, to: 24, atMe: 0.02, named: 0.01, reply: 0.05},
	{id: "lark:company", kind: "group", lark: true, group: true, answer: tierNoise, perHour: 4, from: 8, to: 22, atMe: 0.01},
	{id: "lark:social", kind: "group", lark: true, group: true, answer: tierNoise, perHour: 10, from: 11, to: 23},
	{id: "lark:dm-a", kind: "dm", lark: true, answer: tierAction, perHour: 2, from: 9, to: 19, me: 0.3},
	{id: "lark:dm-b", kind: "dm", lark: true, answer: tierAction, perHour: 1.5, from: 10, to: 20, me: 0.3},
	{id: "lark:dm-c", kind: "dm", lark: true, answer: tierAction, perHour: 1, from: 9, to: 18, me: 0.3},
	{id: "alerts:ci", kind: "bot", rule: tierNoise, answer: tierNoise, perHour: 3, from: 0, to: 24},
	{id: "alerts:deploy", kind: "bot", rule: tierNoise, answer: tierNoise, perHour: 2, from: 0, to: 24},
	{id: "github:pr-1", kind: "comment", answer: tierFYI, perHour: 0.8, from: 9, to: 19, reviewRequests: 1},
	{id: "github:pr-2", kind: "comment", answer: tierFYI, perHour: 0.8, from: 9, to: 19, reviewRequests: 1},
	{id: "github:pr-3", kind: "comment", answer: tierFYI, perHour: 0.6, from: 9, to: 19},
	{id: "github:pr-4", kind: "comment", answer: tierFYI, perHour: 0.6, from: 10, to: 18, named: 0.2},
	{id: "github:issue-5", kind: "comment", answer: tierFYI, perHour: 0.5, from: 9, to: 21},
	{id: "mail:list-a", kind: "mail", rule: tierNoise, answer: tierNoise, perHour: 0.6, from: 0, to: 24},
	{id: "mail:list-b", kind: "mail", rule: tierNoise, answer: tierNoise, perHour: 0.4, from: 6, to: 22},
	{id: "mail:direct", kind: "mail", mailDir: true, rule: tierFYI, answer: tierAction, perHour: 0.4, from: 8, to: 19},
}

// replayMsg is one message of the day.
type replayMsg struct {
	at                      time.Duration
	spec                    int
	sender, text            string
	atMe, rule, reply, mine bool // rule: a move the connector's rules aim at the owner
}

// immediate says the pacing must sort m at once.
func (m replayMsg) immediate(s replaySpec) bool {
	return s.kind == "dm" || s.mailDir || m.atMe || m.rule || NamesOwner(m.text, owner)
}

func replayMessages() []replayMsg {
	rng := rand.New(rand.NewPCG(2026, 12))
	var out []replayMsg
	for i, s := range replayDay {
		var mine []int
		for minute := s.from * 60; minute < s.to*60; minute++ {
			if rng.Float64() >= s.perHour/60 {
				continue
			}
			m := replayMsg{at: time.Duration(minute)*time.Minute + time.Duration(rng.IntN(60))*time.Second, spec: i, text: "an update",
				sender: "person " + strconv.Itoa(rng.IntN(8))}
			switch r := rng.Float64(); {
			case r < s.atMe:
				m.atMe, m.text = true, "@Alex Example please have a look"
			case r < s.atMe+s.named:
				m.text = "Lex might know"
			case r < s.atMe+s.named+s.reply:
				m.reply, m.text = true, "replying to that"
			case r < s.atMe+s.named+s.reply+s.me:
				m.mine, m.text = true, "(the owner) noted"
			}
			out = append(out, m)
			mine = append(mine, len(out)-1)
		}
		for n := range s.reviewRequests { // the connector's own rule: review requested from the owner
			if len(mine) > 0 {
				out[mine[(n+1)*len(mine)/(s.reviewRequests+1)]].rule = true
			}
		}
	}
	slices.SortStableFunc(out, func(a, b replayMsg) int { return int(a.at - b.at) })
	return out
}

// replayInbox is one replay's Inbox: its threads, their conversations and "Needs you" events, and its model.
type replayInbox struct {
	threads []*thread
	msgs    [][]chatMsg // by thread: the messages, for the recheck
	events  []*event    // by thread: the open "Needs you" event, nil none
	model   *fakeModel
	book    *Book
	pacing  bool
}

func newReplayInbox(pacing bool) *replayInbox {
	in := &replayInbox{model: &fakeModel{}, book: &Book{jitter: func() float64 { return 0.5 }}, pacing: pacing,
		msgs: make([][]chatMsg, len(replayDay)), events: make([]*event, len(replayDay))}
	for _, s := range replayDay {
		th := &thread{id: s.id, kind: s.kind, mailDirect: s.mailDir, rule: s.rule, answer: s.answer}
		if s.lark {
			th.lark = &assistantwire.InboxLark{IsGroup: s.group}
		}
		in.threads = append(in.threads, th)
	}
	return in
}

// add applies message m to its thread.
func (in *replayInbox) add(m replayMsg) {
	s, th := replayDay[m.spec], in.threads[m.spec]
	th.move(m.text, m.atMe && s.lark)
	th.rule = map[bool]string{true: tierAction, false: s.rule}[m.rule]
	th.answer = s.answer
	if m.immediate(s) && s.kind != "mail" || s.mailDir {
		th.answer = tierAction
	}
	cm := chatMsg{pos: th.pos, sender: m.sender, text: m.text, mine: m.mine}
	if e := in.events[m.spec]; e != nil && m.reply {
		cm.reply = "m" + strconv.Itoa(e.pos)
	}
	in.msgs[m.spec] = append(in.msgs[m.spec], cm)
}

// triage is one triage pass: before, every thread with an unsorted move was asked about; now pass decides. It returns
// the threads asked.
func (in *replayInbox) triage(now time.Time) []string {
	if in.pacing {
		asked := pass(in.book, in.model, in.threads, owner, DefaultCooldown, now)
		in.noteEvents()
		return asked
	}
	var asked []string
	for _, th := range in.threads {
		if th.unsorted() {
			th.tier, _ = in.model.ask("triage", th.answer)
			th.sorted = th.pos
			asked = append(asked, th.id)
		}
	}
	in.noteEvents()
	return asked
}

// noteEvents opens a "Needs you" event for each Lark conversation the model graded so (the recheck's candidates).
func (in *replayInbox) noteEvents() {
	for i, th := range in.threads {
		if th.lark != nil && th.tier == tierAction && in.events[i] == nil {
			in.events[i] = &event{pos: th.sorted, group: replayDay[i].group}
		}
	}
}

// recheck is one settle pass at now: at most eight events not looked at for every, the longest unlooked first.
func (in *replayInbox) recheck(now time.Time, every time.Duration) {
	var due []int
	for i, e := range in.events {
		if e != nil && now.Sub(e.checked) >= every {
			due = append(due, i)
		}
	}
	slices.SortStableFunc(due, func(a, b int) int { return in.events[a].checked.Compare(in.events[b].checked) })
	for _, i := range due[:min(len(due), 8)] {
		e := in.events[i]
		e.checked, e.msgs = now, in.msgs[i]
		e.recheck(in.model, in.pacing)
	}
}

func TestReplayDayCutsModelCalls(t *testing.T) {
	msgs := replayMessages()
	clock := newClock()
	day := clock.Now()
	// Rounds: one three seconds after each message (the event debounce) and one every two minutes.
	var rounds []time.Duration
	for _, m := range msgs {
		rounds = append(rounds, m.at+3*time.Second)
	}
	for at := time.Duration(0); at < 24*time.Hour; at += 2 * time.Minute {
		rounds = append(rounds, at)
	}
	slices.Sort(rounds)
	rounds = slices.Compact(rounds)

	before, after := newReplayInbox(false), newReplayInbox(true)
	next, immediate, late := 0, 0, 0
	lastSettle := time.Duration(-time.Hour)
	for _, at := range rounds {
		now := day.Add(at)
		var urgent []string
		for ; next < len(msgs) && msgs[next].at <= at; next++ {
			before.add(msgs[next])
			after.add(msgs[next])
			if msgs[next].immediate(replayDay[msgs[next].spec]) {
				urgent = append(urgent, replayDay[msgs[next].spec].id)
			}
		}
		before.triage(now)
		asked := after.triage(now)
		for _, id := range urgent {
			immediate++
			if !slices.Contains(asked, id) {
				late++
				t.Errorf("at %v: %s was aimed at the owner and not sorted at once", at, id)
			}
		}
		if at-lastSettle >= time.Minute { // settle passes start at most a minute apart
			lastSettle = at
			before.recheck(now, 20*time.Minute)
			after.recheck(now, RecheckEvery(Settings{}))
		}
	}

	// An hour's outage (13:00 to 14:00) of the triage model: four new plugin items held back with no rule tier to
	// stand in, and three external routing events failing. Before: the held items were asked every round and the
	// events retried every minute; now both back off.
	held := func(pacing bool) int {
		model, b := &fakeModel{}, &Book{jitter: func() float64 { return 0.5 }}
		admitted := map[string]bool{}
		for _, at := range rounds {
			if at < 13*time.Hour+5*time.Minute {
				continue
			}
			now := day.Add(at)
			model.down = at < 14*time.Hour
			for i := range 4 {
				id := "plugin:" + strconv.Itoa(i)
				if admitted[id] {
					continue
				}
				if _, _, wait := b.AdmitHeld(id, now); pacing && wait {
					continue
				}
				if _, ok := model.ask("admit", tierFYI); ok {
					admitted[id] = true
				} else if pacing {
					b.AdmitFailed(id, inboxcontext.TriageFailed, "failed", now)
				}
			}
			if len(admitted) == 4 {
				break
			}
		}
		return model.calls
	}
	routed := func(pacing bool) int {
		model, b := &fakeModel{}, &Book{jitter: func() float64 { return 0.5 }}
		ready := map[string]time.Time{}
		for i := range 3 {
			ready["event:"+strconv.Itoa(i)] = day.Add(13*time.Hour + 10*time.Minute)
		}
		for at := 13*time.Hour + 10*time.Minute; at < 15*time.Hour && len(ready) > 0; at += 15 * time.Second { // the sweep
			now := day.Add(at)
			model.down = at < 14*time.Hour
			for _, key := range slices.Sorted(maps.Keys(ready)) {
				if now.Before(ready[key]) {
					continue
				}
				if _, ok := model.ask("route", tierFYI); ok {
					delete(ready, key)
				} else if pacing {
					ready[key] = b.RouteRetry(key, now)
				} else {
					ready[key] = now.Add(time.Minute)
				}
			}
		}
		return model.calls
	}

	type line struct {
		name          string
		before, after int
	}
	lines := []line{
		{"triage", before.model.by["triage"], after.model.by["triage"]},
		{"recheck", before.model.by["recheck"], after.model.by["recheck"]},
		{"admission (outage)", held(false), held(true)},
		{"external routing (outage)", routed(false), routed(true)},
	}
	total := line{name: "total"}
	for _, l := range lines {
		total.before += l.before
		total.after += l.after
		t.Logf("%-26s before %4d  after %4d  (%.0f%% fewer)", l.name, l.before, l.after, 100*float64(l.before-l.after)/float64(max(l.before, 1)))
		if l.after >= l.before {
			t.Errorf("%s: %d model calls after, %d before: no drop", l.name, l.after, l.before)
		}
	}
	t.Logf("%-26s before %4d  after %4d  (%.0f%% fewer); %d messages, %d rounds, %d aimed at the owner, %d sorted late",
		total.name, total.before, total.after, 100*float64(total.before-total.after)/float64(total.before), len(msgs),
		len(rounds), immediate, late)
	if total.after*2 > total.before {
		t.Errorf("model calls dropped less than half: %d → %d", total.before, total.after)
	}
	if immediate == 0 || late != 0 {
		t.Errorf("%d messages aimed at the owner, %d sorted late", immediate, late)
	}
}
