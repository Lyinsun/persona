package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/autonomy"
	"github.com/nwverse/persona/server/internal/assistant/availability"
	"github.com/nwverse/persona/server/internal/assistant/convswitch"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/modelretry"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// Backup launchers (#14435, docs/assistant/agent-work.md "Usage limits: a backup launcher"): a conversation the owner
// relies on that a usage limit, unavailable model or persistent gateway failure stopped goes on with the first launcher of
// assistant.limit_fallbacks that can take it, and returns when the original can run again. Both moves are conversation-switch
// batches (internal/assistant/convswitch) like any other: durable before-image, epoch fence, busy queue and the logical
// segment switch with its summary of what went before. What this adds is when they start, that they are FirstTurn
// batches (each switch is done only when the target took its first input, which carries the summary), the one
// message it sends (the hub's own continuation, the auto-continue source, queued behind the forward switch) and the
// restore at the reset. Nothing here interrupts a turn, and a switch made in between is never overwritten: the
// restore's fence leaves a conversation someone changed alone.

const (
	// limitFallbackMinWait: a limit that resets sooner is waited out as before (continued a minute after the reset):
	// a switch costs a summary and a new process, and would come straight back.
	limitFallbackMinWait = 10 * time.Minute
	// A return that lasts less than an hour raises the next return delay until it reaches six hours.
	limitFallbackRepeatWindow  = time.Hour
	limitFallbackMaxReturnWait = 6 * time.Hour
	limitFallbackMaxRepeats    = 4
	// limitFallbackContinueTries: how many times the continuation is handed over before it is left to the
	// conversation's next input (which then carries the summary). Its client_msg_id makes every try the same message.
	limitFallbackContinueTries = 5
	// limitFallbackKeep: how long a finished fallback and its restore stay in the switch state.
	limitFallbackKeep = 7 * 24 * time.Hour
	// maxLimitFallbacks: how many launchers assistant.limit_fallbacks may name.
	maxLimitFallbacks = 8
	// limitFallbackContinuePrefix starts the continuation's client_msg_id; the batch id follows.
	limitFallbackContinuePrefix = "limit-fallback:"
	// limitFallbackStartTimeout bounds a start: it reads the node's launchers and starts the switch.
	limitFallbackStartTimeout = 2 * time.Minute
)

// limitFallbackReturnRepeats follows an accepted automatic restore of the same logical conversation and
// activation. The durable operation's update time marks its acceptance, even if it waited for the owner's
// first input or the manager restarted before it recorded the switched outcome.
func limitFallbackReturnRepeats(ctx context.Context, store logicalSwitchStore, state convswitch.ConversationSwitchState, item convswitch.ConversationSwitchItem, now time.Time) int {
	for _, restore := range slices.Backward(state.Batches) {
		if restore.RestoreOf == "" || !restore.FirstTurn || len(restore.Items) != 1 {
			continue
		}
		returned := restore.Items[0]
		if returned.Outcome != convswitch.Switched || returned.Machine != item.Machine ||
			returned.ConversationID != item.ConversationID || returned.EpochAfter() != item.ExpectedEpoch ||
			returned.Target.Machine != item.Before.Machine || returned.Target.Launcher != item.Before.Launcher {
			continue
		}
		original := slices.IndexFunc(state.Batches, func(batch convswitch.ConversationSwitchBatch) bool {
			return batch.ID == restore.RestoreOf && batch.Fallback != nil && batch.Fallback.RestoreBatch == restore.ID
		})
		if original < 0 {
			return 0
		}
		op, err := store.ConversationSwitch(ctx, returned.Machine, returned.ConversationID, returned.OperationID)
		if err != nil || op == nil || op.Phase != "accepted" || op.UpdatedAt.IsZero() {
			return 0
		}
		if elapsed := now.Sub(op.UpdatedAt); elapsed < 0 || elapsed >= limitFallbackRepeatWindow {
			return 0
		}
		previous := state.Batches[original].Fallback.ReturnRepeats
		return min(max(previous, 0), limitFallbackMaxRepeats-1) + 1
	}
	return 0
}

func limitFallbackReturnAt(reset, now time.Time, repeats int) time.Time {
	if repeats <= 0 {
		return limitContinueAt(reset, now)
	}
	wait := min(limitFallbackMaxReturnWait, limitFallbackRepeatWindow<<min(repeats-1, limitFallbackMaxRepeats-1))
	return reset.Add(wait).UTC()
}

// limitFallbacksOf is assistant.limit_fallbacks as it applies: trimmed, without repeats or blanks, in order.
func limitFallbacksOf(v Settings) []string {
	return models.CleanLimitFallbacks(v.LimitFallbacks)
}

