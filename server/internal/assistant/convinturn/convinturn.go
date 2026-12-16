// Package convinturn owns the identity and claim policy for cross-conversation relay
// messages (conversation_send) that reach a running Space or assistant turn inside that
// turn. The relay queue itself and its persistence stay in the assistant root package
// (they are Service state); this package holds the pure key namespace and the bounded
// selection rule so the in-turn wiring has one tested definition of "which queued
// message this tool call may show".
//
// A conversation relay is held in the shared inturn.Book under Key(onceID); when the
// receiving conversation's next Persona tool call runs, the root claims the same message
// out of the durable relay queue (dropQueued) and only then appends the rendered relay
// text. The book's destructive Take and the queue removal are the two once-only guards.
//
//persona:layer library
package convinturn

import "strings"

// KeyPrefix namespaces conversation-relay entries inside the shared in-turn book, beside
// the A2A delivery keys and the "card:" keys.
const KeyPrefix = "conv:"

// Key returns the in-turn book key for a relay's stable delivery identity (relayMsgID).
func Key(onceID string) string { return KeyPrefix + onceID }

// IsKey reports whether a book key is a conversation-relay entry.
func IsKey(key string) bool { return strings.HasPrefix(key, KeyPrefix) }

// OnceID returns the relay delivery identity behind a book key.
func OnceID(key string) string { return strings.TrimPrefix(key, KeyPrefix) }

// SelectClaim finds onceID in the durable queue's oldest-first identity list. It returns
// the index (-1 when absent, meaning the normal delivery already removed it) and whether
// the in-turn path may claim the entry. A match at index 0 while the queue head is being
// drained by a drain goroutine is not claimed in-turn: the normal delivery owns that head
// and claiming it would risk showing the message twice.
func SelectClaim(queueOnceIDs []string, onceID string, drainingHead bool) (index int, allow bool) {
	for i, id := range queueOnceIDs {
		if id == onceID {
			if i == 0 && drainingHead {
				return i, false
			}
			return i, true
		}
	}
	return -1, false
}

// Reservation records only the identities of rows still in the durable
// queue. A hook acknowledges these after writing its result. A timeout
// leaves the rows in their original order.
type Reservation map[string]struct{}

func (r Reservation) Includes(id string) bool { _, ok := r[id]; return ok }
func (r Reservation) Add(id string)           { r[id] = struct{}{} }

// Select partitions rows under the relay lock. An in-turn batch cannot
// overtake a drain. An individual removal only protects the owned head.
// Return a separate slice so reservation or a failed save leaves q intact.
func Select[T any](q []T, draining, batch bool, take func(T) bool) (taken, kept []T) {
	if draining && batch {
		return nil, q
	}
	kept = make([]T, 0, len(q))
	for i, m := range q {
		if i == 0 && draining || !take(m) {
			kept = append(kept, m)
		} else {
			taken = append(taken, m)
		}
	}
	return taken, kept
}
