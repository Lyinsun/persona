package urgentcall

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/reqbody"
	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/db"
)

const (
	runtimeSettingsKey    = "assistant.urgent_call.runtime"
	maxStoredPackets      = 64
	maxStoredFeedback     = 128
	maxPendingEscalations = 32
	tightenThreshold      = 2 // two consecutive "push_enough" answers tighten the rule
)

type urgentRuntime struct {
	Packets       map[string]assistantwire.OutboundCallContextPacket `json:"packets,omitempty"`
	PacketOrder   []string                                           `json:"packet_order,omitempty"`
	Feedback      map[string]assistantwire.CallFeedbackVerdict       `json:"feedback,omitempty"`
	FeedbackOrder []string                                           `json:"feedback_order,omitempty"`
	Streaks       map[string]int                                     `json:"streaks,omitempty"`
	Pending       []pendingOncallEscalation                          `json:"pending,omitempty"`
}

func (s *Component) loadRuntime(ctx context.Context) urgentRuntime {
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	return s.loadRuntimeLocked(ctx)
}

func (s *Component) loadRuntimeLocked(ctx context.Context) urgentRuntime {
	var rt urgentRuntime
	st := s.host.Store()
	if st == nil {
		return rt
	}
	_, _ = st.Setting(ctx, runtimeSettingsKey, &rt)
	return rt
}

func (s *Component) saveRuntimeLocked(ctx context.Context, rt urgentRuntime) {
	st := s.host.Store()
	if st == nil {
		return
	}
	_ = st.PutSetting(ctx, runtimeSettingsKey, rt)
}

func (s *Component) saveContextPacket(ctx context.Context, packet assistantwire.OutboundCallContextPacket) {
	if packet.CallID == "" {
		return
	}
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	rt := s.loadRuntimeLocked(ctx)
	if rt.Packets == nil {
		rt.Packets = map[string]assistantwire.OutboundCallContextPacket{}
	}
	id := packet.CallID.String()
	if _, exists := rt.Packets[id]; !exists {
		rt.PacketOrder = append(rt.PacketOrder, id)
	}
	rt.Packets[id] = packet
	for len(rt.PacketOrder) > maxStoredPackets {
		drop := rt.PacketOrder[0]
		rt.PacketOrder = rt.PacketOrder[1:]
		delete(rt.Packets, drop)
	}
	s.saveRuntimeLocked(ctx, rt)
}

// enrichCallView attaches the outbound context packet and post-call feedback state to a call's JSON view.
func (s *Component) enrichCallView(ctx context.Context, v map[string]any, c db.UrgentCall, rt urgentRuntime) map[string]any {
	if p, ok := rt.Packets[c.ID]; ok {
		v["context_packet"] = p
	} else if c.Why != WhyReview && c.Why != WhyAppointment {
		v["context_packet"] = s.buildPacketForCall(ctx, c, assistantwire.OutboundPurposeUrgent, "", "")
	}
	if fb, ok := rt.Feedback[c.ID]; ok {
		v["feedback"] = fb
	}
	if usesUrgentPolicy(c.Why) && c.State == CallEnded {
		v["feedback_prompted"] = true
	}
	return v
}