// limitFallbackModelRoute reports a model this launcher cannot run, not an upstream outage that may recover on retry.
func limitFallbackModelRoute(sess proto.Session) bool {
	if strings.TrimSpace(sess.TurnError) == "" {
		sess.TurnError, sess.TurnErrorKind = latestTurnError(sess)
	}
	return sessionTurnErrorCode(sess) == proto.TurnErrorModelRoute && !turnErrorTransient(sess)
}

// limitFallbackTurnSettled: machine's conversation sid ended a turn, which stayed still. When a subscription's usage
// limit stopped it, it resets at least limitFallbackMinWait later; when its model cannot run, continuing on the same
// launcher cannot repair it. An eligible conversation moves to a backup launcher when its fallback policy permits.
func (s *Service) limitFallbackTurnSettled(ctx context.Context, machine, sid string) {
	if s.store() == nil {
		return
	}
	// As the node lists it, when the fleet is here (launcherLimitTurnSettled): session.get costs a pass over the list.
	sess, ok := s.nodeSession(machine, sid)
	if !s.fleetOn() {
		sess, ok = s.session(ctx, machine, sid)
	}
	if !ok {
		return
	}
	lim := limitOfTurn(sess)
	agy := proto.IsAgyAccountLauncher(sess.Launcher)
	reset, known := usageLimitReset(lim)
	now := time.Now()
	fb := convswitch.ConversationSwitchFallback{}
	switch {
	case known:
		if reset.Sub(now) < limitFallbackMinWait {
			s.limitFallbackNotStarted(ctx, machine, sid, sess,
				convswitch.ConversationSwitchFallback{ResetsAt: reset.UTC()}, leaderDownShortReset, "")
			return
		}
		fb.ResetsAt = reset.UTC()
	case sess.UpdatedAt.IsZero() || !limitFallbackModelRoute(sess) && !(agy && lim.TurnErrorKind == proto.TurnErrorUsageLimit):
		return
	default:
		fb.FailedTurnAt = sess.UpdatedAt.UTC()
	}
	if !s.limitFallbackEligible(ctx, machine, sid, sess) {
		return
	}
	v := s.settings(ctx)
	if !agy && !autonomy.LimitFallbacksOn(v.OrchestrationPolicy, v.LimitFallbacksOff, v.LimitFallbacks) {
		s.limitFallbackNotStarted(ctx, machine, sid, sess, fb, leaderDownOff, "")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, limitFallbackStartTimeout)
	defer cancel()
	s.limitFallbackStart(ctx, machine, sid, now, fb)
}

// tryGatewayFallback is called after the transient wake was cleared and the stopped work state was stored.
func (s *Service) tryGatewayFallback(ctx context.Context, machine string, c proto.Session) {
	if c.UpdatedAt.IsZero() {
		return
	}
	if v := s.settings(ctx); !autonomy.LimitFallbacksOn(v.OrchestrationPolicy, v.LimitFallbacksOff, v.LimitFallbacks) {
		s.limitFallbackNotStarted(ctx, machine, c.SessionID, c,
			convswitch.ConversationSwitchFallback{FailedTurnAt: c.UpdatedAt.UTC()}, leaderDownOff, "")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, limitFallbackStartTimeout)
	defer cancel()
	s.limitFallbackStart(ctx, machine, c.SessionID, time.Now(), convswitch.ConversationSwitchFallback{FailedTurnAt: c.UpdatedAt.UTC()})
}

// gatewayFallbackStillStopped revalidates the failed turn before handing it to a backup.
func (s *Service) gatewayFallbackStillStopped(ctx context.Context, machine, sid string, c proto.Session, failedAt time.Time) bool {
	route := limitFallbackModelRoute(c)
	agyQuota := proto.IsAgyAccountLauncher(c.Launcher) && limitOfTurn(c).TurnErrorKind == proto.TurnErrorUsageLimit
	if !c.UpdatedAt.Equal(failedAt) || c.Status != proto.StatusDone && c.Status != proto.StatusIdle || c.ReadOnlyReason != "" ||
		!turnErrorTransient(c) && !route && !agyQuota {
		return false
	}
	if e, ok := s.workEntry([2]string{machine, sid}); ok && (workRetiredForTurn(e.Work, failedAt) || e.Work.Deferred && sameTurn(c, e.TurnAt)) {
		return false
	}
	if agyQuota {
		return s.limitFallbackEligible(ctx, machine, sid, c)
	}
	text, failing := gatewayOrUpstreamTurnFailure(c)
	if route {
		text, _ = latestTurnError(c)
		failing = text != ""
	}
	return failing && !modelretry.AccountExhausted(text) && s.limitFallbackEligible(ctx, machine, sid, c)
}

