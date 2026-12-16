package convswitch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// OperationKey keeps replay, cancellation and idle acceptance on the original public conversation.
type OperationKey struct {
	ref                 assistantwire.SessionRef
	id                  string
	epoch               int64
	needSummary, public bool
}

func (item ConversationSwitchItem) operation() OperationKey {
	return OperationKey{ref: assistantwire.SessionRef{MachineID: item.Machine, SessionID: item.ConversationID},
		id: item.OperationID, epoch: item.ExpectedEpoch, needSummary: item.SummarySource == "" && item.SummaryFallback == ""}
}

func (k OperationKey) Address() (string, string, string, int64) {
	return k.ref.MachineID, k.ref.SessionID, k.id, k.epoch
}

func (k OperationKey) NeedsInput(phase string) bool { return k.public || phase == "active" }

func (k OperationKey) NeedsSummary() bool { return k.needSummary }

func (k OperationKey) Conversation() assistantwire.SessionRef { return k.ref }

// Snapshot captures the public identity separately from the current physical destination.
// Before adoption the public session itself is the source and has no segment ID.
type Snapshot struct {
	logical, physical assistantwire.SessionRef
	segment           string
	epoch             int64
	execution         models.ConversationExecution
	pending           Receipt
	agent             string
	pickedAt          time.Time
}

func NewSnapshot(ref assistantwire.SessionRef, row proto.Session, c *db.LogicalConversation, current models.ConversationExecution, pickedAt time.Time) (Snapshot, error) {
	s := Snapshot{logical: ref, physical: ref, epoch: 1, execution: current, agent: row.Agent, pickedAt: pickedAt}
	if c == nil {
		return s, nil
	}
	if c.Deleted || c.MachineID != ref.MachineID || c.SessionID != ref.SessionID {
		return Snapshot{}, errUnavailable
	}
	a, ok := c.Active()
	if !ok {
		return Snapshot{}, db.ErrConversationEpoch
	}
	s.physical = assistantwire.SessionRef{MachineID: a.MachineID, SessionID: a.SessionID}
	s.segment, s.epoch = a.ID, c.Epoch
	if c.Switch != nil {
		s.pending = HandoffReceipt(c.Switch, nil, nil)
	}
	return s, nil
}

// An original pick carries its write time. Active segments and older picks have
// only the execution value. Neither proves ownership across a later automatic return.
type selectionVersion struct {
	before   models.ConversationExecution
	pickedAt time.Time
}

// ConditionalSwitch is derived from the saved approval and a fresh inspection. The only
// candidate in scope is the approved execution on its named machine. A listed chat pick
// authorizes an in-place change only on the same launcher. Only failover may use an offline source.
type ConditionalSwitch struct {
	key           OperationKey
	source        Snapshot
	selection     selectionVersion
	candidate     models.ConversationExecution
	authorization switchAuthorization
}

type switchAuthorization struct {
	target                                   models.ConversationExecution
	listed, reset, fresh, autoFresh, offline bool
}

func (item ConversationSwitchItem) conditional(batch *ConversationSwitchBatch, source Snapshot, decl models.ExecDecl) ConditionalSwitch {
	target := item.Target
	if batch.RestoreOf != "" && target.PermissionMode == "" {
		target.PermissionMode = "default"
	}
	return ConditionalSwitch{
		key: item.operation(), source: source,
		selection: selectionVersion{before: item.Before, pickedAt: source.pickedAt},
		candidate: decl.NormalExecution(target),
		authorization: switchAuthorization{target: target, listed: item.ListedPick, reset: item.ResetPick,
			fresh: item.FreshSegment, autoFresh: batch.AutoFresh != nil, offline: batch.MachineFallback != nil},
	}
}

var errUnavailable = errors.New("not a public Assistant conversation")

var errChanged = errors.New("the conversation changed independently; its newer settings were left untouched")

func (q ConditionalSwitch) Operation() OperationKey { return q.key }

func offlineRow(ref assistantwire.SessionRef, e models.ConversationExecution) proto.Session {
	return proto.Session{MachineID: ref.MachineID, SessionID: ref.SessionID, Assistant: true,
		Launcher: e.Launcher, Model: e.Model, Effort: e.Effort, PermissionMode: e.PermissionMode}
}

// SourceRow preserves the already checked offline source when the hub has no cached row.
func (q ConditionalSwitch) SourceRow(row proto.Session, known bool) (proto.Session, error) {
	if !known && !row.IsDeleted() && q.authorization.offline {
		return offlineRow(q.key.ref, q.source.execution), nil
	}
	if !known || !row.Assistant || row.PaneID != "" || row.IsDeleted() {
		return proto.Session{}, errUnavailable
	}
	return row, nil
}

// Check compares the saved choice and epoch as well as the active segment seen when the queue woke.
func (q ConditionalSwitch) Check(ctx context.Context, m SwitchModels, now Snapshot) error {
	if q.key.ref != now.logical || q.key.epoch != now.epoch || q.source.epoch != now.epoch ||
		q.source.physical != now.physical || q.source.segment != now.segment ||
		!q.selection.pickedAt.Equal(now.pickedAt) || !m.SameExecutionNow(ctx, q.source.execution, q.selection.before) ||
		!m.SameExecutionNow(ctx, now.execution, q.selection.before) {
		return errChanged
	}
	if now.pending.id != "" {
		return db.ErrConversationSwitchBusy
	}
	return nil
}

