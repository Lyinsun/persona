package convswitch

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/ports"
	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/assistant/segmentrotate"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// conversations_switch coordinates batches; logical_switch.go remains the only
// engine-transition protocol. A batch is durable before its first operation, so
// a restart can replay the same per-conversation operation without duplicating a
// prepared process. Nothing here sends input or interrupts a running turn.
const conversationSwitchesKey = "assistant.conversation_switches"

var (
	errConversationSwitchBatchNotFound = errors.New("conversation switch batch not found")
	errConversationSwitchInvalid       = errors.New("invalid conversation switch")
)

// An item's outcome: ready to start, queued behind its conversation's turn, switching, switched or refused.
const (
	Ready     = "ready"
	Queued    = "queued"
	Switching = "switching"
	Switched  = "switched"
	Refused   = "refused"
)

// ConversationSwitchItem is one conversation's switch in a batch: its before-image, its target and how it went.
type ConversationSwitchItem struct {
	ListedPick     bool                         `json:"listed_pick,omitempty"`
	ResetPick      bool                         `json:"reset_pick,omitempty"`
	Machine        string                       `json:"machine"`
	ConversationID string                       `json:"conversation_id"`
	ExpectedEpoch  int64                        `json:"expected_epoch"`
	Before         models.ConversationExecution `json:"before"`
	Target         models.ConversationExecution `json:"target"`
	OperationID    string                       `json:"operation_id,omitempty"`
	Outcome        string                       `json:"outcome"`
	// Phase projects the underlying logical switch operation's phase
	// ("preparing", "prepared", "active", "accepted", "rejected", "in_doubt"),
	// or "accepted"/"rejected" for synchronously settled non-preview items.
	// Omitted on previews and items that have not started an operation yet.
	Phase  string `json:"phase,omitempty"`
	Reason string `json:"reason,omitempty"`
	Code   string `json:"code,omitempty"`
	// FreshSegment explicitly selects a handoff and an empty new segment even when Before and Target are the same
	// execution. It stays on the item so restore_batch_id cannot turn that rotation back into an in-place pick.
	FreshSegment bool `json:"fresh_segment,omitempty"`
	// Level is how it switched (classifySwitch), once it started: a live switch or a resume keeps the epoch, a
	// handoff (and an item saved before levels) begins the next one.
	Level proto.SwitchLevel `json:"level,omitempty"`
	// SummarySource and SummaryFallback report how a handoff switch obtained its continuation summary once the
	// handoff has been built (omitted on live/resume switches, previews, and items before handoff preparation).
	SummarySource   proto.HandoffSummarySource `json:"summary_source,omitempty"`
	SummaryFallback string                     `json:"summary_fallback,omitempty"`

	// Cancel marks a restore of an item whose switch has not activated: it cancels the original operation
	// OperationID instead of starting a switch back. It is saved with its batch before the cancel runs, so a restart
	// finishes it (runConversationSwitchCancel).
	Cancel       bool                  `json:"cancel,omitempty"`
	BlockedInput *db.ConversationInput `json:"blocked_input,omitempty"`
}

// ConversationSwitchBatch is a batch of switches, saved before its first operation starts.
type ConversationSwitchBatch struct {
	ID        string                   `json:"id"`
	Space     string                   `json:"space,omitempty"`
	RestoreOf string                   `json:"restore_of,omitempty"`
	CreatedAt time.Time                `json:"created_at"`
	Items     []ConversationSwitchItem `json:"items"`
	// FirstTurn: an item's switch is done only when the target took its first input, which carries the switch's
	// summary of what went before; an activated item with none pending waits for one instead of being accepted idle.
	// The usage-limit fallback's batches (limit_fallback.go) are made so; a batch someone asks for is not.
	FirstTurn bool `json:"first_turn,omitempty"`
	// Fallback marks a batch that moves a stopped conversation to a backup launcher (limit_fallback.go).
	Fallback *ConversationSwitchFallback `json:"fallback,omitempty"`
	// MachineFallback marks a batch automatic cross-machine failover opened (machine_fallback.go).
	MachineFallback *ConversationSwitchMachineFallback `json:"machine_fallback,omitempty"`
	// AutoFresh marks a batch automatic idle fresh_segment rotation opened (internal/assistant/autofresh).
	AutoFresh *ConversationSwitchAutoFresh `json:"auto_fresh,omitempty"`
}

// ConversationSwitchState is the book's saved state (conversationSwitchesKey in persona_settings): its batches.
type ConversationSwitchState struct {
	Batches []ConversationSwitchBatch `json:"batches,omitempty"`
}

// ConversationSwitchReport is what the tool and the routes answer for a batch or a preview.
type ConversationSwitchReport struct {
	BatchID   string                   `json:"batch_id,omitempty"`
	Preview   bool                     `json:"preview,omitempty"`
	RestoreOf string                   `json:"restore_of,omitempty"`
	Settled   bool                     `json:"settled"`
	Note      string                   `json:"note,omitempty"`
	Items     []ConversationSwitchItem `json:"items"`
}

type conversationSwitchBook struct {
	mu        sync.Mutex
	scheduled bool
	idle      bool
	// due: when a usage-limit fallback next needs a look though nothing is under way (its restore); zero: none.
	due       time.Time
	autoFresh segmentrotate.Book
}

// settle records what state leaves to do, with b.mu held: idle when no item is under way and no fallback has its
// continuation to hand over, and when a fallback's restore is due.
func (b *conversationSwitchBook) settle(state ConversationSwitchState) {
	b.idle = conversationSwitchStateIdle(state) && !limitFallbackPending(state)
	b.due = limitFallbackDue(state)
}

// The book's own steps for the automatic batches outside it (the usage-limit fallback, limit_fallback.go; the
// cross-machine failover, machine_fallback.go; the idle fresh_segment rotation, internal/assistant/autofresh; an
// existing Lark /agent conversation's runtime change, internal/assistant/larkagentmodel): each holds the book while it
// reads the state, adds a batch of its own and saves it, as executeConversationSwitches does.

// Lock holds the book (Unlock lets it go).
func (c *Component) Lock() { c.conversationSwitches.mu.Lock() }

// Unlock lets the book go.
func (c *Component) Unlock() { c.conversationSwitches.mu.Unlock() }

// Settle records what state leaves to do, with the book held (conversationSwitchBook.settle).
func (c *Component) Settle(state ConversationSwitchState) {
	c.conversationSwitches.settle(state)
}

// NoteBatch says, with the book held, that a batch was saved: the book is not idle, so the next
// wake runs it even before the book settles.
func (c *Component) NoteBatch() { c.conversationSwitches.idle = false }

// Rotations is the idle fresh_segment rotation's book: its cooldowns and backoffs, its clock and its policy
// override.
func (c *Component) Rotations() *segmentrotate.Book { return &c.conversationSwitches.autoFresh }