// limitFallbackEligible: sess, machine's conversation sid, is one a backup launcher carries on. It is an Assistant
// conversation of the assistant's own space, not a guest's, not a reviewer, not running now; and it is the main
// conversation, a leader or the background supervisor (the conversations the manager continues after a limit, #7824),
// or a side conversation whose round that stopped was the owner's own message. Coding Agents, a space's
// conversations, and a round a schedule or another conversation started in a side conversation are left as they are.
func (s *Service) limitFallbackEligible(ctx context.Context, machine, sid string, sess proto.Session) bool {
	if !sess.Assistant || sess.PaneID != "" || sess.IsDeleted() || sess.HiddenByDirectory() || sess.Starting ||
		sess.Status == proto.StatusWorking || spaceOf(sess) != "" || s.isReviewer(machine, sid) || s.meetingTurnNow(machine, sid) {
		return false
	}
	if _, guest, err := s.guestOf(ctx, machine, sid); err != nil || guest {
		return false
	}
	if s.protectedModelConversation(ctx, machine, sid) {
		return true
	}
	round, ok := s.availLastRound(machine, sid)
	return ok && round.source == availability.RoundOwner
}

// limitFallbackTarget is the first launcher of assistant.limit_fallbacks machine's conversation sid, running on
// current, may go on with: not the one it runs on, not unusable by its launcher health there, and one the switch
// takes for it (a registered engine; a supervision role's policy). passed says what was passed over, for the log.
func (s *Service) limitFallbackTarget(ctx context.Context, machine, sid string, current models.ConversationExecution, isQuota bool) (launcher, passed string) {
	role, err := s.logicalRoleRequired(ctx, machine, sid)
	if err != nil {
		return "", err.Error()
	}
	var skipped []string
	settings := s.settings(ctx)
	auto := autonomy.LimitFallbacksAuto(settings.OrchestrationPolicy, settings.LimitFallbacksOff, settings.LimitFallbacks)
	names := s.models().LimitFallbackOrder(ctx, current, limitFallbacksOf(settings), isQuota, auto, maxLimitFallbacks, s.launchers)
	for _, name := range names {
		if name == current.Launcher {
			continue
		}
		if why := s.limitFallbackPassedOver(ctx, current.Machine, name, current.Model); why != "" {
			skipped = append(skipped, name+": "+why)
			continue
		}
		target, err := s.logicalTarget(ctx, current.Machine, name)
		if err != nil {
			skipped = append(skipped, name+": "+err.Error())
			continue
		}
		if role && !target.SupervisionPolicy {
			skipped = append(skipped, name+": no supervision policy")
			continue
		}
		return name, strings.Join(skipped, "; ")
	}
	return "", strings.Join(skipped, "; ")
}

