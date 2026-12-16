package infotag

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/callwindow/callwindowtest"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// countingModel is the info.tag model of these tests: it counts its calls, keeps the text of each, and answers with
// the categories whose words the text has (finance: bank, invoice, salary; health: doctor, medicine; work: deploy,
// release). fail makes it answer an error.
type countingModel struct {
	mu    sync.Mutex
	texts []string
	fail  bool
}

var modelWords = map[string][]string{
	"finance": {"bank", "invoice", "salary"},
	"health":  {"doctor", "medicine", "pregnant"},
	"work":    {"deploy", "release"},
}

func (m *countingModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	text := ""
	if len(in.Messages) > 0 {
		if json.Unmarshal(in.Messages[0].Content, &text) != nil {
			var blocks []struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(in.Messages[0].Content, &blocks)
			for _, b := range blocks {
				text += b.Text
			}
		}
	}
	m.mu.Lock()
	m.texts = append(m.texts, text)
	fail := m.fail
	m.mu.Unlock()
	if fail {
		http.Error(w, `{"error":{"type":"api_error","message":"qa: model down"}}`, http.StatusInternalServerError)
		return
	}
	cats := []string{}
	for _, cat := range fakeCategories {
		if slices.ContainsFunc(modelWords[cat], func(word string) bool { return strings.Contains(strings.ToLower(text), word) }) {
			cats = append(cats, cat)
		}
	}
	answer, _ := json.Marshal(map[string]any{"categories": cats})
	_ = json.NewEncoder(w).Encode(map[string]any{"content": []any{map[string]any{"type": "text", "text": string(answer)}}})
}

func (m *countingModel) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.texts)
}

func (m *countingModel) lastText() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.texts) == 0 {
		return ""
	}
	return m.texts[len(m.texts)-1]
}

func (m *countingModel) setFail(fail bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fail = fail
}

// fakeTranscripts is each conversation's turns as the node keeps them: DeviceSessionItems answers the latest n.
type fakeTranscripts struct {
	mu    sync.Mutex
	turns map[string][][]proto.Item
}

func (f *fakeTranscripts) add(sid string, items ...proto.Item) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.turns[sid] = append(f.turns[sid], items)
}

func (f *fakeTranscripts) handle(_ context.Context, _ string, method string, params any) (any, error) {
	if method != assistantwire.DeviceSessionItems {
		return nil, assistantwire.ErrNoDevice
	}
	p, _ := params.(map[string]any)
	sid, _ := p["session_id"].(string)
	n, _ := p["turns"].(int)
	f.mu.Lock()
	defer f.mu.Unlock()
	turns := f.turns[sid]
	var items []proto.Item
	for _, turn := range turns[max(len(turns)-max(n, 1), 0):] {
		items = append(items, turn...)
	}
	return map[string]any{"items": items}, nil
}

const machine = "qa-machine"

// throttled is the tagging on a fake Host with the counting model, a fake clock and fake transcripts: conversations
// c-main (the main space), c-health (the health track, floor health), c-all (a track whose floor is every category)
// and c-bg (the main space, only background turns), all idle assistant conversations on machine.
type throttled struct {
	t     *testing.T
	c     *Component
	h     *fakeHost
	model *countingModel
	clk   *callwindowtest.Clock
	tr    *fakeTranscripts
	seq   int
}

func newThrottled(t *testing.T) *throttled {
	t.Helper()
	c, h := newFake(t)
	model := &countingModel{}
	srv := httptest.NewServer(model)
	t.Cleanup(srv.Close)
	hello := h.Hello(t.Context())
	hello.Models.AI.BaseURL, hello.Models.AI.APIKey, hello.Models.AI.Model = srv.URL, "fixture-key", "qa-tagger"
	h.SetHello(hello)
	h.mc = models.New(&infoCoolModelsHost{base: h.FakeBase})
	h.spaces["c-all"], h.spaces["c-bg"] = "all", ""
	h.floors["all"] = slices.Clone(fakeCategories)
	tr := &fakeTranscripts{turns: map[string][][]proto.Item{}}
	h.HandleCalls(tr.handle)
	h.SetSessions(machine,
		proto.Session{SessionID: "c-main", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "c-health", Space: "health", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "c-all", Space: "all", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "c-bg", Assistant: true, Status: proto.StatusIdle})
	clk := callwindowtest.New(time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC))
	h.waiting.SetClock(clk)
	t.Cleanup(h.waiting.Stop)
	return &throttled{t: t, c: c, h: h, model: model, clk: clk, tr: tr}
}

