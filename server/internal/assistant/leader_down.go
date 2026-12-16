package assistant

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/convswitch"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// #33594: when a direction lead's launcher ends a turn with a usage limit, model route or gateway failure and the hub
// cannot move it to a backup launcher, the failure used to be a log line only. The main conversation now gets one routine
// line (sigLeaderDown, no phone push). The signal is direction-level: it carries no to-do and routes to the main chat
// exactly like sigLeaderStuck.

// leaderDownWhy names the fixed reason no backup switch started. They are plain string constants (not a named type)
// so the assistant package's named-primitive baseline is unchanged.
const (
	leaderDownOff        = "off"         // backup launchers are disabled by policy/setting
	leaderDownNoTarget   = "no_target"   // the chain has no launcher that can take the conversation
	leaderDownBlocked    = "blocked"     // the switch guard or planner refused this stretch
	leaderDownShortReset = "short_reset" // the quota resets sooner than the minimum wait: waited out, no notice
)

const leaderDownReportSwitched = "switched"

// leaderDownStamp names the failed stretch for dedup: the quota reset when the turn reported one, otherwise the failed
// turn's update time. A later failure or reset is a new key and may be told again.
func leaderDownStamp(fb convswitch.ConversationSwitchFallback, row proto.Session) time.Time {
	if !fb.ResetsAt.IsZero() {
		return fb.ResetsAt.UTC()
	}
	if !fb.FailedTurnAt.IsZero() {
		return fb.FailedTurnAt.UTC()
	}
	return row.UpdatedAt.UTC()
}

// leaderDownCauseText is the short localized cause phrase for the line.
func leaderDownCauseText(l i18n.Lang, row proto.Session) string {
	if limitOfTurn(row).TurnErrorKind == proto.TurnErrorUsageLimit {
		return i18n.T(l, "assistant-reports.leader_down_cause_limit")
	}
	return i18n.T(l, "assistant-reports.leader_down_cause_gateway")
}

// leaderDownText renders the one-line main-conversation notice for why.
func leaderDownText(l i18n.Lang, why, leader, launcher, cause, whyDetail, reset string) string {
	args := i18n.Args{"leader": leader, "launcher": launcher, "cause": cause, "reset": reset}
	switch why {
	case leaderDownOff:
		return i18n.T(l, "assistant-reports.leader_down_off", args)
	case leaderDownBlocked:
		args["detail"] = clip(oneLine(whyDetail), 160)
		return i18n.T(l, "assistant-reports.leader_down_blocked", args)
	default: // leaderDownNoTarget
		args["detail"] = clip(oneLine(whyDetail), 160)
		return i18n.T(l, "assistant-reports.leader_down_no_target", args)
	}
}

// limitFallbackNotStarted records that a qualifying quota/route/gateway failure did not start a backup switch.
// short_reset is the original wait behaviour and says nothing; only a direction lead is told, and only once per
// failed stretch (the Key carries the stretch stamp; the signal slot is the leader conversation).
func (s *Service) limitFallbackNotStarted(ctx context.Context, machine, sid string, row proto.Session,
	fb convswitch.ConversationSwitchFallback, why, whyDetail string,
) {
	if why == leaderDownShortReset {
		// The reset is sooner than limitFallbackMinWait: the conversation waits it out exactly as before, so no
		// notice and no new log here.
		return
	}
	if !s.supervisionRoleOf(ctx, sid).IsLeader() {
		return
	}
	cfg := s.settings(ctx)
	if cfg.Main == "" {
		return
	}
	stamp := leaderDownStamp(fb, row)
	if stamp.IsZero() {
		stamp = time.Now().UTC()
	}
	l := s.lang(ctx)
	leader := cmp.Or(s.leaderNames(ctx, []string{sid})[sid], sid)
	launcher := cmp.Or(row.Launcher, "unknown")
	cause := leaderDownCauseText(l, row)
	reset := ""
	if !fb.ResetsAt.IsZero() {
		reset = i18n.T(l, "assistant-reports.leader_down_reset",
			i18n.Args{"time": fb.ResetsAt.UTC().Format(time.RFC3339)})
	}
	detail := leaderDownText(l, why, leader, launcher, cause, whyDetail, reset)
	seat, _ := s.activeSupervisor(ctx, sid)
	s.signal(superviseSignal{
		Kind:      sigLeaderDown,
		Report:    "down",
		To:        cfg.Main,
		RaisedBy:  sid,
		SpaceSlug: seat.Space,
		Machine:   machine,
		Session:   sid,
		Launcher:  row.Launcher,
		Key:       "leader_down@" + sid + "@" + stamp.Format(time.RFC3339Nano),
		Detail:    clip(oneLine(detail), 300),
		At:        time.Now(),
	})
}

// limitFallbackSwitched tells the main conversation a direction lead moved to a backup launcher. It is routine
// (the ordinary digest merge), never an immediate wake or phone push.
func (s *Service) limitFallbackSwitched(ctx context.Context, machine, sid string, row proto.Session,
	current models.ConversationExecution, launcher string, restoreAt time.Time, batchID string,
) {
	if !s.supervisionRoleOf(ctx, sid).IsLeader() {
		return
	}
	cfg := s.settings(ctx)
	if cfg.Main == "" || batchID == "" {
		return
	}
	l := s.lang(ctx)
	leader := cmp.Or(s.leaderNames(ctx, []string{sid})[sid], sid)
	from := cmp.Or(current.Launcher, row.Launcher, "unknown")
	detail := i18n.T(l, "assistant-reports.leader_down_switched", i18n.Args{
		"leader":   leader,
		"from":     from,
		"launcher": launcher,
		"time":     restoreAt.UTC().Format(time.RFC3339),
	})
	seat, _ := s.activeSupervisor(ctx, sid)
	s.signal(superviseSignal{
		Kind:      sigLeaderDown,
		Report:    leaderDownReportSwitched,
		To:        cfg.Main,
		RaisedBy:  sid,
		SpaceSlug: seat.Space,
		Machine:   machine,
		Session:   sid,
		Launcher:  launcher,
		Key:       "switched@" + batchID,
		Detail:    clip(oneLine(detail), 300),
		At:        time.Now(),
	})
}

// leaderDownDigestEntry renders the direction-level entry. A private space leader gives only the kind, like
// sigLeaderStuck's branch; the full detail never reaches the rendered message.
func (s *Service) leaderDownDigestEntry(ctx context.Context, g superviseSignal) prompts.SuperviseEntry {
	title := cmp.Or(s.leaderNames(ctx, []string{g.RaisedBy})[g.RaisedBy], g.RaisedBy)
	detail := g.Detail
	if s.privateSupervisor(ctx, g.SpaceSlug) {
		title = s.privateSpaceName(ctx)
		detail = g.Kind
	}
	return prompts.SuperviseEntry{
		Kind: g.Kind, Report: g.Report, Title: title, Detail: detail,
		Machine: g.Machine, Session: g.Session,
	}
}

// leaderDownActiveSwitchReason is the LimitFallbackBlocked reason for a batch already moving this conversation: the
// switched notice covers it, so a down line would contradict it.
func leaderDownActiveSwitchReason(why string) bool {
	return strings.HasPrefix(why, "already on a backup")
}