// RecordCallFeedback records the owner's one-time worth-it verdict for a call.
// Two consecutive "push_enough" verdicts for the same rule automatically tighten that rule
// and append an undoable AutoTighten record to CallSettings.
func (s *Component) RecordCallFeedback(
	ctx context.Context,
	callID string,
	verdict assistantwire.CallFeedbackVerdict,
	now time.Time,
) (assistantwire.UrgentCallFeedbackResponse, error) {
	if !verdict.Valid() {
		return assistantwire.UrgentCallFeedbackResponse{}, errUrgentSettings
	}
	st := s.CallStore()
	if st == nil {
		return assistantwire.UrgentCallFeedbackResponse{}, errors.New("no call store")
	}
	call, ok, err := st.UrgentCall(ctx, callID)
	if err != nil {
		return assistantwire.UrgentCallFeedbackResponse{}, err
	}
	if !ok {
		return assistantwire.UrgentCallFeedbackResponse{}, errCallNotFound
	}

	ruleKey := strings.TrimSpace(call.RuleID)
	if ruleKey == "" {
		ruleKey = strings.TrimSpace(call.Why)
	}

	var tighten *assistantwire.UrgentCallAutoTighten
	s.runtimeMu.Lock()
	rt := s.loadRuntimeLocked(ctx)
	if rt.Feedback == nil {
		rt.Feedback = map[string]assistantwire.CallFeedbackVerdict{}
	}
	if rt.Streaks == nil {
		rt.Streaks = map[string]int{}
	}
	if existing, already := rt.Feedback[call.ID]; already {
		s.runtimeMu.Unlock()
		return assistantwire.UrgentCallFeedbackResponse{
			CallID:   assistantwire.UrgentCallID(call.ID),
			Feedback: existing,
		}, nil
	}
	rt.Feedback[call.ID] = verdict
	rt.FeedbackOrder = append(rt.FeedbackOrder, call.ID)
	for len(rt.FeedbackOrder) > maxStoredFeedback {
		drop := rt.FeedbackOrder[0]
		rt.FeedbackOrder = rt.FeedbackOrder[1:]
		delete(rt.Feedback, drop)
	}
	shouldTighten := false
	if ruleKey != "" && usesUrgentPolicy(call.Why) {
		if verdict == assistantwire.CallFeedbackWorthIt {
			rt.Streaks[ruleKey] = 0
		} else {
			rt.Streaks[ruleKey]++
			if rt.Streaks[ruleKey] >= tightenThreshold {
				rt.Streaks[ruleKey] = 0
				shouldTighten = true
			}
		}
	}
	s.saveRuntimeLocked(ctx, rt)
	s.runtimeMu.Unlock()

	if shouldTighten {
		t, terr := s.applyAutoTighten(ctx, ruleKey, now)
		if terr == nil && t != nil {
			tighten = t
			// Privacy: log only rule id and tightening action, never message text, names, or links.
			s.host.Logf("assistant: urgent_call auto_tightened (rule=%s action=%s)", ruleKey, t.Action)
		}
	}
	s.host.WorkEvent(call.MachineID, call.Conversation, "urgent_call_feedback", map[string]any{
		"call":    call.ID,
		"verdict": string(verdict),
		"rule":    ruleKey,
	})
	return assistantwire.UrgentCallFeedbackResponse{
		CallID:        assistantwire.UrgentCallID(call.ID),
		Feedback:      verdict,
		AutoTightened: tighten,
	}, nil
}

// applyAutoTighten tightens ruleKey by one step and records an undoable entry on CallSettings.
func (s *Component) applyAutoTighten(ctx context.Context, ruleKey string, now time.Time) (*assistantwire.UrgentCallAutoTighten, error) {
	st := s.host.Store()
	if st == nil {
		return nil, errors.New("no store")
	}
	set, err := s.Settings(ctx)
	if err != nil {
		return nil, err
	}
	if set.Triggers == nil {
		set.Triggers = defaultTriggers()
	}
	var rec *assistantwire.UrgentCallAutoTighten
	stamp := now.UTC().Format(time.RFC3339)
	if ruleKey == string(assistantwire.UrgentTriggerOncall) {
		trig := set.OncallTrigger()
		switch {
		case trig.MinSeverity != connectorwire.OncallSeverityP0:
			prev := trig.MinSeverity
			trig.MinSeverity = connectorwire.OncallSeverityP0
			set.Triggers[assistantwire.UrgentTriggerOncall] = trig
			rec = &assistantwire.UrgentCallAutoTighten{
				Rule:                ruleKey,
				Action:              assistantwire.UrgentTightenSeverityP0Only,
				AppliedAt:           stamp,
				PreviousMinSeverity: prev,
				CurrentMinSeverity:  connectorwire.OncallSeverityP0,
			}
		case trig.PushWindowMinutes < OncallPushWindowMax:
			prev := trig.PushWindowMinutes
			trig.PushWindowMinutes = min(prev+1, OncallPushWindowMax)
			set.Triggers[assistantwire.UrgentTriggerOncall] = trig
			rec = &assistantwire.UrgentCallAutoTighten{
				Rule:                  ruleKey,
				Action:                assistantwire.UrgentTightenPushWindowLonger,
				AppliedAt:             stamp,
				PreviousPushWindowMin: prev,
				CurrentPushWindowMin:  trig.PushWindowMinutes,
			}
		case set.OncallP0BreakQuiet:
			set.OncallP0BreakQuiet = false
			rec = &assistantwire.UrgentCallAutoTighten{
				Rule:      ruleKey,
				Action:    assistantwire.UrgentTightenQuietOverrideOff,
				AppliedAt: stamp,
			}
		case trig.Enabled:
			trig.Enabled = false
			set.Triggers[assistantwire.UrgentTriggerOncall] = trig
			rec = &assistantwire.UrgentCallAutoTighten{
				Rule:      ruleKey,
				Action:    assistantwire.UrgentTightenTriggerDisabled,
				AppliedAt: stamp,
			}
		}
	} else {
		i := slices.IndexFunc(set.Rules, func(r Rule) bool { return r.ID == ruleKey && !r.Disabled })
		if i >= 0 {
			set.Rules[i].Disabled = true
			rec = &assistantwire.UrgentCallAutoTighten{
				Rule:      ruleKey,
				Action:    assistantwire.UrgentTightenRuleDisabled,
				AppliedAt: stamp,
			}
		}
	}
	if rec == nil {
		return nil, nil
	}
	set.AutoTightenings = append(set.AutoTightenings, *rec)
	if err := st.PutSetting(ctx, SettingsKey, set); err != nil {
		return nil, err
	}
	return rec, nil
}