// setThrottle stores the owner's setting.
func (x *throttled) setThrottle(doc string) {
	x.t.Helper()
	if err := x.h.store.PutSetting(x.t.Context(), ThrottleKey, json.RawMessage(doc)); err != nil {
		x.t.Fatal(err)
	}
}

// owner is a turn the owner started: their words and the reply.
func (x *throttled) owner(ask, reply string) []proto.Item {
	x.seq++
	return []proto.Item{
		{ID: "u" + strconv.Itoa(x.seq), Seq: 2 * x.seq, Role: "user", Kind: proto.KindText, Text: ask, ClientMsgID: "owner-" + strconv.Itoa(x.seq)},
		{ID: "a" + strconv.Itoa(x.seq), Seq: 2*x.seq + 1, Role: "assistant", Kind: proto.KindText, Text: reply},
	}
}

// auto is a turn Persona's own automation of kind started (proto.Source*).
func (x *throttled) auto(kind, ask, reply string) []proto.Item {
	items := x.owner(ask, reply)
	items[0].ClientMsgID, items[0].Source = "", &proto.MessageSource{Kind: kind}
	return items
}

// ends is what the root does when a turn of sid ends (infoTagTurnEnded, infoTagTurnStart): the conversation waits for
// it to be tagged, and its tagging starts (debounced). It then waits for a run that started to end.
func (x *throttled) ends(sid string, items []proto.Item) {
	x.tr.add(sid, items...)
	x.h.waiting.Set(sid, true)
	x.c.TurnStart(x.t.Context(), machine, sid)
	x.join(sid)
}

// join waits for the tagging of sid under way, if one is; it never tags anything itself.
func (x *throttled) join(sid string) {
	x.h.waiting.Resolve(x.t.Context(), sid, time.Minute, func(context.Context) bool { return false })
}

// advance moves the clock, letting the timers that come due start their taggings, and waits for them.
func (x *throttled) advance(d time.Duration, sids ...string) {
	x.clk.Advance(d)
	for _, sid := range sids {
		x.join(sid)
	}
}

// send is what a send to sid carries, as the root's putConversationCategories decides it: a waiting turn is tagged on
// the spot within the send's budget, and the categories are unknown when that is not settled or they cannot be read.
func (x *throttled) send(sid string) (cats []string, unknown bool) {
	budget := 3 * time.Second
	settled := x.h.waiting.Resolve(x.t.Context(), sid, budget, x.c.Latest(machine, sid, budget))
	cats, _, ok := x.c.CategoryState(x.t.Context(), sid)
	if !ok || !settled {
		return nil, true
	}
	return cats, false
}

// known is whether a use of sid as a whole (an extension reading it, a recall elsewhere, memory) takes its categories
// as known, as the root's conversationUse decides it.
func (x *throttled) known(sid string) bool {
	_, _, ok := x.c.CategoryState(x.t.Context(), sid)
	return ok && !x.h.waiting.Has(sid)
}

func (x *throttled) categories(sid string) []string {
	cats, _, _ := x.c.CategoryState(x.t.Context(), sid)
	return cats
}

func (x *throttled) expectCalls(want int, what string) {
	x.t.Helper()
	if got := x.model.calls(); got != want {
		x.t.Fatalf("%s: %d model calls, want %d", what, got, want)
	}
}

