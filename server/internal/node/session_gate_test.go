package node

import (
	"bytes"
	"context"
	"log"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// After a manager restart (a new Node attaches to a resident node's shared runtime host while
// the external runtime connection stays up), sessions reported afterwards must be pushed once
// the new connection's listing gate opens.
func TestRuntimeNewSessionPushedAfterHubReconnect(t *testing.T) {
	rh := sharedHost(t)
	a, hubA := runtimeNodeOn(t, rh)
	listed(t, a) // the manager's first sessions.list clears the listing gate
	rt := dialRuntimeAt(t, rh.path, map[string]any{
		"runtime":  agyRuntimeID,
		"agent":    agyAgent,
		"name":     "Antigravity",
		"version":  "0.1.0",
		"launcher": "agy",
		"caps":     map[string]any{"start": true, "send": true, "interrupt": true, "rename": true},
	})
	old := "agy-11111111-1111-4111-8111-111111111111"
	fresh := "agy-22222222-2222-4222-8222-222222222222"
	row := func(id string) map[string]any {
		return map[string]any{
			"session_id":         id,
			"status":             "idle",
			"cwd":                "/tmp",
			"title":              id[:12],
			"agent":              agyAgent,
			"started_by_persona": true,
		}
	}
	has := func(lists [][]proto.Session, id string) bool {
		for _, l := range lists {
			if slices.ContainsFunc(l, func(s proto.Session) bool { return s.SessionID == id }) {
				return true
			}
		}
		return false
	}
	_ = rt.peer.Notify("runtime.sessions", map[string]any{"sessions": []map[string]any{row(old)}})
	waitFor(t, "hub A pushed the old row", func() bool {
		hubA.mu.Lock()
		defer hubA.mu.Unlock()
		return has(hubA.lists, old)
	})

	// The manager restarts: the old connection ends, a new one attaches; the runtime connection stays.
	detachTestHub(rh, a)
	b, hubB := runtimeNodeOn(t, rh)
	listed(t, b)
	waitFor(t, "runtime told hub back", func() bool {
		st := rt.hubStates()
		return len(st) > 0 && st[len(st)-1]
	})

	_ = rt.peer.Notify("runtime.sessions", map[string]any{"sessions": []map[string]any{row(old), row(fresh)}})
	waitFor(t, "hub B pushed the new runtime row", func() bool {
		hubB.mu.Lock()
		defer hubB.mu.Unlock()
		return has(hubB.lists, fresh)
	})
	if _, ok := listed(t, b)[fresh]; !ok {
		t.Fatal("pushed to hub B but sessions.list misses the fresh row")
	}
}

// While a new connection's listing gate remains closed (sessionListingPending=true), pushes are
// suppressed, leave a rate-limited log entry that escalates to WARNING once the gate stays
// closed past sessionGateWarnAt, and sessions.exists fails closed (unavailable). Once the gate
// opens via sessions.list, the row is visible, gate-open is logged, and sessions.exists answers true.
func TestSessionGateClosedLogsRateLimitedWarning(t *testing.T) {
	oldEvery, oldWarn := sessionGateLogEvery, sessionGateWarnAt
	sessionGateLogEvery, sessionGateWarnAt = 120*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() {
		sessionGateLogEvery, sessionGateWarnAt = oldEvery, oldWarn
	})

	rh := sharedHost(t)
	a, _ := runtimeNodeOn(t, rh)
	listed(t, a)
	rt := dialRuntimeAt(t, rh.path, map[string]any{
		"runtime":  agyRuntimeID,
		"agent":    agyAgent,
		"name":     "Antigravity",
		"version":  "0.1.0",
		"launcher": "agy",
		"caps":     map[string]any{"start": true, "send": true, "interrupt": true, "rename": true},
	})
	detachTestHub(rh, a)
	b, hubB := runtimeNodeOn(t, rh)
	logs := &lockedLogBuffer{}
	b.logger = log.New(logs, "", 0)
	b.sessionListingPending.Store(true) // as Serve leaves it until the manager configures or lists
	b.mu.Lock()
	b.gateClosedSince = time.Now()
	b.mu.Unlock()

	fresh := "agy-33333333-3333-4333-8333-333333333333"
	pushFresh := func(title string) {
		_ = rt.peer.Notify("runtime.sessions", map[string]any{
			"sessions": []map[string]any{{
				"session_id":         fresh,
				"status":             "working",
				"cwd":                "/tmp",
				"agent":              agyAgent,
				"started_by_persona": true,
				"title":              title,
			}},
		})
	}

	// Burst of pushes inside one rate-limit window should produce at most one deferred log.
	for i := 0; i < 4; i++ {
		pushFresh("burst-" + strings.Repeat("x", i+1))
	}
	waitFor(t, "the registry has the fresh row", func() bool {
		return slices.ContainsFunc(rh.reg.appendSessions(nil), func(s proto.Session) bool { return s.SessionID == fresh })
	})
	waitFor(t, "closed session listing gate logged", func() bool {
		return strings.Contains(logs.String(), "sessionListingPending")
	})
	firstCount := strings.Count(logs.String(), "sessionListingPending")
	if firstCount != 1 {
		t.Fatalf("rate-limited log count inside one window = %d, want 1\nlogs:\n%s", firstCount, logs.String())
	}

	// While the gate is closed, sessions.exists has no fresh published inventory and fails closed.
	if _, err := b.sessionsExists(context.Background(), devicewire.SessionsExistsParams{SessionID: wireids.SessionID(fresh)}); err == nil {
		t.Fatal("expected sessions.exists error while listing gate has never opened")
	}

	// Advance past sessionGateWarnAt and sessionGateLogEvery without sleeping, then trigger
	// another suppressed push and verify it escalates to WARNING.
	b.mu.Lock()
	b.gateClosedSince = time.Now().Add(-2 * time.Minute)
	b.gateDropLogAt = time.Now().Add(-2 * time.Minute)
	b.mu.Unlock()
	pushFresh("after-warn")
	waitFor(t, "escalated WARNING logged when gate stayed closed", func() bool {
		return strings.Contains(logs.String(), "WARNING: session list publish blocked")
	})

	if got := hubB.listCount(); got != 0 {
		t.Fatalf("pushes to hub B while gate is closed = %d, want 0", got)
	}
	if _, inPull := listed(t, b)[fresh]; !inPull {
		t.Fatal("sessions.list pull did not return the fresh row")
	}
	if !strings.Contains(logs.String(), "session list gate opened") {
		t.Fatalf("expected gate-opened log after sessions.list, got:\n%s", logs.String())
	}
	// Once sessions.list populated the fresh probe inventory, sessions.exists confirms presence.
	reply, err := b.sessionsExists(context.Background(), devicewire.SessionsExistsParams{SessionID: wireids.SessionID(fresh)})
	if err != nil || !reply.Exists {
		t.Fatalf("sessions.exists after gate opened = (%+v, %v), want exists=true", reply, err)
	}
}
