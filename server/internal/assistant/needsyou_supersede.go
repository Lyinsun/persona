package assistant

import (
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// needsYouSuperseded reports whether a session's stale needs-you wait is overtaken
// by its to-do's lifecycle.
//
//   - closed: the to-do is done or cancelled. A failed start still open for a
//     retry (DoneAt set with StartError and no cancel marker) is not closed for
//     this purpose, so its failure path keeps projecting.
//   - detached: this session's own agent link was released or dismissed.
//   - hasSuccessor: another active agent now works the same open to-do (a
//     reassignment). A detached link without a successor is an orphaned task, not
//     a hand-off, and keeps its wait until the existing orphan handling settles it.
func needsYouSuperseded(closed, detached, hasSuccessor bool) bool {
	if closed {
		return true
	}
	return detached && hasSuccessor
}

// supersededNeedsYouKeys returns the (machine, session) keys whose needs-you wait
// must leave the owner's attention because their to-do closed/cancelled or their
// link was let go while another active agent took the to-do.
//
// It reads the in-memory to-do book only and never starts a load, because session
// decoration runs on the hot list path; before the book is loaded it returns
// nothing and projection stays conservative. Keys use the canonical machine id the
// fleet report's todo links do.
func (s *Service) supersededNeedsYouKeys() map[[2]string]struct{} {
	raw := map[[2]string]struct{}{}
	if s == nil {
		return raw
	}
	b := &s.todos
	b.mu.RLock()
	if !b.loaded {
		b.mu.RUnlock()
		return raw
	}
	// A session may be reused across to-dos (a closed history row and a current
	// active link). It keeps its wait while it actively owns a non-terminal task,
	// so only keys with no such current link can be superseded.
	current := map[[2]string]bool{}
	for _, t := range b.todos {
		if t == nil {
			continue
		}
		terminal := t.DoneAt != nil && !t.failedStart()
		if terminal {
			continue
		}
		for _, a := range t.Agents {
			if a.SessionID != "" && a.ReleasedAt == nil && a.DismissedAt == nil {
				current[[2]string{a.MachineID, a.SessionID}] = true
			}
		}
	}
	for _, t := range b.todos {
		if t == nil {
			continue
		}
		closed := t.DoneAt != nil && !t.failedStart()
		active := make([]TodoAgent, 0, len(t.Agents))
		for _, a := range t.Agents {
			if a.SessionID != "" && a.ReleasedAt == nil && a.DismissedAt == nil {
				active = append(active, a)
			}
		}
		for _, a := range t.Agents {
			if a.SessionID == "" {
				continue
			}
			key := [2]string{a.MachineID, a.SessionID}
			if current[key] {
				continue
			}
			detached := a.ReleasedAt != nil || a.DismissedAt != nil
			if !needsYouSuperseded(closed, detached, hasActiveSuccessor(a, active)) {
				continue
			}
			raw[key] = struct{}{}
		}
	}
	b.mu.RUnlock()
	out := make(map[[2]string]struct{}, len(raw))
	for k := range raw {
		out[[2]string{s.canonical(k[0]), k[1]}] = struct{}{}
	}
	return out
}

// hasActiveSuccessor reports whether a is replaced by a different active agent on
// the same to-do. Parallel workers stay active links, so neither is detached and
// this predicate is only reached for released/dismissed links.
func hasActiveSuccessor(a TodoAgent, active []TodoAgent) bool {
	for _, b := range active {
		if b.MachineID != a.MachineID || b.SessionID != a.SessionID {
			return true
		}
	}
	return false
}

// supersededWaitState recomputes a session's unified state without the stale
// owner-wait triggers (pending cards and a blocked terminal), so a superseded
// session falls back to its real turn/host state instead of staying needs_you.
func supersededWaitState(sess proto.Session, seenAt time.Time) string {
	cleared := sess
	cleared.PendingInteractions = 0
	if cleared.Status == proto.StatusBlocked {
		cleared.Status = ""
	}
	return agentState(cleared, seenAt)
}
