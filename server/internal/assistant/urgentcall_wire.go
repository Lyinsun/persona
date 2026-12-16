package assistant

import (
	"context"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/urgentcall"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/buswire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// urgentcall returns the Service's urgent calls component on first use.
func (s *Service) urgentcall() *urgentcall.Component {
	if c := s.urgentcallComponent.Load(); c != nil {
		return c
	}
	s.urgentcallComponent.CompareAndSwap(nil, urgentcall.New(urgentcallHost{s, s, s}))
	return s.urgentcallComponent.Load()
}

// CallRing asks the hub to ring the owner's phones once.
func (b *BusHub) CallRing(ctx context.Context, c assistantwire.CallRing) (assistantwire.CallRingResult, error) {
	res, err := buswire.Call(ctx, b.client, assistantwire.CallRingMethod, assistantwire.CallRingRequest{Call: c})
	return res, busError(err)
}

type urgentcallHost struct {
	platform.Base
	platform.Routes
	s *Service
}

var _ urgentcall.Host = urgentcallHost{}
var _ urgentcall.CallRinger = (*BusHub)(nil)

func (h urgentcallHost) Presence(ctx context.Context, now time.Time, itemKey string) assistantwire.UrgentCallPresence {
	h.s.fleet.mu.Lock()
	desktop := h.s.fleet.clients.DesktopActive
	h.s.fleet.mu.Unlock()
	inMeeting := urgentcall.ActiveMeeting(snapshotCalendar(h.s.connectorSnapshots(ctx), now), now)
	if !inMeeting && h.s.rec != nil {
		if m := h.s.settings(ctx).MachineID; m != "" {
			if active, err := h.s.rec.MeetingTurnAgentRunning(ctx, m); err == nil && active {
				inMeeting = true
			}
		}
	}
	return assistantwire.UrgentCallPresence{DesktopActive: desktop, InMeeting: inMeeting, ItemHandled: h.s.inboxItemHandled(itemKey)}
}

func (h urgentcallHost) ChannelsCopied(machine, session, title, body string) { h.s.channelsCopied(machine, session, title, body) }
func (h urgentcallHost) ChannelsPushed(machine, session, title, body string) { h.s.channelsPushed(machine, session, title, body) }
func (h urgentcallHost) ExitRedacts(ctx context.Context, text, sid, space string) bool { return h.s.exitPolicy(ctx, text, sid, space).Redact }
func (h urgentcallHost) JustMeNow(machine, sid string) bool { return h.s.justMeNow(machine, sid) }
func (h urgentcallHost) MainConversation(ctx context.Context) (string, string) { cfg := h.s.settings(ctx); return cfg.MachineID, cfg.Main }
func (h urgentcallHost) NorthStarNoted() { h.s.northStar().RecordingNoted() }
func (h urgentcallHost) PendingIx(id string) (proto.Interaction, bool) { return h.s.pendingIx(id) }
func (h urgentcallHost) PushResult(ctx context.Context, n Notification) (NotifyResult, error) { return h.s.pushResult(withCard(ctx, cardUrgentCall), n) }
func (h urgentcallHost) RecordNotify(ctx context.Context, machine, session, missed string) { h.s.northStar().RecordNotify(ctx, machine, session, missed) }
func (h urgentcallHost) RedactedNotice(ctx context.Context, l i18n.Lang, space string) (string, string) { return h.s.redactedNotice(ctx, l, space) }
func (h urgentcallHost) ReviewCallLive(ctx context.Context, c db.UrgentCall, state string, device wireids.DeviceID, now time.Time) { h.s.reviewCallLive(ctx, c, state, device, now) }
func (h urgentcallHost) Ringer() urgentcall.CallRinger { r, _ := h.s.hub.(urgentcall.CallRinger); return r }
func (h urgentcallHost) SelfSpace(ctx context.Context, self string) (string, bool) { return h.s.selfSpace(ctx, self) }
func (h urgentcallHost) ToolsChanged() {
	if err := h.s.hub.Tell(assistantwire.EventToolsChanged, map[string]any{}); err != nil {
		h.s.logf("assistant: %s: %v", assistantwire.EventToolsChanged, err)
	}
}
func (h urgentcallHost) TrackRedacts(ctx context.Context, space string) bool { return h.s.trackPolicy(ctx, space).Redact }
func (h urgentcallHost) WorkEvent(machine, session, kind string, detail map[string]any) { h.s.workEvent(machine, session, kind, detail) }
