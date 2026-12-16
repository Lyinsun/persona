package urgentcall

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/textfmt"
	"github.com/nwverse/persona/server/internal/wireids"
)

// PresenceOf builds UrgentCallPresence from desktop activity, calendar, active recording, and item state.
func PresenceOf(desktop bool, cal *prompts.SnapshotCalendar, activeRec, handled bool, now time.Time) assistantwire.UrgentCallPresence {
	return assistantwire.UrgentCallPresence{
		DesktopActive: desktop,
		InMeeting:     activeRec || ActiveMeeting(cal, now),
		ItemHandled:   handled,
	}
}

// ActiveMeeting reports whether cal contains a calendar event in progress at now.
func ActiveMeeting(cal *prompts.SnapshotCalendar, now time.Time) bool {
	if cal == nil {
		return false
	}
	for _, e := range cal.Events {
		if !e.Start.IsZero() && !e.End.IsZero() && !now.Before(e.Start) && now.Before(e.End) {
			return true
		}
	}
	return false
}

// NewOncallInput constructs an UrgentCallOncallInput from an inbox item's structured oncall fields.
func NewOncallInput(key, source, title, summary, preview string, oc *connectorwire.OncallSignal, assigned, mentioned, handled bool) assistantwire.UrgentCallOncallInput {
	if summary == "" {
		summary = preview
	}
	return assistantwire.UrgentCallOncallInput{
		ItemKey: key, Source: source, Title: title, Summary: summary, ChatName: oc.ChatName, TicketRef: oc.TicketRef,
		Severity: oc.Severity, Assigned: oc.Assigned || assigned, Mentioned: oc.Mentioned || mentioned, Handled: handled,
	}
}

// pendingOncallEscalation holds an oncall alert that was pushed first and will escalate to a call
// at EscalateAt unless handled before then or suppressed by presence/quiet/cap gates.
type pendingOncallEscalation struct {
	Key          string                       `json:"key"`
	Chat         string                       `json:"chat"`
	TicketRef    string                       `json:"ticket_ref,omitempty"`
	Title        string                       `json:"title"`
	Summary      string                       `json:"summary"`
	Severity     connectorwire.OncallSeverity `json:"severity"`
	Assigned     bool                         `json:"assigned"`
	Mentioned    bool                         `json:"mentioned"`
	Machine      wireids.MachineID            `json:"machine,omitempty"`
	Conversation wireids.ConversationID       `json:"conversation,omitempty"`
	PushedAt     time.Time                    `json:"pushed_at"`
	EscalateAt   time.Time                    `json:"escalate_at"`
}

func isFeishuSource(source string) bool {
	s := strings.ToLower(strings.TrimSpace(source))
	return s == "lark" || s == "larkcli" || s == "feishu"
}

func severityAllowed(sev, minSev connectorwire.OncallSeverity) bool {
	if !sev.Known() {
		return false
	}
	if minSev == connectorwire.OncallSeverityP0 {
		return sev == connectorwire.OncallSeverityP0
	}
	return sev == connectorwire.OncallSeverityP0 || sev == connectorwire.OncallSeverityP1
}

// EvaluateOncall checks every hard gate for escalating a Feishu oncall notice to a phone call.
// It is pure and deterministic so unit tests can exercise every branch directly.
func EvaluateOncall(
	set CallSettings,
	in assistantwire.UrgentCallOncallInput,
	presence assistantwire.UrgentCallPresence,
	recentCalls []db.UrgentCall,
	now time.Time,
	loc *time.Location,
) (bool, string) {
	if !set.Enabled {
		return false, SkipOff
	}
	trig := set.OncallTrigger()
	if !trig.Enabled {
		return false, SkipTriggerOff
	}
	if in.Handled || presence.ItemHandled {
		return false, SkipAlreadyHandled
	}
	if !isFeishuSource(in.Source) {
		return false, SkipNoRule
	}
	if !severityAllowed(in.Severity, trig.MinSeverity) {
		return false, SkipSeverityFiltered
	}
	if !in.Assigned && !in.Mentioned {
		return false, SkipNotAddressed
	}
	if presence.DesktopActive {
		return false, SkipAtComputer
	}
	if presence.InMeeting {
		return false, SkipInMeeting
	}
	if loc == nil {
		loc = time.UTC
	}
	if set.Quiet.InQuiet(now.In(loc)) {
		if !(in.Severity == connectorwire.OncallSeverityP0 && set.OncallP0BreakQuiet) {
			return false, SkipQuiet
		}
	}
	matter := "oncall:" + in.ItemKey
	for _, c := range recentCalls {
		if c.Why != WhyTest && c.Matter == matter && c.State != CallFailed {
			return false, SkipAlreadyCalled
		}
	}
	localNow := now.In(loc)
	dayStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)
	var todays []db.UrgentCall
	for _, c := range recentCalls {
		if !c.CreatedAt.Before(dayStart) {
			todays = append(todays, c)
		}
	}
	if countedMatters(todays) >= set.DailyCap {
		return false, SkipCap
	}
	for _, c := range recentCalls {
		if urgentCounted(c) && now.Sub(c.CreatedAt) < urgentSpacing {
			return false, SkipSpacing
		}
	}
	return true, ""
}