func (q ConditionalSwitch) Reset() bool { return q.authorization.reset }

func (q ConditionalSwitch) Level(decl models.ExecDecl) proto.SwitchLevel {
	a := q.authorization
	if a.fresh {
		return models.SwitchHandoff
	}
	level := decl.ClassifySwitch(q.source.execution, q.candidate)
	// An external adapter or remembered custom ID can lack a declared execution edge.
	if a.listed && level == models.SwitchHandoff && a.target.Launcher == q.source.execution.Launcher && a.target.Machine == q.source.execution.Machine {
		return models.SwitchLive
	}
	return level
}

func (q ConditionalSwitch) Pick() proto.ModelPick {
	t := q.authorization.target
	p := proto.ModelPick{Runtime: t.Runtime, Channel: t.Channel, Launcher: t.Launcher, Model: t.Model, Effort: t.Effort}
	if q.authorization.listed {
		p.Runtime, p.Channel = "", ""
	}
	return p
}

func (q ConditionalSwitch) NeedsHandoff(level proto.SwitchLevel, err error) bool {
	var refusal interface{ RefusalCode() string }
	return q.source.agent == "agy" && level == models.SwitchResume && errors.As(err, &refusal) && refusal.RefusalCode() == "explicit_switch_required"
}

func (q ConditionalSwitch) Handoff() LogicalSwitchRequest {
	a := q.authorization
	t := a.target
	return LogicalSwitchRequest{OperationID: q.key.id, ExpectedEpoch: q.key.epoch, MachineID: t.Machine,
		Runtime: t.Runtime, Channel: t.Channel, Launcher: t.Launcher, Model: t.Model, Effort: t.Effort, PermissionMode: t.PermissionMode,
		AllowOfflineSource: a.offline, AutoFreshSegment: a.autoFresh}
}

// Receipt is a projection of one operation, never its stored request or private handoff.
// The zero value means there is no receipt yet.
type Receipt struct {
	id, phase, reason string
	level             proto.SwitchLevel
	blocked           *db.ConversationInput
	summary           proto.HandoffSummarySource
	fallback          string
	sourceSegment     string
	epoch             int64
}

func (k OperationKey) Accepted(level proto.SwitchLevel) Receipt {
	return Receipt{id: k.id, epoch: k.epoch, phase: "accepted", level: level}
}

func HandoffReceipt(op *db.ConversationSwitch, blocked *db.ConversationInput, handoff json.RawMessage) Receipt {
	source, fallback := SummaryMeta(handoff)
	return Receipt{id: op.OperationID, phase: op.Phase, reason: op.Error, level: models.SwitchHandoff, blocked: blocked,
		summary: source, fallback: fallback, sourceSegment: op.SourceSegment, epoch: op.ExpectedEpoch}
}

func (s Snapshot) canCancel(k OperationKey) bool {
	r := s.pending
	return (r.phase == "preparing" || r.phase == "prepared" || r.phase == "in_doubt") && r.epoch == k.epoch &&
		s.epoch == k.epoch && r.id == k.id && s.segment == r.sourceSegment
}

func Started(id, phase string, epoch int64) *Receipt {
	return &Receipt{id: id, phase: phase, epoch: epoch, level: models.SwitchHandoff}
}

func (k OperationKey) CancelLost() Receipt {
	return Receipt{id: k.id, epoch: k.epoch, phase: "rejected"}
}

// Replay compares the exact durable request. Older clients omit the manager-resolved profile.
// As on the original API, a replay returns the operation phase without a new epoch.
func (p LogicalSwitchRequest) Replay(old *db.ConversationSwitch) (*Receipt, error) {
	var saved LogicalSwitchRequest
	if p.ConfigDir == "" && json.Unmarshal(old.Request, &saved) == nil {
		p.ConfigDir = saved.ConfigDir
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(raw, old.Request) {
		return nil, db.ErrConversationEpoch
	}
	return Started(old.OperationID, old.Phase, 0), nil
}

// ExpiredReason says what a switch that ran out of time was still waiting for, with its latest error.
func ExpiredReason(op *db.ConversationSwitch, timeout time.Duration) string {
	limit := timeout.Round(time.Second).String()
	var reason string
	switch op.Phase {
	case "in_doubt":
		reason = "the new conversation's preparation could not be confirmed within " + limit
	case "prepared":
		reason = "the prepared conversation could not take over within " + limit
	default:
		reason = "the new conversation was not ready within " + limit
	}
	if op.Error != "" {
		reason += "; last error: " + op.Error
	}
	return reason + "; the conversation kept its original settings"
}

// ApplyExecution puts the turn a switch's target segment runs into params (assistant.segment.prepare / receipt), as
// withExecTurn does for a send: "exec", and the upstream's model and effort beside the alias.
func (p LogicalSwitchRequest) ApplyExecution(decl models.ExecDecl, params map[string]any) {
	out, ok := decl.ExecTurnOn(proto.ExecutionSpec{Runtime: p.Runtime, Channel: p.Channel, Model: p.Model, Effort: p.Effort}, p.MachineID)
	if !ok {
		return
	}
	params["exec"] = out.Turn
	if out.Turn.WireModel != "" {
		params["model"] = out.Turn.WireModel
	}
	switch {
	case out.Folded:
		delete(params, "effort")
	case out.Turn.WireEffort != "":
		params["effort"] = out.Turn.WireEffort
	}
}