// ConversationsSwitchArgs are the tool's and the route's arguments: a forward switch, a restore or a batch's status.
type ConversationsSwitchArgs struct {
	ConversationIDs []string `json:"conversation_ids,omitempty"`
	Machine         string   `json:"machine_id,omitempty"`
	TargetMachine   string   `json:"target_machine_id,omitempty"`
	Runtime         string   `json:"runtime,omitempty"`
	Channel         string   `json:"channel,omitempty"`
	Launcher        string   `json:"launcher,omitempty"`
	Model           string   `json:"model,omitempty"`
	Effort          string   `json:"effort,omitempty"`
	PermissionMode  string   `json:"permission_mode,omitempty"`
	FreshSegment    bool     `json:"fresh_segment,omitempty"`
	Preview         bool     `json:"preview,omitempty"`
	RestoreBatchID  string   `json:"restore_batch_id,omitempty"`
	BatchID         string   `json:"batch_id,omitempty"`

	// space is set only by the MCP caller. Nil is the full-role HTTP scope.
	space *string
	// cancelUnfinished lets restore_batch_id cancel an item whose switch has not activated (#15317). Set for the
	// person's preview and execution; the usage-limit fallback's automatic restore plans as before and never cancels.
	cancelUnfinished bool
}

// Resolver finds conversation id on machine for a batch item, as the batch's caller may see it.
type Resolver func(ctx context.Context, machine, id string) (proto.Session, error)
type conversationSwitchConfirm func(string) (bool, string, error)

// LogicalSwitchRequest is what a logical switch of a conversation begins from (beginLogicalSwitch, logical_switch.go):
// the body of POST /api/v1/assistant/conversations/{id}/switch, what a batch item asks for, and the target a
// direction clear records. The switch store keeps it, marshalled, as the operation's Request (db.ConversationSwitch).
type LogicalSwitchRequest struct {
	OperationID   string `json:"operation_id"`
	ExpectedEpoch int64  `json:"expected_epoch"`
	MachineID     string `json:"machine_id"`
	// Runtime, Channel, Model and Effort are the spec the target segment runs (docs/assistant/execution-spec.md
	// "Execution identity"); Launcher is the alias that runs it, filled from the spec, or, from a caller that names
	// only a launcher, the one the spec is read from (specSwitchRequest).
	Runtime            string `json:"runtime,omitempty"`
	Channel            string `json:"channel,omitempty"`
	Launcher           string `json:"launcher"`
	Model              string `json:"model,omitempty"`
	Effort             string `json:"effort,omitempty"`
	PermissionMode     string `json:"permission_mode,omitempty"`
	ConfigDir          string `json:"config_dir,omitempty"`
	AllowOfflineSource bool   `json:"allow_offline_source,omitempty"`
	FreshSegment       bool   `json:"fresh_segment,omitempty"`
	AutoFreshSegment   bool   `json:"auto_fresh_segment,omitempty"` // manager-owned receipt metadata
	// FollowsDefault: a handoff of a conversation that follows the defaults onto their other kind of agent
	// (follow_handoff.go). Manager-owned: the target segment then gets no model of its own.
	FollowsDefault bool `json:"follows_default,omitempty"`
}

// NeedsFreshSegmentExecution reports whether a fresh_segment request relies on server-first resolution
// of the conversation's current execution (omitting machine_id or launcher/runtime/channel).
func (r LogicalSwitchRequest) NeedsFreshSegmentExecution() bool {
	return r.FreshSegment && (r.MachineID == "" || (r.Launcher == "" && r.Runtime == "" && r.Channel == ""))
}

// ApplyFreshSegmentExecution fills omitted target execution fields from the conversation's current execution.
func (r *LogicalSwitchRequest) ApplyFreshSegmentExecution(cur models.ConversationExecution) {
	if r.MachineID == "" {
		r.MachineID = cur.Machine
	}
	if r.Launcher == "" && r.Runtime == "" && r.Channel == "" {
		r.Runtime, r.Channel, r.Launcher = cur.Runtime, cur.Channel, cur.Launcher
	}
	if r.Model == "" {
		r.Model = cur.Model
	}
	if r.Effort == "" {
		r.Effort = cur.Effort
	}
	if r.PermissionMode == "" {
		r.PermissionMode = cur.PermissionMode
	}
}

func (a *ConversationsSwitchArgs) validate(status bool) error {
	a.Machine = strings.TrimSpace(a.Machine)
	a.TargetMachine = strings.TrimSpace(a.TargetMachine)
	a.Launcher = strings.TrimSpace(a.Launcher)
	a.Runtime, a.Channel = strings.TrimSpace(a.Runtime), strings.TrimSpace(a.Channel)
	a.Model = strings.TrimSpace(a.Model)
	a.Effort = strings.TrimSpace(a.Effort)
	a.PermissionMode = strings.TrimSpace(a.PermissionMode)
	a.RestoreBatchID = strings.TrimSpace(a.RestoreBatchID)
	a.BatchID = strings.TrimSpace(a.BatchID)
	for i := range a.ConversationIDs {
		a.ConversationIDs[i] = strings.TrimSpace(a.ConversationIDs[i])
	}
	if status {
		if a.BatchID == "" || a.RestoreBatchID != "" || len(a.ConversationIDs) != 0 || a.Machine != "" || a.TargetMachine != "" || a.Launcher != "" || a.Runtime != "" || a.Channel != "" || a.Model != "" || a.Effort != "" || a.PermissionMode != "" || a.FreshSegment || a.Preview {
			return errors.New("batch_id alone selects a batch status")
		}
		return nil
	}
	if a.BatchID != "" {
		return errors.New("batch_id is only for status; use restore_batch_id to restore")
	}
	if a.RestoreBatchID != "" {
		if len(a.ConversationIDs) != 0 || a.Machine != "" || a.TargetMachine != "" || a.Launcher != "" || a.Runtime != "" || a.Channel != "" || a.Model != "" || a.Effort != "" || a.PermissionMode != "" {
			return errors.New("restore_batch_id cannot be combined with conversation IDs or a target")
		}
		return nil
	}
	if len(a.ConversationIDs) == 0 || len(a.ConversationIDs) > 50 {
		return errors.New("name 1 to 50 conversation_ids, or use restore_batch_id")
	}
	if a.Launcher == "" && a.Runtime == "" && a.Channel == "" {
		return errors.New("a runtime and channel, or a launcher, is required for a forward switch")
	}
	seen := map[string]bool{}
	for _, id := range a.ConversationIDs {
		if id == "" || len(id) > 256 {
			return errors.New("conversation IDs must be nonempty and at most 256 bytes")
		}
		if seen[id] {
			return fmt.Errorf("conversation %s is named twice", id)
		}
		seen[id] = true
	}
	return nil
}

// Load reads the book's saved state; found says whether there was any.
func (c *Component) Load(ctx context.Context) (ConversationSwitchState, bool, error) {
	var state ConversationSwitchState
	if c.host.Store() == nil {
		return state, false, errors.New("no database")
	}
	found, err := c.host.Store().Setting(ctx, conversationSwitchesKey, &state)
	return state, found, err
}

// Save writes the book's state.
func (c *Component) Save(ctx context.Context, state ConversationSwitchState) error {
	return c.host.Models().PutSetting(ctx, conversationSwitchesKey, state)
}