// ObserveOncallInbox inspects newly collected Feishu inbox items for structured oncall P0/P1 alerts.
// Qualifying alerts push immediately and schedule escalation to a call after the configured 2-5 minute
// window (default 3 min). Handled items cancel any pending escalation.
func (s *Component) ObserveOncallInbox(ctx context.Context, items []assistantwire.UrgentCallOncallInput, now time.Time) {
	if len(items) == 0 {
		return
	}
	set, err := s.Settings(ctx)
	if err != nil {
		return
	}
	trig := set.OncallTrigger()
	changed := false
	wake := false

	s.runtimeMu.Lock()
	rt := s.loadRuntimeLocked(ctx)
	for _, in := range items {
		if in.ItemKey == "" {
			continue
		}
		if in.Handled {
			before := len(rt.Pending)
			rt.Pending = slices.DeleteFunc(rt.Pending, func(p pendingOncallEscalation) bool { return p.Key == in.ItemKey })
			if len(rt.Pending) != before {
				changed = true
			}
			continue
		}
		if !set.Enabled || !trig.Enabled || !isFeishuSource(in.Source) || !severityAllowed(in.Severity, trig.MinSeverity) || (!in.Assigned && !in.Mentioned) {
			continue
		}
		if slices.ContainsFunc(rt.Pending, func(p pendingOncallEscalation) bool { return p.Key == in.ItemKey }) {
			continue
		}
		if st := s.CallStore(); st != nil {
			if recent, rerr := st.UrgentCallsSince(ctx, s.startOfDay(ctx, now).Add(-24*time.Hour)); rerr == nil {
				matter := "oncall:" + in.ItemKey
				if slices.ContainsFunc(recent, func(c db.UrgentCall) bool { return c.Matter == matter && c.State != CallFailed }) {
					continue
				}
			}
		}
		machine, conv := string(in.Machine), string(in.Conversation)
		if machine == "" || conv == "" {
			m, mainConv := s.host.MainConversation(ctx)
			if machine == "" {
				machine = m
			}
			if conv == "" {
				conv = mainConv
			}
		}
		windowMin := trig.PushWindowMinutes
		if windowMin < OncallPushWindowMin || windowMin > OncallPushWindowMax {
			windowMin = OncallPushWindowDefault
		}
		l := s.host.Lang(ctx)
		chatLabel := sanitizeSpoken(in.ChatName, 30)
		if chatLabel == "" {
			chatLabel = "Oncall"
		}
		title := textfmt.Cut(i18n.T(l, "assistant-urgent_call.oncall_title", i18n.Args{
			"severity": string(in.Severity),
			"chat":     chatLabel,
		}), TitleMax)
		pushBody := i18n.T(l, "assistant-urgent_call.oncall_push_body", i18n.Args{
			"severity": string(in.Severity),
			"chat":     chatLabel,
			"minutes":  windowMin,
		})
		// Push first; escalate only after the push window expires without being handled.
		_, _ = s.host.PushResult(ctx, assistantwire.Notification{
			Subtitle:   "Persona",
			DeviceID:   machine,
			SessionID:  conv,
			Title:      title,
			Body:       pushBody,
			Level:      assistantwire.LevelP0,
			RelatedKey: "oncall:" + in.ItemKey,
		})
		rt.Pending = append(rt.Pending, pendingOncallEscalation{
			Key:          in.ItemKey,
			Chat:         chatLabel,
			TicketRef:    sanitizeSpoken(in.TicketRef, 48),
			Title:        title,
			Summary:      sanitizeSpoken(in.Summary, 180),
			Severity:     in.Severity,
			Assigned:     in.Assigned,
			Mentioned:    in.Mentioned,
			Machine:      wireids.MachineID(machine),
			Conversation: wireids.ConversationID(conv),
			PushedAt:     now.UTC(),
			EscalateAt:   now.Add(time.Duration(windowMin) * time.Minute).UTC(),
		})
		if len(rt.Pending) > maxPendingEscalations {
			rt.Pending = rt.Pending[len(rt.Pending)-maxPendingEscalations:]
		}
		changed = true
		wake = true
		// Privacy: log only severity and window, never message text, names, or links.
		s.host.Logf("assistant: urgent_call oncall queued (severity=%s window_min=%d)", in.Severity, windowMin)
	}
	if changed {
		s.saveRuntimeLocked(ctx, rt)
	}
	s.runtimeMu.Unlock()
	if wake {
		s.wakeUrgent()
	}
}

