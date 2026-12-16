// Package pageroutine is a dashboard page's bound routine (#13020, docs/assistant/dashboards.md "The routine"): the
// routine follows its page (removing the page turns the routine off, restoring it turns it on again, deleting it for
// good deletes the routine, and an orphan's routine goes at start-up), the data grant a routine's run gets for its own
// page, the run's header and the checks that skip a run, and the routine's rule in the owner's words for a watch
// draft's preview. The routines are the schedule's tasks and the pages are the views'; this package holds the rules
// between them. It moved out of the root package as one component (docs/server/architecture.md "The assistant root
// package"): it reaches the rest of the assistant only through its Host, and the root reaches it only through its
// exported names.
//
//persona:layer application
package pageroutine

import (
	"context"

	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistant/views"
)

// Host is what the page routines take from the rest of the assistant: the platform's base, the schedule and the views
// components, and what they ask of the other parts, each the root Service's member it names, narrowed to the values the
// routines read (docs/server/architecture.md "The assistant root package"). The root's pageroutine_wire.go implements
// it.
type Host interface {
	platform.Base

	// CanonicalMachine returns the machine ID a grant uses for its run's conversation.
	CanonicalMachine(machine string) string
	// GuestOf is Service.guestOf: whether a conversation is a meeting guest's, which writes no dashboard.
	GuestOf(ctx context.Context, machine string, session string) ([]string, bool, error)
	// IsBackground is Service.isBackground: whether the hold key names the background supervisor.
	IsBackground(ctx context.Context, id string) bool
	// OutwardReader is Service.outwardReader: whether a conversation writes to other people.
	OutwardReader(ctx context.Context, machine string, session string) bool
	// SameMachine is Service.sameMachine: whether two machine ids name one machine.
	SameMachine(a string, b string) bool
	// Schedule is the schedule component itself, Service.schedule: the routines are its tasks and runs.
	Schedule() *schedule.Component
	// SessionOrigin is what the assistant recorded of where session came from (Service.origins): its origin, the
	// machine and the origin's ref; false when the record cannot be read or session has none.
	SessionOrigin(ctx context.Context, session string) (origin, machine, ref string, ok bool)
	// SupervisionHoldKey is Service.supervisionHoldKey: the key a conversation's supervision is held under.
	SupervisionHoldKey(ctx context.Context, self string) string
	// Views is the views component itself, Service.viewsComp: the pages, their store and their drawing.
	Views() *views.Component
}

// Component is the page routines on a Host. It holds no state of its own: the routines are the schedule's, the pages
// and their grants the views' store.
type Component struct {
	host Host
}

// New is the page routines on h.
func New(h Host) *Component { return &Component{host: h} }
