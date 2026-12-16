// Package leaderdown tells the main conversation when a direction lead's launcher hits a usage limit, model route or
// gateway failure and no backup launcher can take the conversation (#33594). The root assistant package wires the
// Notifier to its supervision signal pipeline through Host; the component owns the reason set, dedup key, localized
// wording and the rendered entry. It has no dependency on the root package, so the root package only keeps thin wiring.
//
//persona:layer library
package leaderdown

import (
	"context"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/limitwait"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// LimitOfTurn is a session's latest turn error decorated with what it says of a usage limit. It is the classification
// the root fallback path and this component share; moving it here keeps the failure vocabulary in one place.
func LimitOfTurn(sess proto.Session) proto.Session {
	out := proto.Session{TurnErrorResetsAt: sess.TurnErrorResetsAt, UpdatedAt: sess.UpdatedAt}
	out.TurnError, out.TurnErrorKind = models.LatestTurnError(sess)
	limitwait.DecorateLimit(&out)
	return out
}

// Kind is the supervision signal kind shared with the root package's routing.
const Kind = "leader_down"

// Report values carried in superviseSignal.Report.
const (
	ReportDown     = "down"
	ReportSwitched = "switched"
)

// Reasons explain why a backup switch did not start. They are plain strings: the assistant root's named-primitive
// baseline forbids adding named primitive types there, and this package keeps its own vocabulary.
const (
	ReasonOff        = "off"         // backup launchers are disabled by policy/setting
	ReasonNoTarget   = "no_target"   // the chain has no launcher that can take the conversation
	ReasonBlocked    = "blocked"     // the switch guard or planner refused this stretch
	ReasonShortReset = "short_reset" // the quota resets sooner than the minimum wait: waited out, no notice
)

// Event is the direction-level notice the root turns into a superviseSignal. Its fields stay unexported so the
// component adds no exported-field record to the domain ratchet; the root reads them through accessors.
type Event struct {
	report    string
	to        string
	raisedBy  string
	spaceSlug string
	machine   string
	session   string
	launcher  string
	key       string
	detail    string
	at        time.Time
}

// NewEvent builds an Event.
func NewEvent(report, to, raisedBy, spaceSlug, machine, session, launcher, key, detail string, at time.Time) Event {
	return Event{report: report, to: to, raisedBy: raisedBy, spaceSlug: spaceSlug, machine: machine,
		session: session, launcher: launcher, key: key, detail: detail, at: at}
}

// Report returns down or switched.
func (e Event) Report() string { return e.report }

// To returns the destination conversation.
func (e Event) To() string { return e.to }

// RaisedBy returns the leader conversation.
func (e Event) RaisedBy() string { return e.raisedBy }

// SpaceSlug returns the leader's space, when it has one.
func (e Event) SpaceSlug() string { return e.spaceSlug }

// Machine returns the leader's machine.
func (e Event) Machine() string { return e.machine }

// Session returns the leader conversation id.
func (e Event) Session() string { return e.session }

// Launcher returns the launcher involved.
func (e Event) Launcher() string { return e.launcher }

// Key returns the dedup stretch key.
func (e Event) Key() string { return e.key }

// Detail returns the localized line.
func (e Event) Detail() string { return e.detail }

// At returns when the event was raised.
func (e Event) At() time.Time { return e.at }

// Info is the root-provided context for one leader conversation.
type Info struct {
	leader    bool
	main      string
	lang      i18n.Lang
	name      string
	spaceSlug string
	private   bool
}

// NewInfo builds Info.
func NewInfo(leader bool, main string, lang i18n.Lang, name, spaceSlug string, private bool) Info {
	return Info{leader: leader, main: main, lang: lang, name: name, spaceSlug: spaceSlug, private: private}
}

// Leader reports whether the conversation is a direction leader.
func (i Info) Leader() bool { return i.leader }

// Main returns the main conversation id.
func (i Info) Main() string { return i.main }

// Lang returns the owner language.
func (i Info) Lang() i18n.Lang { return i.lang }

// Name returns the direction display name.
func (i Info) Name() string { return i.name }

// SpaceSlug returns the leader's space slug.
func (i Info) SpaceSlug() string { return i.spaceSlug }

// Private reports a private space whose name/detail must be hidden.
func (i Info) Private() bool { return i.private }

// Host is what the component needs from the root assistant Service. The root adapter is a thin set of methods on
// *Service; the component never imports the root package.
type Host interface {
	// LDInfo resolves the leader role, main conversation, language, display name and privacy of sid.
	LDInfo(ctx context.Context, machine, sid string) Info
	// LDEmit records the event through the root supervision pipeline (dedup, digest batching, delivery).
	LDEmit(ctx context.Context, ev Event)
}

// Notifier builds and emits leader-down events through Host.
type Notifier struct {
	h Host
}

// New creates a Notifier bound to h.
func New(h Host) *Notifier { return &Notifier{h: h} }

// Stamp names the failed stretch for dedup: the quota reset when the turn reported one, otherwise the failed turn's
// update time. A later failure or reset is a new key and may be told again.
func Stamp(resetsAt, failedAt, updatedAt time.Time) time.Time {
	if !resetsAt.IsZero() {
		return resetsAt.UTC()
	}
	if !failedAt.IsZero() {
		return failedAt.UTC()
	}
	return updatedAt.UTC()
}

// Key is the per-stretch dedup key; ID is the per-leader gather slot the root uses.
func Key(session string, stamp time.Time) string {
	return Kind + "@" + session + "@" + stamp.Format(time.RFC3339Nano)
}

// ID is the root signal slot for one leader conversation (direction-level signals have no to-do).
func ID(machine, session string) string {
	return Kind + "@" + machine + "/" + session
}

// SwitchedKey identifies one successful switch batch.
func SwitchedKey(batchID string) string { return "switched@" + batchID }

// causeText is the short localized cause phrase. isLimit is the turn's classified error kind.
func causeText(l i18n.Lang, isLimit bool) string {
	if isLimit {
		return i18n.T(l, "assistant-reports.leader_down_cause_limit")
	}
	return i18n.T(l, "assistant-reports.leader_down_cause_gateway")
}

// Text renders the one-line main-conversation notice for reason.
func Text(l i18n.Lang, reason, leader, launcher, cause, reasonDetail, reset string) string {
	args := i18n.Args{"leader": leader, "launcher": launcher, "cause": cause, "reset": reset}
	switch reason {
	case ReasonOff:
		return i18n.T(l, "assistant-reports.leader_down_off", args)
	case ReasonBlocked:
		args["detail"] = clipOneLine(reasonDetail, 160)
		return i18n.T(l, "assistant-reports.leader_down_blocked", args)
	default: // ReasonNoTarget
		args["detail"] = clipOneLine(reasonDetail, 160)
		return i18n.T(l, "assistant-reports.leader_down_no_target", args)
	}
}

// Started records that a qualifying failure did not start a backup switch. ReasonShortReset is the original wait
// behaviour and says nothing; only a direction lead is told.
func (n *Notifier) Started(ctx context.Context, machine, sid string, row proto.Session,
	resetsAt, failedAt time.Time, reason, reasonDetail string,
) {
	if reason == ReasonShortReset {
		return
	}
	info := n.h.LDInfo(ctx, machine, sid)
	if !info.Leader() || info.Main() == "" {
		return
	}
	stamp := Stamp(resetsAt, failedAt, row.UpdatedAt)
	if stamp.IsZero() {
		stamp = time.Now().UTC()
	}
	launcher := firstNonEmpty(row.Launcher, "unknown")
	cause := causeText(info.Lang(), LimitOfTurn(row).TurnErrorKind == proto.TurnErrorUsageLimit)
	reset := ""
	if !resetsAt.IsZero() {
		reset = i18n.T(info.Lang(), "assistant-reports.leader_down_reset",
			i18n.Args{"time": resetsAt.UTC().Format(time.RFC3339)})
	}
	detail := Text(info.Lang(), reason, info.Name(), launcher, cause, reasonDetail, reset)
	n.h.LDEmit(ctx, NewEvent(ReportDown, info.Main(), sid, info.SpaceSlug(),
		machine, sid, row.Launcher, Key(sid, stamp), clipOneLine(detail, 300), time.Now()))
}

// Switched records that a direction lead moved to a backup launcher. It is routine (the ordinary digest merge),
// never an immediate wake or phone push.
func (n *Notifier) Switched(ctx context.Context, machine, sid string, row proto.Session,
	currentLauncher, launcher string, restoreAt time.Time, batchID string,
) {
	if batchID == "" {
		return
	}
	info := n.h.LDInfo(ctx, machine, sid)
	if !info.Leader() || info.Main() == "" {
		return
	}
	from := firstNonEmpty(currentLauncher, row.Launcher, "unknown")
	detail := i18n.T(info.Lang(), "assistant-reports.leader_down_switched", i18n.Args{
		"leader": info.Name(), "from": from, "launcher": launcher,
		"time": restoreAt.UTC().Format(time.RFC3339),
	})
	n.h.LDEmit(ctx, NewEvent(ReportSwitched, info.Main(), sid, info.SpaceSlug(),
		machine, sid, launcher, SwitchedKey(batchID), clipOneLine(detail, 300), time.Now()))
}

// Entry renders the direction-level digest entry. A private space leader gives only the kind, like leader_stuck.
func Entry(ev Event, info Info, privateTitle string) prompts.SuperviseEntry {
	title := info.Name()
	detail := ev.Detail()
	if info.Private() {
		title = privateTitle
		detail = Kind
	}
	return prompts.SuperviseEntry{
		Kind: Kind, Report: ev.Report(), Title: title, Detail: detail,
		Machine: ev.Machine(), Session: ev.Session(),
	}
}

// ActiveSwitchReason is the LimitFallbackBlocked reason for a batch already moving this conversation: the switched
// notice covers it, so a down line would contradict it.
func ActiveSwitchReason(why string) bool { return strings.HasPrefix(why, "already on a backup") }

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// clipOneLine collapses whitespace to one line and bounds the length in runes, matching the root's display clipping.
func clipOneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if n <= 0 || len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
