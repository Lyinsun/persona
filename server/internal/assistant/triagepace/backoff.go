package triagepace

import (
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxcontext"
)

// The backoffs of failed asks. Admission: a new item the hub holds back because the model failed on it and it has no
// rule tier to stand in is asked again in the next collection round once (a blip passes unnoticed), then AdmitLeast
// later, doubling up to AdmitMost, instead of every round. Routing: an external routing event that failed is tried
// again RouteLeast later, doubling up to RouteMost.
const (
	AdmitLeast = time.Minute
	AdmitMost  = 30 * time.Minute
	RouteLeast = time.Minute
	RouteMost  = 30 * time.Minute
)

// The rule-tiered items (a rule tier stands in while the model failed on them, RuleOf) are asked again on the first
// pass after the model answers anything, else RuledLeast after the last failure, the wait doubling with each pass
// whose retries got no answer, up to RuledMost: a model that keeps failing (a removed model answers 404 to every call)
// costs at most PerPass calls that often, besides the new items each round asks about once. PerPass is also how many
// stale items (sorted under older criteria) one triage pass sorts again.
const (
	RuledLeast = 10 * time.Minute
	RuledMost  = 2 * time.Hour
	PerPass    = 8
)

// Backoff is the wait after fails failures in a row (one or more): least after the first, doubling with each, at most
// most; jitter in [0, 1) spreads it by up to a tenth either way (0.5 is none), never past most, so failures that came
// together are not retried together.
func Backoff(fails int, least, most time.Duration, jitter float64) time.Duration {
	wait := least
	for n := 1; n < fails && wait < most; n++ {
		wait *= 2
	}
	wait = min(wait, most)
	return min(wait+time.Duration((jitter-0.5)*0.2*float64(wait)), most)
}

// AdmitHeld says whether held-back new item id still waits out the backoff of its failed asks at now, with the last
// failure's state and words, which the hub keeps showing for it (GET /api/v1/inbox triage) meanwhile.
func (b *Book) AdmitHeld(id string, now time.Time) (state, why string, held bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	h, ok := b.held[id]
	if !ok || !now.Before(h.until) {
		return "", "", false
	}
	return h.state, h.why, true
}

// AdmitFailed records that the model was asked about held-back new item id at now and failed with state and why: the
// first failure in a row is asked again the next round, the later ones wait AdmitLeast, doubling up to AdmitMost. Only
// a failed or slow call counts (inboxcontext.TriageFailed, TriageTimeout): no model or a held connection made no call.
// A hold not over yet (AdmitHeld) is left as it is.
func (b *Book) AdmitFailed(id, state, why string, now time.Time) {
	if state != inboxcontext.TriageFailed && state != inboxcontext.TriageTimeout {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held == nil {
		b.held = map[string]hold{}
	}
	h := b.held[id]
	if now.Before(h.until) {
		return
	}
	h = fail(h, now, AdmitMost, state, why)
	h.until = now // the first failure: the next round asks again
	if h.fails > 1 {
		h.until = now.Add(Backoff(h.fails-1, AdmitLeast, AdmitMost, b.draw()))
	}
	b.held[id] = h
	prune(b.held, now, AdmitMost)
}

// RouteRetry is when external routing event key, which failed at now, is tried again: RouteLeast after the first
// failure in a row, doubling up to RouteMost.
func (b *Book) RouteRetry(key string, now time.Time) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.routed == nil {
		b.routed = map[string]hold{}
	}
	h := fail(b.routed[key], now, RouteMost, "", "")
	h.until = now.Add(Backoff(h.fails, RouteLeast, RouteMost, b.draw()))
	b.routed[key] = h
	prune(b.routed, now, RouteMost)
	return h.until
}

// fail is h after one more failure at now, whose wait the caller sets. A run whose last wait ended more than most ago
// is over: this failure is the first of a new one.
func fail(h hold, now time.Time, most time.Duration, state, why string) hold {
	if !h.until.IsZero() && now.Sub(h.until) > most {
		h = hold{}
	}
	h.fails++
	h.state, h.why = state, why
	return h
}

// prune drops, once m holds more than maxTracked ids, those whose wait ended more than most ago.
func prune(m map[string]hold, now time.Time, most time.Duration) {
	if len(m) <= maxTracked {
		return
	}
	for k, h := range m {
		if now.Sub(h.until) > most {
			delete(m, k)
		}
	}
}

// RuledAnswered says the model answered: the rule-tiered items' turn is the next pass.
func (b *Book) RuledAnswered() {
	b.mu.Lock()
	b.ruled = hold{}
	b.mu.Unlock()
}

// DeferRuled puts the rule-tiered items' next retry at least RuledLeast after a failure at now.
func (b *Book) DeferRuled(now time.Time) {
	b.mu.Lock()
	if at := now.Add(RuledLeast); at.After(b.ruled.until) {
		b.ruled.until = at
	}
	b.mu.Unlock()
}

// RuledDue is the rule-tiered items one pass asks the model about again: none before their backoff is over, else the
// newest PerPass by updatedAt; the next ones wait twice as long as these did, unless the model answers meanwhile.
func RuledDue[T any](b *Book, ruled []T, now time.Time, updatedAt func(T) time.Time) []T {
	b.mu.Lock()
	defer b.mu.Unlock()
	var batch []T
	batch, b.ruled.fails, b.ruled.until = inboxcontext.RuledDueBatch(ruled, now, b.ruled.until, b.ruled.fails, RuledLeast,
		RuledMost, PerPass, updatedAt)
	return batch
}

// RuledWait is how long the rule-tiered items still wait at now (zero or less: the next pass retries them), and how
// many passes in a row their retries got no answer.
func (b *Book) RuledWait(now time.Time) (time.Duration, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ruled.until.Sub(now), b.ruled.fails
}

// EndRuledWait lets the next pass retry the rule-tiered items now; the count of failed passes stays.
func (b *Book) EndRuledWait() {
	b.mu.Lock()
	b.ruled.until = time.Time{}
	b.mu.Unlock()
}
