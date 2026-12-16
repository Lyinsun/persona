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

// OwnedAgent is one agent link a to-do's projection needs. Active is false when the
// link was released or dismissed.
type OwnedAgent struct {
	machine string
	session string
	active  bool
}

// NewOwnedAgent builds an agent link for the supersession rule.
func NewOwnedAgent(machine, session string, active bool) OwnedAgent {
	return OwnedAgent{machine: machine, session: session, active: active}
}

// OwnedTask is one to-do's lifecycle state and its agent links. Closed is true for
// a terminal done/cancelled to-do (not a retryable failed start).
type OwnedTask struct {
	closed bool
	agents []OwnedAgent
}

// NewOwnedTask builds a to-do's supersession input.
func NewOwnedTask(closed bool, agents []OwnedAgent) OwnedTask {
	return OwnedTask{closed: closed, agents: agents}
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
		if t.closed {
			continue
		}
		for _, a := range t.agents {
			if a.session != "" && a.active {
				current[[2]string{a.machine, a.session}] = true
			}
		}
	}
	out := map[[2]string]struct{}{}
	for _, t := range tasks {
		active := make([]OwnedAgent, 0, len(t.agents))
		for _, a := range t.agents {
			if a.session != "" && a.active {
				active = append(active, a)
			}
		}
		for _, a := range t.agents {
			if a.session == "" {
				continue
			}
			key := [2]string{a.machine, a.session}
			if current[key] {
				continue
			}
			if !Superseded(t.closed, !a.active, hasSuccessor(a, active)) {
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
		if b.machine != a.machine || b.session != a.session {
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