// Background turns (supervision, a notice, a follow-up) ask no model when they end. A send to the conversation carries
// its categories as they are (never categories_unknown), while every use of it as a whole still takes it as waiting.
// The owner's next turn is tagged together with them in one call, which adds what they carried; background turns
// alone get one merged call once the first has waited the background window. With skip_background off, a background
// turn is tagged at its end like any other.
func TestBackgroundTurnsAreDeferredNotDropped(t *testing.T) {
	x := newThrottled(t)
	x.ends("c-main", x.owner("Plan the week.", "Here is the plan."))
	x.expectCalls(1, "the owner's turn")

	x.advance(time.Minute)
	x.ends("c-main", x.auto(proto.SourceSupervision, "Task report: the release is out.", "Noted."))
	x.advance(time.Minute)
	x.ends("c-main", x.auto(proto.SourceNotice, "Task done: the bank invoice is paid.", "Good."))
	x.advance(time.Minute)
	x.ends("c-main", x.auto(proto.SourceFollowup, "Daily check-in.", "Nothing new."))
	x.expectCalls(1, "three background turns")
	if cats, unknown := x.send("c-main"); unknown || len(cats) != 0 {
		t.Fatalf("a send after background turns carries %q (unknown %v), want the categories as they were, known", cats, unknown)
	}
	x.expectCalls(1, "the send")
	if x.known("c-main") {
		t.Fatal("a conversation whose background turns no call covered yet was taken as known for scene uses")
	}
	if _, tagged, _ := x.c.CategoryState(t.Context(), "c-main"); !tagged {
		t.Fatal("a skipped turn left the conversation untagged")
	}

	x.advance(time.Minute)
	x.ends("c-main", x.owner("And the doctor visit?", "Booked for Friday."))
	x.expectCalls(2, "the owner's next turn")
	text := x.model.lastText()
	for _, want := range []string{"release is out", "bank invoice", "Daily check-in", "doctor visit"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the merged call does not cover %q:\n%s", want, text)
		}
	}
	if got := x.categories("c-main"); !slices.Equal(got, []string{"finance", "health", "work"}) || !x.known("c-main") {
		t.Fatalf("after the merged call: %q, known %v", got, x.known("c-main"))
	}

	// Background turns alone: one call when the first has waited ten minutes, and none before.
	for range 3 {
		x.ends("c-bg", x.auto(proto.SourceSupervision, "Round: tasks are on track.", "OK."))
		x.advance(3*time.Minute, "c-bg")
	}
	x.expectCalls(2, "nine minutes of background turns")
	x.advance(time.Minute, "c-bg")
	x.expectCalls(3, "the background window's end")
	if !x.known("c-bg") || strings.Count(x.model.lastText(), "Round: tasks are on track.") != 3 {
		t.Fatalf("the backstop call: known %v, text %q", x.known("c-bg"), x.model.lastText())
	}

	x.setThrottle(`{"skip_background":false,"debounce_seconds":0}`)
	x.ends("c-bg", x.auto(proto.SourceSupervision, "Round: one task waits.", "OK."))
	x.expectCalls(4, "a background turn with skip_background off")
}

// A tagging that could add nothing asks no model: a track whose defaults are every category, or a conversation that
// carries every category but the ones the user took away (which only the user adds back). The conversation is still
// marked tagged. A single sensitive default (the health track) does not cover the other categories, so it is tagged.
func TestCoveredConversationsAskNoModel(t *testing.T) {
	x := newThrottled(t)
	x.ends("c-all", x.owner("My salary and my doctor.", "Noted."))
	x.expectCalls(0, "a track whose defaults are every category")
	if _, tagged, _ := x.c.CategoryState(t.Context(), "c-all"); !tagged || !x.known("c-all") {
		t.Fatal("a covered conversation was not marked tagged")
	}

	ctx := t.Context()
	if err := x.c.tagConversation(ctx, "c-main", []string{"finance", "health", "work"}, ByModel, ""); err != nil {
		t.Fatal(err)
	}
	if err := x.h.store.RemoveInfoCategories(ctx, db.InfoCategoryConversation, "c-main", []string{"work"}); err != nil {
		t.Fatal(err)
	}
	x.ends("c-main", x.owner("Deploy the release.", "Done."))
	x.expectCalls(0, "every category tagged or taken away by the user")
	if got := x.categories("c-main"); !slices.Equal(got, []string{"finance", "health"}) {
		t.Fatalf("the user's removal did not hold: %q", got)
	}

	x.ends("c-health", x.owner("My bank called.", "OK."))
	x.expectCalls(1, "the health track (one sensitive default)")
	if got := x.categories("c-health"); !slices.Equal(got, []string{"finance", "health"}) {
		t.Fatalf("health track: %q, want finance found besides its floor", got)
	}
}

// Short small talk is tagged like any turn: a short turn can still carry a category, so no length or phrase list can
// show that skipping it never drops one.
func TestShortSmallTalkIsStillTagged(t *testing.T) {
	x := newThrottled(t)
	x.setThrottle(`{"debounce_seconds":0}`)
	x.ends("c-main", x.owner("ok thanks", "You're welcome."))
	x.ends("c-main", x.owner("I'm pregnant", "Congratulations!"))
	x.expectCalls(2, "two short turns")
	if got := x.categories("c-main"); !slices.Equal(got, []string{"health"}) {
		t.Fatalf("a short turn's category was lost: %q", got)
	}
}