// ItemsSettled says no item of items is ready, queued or switching.
func ItemsSettled(items []ConversationSwitchItem) bool {
	for _, item := range items {
		if item.Outcome == Queued || item.Outcome == Switching || item.Outcome == Ready {
			return false
		}
	}
	return true
}

func conversationSwitchStateIdle(state ConversationSwitchState) bool {
	for _, batch := range state.Batches {
		if !ItemsSettled(batch.Items) {
			return false
		}
	}
	return true
}

// Pending says a batch of state has an item of machine's conversation id that is not settled.
func Pending(state ConversationSwitchState, machine, id string) bool {
	for _, batch := range state.Batches {
		for _, item := range batch.Items {
			if item.Machine == machine && item.ConversationID == id && (item.Outcome == Queued || item.Outcome == Switching || item.Outcome == Ready) {
				return true
			}
		}
	}
	return false
}

// PlanItem plans conversation id on machine's switch to target, refused with its reason when it cannot switch:
// freshSegment asks for a new segment even when the execution stays; require, for a restore, is the execution the
// conversation must still run.
func (s *Component) PlanItem(ctx context.Context, state ConversationSwitchState, st ports.LogicalSwitchStore, machine, id string, target models.ConversationExecution, freshSegment bool, require *models.ConversationExecution, resolve Resolver) ConversationSwitchItem {
	item := ConversationSwitchItem{Machine: machine, ConversationID: id, Target: target, FreshSegment: freshSegment}
	refuse := func(reason string) ConversationSwitchItem {
		item.Outcome, item.Reason = Refused, reason
		return item
	}
	row, err := resolve(ctx, machine, id)
	if err != nil {
		return refuse(err.Error())
	}
	// MCP lookup accepts the same unambiguous prefixes as the other conversation tools.
	// Durable operations always use the resolved public identity, never the prefix.
	machine, id = cmp.Or(row.MachineID, machine), cmp.Or(row.SessionID, id)
	item.Machine, item.ConversationID = machine, id
	if Pending(state, machine, id) {
		return refuse("another batch switch is already queued or running")
	}
	if !row.Assistant || row.PaneID != "" || row.IsDeleted() || (item.FreshSegment && row.Archived) {
		return refuse("not an available Assistant conversation")
	}
	c, err := st.LogicalConversation(ctx, machine, id)
	if err != nil {
		return refuse(err.Error())
	}
	item.ExpectedEpoch = 1
	if c != nil {
		if c.Deleted || c.MachineID != machine || c.SessionID != id {
			return refuse("not a public Assistant conversation")
		}
		item.ExpectedEpoch = c.Epoch
	}
	item.Before = s.host.ExecutionNow(machine, row, c)
	item.Target.Machine = cmp.Or(item.Target.Machine, item.Before.Machine)
	if require == nil {
		// advanceLogicalConversation inherits the source permission mode when omitted;
		// record that same effective mode so restore_batch_id's fence matches the prepared segment.
		item.Target.PermissionMode = cmp.Or(item.Target.PermissionMode, item.Before.PermissionMode)
	}
	if c != nil && c.Switch != nil {
		return refuse("another logical switch is still running")
	}
	if require != nil && !s.host.Models().SameExecutionNow(ctx, item.Before, *require) {
		return refuse("the conversation changed independently; its newer settings were left untouched")
	}
	item.Outcome = s.readiness(&item, row)
	if item.Outcome == Refused {
		item.Code, item.Reason = assistantwire.CodeConversationBusy, s.host.Refusal(ctx, "busy").Error()
	}
	return item
}

// An explicit fresh segment can wait for the current turn, but cannot outlive
// a pending decision. Recheck the same constraints when the queue wakes.
func (s *Component) readiness(item *ConversationSwitchItem, row proto.Session) string {
	blocked := s.host.ConversationSwitchBlocked(item.Machine, item.ConversationID, row, item.FreshSegment)
	if item.FreshSegment {
		if blocked || row.State == proto.StateNeedsYou || row.PendingSwitch != nil || row.State == proto.StateOffline || row.State == proto.StateUnknown {
			return Refused
		}
		if row.Status == proto.StatusWorking || row.State == proto.StateWorking {
			return Queued
		}
		if row.Status != proto.StatusIdle && row.Status != proto.StatusDone {
			return Refused
		}
	}
	if blocked || row.Status == proto.StatusWorking {
		return Queued
	}
	return Ready
}

func checkConversationSwitchUnique(items []ConversationSwitchItem) error {
	seen := map[string]bool{}
	for _, item := range items {
		key := item.Machine + "\x00" + item.ConversationID
		if seen[key] {
			return fmt.Errorf("%w: conversation %s resolves to the same conversation more than once", errConversationSwitchInvalid, item.ConversationID)
		}
		seen[key] = true
	}
	return nil
}

// Plan is read-only. In particular, preview neither
// reconciles old batches nor validates a target by starting a node operation.
func (c *Component) Plan(ctx context.Context, state ConversationSwitchState, a ConversationsSwitchArgs, resolve Resolver) ([]ConversationSwitchItem, error) {
	st, ok := c.host.Store().(ports.LogicalSwitchStore)
	if !ok {
		return nil, c.host.Refusal(ctx, "unavailable")
	}
	if a.RestoreBatchID == "" {
		target := models.ConversationExecution{Machine: a.TargetMachine, Runtime: a.Runtime, Channel: a.Channel, Launcher: a.Launcher, Model: a.Model, Effort: a.Effort, PermissionMode: a.PermissionMode}
		if !proto.IsExternalLauncher(a.Launcher) {
			// The target is a spec: its alias and its empty dimensions are filled once, here, for every item.
			projectMachine := cmp.Or(a.TargetMachine, a.Machine)
			got, err := c.host.Models().ExecDecl(ctx).ProjectSpec(a.Launcher, proto.ExecutionSpec{Runtime: a.Runtime, Channel: a.Channel, Model: a.Model, Effort: a.Effort}, projectMachine)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", errConversationSwitchInvalid, err)
			}
			target.Launcher, target.Runtime, target.Channel, target.Model, target.Effort = got.Launcher, got.Spec.Runtime, got.Spec.Channel, got.Spec.Model, got.Spec.Effort
		}
		items := make([]ConversationSwitchItem, 0, len(a.ConversationIDs))
		for _, id := range a.ConversationIDs {
			items = append(items, c.PlanItem(ctx, state, st, a.Machine, id, target, a.FreshSegment, nil, resolve))
		}
		return items, checkConversationSwitchUnique(items)
	}
	var original *ConversationSwitchBatch
	for i := range state.Batches {
		if state.Batches[i].ID == a.RestoreBatchID && (a.space == nil || state.Batches[i].Space == *a.space) {
			original = &state.Batches[i]
			break
		}
	}
	if original == nil {
		return nil, errConversationSwitchBatchNotFound
	}
	items := make([]ConversationSwitchItem, 0, len(original.Items))
	for _, old := range original.Items {
		if old.Outcome == Switching && a.cancelUnfinished {
			items = append(items, c.planConversationSwitchCancel(ctx, st, old, resolve))
			continue
		}
		if old.Outcome != Switched {
			items = append(items, ConversationSwitchItem{Machine: old.Machine, ConversationID: old.ConversationID, Before: old.Target, Target: old.Before, Outcome: Refused, Reason: "the original batch item has not completed a switch"})
			continue
		}
		require := old.Target
		if require.PermissionMode == "" {
			require.PermissionMode = old.Before.PermissionMode
		}
		items = append(items, c.PlanItem(ctx, state, st, old.Machine, old.ConversationID, old.Before, old.FreshSegment || a.FreshSegment, &require, resolve))
	}
	return items, checkConversationSwitchUnique(items)
}

