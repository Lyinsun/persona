package askround

import (
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"time"
)

// askTodo is the record of a question that became a to-do.
type TodoRecord struct {
	Protected   bool   `json:"protected,omitempty"`
	RootKey     string `json:"root_key,omitempty"`
	DoneReason  string `json:"done_reason,omitempty"`
	MergedInto  string `json:"merged_into,omitempty"`
	TodoID      string `json:"todo_id"`
	Interaction string `json:"interaction_id"`
	MachineID   string `json:"machine_id"`
	SessionID   string `json:"session_id"`
	// Questions are the questions as asked.
	Questions       []string         `json:"questions"`
	QuestionDetails []proto.Question `json:"question_details,omitempty"`
	AskedAt         time.Time        `json:"asked_at"`
	// ClaimedAt is when the owner's call was claimed for the conversation and is being sent; AnsweredAt when it went,
	// DroppedAt when closing the to-do without one was told: each is told once. Zero until then. A claim that did not
	// end in AnsweredAt within askClaimHold (the assistant restarted in between) no longer holds.
	ClaimedAt time.Time `json:"claimed_at,omitzero"`
	// ClaimedRun is the reopen/run identity captured when the answer was claimed; it never follows a later reopen.
	ClaimedRun *db.TodoRun `json:"claimed_run,omitempty"`
	AnsweredAt time.Time   `json:"answered_at,omitzero"`
	DroppedAt  time.Time   `json:"dropped_at,omitzero"`
	// Deadline, Reversible and Recommends are the question's deadline, whether it can be undone, and each question's
	// recommended option (#3127, decision_deadline.go). DueAt only records deadline processing: an irreversible
	// question is reminded, not answered, and still needs the owner's decision.
	Deadline   time.Time `json:"deadline,omitzero"`
	Reversible bool      `json:"reversible,omitempty"`
	Recommends []string  `json:"recommends,omitempty"`
	DueAt      time.Time `json:"due_at,omitzero"`
	// ByDefault reserves recommendation delivery, including recovery after a lost claim. A failed default clears it
	// (askDefaultFailed), returning the question to the owner even though DueAt stays set.
	ByDefault bool `json:"by_default,omitempty"`
	// CardSource preserves the originating ask_user card's ledger source (e.g. decision_irreversible) so overdue
	// deadline reminders keep the owner decision class instead of falling back to category-0 cardDecisionDeadline.
	CardSource string `json:"card_source,omitempty"`
}

// Held reports an unexpired answer claim.
func (a TodoRecord) Held(now time.Time, hold time.Duration) bool {
	return !a.ClaimedAt.IsZero() && now.Sub(a.ClaimedAt) < hold
}
