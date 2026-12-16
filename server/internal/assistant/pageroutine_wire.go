package assistant

import (
	"context"

	"github.com/nwverse/persona/server/internal/assistant/pageroutine"
	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistant/views"
)

// The page routines' side of the root package (internal/assistant/pageroutine): the component and its Host, and the
// root's names for what orchestration_policy.go, tools.go, tool_loading.go, fleet_tools.go, inbox_bulk.go,
// externalsources_wire.go and modules_ports.go call.

// pageRoutine is the Service's page routines: a dashboard page's bound routine following the page, and the data grant
// a routine's run gets for it (internal/assistant/pageroutine). It holds no state, so each use makes it on the
// Service, a Service a test builds as a literal too.
func (s *Service) pageRoutine() *pageroutine.Component { return pageroutine.New(pageRoutineHost{s, s}) }

// pageRoutineHost is the page routines' Host: the Service it forwards to, held in a field (platform_host.go says why).
// It reads the origin book itself, so the Host names no root type.
type pageRoutineHost struct {
	platform.Base
	s *Service
}

var _ pageroutine.Host = pageRoutineHost{}

func (h pageRoutineHost) CanonicalMachine(machine string) string {
	return h.s.canonical(machine)
}

func (h pageRoutineHost) GuestOf(ctx context.Context, machine string, session string) ([]string, bool, error) {
	return h.s.guestOf(ctx, machine, session)
}

func (h pageRoutineHost) IsBackground(ctx context.Context, id string) bool {
	return h.s.isBackground(ctx, id)
}

func (h pageRoutineHost) OutwardReader(ctx context.Context, machine string, session string) bool {
	return h.s.outwardReader(ctx, machine, session)
}

func (h pageRoutineHost) SameMachine(a string, b string) bool { return h.s.sameMachine(a, b) }

func (h pageRoutineHost) Schedule() *schedule.Component { return h.s.schedule() }

func (h pageRoutineHost) SessionOrigin(ctx context.Context, session string) (origin, machine, ref string, ok bool) {
	b := &h.s.origins
	b.mu.Lock()
	defer b.mu.Unlock()
	if !h.s.originsLocked(ctx) {
		return "", "", "", false
	}
	o := b.m[session]
	if o == nil {
		return "", "", "", false
	}
	return o.Origin, o.MachineID, o.Ref, true
}

func (h pageRoutineHost) SupervisionHoldKey(ctx context.Context, self string) string {
	return h.s.supervisionHoldKey(ctx, self)
}

func (h pageRoutineHost) Views() *views.Component { return h.s.viewsComp() }

func (s *Service) isPageRoutineConversation(ctx context.Context, machine, session string) bool {
	return s.pageRoutine().IsConversation(ctx, machine, session)
}

func (s *Service) isPageRoutineSession(ctx context.Context, session string) bool {
	return s.pageRoutine().IsSession(ctx, session)
}

func (s *Service) pageRoutineTask(ctx context.Context, id string) (schedule.Task, bool) {
	return s.schedule().PeekTask(ctx, id)
}

func (s *Service) originTaskRef(ctx context.Context, machine, session string) (ref string, isTask bool) {
	return s.pageRoutine().OriginTaskRef(ctx, machine, session)
}
