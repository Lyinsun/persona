package triagepace

import (
	"math/rand/v2"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/assistant/inboxcontext"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

// The tiers and item kinds the rules read, as the Inbox writes them (TierAction…, KindDM…).
const (
	tierAction  = "action"
	tierFYI     = "fyi"
	tierNoise   = "noise"
	kindDM      = "dm"
	kindMention = "mention"
	kindGroup   = "group"
	kindBot     = "bot"
)

// maxTracked is how many ids a map of the Book holds before it drops the ones whose wait is long over; tailBytes how
// much of an item's conversation text it keeps from its last sort, to find what came after.
const (
	maxTracked = 4096
	tailBytes  = 256
)

// Book is the Inbox's memory of its asks to the triage model: when the model last sorted each item, the backoff of the
// rule-tiered retries, and the failures of held-back new items and of external routing events. Its zero value is
// ready, and it is safe for concurrent use; callers holding the Inbox's own lock may call it.
type Book struct {
	mu     sync.Mutex
	sorts  map[string]sorting // item id → its last sort
	held   map[string]hold    // held-back new item id → its failed asks (admission)
	routed map[string]hold    // external routing event key → its failed tries
	ruled  hold               // the rule-tiered items' retries, all together
	jitter func() float64     // in [0, 1): math/rand/v2 unless a test pins it
}

// sorting is an item's last sort: when the model was asked (zero: the rules kept its grade since), and the end of its
// conversation text then.
type sorting struct {
	at   time.Time
	tail string
}

// hold is a run of failures: how many in a row, until when the next try waits, and the last one's state and words.
type hold struct {
	fails      int
	until      time.Time
	state, why string
}

// draw is a jitter in [0, 1). Under b.mu.
func (b *Book) draw() float64 {
	if b.jitter != nil {
		return b.jitter()
	}
	return rand.Float64()
}

// Move is an item's newest move as the rules read it without a model: whether it is a direct message, an @ of the
// owner or part of a group chat, the hub's rule tier for it, and its text.
type Move struct {
	direct, atOwner, group bool
	rule, text             string
}

// NewMove reads an item's newest move. kind is the item's (dm, mention, group, bot, mail, doc or a connector's own),
// text its newest move in a line (Preview), last its position and sorted the position last sorted (TriagedAt); lark is
// its Lark details (nil for any other source), mailDirect says a mail is addressed to the owner, and rule is the tier
// the hub's rules give the item (a connector's own rule, else by kind).
//
// A Lark item keeps at_me while it is open, so its @ of the owner is new only when the unread @ is the newest move or
// after the position last sorted; a Lark group's other moves are FYI by rule, a bot's noise. Any other source's rule
// tier action is an @ (a document or moment mention, a connector's rule such as "a human @-mentions you"), as is a
// connector's kind mention.
func NewMove(kind, text, last, sorted string, lark *assistantwire.InboxLark, mailDirect bool, rule string) Move {
	m := Move{direct: kind == kindDM || mailDirect, rule: rule, text: text}
	if lark == nil {
		m.group = kind == kindGroup || kind == kindMention
		m.atOwner = !m.direct && (rule == tierAction || kind == kindMention)
		return m
	}
	m.group = lark.IsGroup || kind == kindGroup || kind == kindMention
	at := lark.MentionPosition
	m.atOwner = !m.direct && lark.AtMe && at != "" && (at == last || inboxcontext.PositionAfter(at, sorted))
	switch {
	case m.direct || m.atOwner:
	case kind == kindBot:
		m.rule = tierNoise
	case m.group:
		m.rule = tierFYI
	}
	return m
}

// What a Step does.
const (
	stepAsk = iota
	stepKeep
	stepWait
)

// Step is what a triage pass does about an item whose newest move the model has not sorted: ask the model now, keep
// the item's grade by rule with no model call, or wait out the cooldown (a later pass asks).
type Step struct {
	do  int8
	why string
}

// Asks says the model sorts the item in this pass.
func (s Step) Asks() bool { return s.do == stepAsk }

// Keeps says the item keeps its grade by rule: its newest move counts as sorted, and no model is asked.
func (s Step) Keeps() bool { return s.do == stepKeep }

// Waits says the item stays as it is until a pass after the cooldown.
func (s Step) Waits() bool { return s.do == stepWait }

// Why is the reason, for logs and tests: first (never sorted), direct, mention, named (the owner's name or an alias),
// group (a group's FYI or noise keeps the grade), cooldown, or due (the cooldown is over).
func (s Step) Why() string { return s.why }

// Triage is the step for item id whose newest move m the model has not sorted. sorted says the item was sorted before
// (by the model or the rules); context is its conversation text, in which the owner's names (owner: their name and
// aliases, NamesOwner) are looked for in all that came since its last sort, not only the newest move; cooldown is the
// shortest wait between two model sorts of one item (Cooldown; zero sorts every change), counted from its last Asked.
// A step that keeps the grade counts as the item's sort: what came until now is not looked at again.
func (b *Book) Triage(id string, sorted bool, m Move, context string, owner []string, cooldown time.Duration, now time.Time) Step {
	b.mu.Lock()
	defer b.mu.Unlock()
	last := b.sorts[id]
	switch {
	case !sorted:
		return Step{stepAsk, "first"}
	case m.direct:
		return Step{stepAsk, "direct"}
	case m.atOwner:
		return Step{stepAsk, "mention"}
	case NamesOwner(m.text, owner) || NamesOwner(since(context, last.tail), owner):
		return Step{stepAsk, "named"}
	case m.group && m.rule != tierAction:
		b.sorted(id, sorting{at: last.at, tail: tailOf(context)}, now)
		return Step{stepKeep, "group"}
	case !last.at.IsZero() && now.Before(last.at.Add(cooldown)):
		return Step{stepWait, "cooldown"}
	}
	return Step{stepAsk, "due"}
}

// Asked records that the model was asked to sort item id, whose conversation text is context, at now: its next sort
// waits the cooldown from then.
func (b *Book) Asked(id, context string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sorted(id, sorting{at: now, tail: tailOf(context)}, now)
}

// sorted keeps s as item id's last sort. Under b.mu.
func (b *Book) sorted(id string, s sorting, now time.Time) {
	if b.sorts == nil {
		b.sorts = map[string]sorting{}
	}
	b.sorts[id] = s
	if len(b.sorts) > maxTracked {
		for k, x := range b.sorts {
			if now.Sub(x.at) > CooldownMaxMinutes*time.Minute {
				delete(b.sorts, k)
			}
		}
	}
}

// since is what context holds after tail, the end it had at the item's last sort: all of it when there is no tail
// (never sorted here, or the hub restarted) or the conversation scrolled past it.
func since(context, tail string) string {
	if i := strings.LastIndex(context, tail); tail != "" && i >= 0 {
		return context[i+len(tail):]
	}
	return context
}

// tailOf is the last tailBytes of context, cut at a rune boundary.
func tailOf(context string) string {
	cut := max(len(context)-tailBytes, 0)
	for cut < len(context) && !utf8.RuneStart(context[cut]) {
		cut++
	}
	return context[cut:]
}

// Named is NamesOwner over names, as a test of a message's text.
func Named(names []string) func(string) bool {
	return func(text string) bool { return NamesOwner(text, names) }
}

// NamesOwner says whether text names the owner: one of names (their name and aliases) as a whole word, ignoring case.
// A name of fewer than two letters never matches. A neighbouring Han, kana or Hangul letter is a word boundary, so a
// name in a script written without spaces matches inside a sentence.
func NamesOwner(text string, names []string) bool {
	lower := strings.ToLower(text)
	for _, n := range names {
		n = strings.ToLower(strings.TrimSpace(n))
		if utf8.RuneCountInString(n) < 2 {
			continue
		}
		for from := 0; from < len(lower); {
			i := strings.Index(lower[from:], n)
			if i < 0 {
				break
			}
			start, end := from+i, from+i+len(n)
			before, _ := utf8.DecodeLastRuneInString(lower[:start])
			after, _ := utf8.DecodeRuneInString(lower[end:])
			if !spacedLetter(before, start > 0) && !spacedLetter(after, end < len(lower)) {
				return true
			}
			_, size := utf8.DecodeRuneInString(lower[start:])
			from = start + size
		}
	}
	return false
}

// spacedLetter says a rune next to a match (present: there is one) continues its word: a letter or digit of a script
// that separates its words with spaces.
func spacedLetter(r rune, present bool) bool {
	return present && (unicode.IsLetter(r) || unicode.IsDigit(r)) &&
		!unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}