// The first turn after a quiet window is tagged at once; the turns that end inside the window share one call when it
// ends, which covers every one of them and none already tagged.
func TestDebounceMergesTurnsIntoOneCall(t *testing.T) {
	x := newThrottled(t)
	x.ends("c-main", x.owner("Plan the week.", "Done."))
	x.expectCalls(1, "the first turn")
	x.advance(5 * time.Second)
	x.ends("c-main", x.owner("Pay the invoice.", "Paid."))
	x.advance(5 * time.Second)
	x.ends("c-main", x.owner("Call the doctor.", "Called."))
	x.expectCalls(1, "two turns inside the window")
	if x.known("c-main") {
		t.Fatal("turns waiting in the window were taken as known")
	}
	x.advance(20*time.Second, "c-main")
	x.expectCalls(2, "the window's end")
	text := x.model.lastText()
	if !strings.Contains(text, "Pay the invoice.") || !strings.Contains(text, "Call the doctor.") || strings.Contains(text, "Plan the week.") {
		t.Fatalf("the merged call covers the wrong turns:\n%s", text)
	}
	if got := x.categories("c-main"); !slices.Equal(got, []string{"finance", "health"}) || !x.known("c-main") {
		t.Fatalf("after the merged call: %q, known %v", got, x.known("c-main"))
	}
}

// A merged call only adds: what it does not find stays, and what the user took away stays away.
func TestMergedCallsNeverShrinkCategories(t *testing.T) {
	x := newThrottled(t)
	ctx := t.Context()
	if err := x.c.tagConversation(ctx, "c-main", []string{"finance", "work"}, ByModel, ""); err != nil {
		t.Fatal(err)
	}
	if err := x.h.store.RemoveInfoCategories(ctx, db.InfoCategoryConversation, "c-main", []string{"work"}); err != nil {
		t.Fatal(err)
	}
	x.ends("c-main", x.owner("Hello.", "Hi."))
	x.advance(time.Second)
	x.ends("c-main", x.owner("Nice weather.", "Indeed."))
	x.advance(time.Minute, "c-main")
	x.expectCalls(2, "two general turns")
	if got := x.categories("c-main"); !slices.Equal(got, []string{"finance"}) {
		t.Fatalf("a call that found nothing changed the categories: %q", got)
	}
	x.ends("c-main", x.owner("Deploy the release, see the doctor.", "OK."))
	if got := x.categories("c-main"); !slices.Equal(got, []string{"finance", "health"}) {
		t.Fatalf("after a call that found work and health: %q, want finance kept, health added, work still taken away", got)
	}
}

// While a turn waits to be tagged, in the debounce window or not, every use treats it as today's untagged turn: a use of
// the conversation as a whole does not take its categories as known, and a send tags it on the spot or carries
// categories_unknown. categories_unknown is how the manager tells the node it does not know (node/categories_env.go):
// the node leaves PERSONA_CATEGORIES out of the process's environment, which a command takes as sensitive, and a
// process started with known categories is restarted or refuses the message as a stricter change. So the debounced
// turn is compared, outcome by outcome, with a turn tagged at its end as before (debounce 0) that is still untagged.
func TestPendingTurnsAreAsConservativeAsUntaggedOnes(t *testing.T) {
	type outcome struct {
		knownWhileWaiting bool
		sendUnknown       bool
		sendCats          []string
	}
	run := func(t *testing.T, debounce string, modelUp bool) outcome {
		x := newThrottled(t)
		x.setThrottle(`{"debounce_seconds":` + debounce + `}`)
		x.ends("c-main", x.owner("Plan the week.", "Done."))
		x.advance(5 * time.Second)
		x.model.setFail(true) // today's untagged turn: its tagging at the end failed
		x.ends("c-main", x.owner("Pay the bank invoice.", "Paid."))
		x.model.setFail(!modelUp)
		var o outcome
		o.knownWhileWaiting = x.known("c-main")
		o.sendCats, o.sendUnknown = x.send("c-main")
		return o
	}
	for _, modelUp := range []bool{false, true} {
		today := run(t, "0", modelUp)
		debounced := run(t, "30", modelUp)
		if today.knownWhileWaiting || debounced.knownWhileWaiting {
			t.Fatalf("model up %v: a waiting turn was known (today %v, debounced %v)", modelUp, today.knownWhileWaiting, debounced.knownWhileWaiting)
		}
		if today.sendUnknown != debounced.sendUnknown || !slices.Equal(today.sendCats, debounced.sendCats) {
			t.Fatalf("model up %v: a send carries %q unknown %v while debounced, %q unknown %v untagged today",
				modelUp, debounced.sendCats, debounced.sendUnknown, today.sendCats, today.sendUnknown)
		}
		if modelUp == debounced.sendUnknown || modelUp && !slices.Equal(debounced.sendCats, []string{"finance"}) {
			t.Fatalf("model up %v: send %q unknown %v", modelUp, debounced.sendCats, debounced.sendUnknown)
		}
	}

	// A newer turn at work: the send cannot tag the turn waiting in the window and carries categories_unknown.
	x := newThrottled(t)
	x.setThrottle(`{"debounce_seconds":30}`)
	x.ends("c-main", x.owner("Plan.", "Done."))
	x.ends("c-main", x.owner("Pay the invoice.", "Paid."))
	x.h.SetSessions(machine, proto.Session{SessionID: "c-main", Assistant: true, Status: proto.StatusWorking})
	if cats, unknown := x.send("c-main"); !unknown || cats != nil {
		t.Fatalf("a waiting turn behind a working one sent %q, unknown %v", cats, unknown)
	}
	if x.known("c-main") {
		t.Fatal("a waiting turn behind a working one was known")
	}
}

