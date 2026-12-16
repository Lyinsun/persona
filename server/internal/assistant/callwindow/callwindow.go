// Package callwindow spaces out background model calls made for one thing (a conversation, a task): at most one call
// per key per window. The first call after a quiet window runs at once; the ones asked for inside the window
// coalesce into one that runs when the window ends, with whatever the latest asker handed in. It reads the time and
// sets its timers through a Clock, so a test moves time by hand instead of sleeping.
//
//persona:layer library
package callwindow

import (
	"sync"
	"time"
)

// Clock is where a Window reads the time and sets its timers.
type Clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) Timer
}

// Timer is a timer a Clock set; Stop reports whether it stopped it before it fired.
type Timer interface {
	Stop() bool
}

// System is the machine's clock.
type System struct{}

// Now reads the machine's clock.
func (System) Now() time.Time { return time.Now() }

// AfterFunc runs f on its own goroutine after d.
func (System) AfterFunc(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }

// Window keeps, per key, when its last call ran and the call waiting for the window to end. The zero Window is ready
// and reads the machine's clock. Its lock is a leaf: f always runs without it.
type Window struct {
	mu      sync.Mutex
	clock   Clock
	keys    map[string]*slot
	stopped bool
}

type slot struct {
	last  time.Time // when the last call ran
	timer Timer     // the call waiting for the window to end; nil when none
	f     func()    // what that call runs: the latest asker's
}

// SetClock makes w read c; nil goes back to the machine's clock. Set it before the first Run.
func (w *Window) SetClock(c Clock) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.clock = c
}

// Now is the time on w's clock.
func (w *Window) Now() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.clockLocked().Now()
}

// AfterFunc sets a timer on w's clock.
func (w *Window) AfterFunc(d time.Duration, f func()) Timer {
	w.mu.Lock()
	c := w.clockLocked()
	w.mu.Unlock()
	return c.AfterFunc(d, f)
}

func (w *Window) clockLocked() Clock {
	if w.clock == nil {
		return System{}
	}
	return w.clock
}

// Run runs f for key now when key's last call is at least window ago (or there was none, or window is not positive),
// and reports true. Otherwise f waits for the window to end and Run reports false: a call already waiting takes f in
// place of what it had, so every Run inside one window comes down to one call, the latest's. Keys that stay quiet for
// a whole window are forgotten.
func (w *Window) Run(key string, window time.Duration, f func()) bool {
	w.mu.Lock()
	c := w.clockLocked()
	now := c.Now()
	w.forgetLocked(now, window)
	s := w.keys[key]
	if window <= 0 || s == nil || !now.Before(s.last.Add(window)) {
		if s == nil {
			if w.keys == nil {
				w.keys = map[string]*slot{}
			}
			s = &slot{}
			w.keys[key] = s
		}
		if s.timer != nil { // a waiting call is overtaken by this one, which covers it
			s.timer.Stop()
			s.timer, s.f = nil, nil
		}
		s.last = now
		w.mu.Unlock()
		f()
		return true
	}
	if w.stopped {
		w.mu.Unlock()
		return false
	}
	s.f = f
	if s.timer == nil {
		s.timer = c.AfterFunc(s.last.Add(window).Sub(now), func() { w.fire(key, s) })
	}
	w.mu.Unlock()
	return false
}

// fire runs the call that waited for s's window to end.
func (w *Window) fire(key string, s *slot) {
	w.mu.Lock()
	if w.keys[key] != s || s.f == nil {
		w.mu.Unlock()
		return
	}
	f := s.f
	s.timer, s.f = nil, nil
	s.last = w.clockLocked().Now()
	w.mu.Unlock()
	f()
}

// Stop drops every call waiting for its window to end, and every one asked for later: from now on Run runs only the
// calls it would run at once. For a process (or a test) that is ending.
func (w *Window) Stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	for _, s := range w.keys {
		if s.timer != nil {
			s.timer.Stop()
			s.timer, s.f = nil, nil
		}
	}
}

// Waiting reports whether a call for key waits for its window to end.
func (w *Window) Waiting(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.keys[key]
	return s != nil && s.timer != nil
}

// forgetLocked drops the keys with nothing waiting whose last call is more than an hour and a window ago, so a
// long-running process does not keep every key it ever saw.
func (w *Window) forgetLocked(now time.Time, window time.Duration) {
	if len(w.keys) < 256 {
		return
	}
	horizon := time.Hour + max(window, 0)
	for k, s := range w.keys {
		if s.timer == nil && now.Sub(s.last) > horizon {
			delete(w.keys, k)
		}
	}
}
