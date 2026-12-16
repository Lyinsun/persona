package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/convswitch"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// The conversation switch book's side of the root package (internal/assistant/convswitch): the component on first
// use and its Host. The automatic batches reach the book through its exported steps: the usage-limit fallback
// (limit_fallback.go), the cross-machine failover (machine_fallback.go), the idle fresh_segment rotation
// (internal/assistant/autofresh) and an existing Lark /agent conversation's runtime change
// (internal/assistant/larkagentmodel). The logical switch every item runs stays in logical_switch.go.

// convswitch is the Service's conversation switch book (internal/assistant/convswitch). A Service gets it at its
// first use, a Service a test builds as a literal too.
func (s *Service) convswitch() *convswitch.Component {
	if c := s.convswitchComponent.Load(); c != nil {
		return c
	}
	s.convswitchComponent.CompareAndSwap(nil, convswitch.New(convswitchHost{s, s, s}))
	return s.convswitchComponent.Load()
}

// convswitchHost is the conversation switch book's Host: the Service it forwards to, held in a field (platform_host.go
// says why).
type convswitchHost struct {
	platform.Base
	platform.Routes
	s *Service
}

var _ convswitch.Host = convswitchHost{}

func (h convswitchHost) AccessibleConversation(ctx context.Context, self string, id string) (proto.Session, error) {
	return h.s.accessibleConversation(ctx, self, id)
}

func (h convswitchHost) AccessibleConversationOnMachine(ctx context.Context, machine string, self string, id string) (proto.Session, error) {
	return h.s.accessibleConversationOnMachine(ctx, machine, self, id)
}

func (h convswitchHost) AfterLogicalSwitchCancel(ctx context.Context, st logicalSwitchStore, machine string, id string) {
	h.s.afterLogicalSwitchCancel(ctx, st, machine, id)
}

func (h convswitchHost) BeginLogicalSwitch(ctx context.Context, machine string, id string, p logicalSwitchRequest) (any, error) {
	return h.s.beginLogicalSwitch(ctx, machine, id, p)
}

func (h convswitchHost) BlockedInput(ctx context.Context, st logicalSwitchStore, c *db.LogicalConversation) *db.ConversationInput {
	return h.s.logicalBlockedInput(ctx, st, c)
}

func (h convswitchHost) ConfirmOutbound(ctx context.Context, machine string, self string, tool string, text string, summary string, input json.RawMessage) (bool, string, error) {
	return h.s.confirmOutbound(ctx, machine, self, tool, text, summary, input)
}

func (h convswitchHost) ConversationSwitchBlocked(machine string, id string, row proto.Session, fresh bool) bool {
	return h.s.conversationSwitchBlocked(machine, id, row) || fresh && h.s.autoCompact().HasPendingInteraction(machine, id)
}

func (h convswitchHost) DirectionMachine(ctx context.Context, id string) string {
	return h.s.directionMachineNow(ctx, id)
}

func (h convswitchHost) ExecutionNow(machine string, row proto.Session, c *db.LogicalConversation) models.ConversationExecution {
	return conversationExecutionNow(machine, row, c)
}

func (h convswitchHost) FailoverEligibleOffline(ctx context.Context, machine string, sid string) bool {
	return h.s.isFailoverEligibleOffline(ctx, machine, sid)
}

// FallbacksLocked moves the automatic batches on, each in turn: the usage-limit fallbacks, the cross-machine
// failovers and the idle fresh_segment rotations (autofresh's SettleLocked).
func (h convswitchHost) FallbacksLocked(ctx context.Context, state *convswitch.ConversationSwitchState, now time.Time) bool {
	changed := h.s.limitFallbacksLocked(ctx, state, now)
	if h.s.machineFallbacksLocked(ctx, state, now) {
		changed = true
	}
	if h.s.autoFresh().SettleLocked(state, now) {
		changed = true
	}
	return changed
}

func (h convswitchHost) GatewayFallbackStillStopped(ctx context.Context, machine string, sid string, c proto.Session, failedAt time.Time) bool {
	return h.s.gatewayFallbackStillStopped(ctx, machine, sid, c, failedAt)
}

func (h convswitchHost) HistoryWake() { h.s.historyWake() }

func (h convswitchHost) KnownSpace(ctx context.Context, self string) (string, error) {
	return h.s.knownSpace(ctx, self)
}

func (h convswitchHost) LimitRestoreNodeOffline(ctx context.Context, machine string) bool {
	return h.s.limitRestoreNodeOffline(ctx, machine)
}

// LinkDown is the hub saying the machine is offline or its node link closed (busError).
func (h convswitchHost) LinkDown(err error) bool {
	linkErr := busError(err)
	return errors.Is(linkErr, apierr.ErrOffline) || errors.Is(linkErr, rpc.ErrClosed)
}

func (h convswitchHost) LogicalChanged() { h.s.logicalChanged() }

func (h convswitchHost) MachineID(ctx context.Context) string { return h.s.settings(ctx).MachineID }

func (h convswitchHost) MachinePhysicallyOffline(ctx context.Context, machine string) bool {
	return h.s.machinePhysicallyOffline(ctx, machine)
}

func (h convswitchHost) Models() *models.Component { return h.s.models() }

func (h convswitchHost) Refusal(ctx context.Context, code string) error {
	return logicalRefusal(ctx, code)
}