// planConversationSwitchCancel plans restoring old, whose switch is under way, by cancelling that switch. It is
// read-only. Only a switch that has not activated its target can be cancelled, and only while the conversation is
// still at old's epoch on its saved before-image; anything else is refused as before, and an activated switch is
// restored once it settles.
func (s *Component) planConversationSwitchCancel(ctx context.Context, st ports.LogicalSwitchStore, old ConversationSwitchItem, resolve Resolver) ConversationSwitchItem {
	item := ConversationSwitchItem{Machine: old.Machine, ConversationID: old.ConversationID, ExpectedEpoch: old.ExpectedEpoch, Before: old.Before, Target: old.Before, OperationID: old.OperationID}
	refuse := func(reason string) ConversationSwitchItem {
		// The same shape as any other unfinished item restore_batch_id refuses.
		return ConversationSwitchItem{Machine: old.Machine, ConversationID: old.ConversationID, Before: old.Target, Target: old.Before, Outcome: Refused, Reason: reason}
	}
	op, err := st.ConversationSwitch(ctx, old.Machine, old.ConversationID, old.OperationID)
	if err != nil {
		return refuse(err.Error())
	}
	c, err := st.LogicalConversation(ctx, old.Machine, old.ConversationID)
	if err != nil {
		return refuse(err.Error())
	}
	if op == nil || op.Phase != "preparing" && op.Phase != "prepared" && op.Phase != "in_doubt" || op.ExpectedEpoch != old.ExpectedEpoch ||
		c == nil || c.Epoch != old.ExpectedEpoch || c.Switch == nil || c.Switch.OperationID != old.OperationID {
		return refuse("the original batch item has not completed a switch")
	}
	if active, ok := c.Active(); !ok || active.ID != op.SourceSegment {
		return refuse("the original batch item has not completed a switch")
	}
	row, err := resolve(ctx, old.Machine, old.ConversationID)
	if err != nil {
		return refuse(err.Error())
	}
	if !s.host.Models().SameExecutionNow(ctx, s.host.ExecutionNow(old.Machine, row, c), old.Before) {
		return refuse("the conversation changed independently; its newer settings were left untouched")
	}
	item.Outcome, item.Cancel = Ready, true
	return item
}

// runConversationSwitchCancel finishes the saved cancel of a restore batch's item (Cancel): it cancels the original
// operation, or finds that an earlier pass of this batch did before a crash lost the outcome. The cancel shares the
// conversation's row lock with activation and is fenced by its epoch, so a switch that activated meanwhile is left
// to finish and this item is refused. A lock held for a moment is retried on the next pass.
func (c *Component) runConversationSwitchCancel(ctx context.Context, st ports.LogicalSwitchStore, batchID string, item *ConversationSwitchItem) bool {
	if item.Outcome != Queued && item.Outcome != Ready {
		return false
	}
	reason := "cancelled by restore batch " + batchID + "; the conversation kept its original settings"
	cancelled, err := st.CancelConversationSwitch(ctx, item.Machine, item.ConversationID, item.OperationID, item.ExpectedEpoch, reason)
	if errors.Is(err, db.ErrConversationSwitchBusy) {
		return false
	}
	if err == nil && !cancelled {
		op, opErr := st.ConversationSwitch(ctx, item.Machine, item.ConversationID, item.OperationID)
		if opErr != nil {
			c.host.Logf("conversations_switch %s: cancel check: %v", item.OperationID, opErr)
			return false
		}
		cancelled = op != nil && op.Phase == "rejected" && op.Error == reason
	}
	switch {
	case err != nil:
		item.Outcome, item.Phase, item.Reason, item.OperationID = Refused, "rejected", err.Error(), ""
	case !cancelled:
		item.Outcome, item.Phase, item.Reason, item.OperationID = Refused, "rejected", "the switch went ahead before it could be cancelled; restore the batch again once it finishes", ""
	default:
		item.Outcome, item.Phase, item.Reason = Switched, "accepted", "the unfinished switch was cancelled; the conversation kept its original settings"
		c.host.AfterLogicalSwitchCancel(ctx, st, item.Machine, item.ConversationID)
	}
	return true
}

// ActionableItems counts the items that are not refused.
func ActionableItems(items []ConversationSwitchItem) int {
	n := 0
	for _, item := range items {
		if item.Outcome != Refused {
			n++
		}
	}
	return n
}

func conversationSwitchSummary(items []ConversationSwitchItem, a ConversationsSwitchArgs) string {
	lines := make([]string, 0, len(items))
	for _, item := range items {
		if item.Outcome != Refused {
			if item.Target.Machine != "" && item.Target.Machine != item.Machine {
				lines = append(lines, fmt.Sprintf("%s · %s → %s · %s/%s", item.Machine, item.ConversationID, item.Target.Machine, item.Target.Launcher, cmp.Or(item.Target.Model, "launcher default")))
			} else {
				lines = append(lines, fmt.Sprintf("%s · %s → %s/%s", item.Machine, item.ConversationID, item.Target.Launcher, cmp.Or(item.Target.Model, "launcher default")))
			}
		}
	}
	if a.RestoreBatchID != "" {
		return "Restore batch " + a.RestoreBatchID + "\n\n" + strings.Join(lines, "\n")
	}
	return "Switch Assistant conversations\n\n" + strings.Join(lines, "\n")
}

// SummaryMeta is the summary source and fallback a handoff's preparation recorded (raw: its JSON).
func SummaryMeta(raw json.RawMessage) (proto.HandoffSummarySource, string) {
	if len(raw) == 0 {
		return "", ""
	}
	var meta struct {
		SummarySource   proto.HandoffSummarySource `json:"summary_source,omitempty"`
		SummaryFallback string                     `json:"summary_fallback,omitempty"`
	}
	if json.Unmarshal(raw, &meta) != nil {
		return "", ""
	}
	return meta.SummarySource, meta.SummaryFallback
}

