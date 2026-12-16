package fleetstate

import (
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// Superseded reports whether a session's stale needs-you wait is overtaken by its
// to-do's lifecycle.
//
//   - closed: the to-do is done or cancelled. A failed start still open for a
//     retry (done_at set with a start error and no cancel marker) is not closed
//     for this purpose, so its failure path keeps projecting.
//   - detached: this session's own agent link was released or dismissed.
//   - hasSuccessor: another active agent now works the same open to-do (a
//     reassignment). A detached link without a successor is an orphaned task, not
//     a hand-off, and keeps its wait until the existing orphan handling settles it.
func Superseded(closed, detached, hasSuccessor bool) bool {
	if closed {
		return true
	}
	return detached && hasSuccessor
}

// OwnedAgent is one agent link a to-do's projection needs. Active is true when the
// link is neither released nor dismissed.
type OwnedAgent struct {
	Machine string
	Session string
	Active  bool
}

// OwnedTask is one to-do's lifecycle state and its agent links. Closed is true for
// a terminal done/cancelled to-do (not a retryable failed start).
type OwnedTask struct {
	Closed bool
	Agents []OwnedAgent
}

// SupersededKeys returns the (machine, session) keys whose needs-you wait must
// leave the owner's attention because their to-do closed/cancelled or their link
// was let go while another active agent took the to-do.
//
// A session that actively owns a non-terminal to-do is protected: the same
// session can be reused across a closed history row and a current open task, and
// its live wait must not be suppressed by the old task's closure.
func SupersededKeys(tasks []OwnedTask) map[[2]string]struct{} {
	current := map[[2]string]bool{}
	for _, t := range tasks {
		if t.Closed {
			continue
		}
		for _, a := range t.Agents {
			if a.Session != "" && a.Active {
				current[[2]string{a.Machine, a.Session}] = true
			}
		}
	}
	out := map[[2]string]struct{}{}
	for _, t := range tasks {
		active := make([]OwnedAgent, 0, len(t.Agents))
		for _, a := range t.Agents {
			if a.Session != "" && a.Active {
				active = append(active, a)
			}
		}
		for _, a := range t.Agents {
			if a.Session == "" {
				continue
			}
			key := [2]string{a.Machine, a.Session}
			if current[key] {
				continue
			}
			if !Superseded(t.Closed, !a.Active, hasSuccessor(a, active)) {
				continue
			}
			out[key] = struct{}{}
		}
	}
	return out
}

// hasSuccessor reports whether a is replaced by a different active agent on the
// same to-do. Parallel workers stay active links, so this is only reached for
// released/dismissed links.
func hasSuccessor(a OwnedAgent, active []OwnedAgent) bool {
	for _, b := range active {
		if b.Machine != a.Machine || b.Session != a.Session {
			return true
		}
	}
	return false
}

// DowngradeState recomputes a session's unified state without the stale owner-wait
// triggers (pending cards and a blocked terminal), so a superseded session falls
// back to its real turn/host state instead of staying needs_you.
func DowngradeState(sess proto.Session, seenAt time.Time) string {
	cleared := sess
	cleared.PendingInteractions = 0
	if cleared.Status == proto.StatusBlocked {
		cleared.Status = ""
	}
	return AgentState(cleared, seenAt)
}
