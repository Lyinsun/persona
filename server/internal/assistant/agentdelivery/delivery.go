package agentdelivery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// Request adapts a recoverable delivery to the existing session.send_once
// transport. An empty id is an ordinary, non-idempotent manager message.
func Request(plainMethod, onceMethod, id, sessionID, text string) (string, map[string]any) {
	params := map[string]any{"session_id": sessionID, "text": text}
	if id == "" {
		return plainMethod, params
	}
	params["client_msg_id"] = id
	return onceMethod, params
}

// WakeID keeps every retry of one persisted wake on the same message. Attempt
// counts are incremented only in memory until acknowledgement, so managers
// restoring the same due row derive the same identity. PostgreSQL timestamps
// retain microseconds; truncation keeps that identity across the round trip.
func WakeID(e db.SessionWork, kind string) string {
	attempt := e.Wakes
	if kind != "woke" {
		attempt = e.Retries
	}
	turn := e.TurnAt.Truncate(time.Microsecond).UnixNano()
	if kind == "continued" {
		// Keep the transient retry identity readable by an earlier manager after a
		// rolling upgrade, including its already-persisted hub send receipts.
		return fmt.Sprintf("model-retry:%s:%d:%d", e.SessionID, turn, attempt)
	}
	identity := fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%d", e.MachineID, e.SessionID, kind, turn, attempt)
	sum := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("work-wake:%s:%x", kind, sum[:12])
}

// DeliverWake sends e's due wake and settles its durable row. current reads the
// latest manager state, save persists a retry or acknowledgement, and send uses
// the hub's once-only guard. The due row is retained until send acknowledges it;
// a cancelled, deferred, missing, or newer turn is never settled by this attempt,
// including when its send fails while that change is in flight.
func DeliverWake(ctx context.Context, e db.SessionWork, kind string, now time.Time, rateLimited bool, launcher string,
	current func() (db.SessionWork, bool), save func(db.SessionWork), send func(context.Context, string) error) (int, bool, error) {
	latest, ok := current()
	if !sameActiveTurn(latest, ok, e.TurnAt) {
		return 0, false, nil
	}
	attempt := max(e.Retries, e.Wakes)
	if err := send(ctx, WakeID(e, kind)); err != nil {
		latest, ok = current()
		if !sameActiveTurn(latest, ok, e.TurnAt) {
			return attempt, false, err
		}
		at := now.Add(2 * time.Minute).UTC()
		e.WakeAt, e.Work.WakeAt = &at, at
		if kind == "woke" {
			e.Wakes--
		} else {
			e.Retries--
		}
		save(e)
		return attempt, false, err
	}
	latest, ok = current()
	if sameActiveTurn(latest, ok, e.TurnAt) {
		if kind == "continued" && rateLimited {
			e.RateLimitRetries++
			e.RateLimitLauncher = launcher
		}
		e.WakeAt, e.Work.WakeAt = nil, time.Time{}
		if e.Work.On == proto.WaitTransient {
			e.Work.Attempts, e.Work.Max = 0, 0
		}
		save(e)
	}
	return attempt, true, nil
}

func sameActiveTurn(latest db.SessionWork, ok bool, turnAt time.Time) bool {
	return ok && latest.TurnAt.Equal(turnAt) && latest.WakeAt != nil && latest.Work.RetiredAt.IsZero() && !latest.Work.Deferred
}

// ReanswerKey identifies one changed answer independently of delivery language.
func ReanswerKey(id, canonicalText string) string {
	sum := sha256.Sum256([]byte(canonicalText))
	return id + "_" + hex.EncodeToString(sum[:6])
}

// ReanswerMessageID is the hub once-only identity of a changed answer.
func ReanswerMessageID(key string) string { return "reanswer:" + key }

// Reservations serializes identical reanswer delivery within one manager. The
// zero value is ready for use. A successful reservation remains marked; a real
// failure releases it, while process recovery relies on ReanswerMessageID.
type Reservations struct {
	mu   sync.Mutex
	keys map[string]struct{}
}

// Do reserves key before deliver. It reports whether this call attempted
// delivery; an identical overlapping or completed call is a no-op. Failure and
// panic release the reservation, so neither leaves a permanent stuck key.
func (r *Reservations) Do(key string, deliver func() error) (bool, error) {
	r.mu.Lock()
	if _, exists := r.keys[key]; exists {
		r.mu.Unlock()
		return false, nil
	}
	if r.keys == nil {
		r.keys = map[string]struct{}{}
	}
	r.keys[key] = struct{}{}
	r.mu.Unlock()
	completed := false
	defer func() {
		if !completed {
			r.mu.Lock()
			delete(r.keys, key)
			r.mu.Unlock()
		}
	}()
	if err := deliver(); err != nil {
		return true, err
	}
	completed = true
	return true, nil
}

// AnswerDelivered is what a hub is told of a recorded answer whose receipt says delivery (#25289), as
// assistantwire.TodoAnswerDelivery's Delivered and Handed, the way the answer to the write itself says it: "yes" once
// its Agent has it (sent); "none" and handed when no Agent could take it and the to-do's supervisor has it (none, a 200
// that says delivered "none"); "none" alone when the Agent's computer refused it before anything was typed (blocked,
// a refusal that says delivered "none"). False while it is still pending, or for a delivery it does not know.
func AnswerDelivered(delivery string) (delivered string, handed, ok bool) {
	switch delivery {
	case "sent":
		return "yes", false, true
	case "none":
		return "none", true, true
	case "blocked":
		return "none", false, true
	}
	return "", false, false
}