// RecordSummary puts a handoff's summary source and fallback on the item of operation operationID, while the book
// has an item under way.
func (c *Component) RecordSummary(ctx context.Context, machine, id, operationID string, source proto.HandoffSummarySource, fallback string) {
	if operationID == "" || (source == "" && fallback == "") || c.host.Store() == nil {
		return
	}
	c.conversationSwitches.mu.Lock()
	defer c.conversationSwitches.mu.Unlock()
	if c.conversationSwitches.idle {
		return
	}
	state, found, err := c.Load(ctx)
	if err != nil || !found {
		return
	}
	changed := false
	for bi := range state.Batches {
		for ii := range state.Batches[bi].Items {
			item := &state.Batches[bi].Items[ii]
			if item.Machine == machine && item.ConversationID == id && item.OperationID == operationID {
				if item.SummarySource != source || item.SummaryFallback != fallback {
					item.SummarySource, item.SummaryFallback = source, fallback
					changed = true
				}
			}
		}
	}
	if changed {
		if err := c.Save(ctx, state); err != nil {
			c.host.Logf("conversations_switch %s: record summary metadata: %v", operationID, err)
		}
	}
}

func (s *Component) reconcileConversationSwitchItem(ctx context.Context, st ports.LogicalSwitchStore, firstTurn bool, item *ConversationSwitchItem) (bool, error) {
	op, err := st.ConversationSwitch(ctx, item.Machine, item.ConversationID, item.OperationID)
	if err != nil {
		return false, err
	}
	if op == nil {
		if item.Outcome == Switching {
			item.Outcome, item.Phase = Queued, ""
			return true, nil
		}
		return false, nil
	}
	changed := false
	if item.Phase != op.Phase {
		item.Phase = op.Phase
		changed = true
	}
	if item.SummarySource == "" && item.SummaryFallback == "" {
		if handoff, _, herr := st.ConversationPreparation(ctx, item.Machine, item.ConversationID, item.OperationID); herr == nil && len(handoff) > 0 {
			if source, fallback := SummaryMeta(handoff); source != "" || fallback != "" {
				item.SummarySource, item.SummaryFallback = source, fallback
				changed = true
			}
		}
	}
	switch op.Phase {
	case "accepted":
		if item.Outcome != Switched {
			item.Outcome, item.Phase, item.Reason = Switched, "accepted", ""
			return true, nil
		}
	case "rejected":
		if item.Outcome != Refused {
			item.Outcome, item.Phase = Refused, "rejected"
			item.Reason = cmp.Or(op.Error, "the logical switch was rejected")
			return true, nil
		}
	case "active":
		c, err := st.LogicalConversation(ctx, item.Machine, item.ConversationID)
		if err != nil {
			return changed, err
		}
		blocked := s.host.BlockedInput(ctx, st, c)
		if blocked != nil {
			item.BlockedInput = blocked
			item.Reason = "blocked_input: " + blocked.ClientMsgID + ": " + blocked.BlockedReason
			return true, nil
		}
		if item.BlockedInput != nil {
			item.BlockedInput, item.Reason = nil, ""
			return true, nil
		}
		if firstTurn {
			// Its first input carries the summary (drainLogicalInput) and settles it as accepted or rejected.
			return changed, nil
		}
		// The no-input check and acceptance share one database lock. A real
		// input arriving concurrently therefore either keeps the original
		// delivery/rollback protocol or is queued after acceptance, never lost
		// between two separate checks.
		accepted, err := st.AcceptIdleConversationSwitch(ctx, item.Machine, item.ConversationID, item.OperationID, item.ExpectedEpoch)
		if err != nil {
			return changed, err
		}
		if accepted {
			item.Outcome, item.Phase, item.Reason = Switched, "accepted", ""
			s.host.LogicalChanged()
			return true, nil
		}
	}
	return changed, nil
}

func conversationSwitchBusyError(err error) bool {
	var re *rpc.Error
	return errors.As(err, &re) && re.Code == assistantwire.CodeConversationBusy
}

func (s *Component) agyFallbackStillAllowed(ctx context.Context, machine string, target models.ConversationExecution, row proto.Session) (allowed, known bool) {
	if !proto.IsAgyAccountLauncher(target.Launcher) {
		return s.host.Models().LimitFallbackStillAllowed(ctx, target.Launcher), true
	}
	if target.Machine != "" && target.Machine != machine {
		return false, true
	}
	return s.host.Models().AgyFallbackStillAllowed(ctx, machine, target.Launcher, row)
}

