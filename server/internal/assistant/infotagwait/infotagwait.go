// Package infotagwait keeps which assistant conversations have a turn that ended and is not tagged with its
// information categories yet (#13246, docs/assistant/health.md "Information categories"), and settles that wait when
// someone needs the answer instead of when a timer fires.
//
// While a turn waits to be tagged, the conversation's categories are not known, and the manager tells the node so on
// every send (categories_unknown). The node takes unknown as stricter than what its live process runs with: a
// process at work, a background task included, refuses the message, and an idle one is stopped and started cold.
// The turn used to be tagged only once it had stayed still for the done delay (a minute by default), so the owner's
// quick follow-up met one of the two every time; with a background Agent running it waited in the undelivered queue
// for minutes. Resolve lets the send tag the waiting turn itself, sharing one run with every other caller at the same
// time (the settle timer included), and waits a bounded time for it: the send then carries the categories the turn
// really has, and only a tagging that fails or is late leaves them unknown, which fails closed as before.
//
// The Book also keeps what the next tagging must cover, so one model call can tag several turns: the turns that ended
// since a tagging last covered them (Turns, Covered), the background turns settled without a call whose text still
// waits for one (Defer: the conversation still counts as waiting for every use that reads Has, only a send takes its
// categories as they are), and the debounce of the tagging a turn's end starts (Debounce, internal/assistant/callwindow).
//
//persona:layer application
package infotagwait

import (
	"context"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/callwindow"
)

// Book is the conversations whose latest turn waits to be tagged, by session id. The zero Book is ready and reads the
// machine's clock. No method calls out while holding its lock, except into its own clock and debounce, whose locks
// are leaves.
type Book struct {
	mu      sync.Mutex
	gen     uint64
	waiting map[string]uint64        // session id -> the turn end it waits on (gen when it was marked)
	flights map[string]chan struct{} // session id -> the tagging under way, closed when it is over
	backlog map[string]*backlog      // session id -> the turns no tagging covered yet
	starts  callwindow.Window        // the debounce of the tagging turn ends start, by session id
	stopped bool                     // Stop: no backstop is set any more
}

// backlog is what the next tagging of one conversation must cover.
type backlog struct {
	turns    int              // turn ends since a tagging last covered them
	deferred time.Time        // when a background turn was first settled without a call; zero when none waits
	backstop callwindow.Timer // the merged call deferred turns get at the latest; nil when none is set
}

// SetClock makes the Book read c (its debounce and its deferred turns' backstop); nil is the machine's clock.
func (b *Book) SetClock(c callwindow.Clock) { b.starts.SetClock(c) }

// Set marks conversation sid as waiting for its latest turn to be tagged (on), or as tagged (off). Each mark is a new
// turn end: a tagging that began before it does not clear it, and the next tagging covers one more turn.
func (b *Book) Set(sid string, on bool) {
	if sid == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !on {
		delete(b.waiting, sid)
		return
	}
	b.markLocked(sid)
	b.backlogLocked(sid).turns++
}

func (b *Book) markLocked(sid string) {
	if b.waiting == nil {
		b.waiting = map[string]uint64{}
	}
	b.gen++
	b.waiting[sid] = b.gen
}

func (b *Book) backlogLocked(sid string) *backlog {
	if b.backlog == nil {
		b.backlog = map[string]*backlog{}
	}
	l := b.backlog[sid]
	if l == nil {
		l = &backlog{}
		b.backlog[sid] = l
	}
	return l
}

// Has reports whether conversation sid waits for a turn to be tagged: one that ended and was not settled yet, or a
// background turn settled without a call (Defer) that no tagging covered yet. Everything that reads a conversation
// as a whole goes by it, so a deferred turn is as unknown there as an untagged one.
func (b *Book) Has(sid string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.waiting[sid]
	return ok || b.backlog[sid] != nil && !b.backlog[sid].deferred.IsZero()
}

// Turns is how many turns of conversation sid ended since a tagging last covered them: what the next tagging reads.
// It is at least one, the latest turn, which is what a tagging read before there was a backlog.
func (b *Book) Turns(sid string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if l := b.backlog[sid]; l != nil && l.turns > 1 {
		return l.turns
	}
	return 1
}

// Covered records that a tagging covered conversation sid's n oldest waiting turns: a model call tagged their text,
// or nothing a call could add was missing. When none is left, no deferred turn waits and its backstop is stopped.
func (b *Book) Covered(sid string, n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.backlog[sid]
	if l == nil {
		return
	}
	l.turns = max(l.turns-n, 0)
	if l.turns > 0 {
		return
	}
	if l.backstop != nil {
		l.backstop.Stop()
	}
	delete(b.backlog, sid)
}

