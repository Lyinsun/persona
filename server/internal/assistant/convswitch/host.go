// Package convswitch is the assistant's conversation switch book (docs/assistant/assistant.md "Logical assistant
// conversations", #14222): conversations_switch and POST /api/v1/assistant/conversation-switches, the durable batches
// of logical switches they plan, run, restore and report, and the loop that moves a queued item on once its
// conversation's turn ends. It moved out of the root package as one component (docs/server/architecture.md "The
// assistant root package"): it reaches the rest of the assistant only through its Host, and the root reaches it only
// through its exported methods. The logical switch each item runs, and the root's own automatic batches (the
// usage-limit fallback, the cross-machine failover), stay in the root, and the idle fresh_segment rotation is
// internal/assistant/autofresh; a file or function a comment here names without a package is the root's unless this
// package declares it.
//
//persona:layer application
package convswitch

import (
	"context"
	"encoding/json"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// ConversationSwitch owns one conversation, including its execution, input queue and operation receipts.
// The book journals an operation before Apply and observes that same operation after a restart.
type ConversationSwitch interface {
	Inspect(context.Context, OperationKey, proto.Session) (Snapshot, error)
	Apply(context.Context, ConditionalSwitch) (Receipt, error)
	Observe(context.Context, OperationKey) (Receipt, error)
	CancelBeforeActivation(context.Context, OperationKey, string) (Receipt, error)
	AcceptIdle(context.Context, OperationKey) (Receipt, error)
}

// SwitchModels supplies declarations and policy for planning. Only the conversation can change a pick.
type SwitchModels interface {
	ExecDecl(context.Context) models.ExecDecl
	SameExecutionNow(context.Context, models.ConversationExecution, models.ConversationExecution) bool
	ChatTargetExecution(context.Context, assistantwire.ChatModelSwitchReq, models.ConversationExecution) (models.ConversationExecution, []proto.ExecutionSpec, error)
	LimitFallbackStillAllowed(context.Context, string) bool
	AgyFallbackStillAllowed(context.Context, string, string, proto.Session) (bool, bool)
}

// Host is what the switch book takes from the rest of the assistant: the platform's base and routes, and what it asks
// of the other parts, each the root Service's member it names (docs/server/architecture.md "The assistant root
// package"). The root's convswitch_wire.go implements it.
type Host interface {
	platform.Base
	platform.Routes

	// AccessibleConversation is Service.accessibleConversation: conversation id as the tool's caller self may see
	// it (1 uses).
	AccessibleConversation(ctx context.Context, self string, id string) (proto.Session, error)
	// AccessibleConversationOnMachine is Service.accessibleConversationOnMachine: the same, on a machine the caller
	// named (1 uses).
	AccessibleConversationOnMachine(ctx context.Context, machine string, self string, id string) (proto.Session, error)
	// ConversationSwitch is unavailable when the store does not support logical conversations.
	ConversationSwitch() ConversationSwitch
	// ConfirmOutbound is Service.confirmOutbound: the owner's confirmation of the tool's batch on the phone (1 uses).
	ConfirmOutbound(ctx context.Context, machine string, self string, tool string, text string, summary string, input json.RawMessage) (bool, string, error)
	// ConversationSwitchBlocked is Service.conversationSwitchBlocked: work other than the active turn
	// prevents a switch.
	ConversationSwitchBlocked(machine string, id string, row proto.Session, fresh bool) bool
	// DirectionMachine is Service.directionMachineNow: the computer hosting conversation id, by the settings as they
	// are (1 uses).
	DirectionMachine(ctx context.Context, id string) string
	// FailoverEligibleOffline is Service.isFailoverEligibleOffline: an offline machine's conversation a failover may
	// still move (1 uses).
	FailoverEligibleOffline(ctx context.Context, machine string, sid string) bool
	// FallbacksLocked moves the automatic batches on after the book ran their items, with the book held: the
	// usage-limit fallbacks, the cross-machine failovers and the idle fresh_segment rotations. It says whether state
	// changed (1 uses).
	FallbacksLocked(ctx context.Context, state *ConversationSwitchState, now time.Time) bool
	// GatewayFallbackStillStopped is Service.gatewayFallbackStillStopped: a gateway fallback's failed turn still
	// stands (1 uses).
	GatewayFallbackStillStopped(ctx context.Context, machine string, sid string, c proto.Session, failedAt time.Time) bool
	// HistoryWake is Service.historyWake: the history loop looks again (3 uses).
	HistoryWake()
	// KnownSpace is Service.knownSpace: the conversation space of the tool's caller (1 uses).
	KnownSpace(ctx context.Context, self string) (string, error)
	// LimitRestoreNodeOffline is Service.limitRestoreNodeOffline: the machine is a registered node that cannot be
	// reached now, so an automatic return waits for it (1 uses).
	LimitRestoreNodeOffline(ctx context.Context, machine string) bool
	// LinkDown says whether err is the hub saying the machine is offline or its node link closed: an automatic
	// return that could not start then is tried again on a later pass (1 uses).
	LinkDown(err error) bool
	// LogicalChanged is Service.logicalChanged: the logical conversations' index is read again (3 uses).
	LogicalChanged()
	// MachineID is the assistant's own machine (its settings' MachineID), where a switch looks for a conversation no
	// machine was named for (2 uses).
	MachineID(ctx context.Context) string
	// MachinePhysicallyOffline is Service.machinePhysicallyOffline (1 uses).
	MachinePhysicallyOffline(ctx context.Context, machine string) bool
	Models() SwitchModels
	// Refusal is logicalRefusal: the logical switch's refusal with code, which the apps and tools read as the
	// switch's own (2 uses).
	Refusal(ctx context.Context, code string) error
}

// Component is the switch book: its lock, its schedule and the idle fresh_segment rotation's cooldowns. A Service
// gets it at its first use (the root's convswitch_wire.go).
type Component struct {
	host                 Host
	conversationSwitches conversationSwitchBook
}

// New is the switch book on h.
func New(h Host) *Component { return &Component{host: h} }
