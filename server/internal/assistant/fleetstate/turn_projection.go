package fleetstate

import (
	"strings"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// TurnError is the model API error that cut s's latest turn off, while it has
// stopped (unread or idle): not finished (#1516), and its kind when the agent's
// record gives one. The node's word comes first: the agent's own record said the
// turn failed (Codex, #2185). Otherwise its last words when they are the error, as
// Claude Code writes it; only an answer that starts with the error counts: a reply
// that talks about one ("fixed the crash on API Error: …") is a reply.
func TurnError(sess proto.Session) (text, kind string) {
	if sess.State != proto.StateUnread && sess.State != proto.StateIdle {
		return "", ""
	}
	return models.LatestTurnError(sess)
}

// PendingUnseenResult reports whether a done turn nobody has seen is a result the
// owner has not seen yet. A pending card can outlive its turn: the node's reply is
// inspected before the primary needs-you state masks the turn error, and a blocked
// tool may still carry earlier text. quietHolds is the quiet-mark verdict for the
// session; quietRunHolds is the scheduled-run quiet verdict.
func PendingUnseenResult(sess *proto.Session, quietHolds, quietRunHolds bool) bool {
	if sess.Archived || sess.PendingInteractions == 0 || sess.Status != proto.StatusDone || sess.UpdatedAt.IsZero() ||
		SeenFinishedTurn(sess.UpdatedAt, sess.SeenAt) || sess.Starting || sess.StartError != "" ||
		sess.StartErrorCode != "" || sess.TurnErrorCode != "" || strings.TrimSpace(assistantwire.FinishedText(*sess)) == "" {
		return false
	}
	if quietHolds {
		return false
	}
	return assistantwire.NormalFinish(*sess) && BackgroundState(proto.StateUnread, *sess) == proto.StateUnread &&
		!(sess.Assistant && quietRunHolds)
}