// Defer records that conversation sid's waiting turns are background turns settled without a model call: a send takes
// the conversation's categories as they are, while Has keeps reporting it waiting until a tagging covers them
// (Covered). It reports whether they are due for a call instead: the first of them was deferred at least after ago.
// Otherwise it makes sure tag runs once for them when that time comes, as if a turn had just ended; the
// conversation's next tagging covers them sooner.
func (b *Book) Defer(ctx context.Context, sid string, after time.Duration, tag func(context.Context) bool) (due bool) {
	if sid == "" {
		return true
	}
	now := b.starts.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.backlogLocked(sid)
	if l.deferred.IsZero() {
		l.deferred = now
	}
	wait := l.deferred.Add(after).Sub(now)
	if wait <= 0 {
		return true
	}
	if l.backstop == nil && !b.stopped {
		ctx = context.WithoutCancel(ctx)
		l.backstop = b.starts.AfterFunc(wait, func() {
			b.mu.Lock()
			if b.backlog[sid] != l {
				b.mu.Unlock()
				return
			}
			l.backstop = nil
			b.markLocked(sid)
			b.mu.Unlock()
			b.Start(ctx, sid, tag)
		})
	}
	return false
}

// Debounce starts settling conversation sid's wait the way Start does, at most once per window: at once when no
// tagging started from here in the last window, otherwise when the window ends, for every turn that ended inside it
// (internal/assistant/callwindow). Until then sid waits as an untagged turn does, and a Resolve (a send, the settle
// timer) still tags it on the spot. A window that is not positive starts it at once; a conversation that waits for
// nothing starts nothing and leaves the window as it was.
func (b *Book) Debounce(ctx context.Context, sid string, window time.Duration, tag func(context.Context) bool) {
	b.mu.Lock()
	_, waiting := b.waiting[sid]
	b.mu.Unlock()
	if sid == "" || !waiting {
		return
	}
	ctx = context.WithoutCancel(ctx)
	b.starts.Run(sid, window, func() { b.Start(ctx, sid, tag) })
}

// Stop stops the Book's timers, the debounce's and the backstops', for a process (or a test) that is ending: turns
// still waiting stay waiting, and a Resolve still tags them.
func (b *Book) Stop() {
	b.starts.Stop()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopped = true
	for _, l := range b.backlog {
		if l.backstop != nil {
			l.backstop.Stop()
			l.backstop = nil
		}
	}
}

// Now is the time on the Book's clock.
func (b *Book) Now() time.Time { return b.starts.Now() }

// Resolve settles conversation sid's wait and reports whether it is over: true at once when sid waits for nothing.
// Otherwise tag runs (or the run already under way is joined): it tags the conversation's latest turn and reports
// whether nothing is left to tag; false (the turn could not be read or tagged, or a newer turn is running) leaves sid
// waiting. The caller waits at most wait, or until ctx ends, and gets false when the run is not over by then. The run
// itself is not cut by the caller giving up: it goes on under ctx's values without its cancellation, so a slow tagging
// still settles the wait for the next caller. A turn that ends while the run is under way keeps sid waiting. Deferred
// background turns (Defer) are no wait here: they are settled for a send, though Has still reports them.
func (b *Book) Resolve(ctx context.Context, sid string, wait time.Duration, tag func(context.Context) bool) bool {
	if sid == "" {
		return true
	}
	done, waiting := b.begin(ctx, sid, tag)
	if !waiting {
		return true
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	_, waiting = b.waiting[sid]
	return !waiting // deferred background turns are settled for a send (Defer)
}

// Start begins settling conversation sid's wait the way Resolve does, without anyone waiting for it: when a turn ends,
// so a send that comes soon after joins a tagging already under way instead of starting it on its own path. Nothing
// happens when sid waits for nothing or a run is already under way. It reports whether sid waits.
func (b *Book) Start(ctx context.Context, sid string, tag func(context.Context) bool) bool {
	if sid == "" {
		return false
	}
	_, waiting := b.begin(ctx, sid, tag)
	return waiting
}

// begin starts the run settling sid's wait, or finds the one under way, and returns the channel closed when that run is
// over. waiting is false when sid waits for nothing (no run).
func (b *Book) begin(ctx context.Context, sid string, tag func(context.Context) bool) (done chan struct{}, waiting bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	gen, ok := b.waiting[sid]
	if !ok {
		return nil, false
	}
	done, running := b.flights[sid]
	if !running {
		done = make(chan struct{})
		if b.flights == nil {
			b.flights = map[string]chan struct{}{}
		}
		b.flights[sid] = done
		go b.run(context.WithoutCancel(ctx), sid, gen, done, tag)
	}
	return done, true
}

// run is one tagging of sid's turn end gen: it clears the wait only when tag settled it and no turn ended since.
func (b *Book) run(ctx context.Context, sid string, gen uint64, done chan struct{}, tag func(context.Context) bool) {
	settled := false
	defer func() {
		b.mu.Lock()
		if settled && b.waiting[sid] == gen {
			delete(b.waiting, sid)
		}
		delete(b.flights, sid)
		b.mu.Unlock()
		close(done)
	}()
	settled = tag(ctx)
}