// limitFallbackPassedOver says why launcher name on machine cannot take a conversation running model now: its health
// there shows it unusable (an Antigravity quota is per model and is left to its own checks), or model is cooling down
// on it. "" when it can.
func (s *Service) limitFallbackPassedOver(ctx context.Context, machine, name, model string) string {
	if h, found := s.models().LauncherHealth(ctx, machine, name); found && h.Unusable() && !h.AgyQuota() {
		return cmp.Or(h.Kind, h.State)
	}
	if model != "" {
		if until, cooling := s.models().ModelCapacityCooldown(ctx, machine, name, "", model, time.Now()); cooling {
			return "capacity_cooldown until " + until.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

// limitFallbackStartLauncher: params are a new conversation's start on machine, resolved for purpose from Model
// configuration, not picked by the owner (startOnResult says when). When the launcher they resolved to is one its
// health already shows unusable there (a usage limit until its reset, a failing gateway), the conversation starts on
// the first launcher of assistant.limit_fallbacks that can take it, with that launcher's default model and effort,
// rather than sending its first message into a refusal it would then have to fall back from. Nothing is moved back
// later (its launcher note names a usage limit only when that is what the health shows, and otherwise just says the
// launcher is unavailable): the conversation stays where it started, as one moved by an explicit switch does, and the next new
// conversation reads the health again, so one started after the reset runs on the configured launcher. With the
// setting off, no launcher able to take it, or an Antigravity quota (per model: FinishMainChatModel's own check),
// params are left as they are.
func (s *Service) limitFallbackStartLauncher(ctx context.Context, machine, purpose string, params map[string]any) {
	name, _ := params["launcher"].(string)
	if name == "" || proto.IsExternalLauncher(name) {
		return
	}
	h, found := s.models().LauncherHealth(ctx, machine, name)
	if !found || !h.Unusable() || h.AgyQuota() {
		return
	}
	v := s.settings(ctx)
	if !autonomy.LimitFallbacksOn(v.OrchestrationPolicy, v.LimitFallbacksOff, v.LimitFallbacks) {
		return
	}
	auto := autonomy.LimitFallbacksAuto(v.OrchestrationPolicy, v.LimitFallbacksOff, v.LimitFallbacks)
	model, _ := params["model"].(string)
	current := models.ConversationExecution{Machine: machine, Launcher: name, Model: model}
	var skipped []string
	for _, to := range s.models().LimitFallbackOrder(ctx, current, limitFallbacksOf(v), h.Kind == models.ErrKindUsageLimit, auto, maxLimitFallbacks, s.launchers) {
		if to == name || proto.IsExternalLauncher(to) {
			continue
		}
		if why := s.limitFallbackPassedOver(ctx, machine, to, ""); why != "" {
			skipped = append(skipped, to+": "+why)
			continue
		}
		next := maps.Clone(params)
		next["launcher"] = to
		delete(next, "model")
		delete(next, "effort")
		delete(next, "service_tier")
		if err := s.models().ApplyModel(ctx, purpose, next); err != nil {
			skipped = append(skipped, to+": "+err.Error())
			continue
		}
		if _, err := s.models().FinishMainChatModel(ctx, machine, purpose, next, false); err != nil {
			skipped = append(skipped, to+": "+err.Error())
			continue
		}
		clear(params)
		maps.Copy(params, next)
		used, _ := params["launcher"].(string)
		s.logf("limit fallback: new conversation on %s: %s is %s, starting on %s", machine, name, cmp.Or(h.Kind, h.State), used)
		note := "assistant-start.launcher_unavailable_backup"
		if h.Kind == models.ErrKindUsageLimit {
			note = "assistant-start.launcher_limit_backup"
		}
		models.LeaveLauncherNote(ctx, i18n.T(s.lang(ctx), note, i18n.Args{"launcher": name, "to": used}))
		return
	}
	s.logf("limit fallback: new conversation on %s: %s is %s, and no backup launcher can take it (%s)", machine, name,
		cmp.Or(h.Kind, h.State), cmp.Or(strings.Join(skipped, "; "), "none listed but its own"))
}

// limitFallbackStart moves a stopped conversation to a backup launcher in a durable FirstTurn batch. The continuation
// is queued behind the switch in the same pass (limitFallbacksLocked). Notices to the main conversation are sent after
// the switch-state lock is released.
func (s *Service) limitFallbackStart(ctx context.Context, machine, sid string, now time.Time, fb convswitch.ConversationSwitchFallback) {
	st, ok := s.store().(logicalSwitchStore)
	if !ok {
		return
	}
	resolve := s.conversationSwitchResolver(machine)
	notify, started, restoreAt, launcher, batchID, current, row := s.limitFallbackStartLocked(ctx, st, resolve, machine, sid, now, fb)
	if notify != nil {
		notify()
	}
	if started {
		s.limitFallbackSwitched(ctx, machine, sid, row, current, launcher, restoreAt, batchID)
	}
}

// limitFallbackStartLocked holds the switch-state lock for limitFallbackStart. It returns the notice to send for a
// stretch that did not switch (nil when the failure does not qualify or a batch is already moving), and the facts of a
// started switch for the caller to tell after unlock.
func (s *Service) limitFallbackStartLocked(ctx context.Context, st logicalSwitchStore, resolve convswitch.Resolver, machine, sid string, now time.Time, fb convswitch.ConversationSwitchFallback,
) (notify func(), started bool, restoreAt time.Time, launcher, batchID string, current models.ConversationExecution, row proto.Session) {
	s.convswitch().Lock()
	defer s.convswitch().Unlock()
	state, _, err := s.convswitch().Load(ctx)
	if err != nil {
		s.logf("limit fallback %s/%s: switch state: %v", machine, short(sid), err)
		return nil, false, time.Time{}, "", "", current, row
	}
	if s.convswitch().RunLocked(ctx, &state) {
		if err := s.convswitch().Save(ctx, state); err != nil {
			s.logf("limit fallback %s/%s: switch state: %v", machine, short(sid), err)
			return nil, false, time.Time{}, "", "", current, row
		}
	}
	defer func() { s.convswitch().Settle(state) }()
	if why := state.LimitFallbackBlocked(machine, sid, now, fb.FailedTurnAt); why != "" {
		s.logf("limit fallback %s/%s: %s", machine, short(sid), why)
		// An active batch already moved or is moving the conversation: the switched notice covers it. Only a refused
		// or reset-waiting stretch is a genuine "could not switch" to report.
		if !leaderDownActiveSwitchReason(why) {
			if r, err := resolve(ctx, machine, sid); err == nil {
				return func() { s.limitFallbackNotStarted(ctx, machine, sid, r, fb, leaderDownBlocked, why) }, false, time.Time{}, "", "", current, r
			}
		}
		return nil, false, time.Time{}, "", "", current, row
	}
	r, err := resolve(ctx, machine, sid)
	if err != nil {
		return nil, false, time.Time{}, "", "", current, row
	}
	row = r
	if !fb.FailedTurnAt.IsZero() && !s.gatewayFallbackStillStopped(ctx, machine, sid, r, fb.FailedTurnAt) {
		return nil, false, time.Time{}, "", "", current, row
	}
	c, err := st.LogicalConversation(ctx, machine, sid)
	if err != nil {
		s.logf("limit fallback %s/%s: %v", machine, short(sid), err)
		return nil, false, time.Time{}, "", "", current, row
	}
	current = conversationExecutionNow(machine, r, c)
	launcher, passed := s.limitFallbackTarget(ctx, machine, sid, current, limitOfTurn(r).TurnErrorKind == proto.TurnErrorUsageLimit)
	if launcher == "" {
		reason := cmp.Or(passed, "none listed but its own")
		s.logf("limit fallback %s/%s: no backup launcher can take it (%s)", machine, short(sid), reason)
		return func() { s.limitFallbackNotStarted(ctx, machine, sid, r, fb, leaderDownNoTarget, reason) }, false, time.Time{}, "", "", current, row
	}
	// Launcher default model and effort, as an explicit switch to it would be; the permission mode goes with it as
	// the switch carries it, so the restore's fence finds the target as it was prepared.
	target := models.ConversationExecution{Launcher: launcher, PermissionMode: cmp.Or(current.PermissionMode, "default")}
	if proto.IsAgyAccountLauncher(current.Launcher) && proto.IsAgyAccountLauncher(launcher) {
		target.Model = current.Model
	}
	item := s.convswitch().PlanItem(ctx, state, st, machine, sid, target, false, nil, resolve)
	if item.Outcome == convswitch.Refused {
		s.logf("limit fallback %s/%s: not switched to %s: %s", machine, short(sid), launcher, item.Reason)
		return func() { s.limitFallbackNotStarted(ctx, machine, sid, r, fb, leaderDownBlocked, item.Reason) }, false, time.Time{}, "", "", current, row
	}
	item.OperationID, item.Outcome = randomHex(16), convswitch.Queued
	fb.ReturnRepeats = limitFallbackReturnRepeats(ctx, st, state, item, now)
	reason := "model or gateway failure"
	if fb.FailedTurnAt.IsZero() {
		fb.RestoreAt = limitFallbackReturnAt(fb.ResetsAt, now, fb.ReturnRepeats)
		reason = "usage limit until " + fb.ResetsAt.Format(time.RFC3339)
	} else {
		fb.RestoreAt = now.Add(convswitch.LimitFallbackRecheck).UTC()
		if fb.ReturnRepeats > 0 {
			fb.RestoreAt = limitFallbackReturnAt(fb.RestoreAt, now, fb.ReturnRepeats)
		}
	}
	batch := convswitch.ConversationSwitchBatch{ID: randomHex(16), CreatedAt: now.UTC(), Items: []convswitch.ConversationSwitchItem{item}, FirstTurn: true, Fallback: &fb}
	batch.Fallback.ContinueID = limitFallbackContinuePrefix + batch.ID
	state.Batches = append(state.Batches, batch)
	// The before-image and operation ID are durable before the switch starts (as convswitch's own batches are).
	if err := s.convswitch().Save(ctx, state); err != nil {
		s.logf("limit fallback %s/%s: switch state: %v", machine, short(sid), err)
		return nil, false, time.Time{}, "", "", current, row
	}
	s.logf("limit fallback %s/%s: %s: %s → %s, back about %s (batch %s)", machine, short(sid),
		reason, current.Launcher, launcher, fb.RestoreAt.Format(time.RFC3339), batch.ID)
	if s.convswitch().RunLocked(ctx, &state) {
		if err := s.convswitch().Save(ctx, state); err != nil {
			s.logf("limit fallback %s/%s: switch state: %v", machine, short(sid), err)
		}
	}
	return nil, true, fb.RestoreAt, launcher, batch.ID, current, row
}

// conversationSwitchResolver finds a conversation on targetMachine (defaulting to defaultMachine) for a batch the
// manager makes itself, as the full-role HTTP route does.
func (s *Service) conversationSwitchResolver(defaultMachine string) convswitch.Resolver {
	return func(ctx context.Context, targetMachine, id string) (proto.Session, error) {
		machine := cmp.Or(targetMachine, defaultMachine)
		row, ok := s.session(ctx, machine, id)
		if !ok {
			return proto.Session{}, errors.New("conversation not found")
		}
		row.MachineID = machine
		return row, nil
	}
}

// limitFallbacksLocked moves the fallback batches on, after convswitch's RunLocked ran their items (with
// the book held; true when state changed): a continuation once its switch has started, a restore once its time came,
// and finished ones forgotten after
// limitFallbackKeep. A restore batch made here starts on a later pass, after state was saved: the durability
// boundary of every batch.
func (s *Service) limitFallbacksLocked(ctx context.Context, state *convswitch.ConversationSwitchState, now time.Time) bool {
	changed := false
	for i := range state.Batches {
		b := &state.Batches[i]
		fb := b.Fallback
		if fb == nil || fb.Done || len(b.Items) != 1 {
			continue
		}
		item := &b.Items[0]
		switch item.Outcome {
		case convswitch.Refused:
			// Nothing moved, or the target refused its first turn and the original came back: nothing to continue
			// or restore. Its turn waits for the reset as before.
			s.logf("limit fallback %s/%s: not switched: %s", item.Machine, short(item.ConversationID), item.Reason)
			fb.Done, changed = true, true
			continue
		case convswitch.Switching, convswitch.Switched:
		default:
			continue
		}
		if !fb.Continued {
			s.limitFallbackContinue(ctx, b)
			changed = true
		}
		// Switched: the backup took its first input, so the summary went with it.
		if item.Outcome == convswitch.Switched && fb.Continued && !now.Before(fb.RestoreAt) && s.limitFallbackRestore(ctx, state, i, now) {
			changed = true
		}
	}
	if pruneLimitFallbacks(state, now) {
		changed = true
	}
	return changed
}

// limitFallbackContinueText is the continuation in the owner's language.
func (s *Service) limitFallbackContinueText(ctx context.Context) string {
	return prompts.RenderLimitFallbackContinue(answerLanguage(s.hello(ctx).Locale))
}

// limitFallbackContinue hands b's continuation over: queued behind the started switch, it is the backup's first
// input, after the summary, so the work the limit stopped goes on there. An input already waiting for the backup
// (the owner's message, a supervision digest) is newer and goes first with the summary: no continuation then.
func (s *Service) limitFallbackContinue(ctx context.Context, b *convswitch.ConversationSwitchBatch) {
	fb, item := b.Fallback, b.Items[0]
	if st, ok := s.store().(logicalSwitchStore); ok && item.Outcome == convswitch.Switching {
		if pending, err := st.ConversationInputPending(ctx, item.Machine, item.ConversationID); err == nil && pending {
			fb.Continued = true
			s.logf("limit fallback %s/%s: an input is already waiting: no continuation", item.Machine, short(item.ConversationID))
			return
		}
	}
	text := continueText
	if fb.FailedTurnAt.IsZero() {
		text = s.limitFallbackContinueText(ctx)
	}
	params := map[string]any{"session_id": item.ConversationID, "text": text,
		"client_msg_id": fb.ContinueID, "message_source": autoContinueSource()}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err := s.call(cctx, item.Machine, DeviceSessionSend, params, nil)
	cancel()
	fb.ContinueTries++
	switch {
	case err == nil:
		fb.Continued = true
	case fb.ContinueTries >= limitFallbackContinueTries:
		fb.Continued = true
		s.logf("limit fallback %s/%s: continuation left after %d tries: %v", item.Machine, short(item.ConversationID), fb.ContinueTries, err)
	default:
		s.logf("limit fallback %s/%s: continuation (try %d): %v", item.Machine, short(item.ConversationID), fb.ContinueTries, err)
	}
}

// limitFallbackRestore makes the batch that restores state.Batches[i], whose time came: unless its original launcher
// still shows a failure, which postpones it. A restore that the conversation's own later change refuses ends the
// fallback: that choice stands.
func (s *Service) limitFallbackRestore(ctx context.Context, state *convswitch.ConversationSwitchState, i int, now time.Time) bool {
	b := &state.Batches[i]
	fb, item := b.Fallback, b.Items[0]
	for _, other := range state.Batches {
		if other.RestoreOf == b.ID {
			fb.Done, fb.RestoreBatch = true, other.ID // restored already (conversations_switch restore_batch_id)
			return true
		}
	}
	if h, blocked := s.models().FallbackRestoreBlocked(ctx, item.Before.Machine, item.Before.Launcher, item.Before.Model); blocked {
		next := now.Add(convswitch.LimitFallbackRecheck)
		if reset, ok := h.LimitReset(); ok && reset.After(now) {
			next = limitFallbackReturnAt(reset, now, fb.ReturnRepeats)
		}
		s.logf("limit fallback %s/%s: %s still unusable (%s): back about %s", item.Machine, short(item.ConversationID),
			item.Before.Launcher, cmp.Or(h.Kind, h.State), next.UTC().Format(time.RFC3339))
		fb.RestoreAt = next.UTC()
		return true
	}
	items, err := s.convswitch().Plan(ctx, *state, convswitch.ConversationsSwitchArgs{RestoreBatchID: b.ID}, s.conversationSwitchResolver(item.Machine))
	if err != nil {
		fb.RestoreAt = now.Add(convswitch.LimitFallbackRecheck).UTC()
		s.logf("limit fallback %s/%s: restore: %v", item.Machine, short(item.ConversationID), err)
		return true
	}
	if convswitch.ActionableItems(items) == 0 {
		// While the node is away its session row may also be missing from the plan.
		if s.limitRestoreNodeOffline(ctx, item.Machine) {
			fb.RestoreAt = now.Add(convswitch.LimitFallbackRecheck).UTC()
			return true
		}
		fb.Done = true
		reason := ""
		if len(items) > 0 {
			reason = items[0].Reason
		}
		s.logf("limit fallback %s/%s: not restored: %s", item.Machine, short(item.ConversationID), reason)
		return true
	}
	restore := convswitch.ConversationSwitchBatch{ID: randomHex(16), RestoreOf: b.ID, CreatedAt: now.UTC(), Items: items, FirstTurn: true}
	for j := range restore.Items {
		if restore.Items[j].Outcome != convswitch.Refused {
			restore.Items[j].OperationID, restore.Items[j].Outcome = randomHex(16), convswitch.Queued
		}
	}
	fb.Done, fb.RestoreBatch = true, restore.ID
	state.Batches = append(state.Batches, restore) // b and fb are not used past here: the append may move the slice
	s.logf("limit fallback %s/%s: back to %s (batch %s)", item.Machine, short(item.ConversationID), item.Before.Launcher, restore.ID)
	return true
}

// A registered but unreachable node can come back. A removed machine is a permanent refusal.
func (s *Service) limitRestoreNodeOffline(ctx context.Context, machine string) bool {
	d, found := s.device(ctx, machine)
	return found && !d.Reachable
}

// pruneLimitFallbacks forgets finished fallbacks older than limitFallbackKeep, with their restores once those
// settled. A batch someone asked for is never pruned here.
func pruneLimitFallbacks(state *convswitch.ConversationSwitchState, now time.Time) bool {
	old := map[string]bool{}
	for _, b := range state.Batches {
		if b.Fallback != nil && b.Fallback.Done && now.Sub(b.CreatedAt) > limitFallbackKeep {
			old[b.ID] = true
		}
	}
	if len(old) == 0 {
		return false
	}
	settled := func(b convswitch.ConversationSwitchBatch) bool {
		for _, item := range b.Items {
			if item.Outcome != convswitch.Switched && item.Outcome != convswitch.Refused {
				return false
			}
		}
		return true
	}
	before := len(state.Batches)
	state.Batches = slices.DeleteFunc(state.Batches, func(b convswitch.ConversationSwitchBatch) bool {
		if b.RestoreOf != "" && old[b.RestoreOf] {
			return settled(b)
		}
		return old[b.ID] && !restorePending(*state, b.ID, settled)
	})
	return len(state.Batches) != before
}

// restorePending: the batch restoring id is still under way (it is kept, and so is the fallback it restores).
func restorePending(state convswitch.ConversationSwitchState, id string, settled func(convswitch.ConversationSwitchBatch) bool) bool {
	for _, b := range state.Batches {
		if b.RestoreOf == id && !settled(b) {
			return true
		}
	}
	return false
}

// ---- assistant.limit_fallbacks in persona_settings ----

// getLimitFallbacks says assistant.limit_fallbacks and the launchers it can name.
func (s *Service) getLimitFallbacks(ctx context.Context) (string, error) {
	var b strings.Builder
	if v := s.settings(ctx); autonomy.LimitFallbacksAuto(v.OrchestrationPolicy, v.LimitFallbacksOff, v.LimitFallbacks) {
		b.WriteString("now: unset, autonomous default: the machine's other launchers below, in order ([] turns it off)\n")
	} else if now := limitFallbacksOf(v); len(now) == 0 {
		b.WriteString("now: [] (off: a conversation a usage limit stopped waits for the reset)\n")
	} else {
		raw, _ := json.Marshal(now)
		fmt.Fprintf(&b, "now: %s\n", raw)
	}
	ls, err := s.launchers(ctx)
	if err != nil {
		fmt.Fprintf(&b, "(the machine's launchers could not be listed: %s)\n", err)
		return b.String(), nil
	}
	b.WriteString("available:\n")
	for _, l := range ls {
		fmt.Fprintf(&b, "- %s (model %s)\n", l.Name, orNone(l.Model))
	}
	return b.String(), nil
}

// setLimitFallbacks saves assistant.limit_fallbacks: launcher names of the assistant's machine, first choice first;
// [] turns it off.
func (s *Service) setLimitFallbacks(ctx context.Context, raw json.RawMessage) (*ownChange, error) {
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return nil, i18n.Err("assistant-settings_tool.bad_limit_fallbacks")
	}
	value := models.CleanLimitFallbacks(names)
	if len(value) > maxLimitFallbacks {
		return nil, i18n.Err("assistant-settings_tool.bad_limit_fallbacks")
	}
	if len(value) > 0 {
		ls, err := s.launchers(ctx)
		if err != nil {
			return nil, err
		}
		for _, name := range value {
			if proto.IsExternalLauncher(name) {
				return nil, i18n.Err("external-adapter.purpose_unsupported")
			}
			if !slices.ContainsFunc(ls, func(l proto.Launcher) bool { return l.Name == name }) {
				return nil, fmt.Errorf("no launcher %q on the assistant's machine (get lists them): %w", name, i18n.Err("assistant-models.err_provider_unsupported"))
			}
		}
	}
	before := limitFallbacksOf(s.settings(ctx))
	if slices.Equal(before, value) && (len(value) > 0 || !autonomy.LimitFallbacksAuto(s.settings(ctx).OrchestrationPolicy, s.settings(ctx).LimitFallbacksOff, nil)) { // [] over the autonomous default turns it off
		return &ownChange{summary: i18n.T(s.lang(ctx), "assistant-settings_tool.limit_fallbacks_unchanged")}, nil
	}
	if s.store() == nil {
		return nil, errors.New("no database on this hub")
	}
	verdict := settings.EvaluateLimitFallbacksGuard(before, value,
		func(name string) bool { return s.models().IsAPILauncher(ctx, name) },
		func(name string) string { return s.models().LauncherAPIWarning(ctx, name, "") },
	)
	savedMsg := i18n.T(s.lang(ctx), "assistant-settings_tool.limit_fallbacks_saved", i18n.Args{"value": settings.FormatFallbackList(s.lang(ctx), value)})
	ch := &ownChange{decisionClass: verdict.DecisionClass(), cardText: func(l i18n.Lang) string {
		return i18n.T(l, "assistant-settings_tool.change_limit_fallbacks", i18n.Args{"before": settings.FormatFallbackList(l, before), "after": settings.FormatFallbackList(l, value)})
	}, apply: func(ctx context.Context) (string, error) {
		if _, err := s.updateSettings(ctx, func(v *Settings) error { v.LimitFallbacks, v.LimitFallbacksOff = value, len(value) == 0; return nil }); err != nil {
			return "", err
		}
		s.settingsChanged(ctx)
		return savedMsg, nil
	}}
	if verdict.ReversibleOK() {
		ch.reversible = s.settingsReversible(ctx, settings.NonNilStrings(before), settings.NonNilStrings(value),
			func(v Settings) any { return [2]any{v.LimitFallbacks, v.LimitFallbacksOff} },
			func(v *Settings) error { v.LimitFallbacks, v.LimitFallbacksOff = value, len(value) == 0; return nil }, savedMsg, nil)
	}
	return ch, nil
}

// limitOfTurn is sess's latest turn error decorated with what it says of a usage limit (decorateLimit): the node's
// word, else Claude Code's last words when they are the error. Whatever sess's state now, unlike the lists'
// turnError: a background task wakes an agent its limit stopped again and again, and it counts as working meanwhile.
func limitOfTurn(sess proto.Session) proto.Session {
	out := proto.Session{TurnErrorResetsAt: sess.TurnErrorResetsAt, UpdatedAt: sess.UpdatedAt}
	out.TurnError, out.TurnErrorKind = latestTurnError(sess)
	decorateLimit(&out)
	return out
}
