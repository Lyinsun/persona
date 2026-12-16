package triagepace

import (
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

var owner = []string{"Alex Example", "Lex", "阿勒"}

// sortedOnce is t after its first sort by the model at clock's now.
func sortedOnce(t *testing.T, b *Book, model *fakeModel, th *thread, clock *fakeClock) {
	t.Helper()
	th.move("hello", false)
	if asked := pass(b, model, []*thread{th}, owner, DefaultCooldown, clock.Now()); !slices.Equal(asked, []string{th.id}) {
		t.Fatalf("first sort of %s: asked %v", th.id, asked)
	}
}

// An item the model sorted waits the cooldown: moves within it are not sorted, and the first pass after it sorts them
// all with one call. A zero cooldown sorts every change.
func TestCooldownSuppressesResort(t *testing.T) {
	clock, model, b := newClock(), &fakeModel{}, &Book{}
	gh := &thread{id: "github:pr-1", kind: "comment", answer: tierFYI}
	sortedOnce(t, b, model, gh, clock)
	for range 4 { // a comment every two minutes: each pass finds it within the cooldown
		clock.Advance(2 * time.Minute)
		gh.move("another comment", false)
		if asked := pass(b, model, []*thread{gh}, owner, DefaultCooldown, clock.Now()); len(asked) != 0 {
			t.Fatalf("at %v: asked %v within the cooldown", clock.Now(), asked)
		}
	}
	step := b.Triage(gh.id, true, NewMove(gh.kind, gh.text, gh.last(), gh.triaged(), nil, false, ""), gh.context, owner, DefaultCooldown, clock.Now())
	if !step.Waits() || step.Why() != "cooldown" {
		t.Fatalf("step within the cooldown: %+v", step)
	}
	if model.calls != 1 || !gh.unsorted() {
		t.Fatalf("within the cooldown: %d call(s), unsorted %v", model.calls, gh.unsorted())
	}
	clock.Advance(2 * time.Minute) // ten minutes after the first sort
	if asked := pass(b, model, []*thread{gh}, owner, DefaultCooldown, clock.Now()); len(asked) != 1 || model.calls != 2 || gh.unsorted() {
		t.Fatalf("after the cooldown: asked %v, %d call(s), unsorted %v", asked, model.calls, gh.unsorted())
	}

	// Off (0): every change is sorted again, as before.
	clock2, model2, b2 := newClock(), &fakeModel{}, &Book{}
	gh2 := &thread{id: "github:pr-2", kind: "comment", answer: tierFYI}
	sortedOnce(t, b2, model2, gh2, clock2)
	for range 3 {
		clock2.Advance(time.Minute)
		gh2.move("more", false)
		pass(b2, model2, []*thread{gh2}, owner, 0, clock2.Now())
	}
	if model2.calls != 4 {
		t.Fatalf("cooldown 0: %d call(s), want 4", model2.calls)
	}
}

// What is aimed at the owner is sorted at once, inside the cooldown: a direct message (chat or mail), a new @ of the
// owner (a Lark at_me at the newest move, a document or moment mention, a connector's rule, a connector mention), and
// a message naming the owner or one of their aliases.
func TestImmediatePathsBypassCooldown(t *testing.T) {
	cases := []struct {
		name, why, text string
		th              *thread
		atMe            bool
	}{
		{name: "lark direct message", why: "direct", th: &thread{kind: "dm", lark: &assistantwire.InboxLark{}}},
		{name: "connector direct message", why: "direct", th: &thread{kind: "dm"}},
		{name: "mail to the owner", why: "direct", th: &thread{kind: "mail", mailDirect: true, rule: tierFYI}},
		{name: "lark group @ of the owner", why: "mention", atMe: true, th: &thread{kind: "group", lark: &assistantwire.InboxLark{IsGroup: true}}},
		{name: "document mention", why: "mention", th: &thread{kind: "doc", rule: tierAction}},
		{name: "connector rule aims it at the owner", why: "mention", th: &thread{kind: "review_requested", rule: tierAction}},
		{name: "connector chat mention", why: "mention", th: &thread{kind: "mention"}},
		{name: "names the owner", why: "named", text: "can Alex Example sign this off?", th: &thread{kind: "group", lark: &assistantwire.InboxLark{IsGroup: true}}},
		{name: "names an alias", why: "named", text: "lex, the build is red again", th: &thread{kind: "comment"}},
		{name: "names an alias in a sentence without spaces", why: "named", text: "阿勒看一下这个", th: &thread{kind: "bot"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock, model, b := newClock(), &fakeModel{}, &Book{}
			tc.th.id, tc.th.answer = "item", tierAction
			sortedOnce(t, b, model, tc.th, clock)
			clock.Advance(30 * time.Second) // well inside the cooldown
			tc.th.move(cmpText(tc.text, "the newest move"), tc.atMe)
			m := NewMove(tc.th.kind, tc.th.text, tc.th.last(), tc.th.triaged(), tc.th.lark, tc.th.mailDirect, tc.th.rule)
			if step := b.Triage(tc.th.id, true, m, tc.th.context, owner, DefaultCooldown, clock.Now()); !step.Asks() || step.Why() != tc.why {
				t.Fatalf("step %+v, want asks (%s)", step, tc.why)
			}
			if asked := pass(b, model, []*thread{tc.th}, owner, DefaultCooldown, clock.Now()); len(asked) != 1 || model.calls != 2 {
				t.Fatalf("asked %v, %d call(s): not sorted at once", asked, model.calls)
			}
		})
	}
}

func cmpText(text, or string) string {
	if text != "" {
		return text
	}
	return or
}

// A Lark item keeps at_me while it is open: an older @ does not make later chatter immediate.
func TestOldMentionIsNotNew(t *testing.T) {
	clock, model, b := newClock(), &fakeModel{}, &Book{}
	g := &thread{id: "lark:group", kind: "mention", lark: &assistantwire.InboxLark{IsGroup: true}, answer: tierAction}
	g.move("@Alex Example please look", true)
	pass(b, model, []*thread{g}, owner, DefaultCooldown, clock.Now())
	clock.Advance(time.Minute)
	g.move("lunch anyone?", false)
	m := NewMove(g.kind, g.text, g.last(), g.triaged(), g.lark, false, tierAction)
	if step := b.Triage(g.id, true, m, g.context, owner, DefaultCooldown, clock.Now()); !step.Keeps() {
		t.Fatalf("chatter after an old @: %+v, want keeps", step)
	}
}

// A group chat's FYI or noise without an @ of the owner keeps the item's grade by rule: no model call, during the
// cooldown or after it; the item's first sort still asks.
func TestGroupNoiseKeepsGrade(t *testing.T) {
	cases := []struct {
		name string
		th   *thread
	}{
		{"lark group chatter", &thread{kind: "group", lark: &assistantwire.InboxLark{IsGroup: true}}},
		{"lark group @all", &thread{kind: "mention", lark: &assistantwire.InboxLark{IsGroup: true, AtAll: true}}},
		{"lark bot in a group", &thread{kind: "bot", lark: &assistantwire.InboxLark{IsGroup: true}}},
		{"connector group, FYI by its rule", &thread{kind: "group", rule: tierFYI}},
		{"connector group, noise by its rule", &thread{kind: "group", rule: tierNoise}},
		{"connector group, no rule", &thread{kind: "group"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock, model, b := newClock(), &fakeModel{}, &Book{}
			tc.th.id, tc.th.answer = "item", tierAction
			sortedOnce(t, b, model, tc.th, clock)
			for _, after := range []time.Duration{time.Minute, time.Hour} {
				clock.Advance(after)
				tc.th.move("the usual chatter", false)
				if asked := pass(b, model, []*thread{tc.th}, owner, DefaultCooldown, clock.Now()); len(asked) != 0 {
					t.Fatalf("%v later: asked %v", after, asked)
				}
				if tc.th.unsorted() || tc.th.tier != tierAction {
					t.Fatalf("%v later: unsorted %v, tier %q (want the grade kept)", after, tc.th.unsorted(), tc.th.tier)
				}
			}
			if model.calls != 1 {
				t.Fatalf("%d model call(s), want only the first sort", model.calls)
			}
		})
	}
}

func TestNamesOwner(t *testing.T) {
	for text, want := range map[string]bool{
		"ping Lex please":       true,
		"@lex":                  true,
		"Lexicon update":        false, // inside another word
		"flex box":              false,
		"阿勒你好":                  true,
		"alex example, look":    true,
		"nothing for you today": false,
	} {
		if got := NamesOwner(text, owner); got != want {
			t.Errorf("NamesOwner(%q) = %v, want %v", text, got, want)
		}
	}
	if NamesOwner("a b c", []string{"a", " "}) {
		t.Errorf("a one-letter name matched")
	}
}

func TestSettingsDefaultsAndRanges(t *testing.T) {
	var s Settings
	if Cooldown(s) != 10*time.Minute || RecheckEvery(s) != 60*time.Minute {
		t.Fatalf("defaults: cooldown %v, recheck %v", Cooldown(s), RecheckEvery(s))
	}
	zero, two, tooBig := 0, 2, 5000
	s.InboxTriageCooldownMinutes, s.InboxRecheckMinutes = &zero, &two
	if Cooldown(s) != 0 || RecheckEvery(s) != DefaultRecheck {
		t.Fatalf("0 and an out-of-range 2: cooldown %v, recheck %v", Cooldown(s), RecheckEvery(s))
	}
	s.InboxTriageCooldownMinutes = &tooBig
	if Cooldown(s) != DefaultCooldown {
		t.Fatalf("out of range cooldown: %v", Cooldown(s))
	}
	var keys []string
	for _, name := range IntNames {
		keys = append(keys, CatalogKey(name))
		if *Field(&s, name) == nil {
			t.Fatalf("%s: no field", name)
		}
	}
	if !slices.Equal(keys, []string{"inbox.triage_cooldown_minutes", "inbox.recheck_minutes"}) {
		t.Fatalf("keys %v", keys)
	}
}