// UndoAutoTighten reverses the most recent automatic tightening for ruleKey and resets its streak.
func (s *Component) UndoAutoTighten(ctx context.Context, ruleKey string) (CallSettings, bool, error) {
	st := s.host.Store()
	if st == nil {
		return CallSettings{}, false, errors.New("no store")
	}
	set, err := s.Settings(ctx)
	if err != nil {
		return CallSettings{}, false, err
	}
	ruleKey = strings.TrimSpace(ruleKey)
	idx := -1
	for i := len(set.AutoTightenings) - 1; i >= 0; i-- {
		if ruleKey == "" || set.AutoTightenings[i].Rule == ruleKey {
			idx = i
			break
		}
	}
	if idx < 0 {
		return set, false, nil
	}
	rec := set.AutoTightenings[idx]
	set.AutoTightenings = slices.Delete(set.AutoTightenings, idx, idx+1)
	if set.Triggers == nil {
		set.Triggers = defaultTriggers()
	}
	switch rec.Action {
	case assistantwire.UrgentTightenSeverityP0Only:
		trig := set.OncallTrigger()
		if rec.PreviousMinSeverity.Known() {
			trig.MinSeverity = rec.PreviousMinSeverity
		} else {
			trig.MinSeverity = connectorwire.OncallSeverityP1
		}
		set.Triggers[assistantwire.UrgentTriggerOncall] = trig
	case assistantwire.UrgentTightenPushWindowLonger:
		trig := set.OncallTrigger()
		if rec.PreviousPushWindowMin >= OncallPushWindowMin && rec.PreviousPushWindowMin <= OncallPushWindowMax {
			trig.PushWindowMinutes = rec.PreviousPushWindowMin
		} else {
			trig.PushWindowMinutes = OncallPushWindowDefault
		}
		set.Triggers[assistantwire.UrgentTriggerOncall] = trig
	case assistantwire.UrgentTightenQuietOverrideOff:
		set.OncallP0BreakQuiet = true
	case assistantwire.UrgentTightenTriggerDisabled:
		trig := set.OncallTrigger()
		trig.Enabled = true
		set.Triggers[assistantwire.UrgentTriggerOncall] = trig
	case assistantwire.UrgentTightenRuleDisabled:
		if i := slices.IndexFunc(set.Rules, func(r Rule) bool { return r.ID == rec.Rule }); i >= 0 {
			set.Rules[i].Disabled = false
		}
	}
	if err := st.PutSetting(ctx, SettingsKey, set); err != nil {
		return CallSettings{}, false, err
	}
	s.runtimeMu.Lock()
	rt := s.loadRuntimeLocked(ctx)
	if rt.Streaks != nil {
		rt.Streaks[rec.Rule] = 0
		s.saveRuntimeLocked(ctx, rt)
	}
	s.runtimeMu.Unlock()
	return set, true, nil
}

func (s *Component) postUrgentCallFeedback(w http.ResponseWriter, r *http.Request) {
	if !requestrole.Full(r) {
		urgentErr(w, 403, "read_only")
		return
	}
	var body struct {
		Verdict assistantwire.CallFeedbackVerdict `json:"verdict"`
	}
	if err := reqbody.Decode(w, r, &body, 8<<10); err != nil {
		reqbody.WriteErr(w, err, err)
		return
	}
	res, err := s.RecordCallFeedback(r.Context(), r.PathValue("id"), body.Verdict, time.Now())
	switch {
	case errors.Is(err, errUrgentSettings):
		urgentErr(w, 400, "invalid")
	case errors.Is(err, errCallNotFound):
		urgentErr(w, 404, "not_found")
	case err != nil:
		urgentErr(w, 503, "store")
	default:
		apierr.WriteJSON(w, res)
	}
}

func (s *Component) postUrgentUndoTighten(w http.ResponseWriter, r *http.Request) {
	if !requestrole.Full(r) {
		urgentErr(w, 403, "read_only")
		return
	}
	var body struct {
		Rule string `json:"rule_id"`
	}
	if err := reqbody.Decode(w, r, &body, 8<<10); err != nil {
		reqbody.WriteErr(w, err, err)
		return
	}
	set, undone, err := s.UndoAutoTighten(r.Context(), body.Rule)
	if err != nil {
		urgentErr(w, 503, "store")
		return
	}
	if !undone {
		urgentErr(w, 404, "not_found")
		return
	}
	s.writeUrgentSettings(w, r, set)
}
