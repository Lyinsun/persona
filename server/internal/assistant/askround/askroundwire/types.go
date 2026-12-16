package askroundwire

import (
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// TodoRun is the persisted reopen/run identity captured when a question answer is claimed.
type TodoRun struct {
	ReopenEpoch int64 `json:"reopen_epoch"`
	RunEpoch    int64 `json:"run_epoch"`
}

// TodoRecord is the persisted record of a question that became a to-do.
type TodoRecord struct {
	Protected       bool              `json:"protected,omitempty"`
	RootKey         string            `json:"root_key,omitempty"`
	DoneReason      string            `json:"done_reason,omitempty"`
	MergedInto      string            `json:"merged_into,omitempty"`
	TodoID          wireids.TodoID    `json:"todo_id"`
	Interaction     string            `json:"interaction_id"`
	MachineID       wireids.MachineID `json:"machine_id"`
	SessionID       wireids.SessionID `json:"session_id"`
	Questions       []string          `json:"questions"`
	QuestionDetails []proto.Question  `json:"question_details,omitempty"`
	AskedAt         time.Time         `json:"asked_at"`
	ClaimedAt       time.Time         `json:"claimed_at,omitzero"`
	ClaimedRun      *TodoRun          `json:"claimed_run,omitempty"`
	AnsweredAt      time.Time         `json:"answered_at,omitzero"`
	DroppedAt       time.Time         `json:"dropped_at,omitzero"`
	Deadline        time.Time         `json:"deadline,omitzero"`
	Reversible      bool              `json:"reversible,omitempty"`
	Recommends      []string          `json:"recommends,omitempty"`
	DueAt           time.Time         `json:"due_at,omitzero"`
	ByDefault       bool              `json:"by_default,omitempty"`
	CardSource      string            `json:"card_source,omitempty"`
}

// Held reports an unexpired answer claim.
func (a TodoRecord) Held(now time.Time, hold time.Duration) bool {
	return !a.ClaimedAt.IsZero() && now.Sub(a.ClaimedAt) < hold
}

// Merge names only caller-declared equivalence. Similar wording is never evidence.
type Merge struct {
	RootKey           string           `json:"root_key,omitempty"`
	DedupKey          string           `json:"dedup_key,omitempty"`
	SupersedesTodoIDs []wireids.TodoID `json:"supersedes_todo_ids,omitempty"`
}

// Key normalizes whitespace and case; a root key takes precedence over its alias.
func (m Merge) Key() string {
	key := m.RootKey
	if strings.TrimSpace(key) == "" {
		key = m.DedupKey
	}
	return strings.ToLower(strings.Join(strings.Fields(key), " "))
}

// Policy is an owner-configured opt-in snapshot for ask-todo lifecycle sweeps.
type Policy struct {
	TTLHours                           int
	CloseOnProgress, SupersedeSameRoot bool
}

// Trigger is a sweep, exact session progress, or a newly durable replacement.
type Trigger struct {
	MachineID     wireids.MachineID
	SessionID     wireids.SessionID
	NewID         wireids.TodoID
	Merge         Merge
	OwnerVerified bool
}

// OralProof carries server-verified provenance for an owner's oral settlement in the main chat.
type OralProof struct {
	VerifiedOwner bool
	DirectOwner   bool
	AskedAt       time.Time
	QuoteAt       time.Time
	QuoteText     string
	Recommend     string
}

// OutsideNormalized carries the rich validator's normalized wire values.
type OutsideNormalized struct {
	Options                                                                       []assistantwire.OutsideDecisionOption
	Reason, WhyOwner, Recommend, CostOfWaiting, CostOfWaitingFull, EvidenceDetail string
}

// CardReplyClassification is the deterministic result of classifying an owner's
// free-text reply to a decision card.
type CardReplyClassification struct {
	IsQuestion    bool
	Ambiguous     bool
	MatchedOption string
	Reason        string
}