func (s *Component) runConversationSwitchItem(ctx context.Context, st ports.LogicalSwitchStore, state *ConversationSwitchState, batch *ConversationSwitchBatch, item *ConversationSwitchItem) bool {
	if item.Cancel {
		return s.runConversationSwitchCancel(ctx, st, batch.ID, item)
	}
	if item.Outcome == Switching {
		changed, err := s.reconcileConversationSwitchItem(ctx, st, batch.FirstTurn, item)
		if err != nil {
			s.host.Logf("conversations_switch %s: reconcile: %v", item.OperationID, err)
			return false
		}
		if changed {
			s.host.HistoryWake()
		}
		return changed
	}
	if item.Outcome != Queued && item.Outcome != Ready {
		return false
	}
	// A crash can happen after BeginConversationSwitch and before the settings
	// write. Seeing the stored operation turns this back into reconciliation,
	// never a second logical operation.
	op, err := st.ConversationSwitch(ctx, item.Machine, item.ConversationID, item.OperationID)
	if err != nil {
		s.host.Logf("conversations_switch %s: operation read: %v", item.OperationID, err)
		return false
	}
	if op != nil {
		item.Outcome, item.Phase = Switching, op.Phase
		_, reconcileErr := s.reconcileConversationSwitchItem(ctx, st, batch.FirstTurn, item)
		if reconcileErr != nil {
			s.host.Logf("conversations_switch %s: replay reconcile: %v", item.OperationID, reconcileErr)
		}
		return true
	}
	// Reconcile an operation already begun even if the reset passed before its batch was saved.
	if fb := batch.Fallback; fb != nil && !time.Now().Before(batch.limitFallbackDeadline()) {
		item.Outcome, item.Phase = Refused, "rejected"
		item.Reason = "the usage limit reset before the switch could start"
		if !fb.FailedTurnAt.IsZero() {
			item.Reason = "the switch could not start in the gateway recovery window"
		}
		return true
	}
	automaticRestore := batch.RestoreOf != "" && batch.FirstTurn
	machineFallback := batch.MachineFallback != nil
	row, known := s.host.Session(ctx, item.Machine, item.ConversationID)
	if !known || !row.Assistant || row.PaneID != "" || row.IsDeleted() {
		// Disconnected nodes can lose their cached row before their next snapshot. An explicit deletion is final.
		if automaticRestore && !row.IsDeleted() && s.host.LimitRestoreNodeOffline(ctx, item.Machine) {
			return false
		}
		if machineFallback && !row.IsDeleted() && s.host.MachinePhysicallyOffline(ctx, item.Machine) && s.host.FailoverEligibleOffline(ctx, item.Machine, item.ConversationID) {
			row = proto.Session{
				MachineID:      item.Machine,
				SessionID:      item.ConversationID,
				Assistant:      true,
				Launcher:       item.Before.Launcher,
				Model:          item.Before.Model,
				Effort:         item.Before.Effort,
				PermissionMode: item.Before.PermissionMode,
			}
			known = true
		} else {
			item.Outcome, item.Phase, item.Reason = Refused, "rejected", "the conversation is no longer available"
			return true
		}
	}
	if fb := batch.Fallback; fb != nil && !fb.FailedTurnAt.IsZero() &&
		!s.host.GatewayFallbackStillStopped(ctx, item.Machine, item.ConversationID, row, fb.FailedTurnAt) {
		item.Outcome, item.Phase, item.Reason = Refused, "rejected", "the conversation is no longer stopped on this model or gateway failure"
		return true
	}
	c, err := st.LogicalConversation(ctx, item.Machine, item.ConversationID)
	if err != nil {
		s.host.Logf("conversations_switch %s: epoch read: %v", item.OperationID, err)
		return false
	}
	epoch := int64(1)
	if c != nil {
		epoch = c.Epoch
	}
	current := s.host.ExecutionNow(item.Machine, row, c)
	if epoch != item.ExpectedEpoch || !s.host.Models().SameExecutionNow(ctx, current, item.Before) || (automaticRestore && !limitFallbackOwnsEpoch(state, batch.RestoreOf, epoch)) {
		item.Outcome, item.Phase, item.Reason = Refused, "rejected", "the conversation changed independently; its newer settings were left untouched"
		return true
	}
	if row.Archived && strings.HasPrefix(item.OperationID, "fb_sw_") {
		item.Outcome, item.Phase = Refused, "rejected"
		return true
	}
	if item.ResetPick {
		if err := s.host.Models().ResetConversationPick(ctx, item.ConversationID); err != nil {
			if conversationSwitchBusyError(err) {
				return false
			}
			item.Outcome, item.Phase, item.Reason = Refused, "rejected", err.Error()
		} else {
			item.Outcome, item.Phase = Switched, "accepted"
		}
		return true
	}
	if item.FreshSegment && batch.AutoFresh == nil {
		if row.Archived || c != nil && (c.Deleted || c.Switch != nil) {
			item.Outcome, item.Phase, item.Reason = Refused, "rejected", "the conversation is no longer available for a fresh segment"
			return true
		}
		switch s.readiness(item, row) {
		case Queued:
			return false
		case Refused:
			item.Outcome, item.Phase, item.Code, item.Reason = Refused, "rejected", assistantwire.CodeConversationBusy, s.host.Refusal(ctx, "busy").Error()
			return true
		}
	}
	permission := item.Target.PermissionMode
	if batch.RestoreOf != "" && permission == "" {
		permission = "default"
	}
	target := item.Target
	target.PermissionMode = permission
	if batch.Fallback != nil && proto.IsAgyAccountLauncher(current.Launcher) {
		allowed, known := s.agyFallbackStillAllowed(ctx, current.Machine, target, row)
		if !known {
			return false
		}
		if !allowed {
			item.Outcome, item.Phase, item.Reason = Refused, "rejected", "the Antigravity account fallback is no longer enabled"
			return true
		}
	}
	level := s.host.Models().ExecDecl(ctx).ClassifySwitch(current, target)
	// An external adapter or remembered custom ID can lack a declared execution edge.
	// An explicitly listed replacement on that same launcher still uses its validated pick.
	if item.ListedPick && level == models.SwitchHandoff && target.Launcher == current.Launcher && target.Machine == current.Machine {
		level = models.SwitchLive
	}
	if !item.FreshSegment && level != models.SwitchHandoff {
		if done, handoff := s.runConversationSwitchInPlace(ctx, item, level, row.Agent); !handoff {
			return done
		}
	}
	item.Level = models.SwitchHandoff
	opReply, err := s.host.BeginLogicalSwitch(ctx, item.Machine, item.ConversationID, LogicalSwitchRequest{
		OperationID: item.OperationID, ExpectedEpoch: item.ExpectedEpoch, MachineID: item.Target.Machine,
		Runtime: item.Target.Runtime, Channel: item.Target.Channel, Launcher: item.Target.Launcher, Model: item.Target.Model, Effort: item.Target.Effort, PermissionMode: permission,
		AllowOfflineSource: machineFallback,
		AutoFreshSegment:   batch.AutoFresh != nil,
	})
	// The row can still be cached when the original launcher's live check finds its link down.
	// Keep this automatic return's durable operation and recheck its epoch and settings on the next pass.
	if automaticRestore && err != nil && s.host.LinkDown(err) {
		return false
	}
	if conversationSwitchBusyError(err) {
		if item.FreshSegment {
			item.Outcome, item.Phase, item.Code, item.Reason = Refused, "rejected", assistantwire.CodeConversationBusy, err.Error()
			return true
		}
		item.Outcome, item.Phase = Queued, ""
		return false
	}
	if err != nil {
		item.Outcome, item.Phase, item.Reason = Refused, "rejected", err.Error()
		return true
	}
	phase := "preparing"
	if m, ok := opReply.(map[string]any); ok {
		if p, _ := m["phase"].(string); p != "" {
			phase = p
		}
	}
	item.Outcome, item.Phase, item.Reason = Switching, phase, ""
	s.host.LogicalChanged()
	s.host.HistoryWake()
	return true
}

// runConversationSwitchInPlace switches item without a new segment (classifySwitch: live or resume): its target goes
// on the conversation as its pick does, so the next turn runs on it in the same session and epoch, and the computer
// switches the running process or restarts it on the same session. No summary is made, so it is switched at once.
func (c *Component) runConversationSwitchInPlace(ctx context.Context, item *ConversationSwitchItem, level proto.SwitchLevel, agent string) (done, handoff bool) {
	pick := proto.ModelPick{Runtime: item.Target.Runtime, Channel: item.Target.Channel, Launcher: item.Target.Launcher, Model: item.Target.Model, Effort: item.Target.Effort}
	if item.ListedPick {
		pick.Runtime, pick.Channel = "", ""
	}
	_, err := c.host.Models().PickModelWithSource(ctx, item.ConversationID, item.Machine, pick, c.host.Lang(ctx), assistantwire.ModelPickSourceSwitch)
	if conversationSwitchBusyError(err) {
		item.Outcome, item.Phase = Queued, ""
		return false, false
	}
	var refusal interface{ RefusalCode() string }
	if agent == "agy" && level == models.SwitchResume && errors.As(err, &refusal) && refusal.RefusalCode() == "explicit_switch_required" {
		return false, true
	}
	if err != nil {
		item.Outcome, item.Phase, item.Reason = Refused, "rejected", err.Error()
		return true, false
	}
	item.Outcome, item.Phase, item.Reason, item.Level = Switched, "accepted", "", level
	c.host.LogicalChanged()
	c.host.HistoryWake()
	return true, false
}

// EpochAfter is the conversation's epoch once item switched: a handoff begins a new segment, a live switch or a
// resume keeps the one it ran on.
func (item ConversationSwitchItem) EpochAfter() int64 {
	if item.Level == models.SwitchLive || item.Level == models.SwitchResume {
		return item.ExpectedEpoch
	}
	return item.ExpectedEpoch + 1
}