// The setting: its defaults, a sparse change merged over them, the range checks, and an unchanged value.
func TestThrottleSetting(t *testing.T) {
	x := newThrottled(t)
	ctx := t.Context()
	if doc, err := x.c.ThrottleDocument(ctx); err != nil || doc != `{"skip_background":true,"debounce_seconds":30,"background_minutes":10}` {
		t.Fatalf("defaults: %s %v", doc, err)
	}
	summary, card, apply, err := x.c.SetThrottle(ctx, json.RawMessage(`{"debounce_seconds":0}`))
	if err != nil || summary != "" || card == nil || apply == nil {
		t.Fatalf("a change: %q %v", summary, err)
	}
	if _, err := apply(ctx); err != nil {
		t.Fatal(err)
	}
	if doc, _ := x.c.ThrottleDocument(ctx); doc != `{"skip_background":true,"debounce_seconds":0,"background_minutes":10}` {
		t.Fatalf("after the change: %s", doc)
	}
	if summary, card, _, err := x.c.SetThrottle(ctx, json.RawMessage(`{"debounce_seconds":0}`)); err != nil || card != nil || !strings.Contains(summary, "unchanged") {
		t.Fatalf("an unchanged value: %q %v", summary, err)
	}
	for _, bad := range []string{`{"debounce_seconds":-1}`, `{"debounce_seconds":601}`, `{"background_minutes":0}`, `{"background_minutes":61}`, `{"other":1}`, `[]`} {
		if _, _, _, err := x.c.SetThrottle(ctx, json.RawMessage(bad)); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

// replayEvent is one turn of the replay: its conversation, when it starts (the send that starts it), how long it runs,
// and its words; auto names the automation that started it ("" the owner).
type replayEvent struct {
	sid      string
	at, took time.Duration
	auto     string
	ask      string
}

// replayDay is two hours of a busy owner's assistant: three bursts of chat in the main conversation with task notices
// and supervision results arriving in it every five minutes, the background supervisor's round every three minutes, a
// scheduled task's follow-up every twenty minutes, and a short chat in the health track.
func replayDay() []replayEvent {
	var day []replayEvent
	chats := []string{"Plan the week.", "What is on Monday?", "Move the dentist to Friday.", "Pay the bank invoice.",
		"Draft the reply to Sam.", "Thanks!"}
	for burst, start := range []time.Duration{5 * time.Minute, 50 * time.Minute, 95 * time.Minute} {
		at := start
		for i, ask := range chats {
			day = append(day, replayEvent{sid: "c-main", at: at, took: 15 * time.Second, ask: ask + " (" + strconv.Itoa(burst) + "." + strconv.Itoa(i) + ")"})
			at += 15*time.Second + time.Duration(20+15*i)*time.Second // the reply, then reading and typing
		}
	}
	for i := range 24 {
		kind := proto.SourceNotice
		if i%2 == 1 {
			kind = proto.SourceSupervision
		}
		day = append(day, replayEvent{sid: "c-main", at: time.Duration(i)*5*time.Minute + 2*time.Minute, took: 10 * time.Second, auto: kind,
			ask: "Task update " + strconv.Itoa(i) + ": the doctor's booking script passed its checks."})
	}
	for i := range 40 {
		day = append(day, replayEvent{sid: "c-bg", at: time.Duration(i)*3*time.Minute + time.Minute, took: 20 * time.Second,
			auto: proto.SourceSupervision, ask: "Supervision round " + strconv.Itoa(i) + ": two tasks running, one waiting on review."})
	}
	for i := range 6 {
		day = append(day, replayEvent{sid: "c-task", at: time.Duration(i)*20*time.Minute + 7*time.Minute, took: 30 * time.Second,
			auto: proto.SourceFollowup, ask: "Follow-up " + strconv.Itoa(i) + ": check the salary transfer status."})
	}
	for i, ask := range []string{"I slept badly.", "Log 20 minutes of walking.", "Remind me of the medicine.", "Thanks.", "Bye."} {
		day = append(day, replayEvent{sid: "c-health", at: 30*time.Minute + time.Duration(i)*45*time.Second, took: 10 * time.Second, ask: ask})
	}
	slices.SortStableFunc(day, func(a, b replayEvent) int { return int(a.at - b.at) })
	return day
}

// replay runs day on a fresh tagging with the owner's setting doc: each turn's send (which tags a waiting turn on the
// spot), its end, and the settle timer a minute after it, in time order, then an hour more. It reports the model calls
// and each conversation's categories at the end.
func replay(t *testing.T, doc string, day []replayEvent) (int, map[string][]string) {
	x := newThrottled(t)
	x.setThrottle(doc)
	x.h.spaces["c-task"] = ""
	x.h.SetSessions(machine,
		proto.Session{SessionID: "c-main", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "c-health", Space: "health", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "c-bg", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "c-task", Assistant: true, Status: proto.StatusIdle})
	sids := []string{"c-main", "c-health", "c-bg", "c-task"}
	type step struct {
		at     time.Duration
		settle bool
		ev     replayEvent
	}
	var steps []step
	for _, ev := range day {
		steps = append(steps, step{at: ev.at, ev: ev}, step{at: ev.at + ev.took + time.Minute, settle: true, ev: ev})
	}
	slices.SortStableFunc(steps, func(a, b step) int { return int(a.at - b.at) })
	now := time.Duration(0)
	for _, s := range steps {
		x.advance(s.at-now, sids...)
		now = s.at
		if s.settle {
			x.c.TurnSettled(t.Context(), machine, s.ev.sid)
			continue
		}
		x.send(s.ev.sid)
		x.advance(s.ev.took, sids...)
		now += s.ev.took
		items := x.owner(s.ev.ask, "Done: "+s.ev.ask)
		if s.ev.auto != "" {
			items = x.auto(s.ev.auto, s.ev.ask, "Noted: "+s.ev.ask)
		}
		x.ends(s.ev.sid, items)
	}
	x.advance(time.Hour, sids...)
	cats := map[string][]string{}
	for _, sid := range sids {
		if x.h.waiting.Has(sid) {
			t.Fatalf("%s still waits after the replay", sid)
		}
		cats[sid] = x.categories(sid)
	}
	return x.model.calls(), cats
}

// Replaying the same two hours, tagging each turn at its end (as before) asks the model once per turn; the defaults
// ask it far less, and every conversation ends with the same categories. Conversations are paced on their own, so the
// replay runs each one alone to say where the calls go.
func TestReplayCallCountDrops(t *testing.T) {
	day := replayDay()
	totalBefore, totalAfter := 0, 0
	for _, sid := range []string{"c-main", "c-bg", "c-task", "c-health"} {
		var turns []replayEvent
		background := 0
		for _, ev := range day {
			if ev.sid == sid {
				turns = append(turns, ev)
				if ev.auto != "" {
					background++
				}
			}
		}
		before, beforeCats := replay(t, `{"skip_background":false,"debounce_seconds":0}`, turns)
		after, afterCats := replay(t, `{}`, turns)
		if before != len(turns) {
			t.Fatalf("%s: tagging each turn at its end asked the model %d times for %d turns", sid, before, len(turns))
		}
		for sid, cats := range beforeCats {
			if !slices.Equal(cats, afterCats[sid]) {
				t.Fatalf("%s ends with %q, want %q as when every turn is tagged", sid, afterCats[sid], cats)
			}
		}
		t.Logf("replay %-8s %2d turns (%2d background): %2d calls before, %2d with the defaults", sid, len(turns), background, before, after)
		totalBefore += before
		totalAfter += after
	}
	t.Logf("replay total: %d model calls before, %d with the defaults (%.0f%% fewer)",
		totalBefore, totalAfter, 100*float64(totalBefore-totalAfter)/float64(totalBefore))
	if totalAfter >= totalBefore*3/5 {
		t.Fatalf("the defaults asked the model %d times, want under three fifths of %d", totalAfter, totalBefore)
	}
}