// processPendingEscalations checks due push-first oncall escalations and returns the next due time.
func (s *Component) processPendingEscalations(ctx context.Context, now time.Time) time.Time {
	s.runtimeMu.Lock()
	rt := s.loadRuntimeLocked(ctx)
	if len(rt.Pending) == 0 {
		s.runtimeMu.Unlock()
		return time.Time{}
	}
	var due []pendingOncallEscalation
	var keep []pendingOncallEscalation
	var next time.Time
	for _, p := range rt.Pending {
		if !p.EscalateAt.After(now) {
			due = append(due, p)
			continue
		}
		keep = append(keep, p)
		if next.IsZero() || p.EscalateAt.Before(next) {
			next = p.EscalateAt
		}
	}
	if len(due) > 0 {
		rt.Pending = keep
		s.saveRuntimeLocked(ctx, rt)
	}
	s.runtimeMu.Unlock()

	if len(due) == 0 {
		return next
	}
	set, err := s.Settings(ctx)
	if err != nil {
		return next
	}
	st := s.CallStore()
	if st == nil {
		return next
	}
	loc := s.host.Location(ctx)
	for _, p := range due {
		presence := s.host.Presence(ctx, now, p.Key)
		recent, rerr := st.UrgentCallsSince(ctx, s.startOfDay(ctx, now).Add(-24*time.Hour))
		if rerr != nil {
			continue
		}
		in := assistantwire.UrgentCallOncallInput{
			ItemKey:      p.Key,
			Source:       "larkcli",
			Title:        p.Title,
			Summary:      p.Summary,
			ChatName:     p.Chat,
			TicketRef:    p.TicketRef,
			Severity:     p.Severity,
			Assigned:     p.Assigned,
			Mentioned:    p.Mentioned,
			Handled:      presence.ItemHandled,
			Conversation: p.Conversation,
			Machine:      p.Machine,
		}
		ok, reason := EvaluateOncall(set, in, presence, recent, now, loc)
		if !ok {
			s.host.NorthStarNoted()
			s.host.WorkEvent(string(p.Machine), string(p.Conversation), SkippedEvent, map[string]any{
				"reason": reason,
				"rule":   string(assistantwire.UrgentTriggerOncall),
			})
			// Privacy: log only reason and severity, never message text, names, or links.
			s.host.Logf("assistant: urgent_call oncall skipped (severity=%s reason=%s)", p.Severity, reason)
			if reason == SkipAtComputer || reason == SkipInMeeting || reason == SkipQuiet || reason == SkipCap || reason == SkipSpacing {
				_, _ = s.host.PushResult(ctx, assistantwire.Notification{
					Subtitle:   "Persona",
					DeviceID:   string(p.Machine),
					SessionID:  string(p.Conversation),
					Title:      p.Title,
					Body:       p.Summary,
					Level:      assistantwire.LevelP0,
					RelatedKey: "oncall:suppressed:" + p.Key,
				})
			}
			continue
		}
		packet := assistantwire.OutboundCallContextPacket{
			Kind:            assistantwire.UrgentCallKindUrgent,
			Purpose:         assistantwire.OutboundPurposeOncall,
			Rule:            string(assistantwire.UrgentTriggerOncall),
			RuleText:        "Feishu oncall " + string(p.Severity),
			Title:           p.Title,
			OpeningLine:     s.defaultOpeningLine(ctx, p.Title, p.Summary, p.Severity, p.Chat),
			Reason:          p.Summary,
			Body:            p.Summary,
			Severity:        p.Severity,
			SourceRef:       p.TicketRef,
			ConversationID:  p.Conversation,
			MachineID:       p.Machine,
			FallbackAfterMS: DefaultRealtimeFallbackMS,
		}
		call, _, res, cerr := s.StartOutboundCall(ctx, st, packet, WhyRule, "oncall:"+p.Key, now)
		if cerr != nil {
			s.host.Logf("assistant: urgent_call oncall start failed (severity=%s)", p.Severity)
			continue
		}
		if res.Devices == 0 {
			s.urgentPush(ctx, call, call.Title, call.Body)
		}
	}
	return next
}