// RunLocked moves every batch of state on, then the root's automatic batches (Host.FallbacksLocked), with the book
// held. It says whether state changed.
func (c *Component) RunLocked(ctx context.Context, state *ConversationSwitchState) bool {
	if len(state.Batches) == 0 {
		return false
	}
	st, ok := c.host.Store().(ports.LogicalSwitchStore)
	if !ok {
		return false
	}
	changed := false
	for bi := range state.Batches {
		batch := &state.Batches[bi]
		for ii := range batch.Items {
			if c.runConversationSwitchItem(ctx, st, state, batch, &batch.Items[ii]) {
				changed = true
			}
		}
	}
	if c.host.FallbacksLocked(ctx, state, time.Now()) {
		changed = true
	}
	return changed
}

func conversationSwitchReportNote(batchID string, preview, settled bool, items []ConversationSwitchItem) string {
	if preview {
		return ""
	}
	if !settled {
		if batchID != "" {
			return fmt.Sprintf("Switch is still in progress (settled: false). If this conversation is queued, finish this turn. Check batch_id %q for settled: true before confirming completion.", batchID)
		}
		return "Switch is still in progress (settled: false). Switching or queued items are not complete yet."
	}
	switched, refused := 0, 0
	for _, item := range items {
		switch item.Outcome {
		case Switched:
			switched++
		case Refused:
			refused++
		}
	}
	switch {
	case refused > 0 && switched == 0:
		return "Switch settled with no conversations switched; check each item's reason."
	case refused > 0:
		return "Switch settled with partial results; check each item's outcome and reason."
	default:
		return "Switch settled; all items completed."
	}
}

func newConversationSwitchReport(batchID, restoreOf string, preview bool, items []ConversationSwitchItem) ConversationSwitchReport {
	out := make([]ConversationSwitchItem, len(items))
	copy(out, items)
	if !preview {
		for i := range out {
			if out[i].Phase != "" {
				continue
			}
			switch out[i].Outcome {
			case Switched:
				out[i].Phase = "accepted"
			case Refused:
				out[i].Phase = "rejected"
			}
		}
	}
	settled := ItemsSettled(out)
	return ConversationSwitchReport{
		BatchID:   batchID,
		Preview:   preview,
		RestoreOf: restoreOf,
		Settled:   settled,
		Note:      conversationSwitchReportNote(batchID, preview, settled, out),
		Items:     out,
	}
}

func makeConversationSwitchReport(batch ConversationSwitchBatch, preview bool) ConversationSwitchReport {
	return newConversationSwitchReport(batch.ID, batch.RestoreOf, preview, batch.Items)
}

func conversationSwitchPreviewReport(items []ConversationSwitchItem, restore string) ConversationSwitchReport {
	return newConversationSwitchReport("", restore, true, items)
}

func (c *Component) previewConversationSwitches(ctx context.Context, a ConversationsSwitchArgs, resolve Resolver) (ConversationSwitchReport, error) {
	a.cancelUnfinished = true
	c.conversationSwitches.mu.Lock()
	defer c.conversationSwitches.mu.Unlock()
	state, _, err := c.Load(ctx)
	if err != nil {
		return ConversationSwitchReport{}, err
	}
	items, err := c.Plan(ctx, state, a, resolve)
	if err != nil {
		return ConversationSwitchReport{}, err
	}
	return conversationSwitchPreviewReport(items, a.RestoreBatchID), nil
}

func (c *Component) executeConversationSwitches(ctx context.Context, a ConversationsSwitchArgs, space string, resolve Resolver, confirm conversationSwitchConfirm) (ConversationSwitchReport, string, error) {
	a.cancelUnfinished = true
	var allowed map[string]ConversationSwitchItem
	if confirm != nil {
		c.conversationSwitches.mu.Lock()
		state, _, err := c.Load(ctx)
		if err == nil {
			if c.RunLocked(ctx, &state) {
				err = c.Save(ctx, state)
			}
		}
		var items []ConversationSwitchItem
		if err == nil {
			items, err = c.Plan(ctx, state, a, resolve)
		}
		c.conversationSwitches.mu.Unlock()
		if err != nil {
			return ConversationSwitchReport{}, "", err
		}
		if ActionableItems(items) == 0 {
			return newConversationSwitchReport("", a.RestoreBatchID, false, items), "", nil
		}
		ok, outcome, err := confirm(conversationSwitchSummary(items, a))
		if err != nil || !ok {
			if err == nil && outcome == "" {
				outcome = "declined"
			}
			return ConversationSwitchReport{}, outcome, err
		}
		// Replanning can change the destination or inherited permission under the same conversation ID.
		allowed = make(map[string]ConversationSwitchItem, len(items))
		for _, item := range items {
			if item.Outcome != Refused {
				allowed[item.Machine+"\x00"+item.ConversationID] = item
			}
		}
	}

	c.conversationSwitches.mu.Lock()
	defer c.conversationSwitches.mu.Unlock()
	state, _, err := c.Load(ctx)
	if err != nil {
		return ConversationSwitchReport{}, "", err
	}
	if c.RunLocked(ctx, &state) {
		if err := c.Save(ctx, state); err != nil {
			return ConversationSwitchReport{}, "", err
		}
	}
	items, err := c.Plan(ctx, state, a, resolve)
	if err != nil {
		return ConversationSwitchReport{}, "", err
	}
	if allowed != nil {
		for i := range items {
			if items[i].Outcome == Refused {
				continue
			}
			approved, ok := allowed[items[i].Machine+"\x00"+items[i].ConversationID]
			if !ok {
				items[i].Outcome, items[i].OperationID, items[i].Cancel = Refused, "", false
				items[i].Reason = "the item became eligible while confirmation was open; preview and confirm it again"
			} else if approved.Cancel != items[i].Cancel || approved.OperationID != items[i].OperationID ||
				approved.ExpectedEpoch != items[i].ExpectedEpoch || approved.Target != items[i].Target {
				// A switch that activated (or settled) while confirmation was open is not cancelled, nor switched back unasked.
				items[i].Outcome, items[i].OperationID, items[i].Cancel = Refused, "", false
				items[i].Reason = "the switch moved on while confirmation was open; preview and confirm it again"
			}
		}
	}
	if ActionableItems(items) == 0 {
		return newConversationSwitchReport("", a.RestoreBatchID, false, items), "", nil
	}
	batch := ConversationSwitchBatch{ID: randomHex(16), Space: space, RestoreOf: a.RestoreBatchID, CreatedAt: time.Now().UTC(), Items: items}
	for i := range batch.Items {
		item := &batch.Items[i]
		switch {
		case item.Cancel:
			// A switch that has not activated is cancelled, not switched back. The item keeps the original operation's
			// ID, and the cancel runs only once this batch is saved (runConversationSwitchCancel).
			item.Outcome = Queued
		case item.Outcome != Refused:
			item.OperationID = randomHex(16)
			item.Outcome = Queued
		}
	}
	state.Batches = append(state.Batches, batch)
	// The before-images and operation IDs are durable before the first node or
	// logical-segment mutation. This is the crash-recovery boundary.
	if err := c.Save(ctx, state); err != nil {
		return ConversationSwitchReport{}, "", err
	}
	c.conversationSwitches.idle = false
	if c.RunLocked(ctx, &state) {
		if err := c.Save(ctx, state); err != nil {
			return ConversationSwitchReport{}, "", err
		}
	}
	c.conversationSwitches.settle(state)
	return makeConversationSwitchReport(state.Batches[len(state.Batches)-1], false), "", nil
}

func (c *Component) conversationSwitchStatus(ctx context.Context, id string, space *string) (ConversationSwitchReport, error) {
	c.conversationSwitches.mu.Lock()
	defer c.conversationSwitches.mu.Unlock()
	state, found, err := c.Load(ctx)
	if err != nil {
		return ConversationSwitchReport{}, err
	}
	if c.RunLocked(ctx, &state) {
		if err := c.Save(ctx, state); err != nil {
			return ConversationSwitchReport{}, err
		}
	}
	c.conversationSwitches.settle(state)
	if found {
		for _, batch := range state.Batches {
			if batch.ID == id && (space == nil || batch.Space == *space) {
				return makeConversationSwitchReport(batch, false), nil
			}
		}
	}
	return ConversationSwitchReport{}, errConversationSwitchBatchNotFound
}

// Wake runs the book once in the background, unless a run is under way or the book is idle with no fallback's
// restore due.
func (c *Component) Wake() {
	book := &c.conversationSwitches
	book.mu.Lock()
	if book.scheduled || book.idle && (book.due.IsZero() || time.Now().Before(book.due)) {
		book.mu.Unlock()
		return
	}
	book.scheduled = true
	book.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		defer func() {
			book.mu.Lock()
			book.scheduled = false
			book.mu.Unlock()
		}()
		book.mu.Lock()
		defer book.mu.Unlock()
		state, _, err := c.Load(ctx)
		if err != nil {
			c.host.Logf("conversations_switch: load: %v", err)
			return
		}
		if c.RunLocked(ctx, &state) {
			if err := c.Save(ctx, state); err != nil {
				c.host.Logf("conversations_switch: save: %v", err)
				return
			}
		}
		book.settle(state)
	}()
}

func writeConversationSwitchError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errConversationSwitchBatchNotFound):
		apierr.Write(w, http.StatusNotFound, err)
	case errors.Is(err, errConversationSwitchInvalid):
		apierr.Write(w, http.StatusBadRequest, err)
	default:
		apierr.Call(w, err)
	}
}

// Routes serves a batch's start (POST /api/v1/assistant/conversation-switches) and its status.
func (c *Component) Routes() {
	c.host.Handle("POST /api/v1/assistant/conversation-switches", func(w http.ResponseWriter, r *http.Request) {
		if !requestrole.Full(r) {
			apierr.Write(w, 403, i18n.Err("assistant-model_pick.err_role"))
			return
		}
		var a ConversationsSwitchArgs
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&a); err != nil {
			apierr.Write(w, 400, err)
			return
		}
		if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			apierr.Write(w, 400, errors.New("one JSON object is required"))
			return
		}
		if err := a.validate(false); err != nil {
			apierr.Write(w, 400, err)
			return
		}
		explicitMachine := a.Machine
		defaultMachine := cmp.Or(explicitMachine, c.host.MachineID(r.Context()))
		a.Machine = defaultMachine
		resolve := func(ctx context.Context, targetMachine, id string) (proto.Session, error) {
			machine := targetMachine
			if explicitMachine == "" && (machine == "" || machine == defaultMachine) {
				machine = cmp.Or(c.host.DirectionMachine(ctx, id), defaultMachine)
			}
			machine = cmp.Or(machine, defaultMachine)
			row, ok := c.host.Session(ctx, machine, id)
			if !ok {
				return proto.Session{}, fmt.Errorf("conversation not found")
			}
			row.MachineID = machine
			return row, nil
		}
		if a.Preview {
			report, err := c.previewConversationSwitches(r.Context(), a, resolve)
			if err != nil {
				writeConversationSwitchError(w, err)
				return
			}
			apierr.WriteJSON(w, report)
			return
		}
		report, _, err := c.executeConversationSwitches(r.Context(), a, "", resolve, nil)
		if err != nil {
			writeConversationSwitchError(w, err)
			return
		}
		apierr.WriteJSON(w, report)
	})
	c.host.Handle("GET /api/v1/assistant/conversation-switches/{batch}", func(w http.ResponseWriter, r *http.Request) {
		if !requestrole.Full(r) {
			apierr.Write(w, 403, i18n.Err("assistant-model_pick.err_role"))
			return
		}
		report, err := c.conversationSwitchStatus(r.Context(), r.PathValue("batch"), nil)
		if err != nil {
			writeConversationSwitchError(w, err)
			return
		}
		apierr.WriteJSON(w, report)
	})
}

// Tool is the conversations_switch tool, called from conversation self on machine.
func (c *Component) Tool(ctx context.Context, machine, self string, raw json.RawMessage) (string, error) {
	var a ConversationsSwitchArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("arguments: %w", err)
	}
	status := a.BatchID != ""
	if err := a.validate(status); err != nil {
		return "", err
	}
	space, err := c.host.KnownSpace(ctx, self)
	if err != nil {
		return "", err
	}
	a.space = &space
	if status {
		report, err := c.conversationSwitchStatus(ctx, a.BatchID, &space)
		if err != nil {
			return "", err
		}
		encoded, _ := json.MarshalIndent(report, "", "  ")
		return string(encoded), nil
	}
	explicitMachine := a.Machine
	defaultMachine := cmp.Or(explicitMachine, c.host.MachineID(ctx))
	a.Machine = defaultMachine
	resolve := func(ctx context.Context, targetMachine, id string) (proto.Session, error) {
		if explicitMachine == "" && (targetMachine == "" || targetMachine == defaultMachine) {
			row, err := c.host.AccessibleConversation(ctx, self, id)
			if err != nil {
				return proto.Session{}, err
			}
			row.MachineID = cmp.Or(row.MachineID, defaultMachine)
			return row, nil
		}
		target := cmp.Or(targetMachine, defaultMachine)
		row, err := c.host.AccessibleConversationOnMachine(ctx, target, self, id)
		if err != nil {
			return proto.Session{}, err
		}
		row.MachineID = cmp.Or(row.MachineID, target)
		return row, nil
	}
	if a.Preview {
		report, err := c.previewConversationSwitches(ctx, a, resolve)
		if err != nil {
			return "", err
		}
		encoded, _ := json.MarshalIndent(report, "", "  ")
		return "Preview, nothing done yet\n" + string(encoded), nil
	}
	confirm := func(summary string) (bool, string, error) {
		return c.host.ConfirmOutbound(ctx, machine, self, "conversations_switch", "", summary, raw)
	}
	report, outcome, err := c.executeConversationSwitches(ctx, a, space, resolve, confirm)
	if err != nil {
		return "", err
	}
	if outcome != "" {
		return outboundNotDone(outcome, "The user declined on the phone: no conversation was switched and nothing was sent.", "no conversation was switched and nothing was sent"), nil
	}
	encoded, _ := json.MarshalIndent(report, "", "  ")
	return string(encoded), nil
}
