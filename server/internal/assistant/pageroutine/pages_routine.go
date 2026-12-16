package pageroutine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/sdk/go/wire"
	"github.com/nwverse/persona/server/internal/assistant/conversationhistory"
	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistant/views"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// A page's bound routine follows the page (#13020, docs/assistant/dashboards.md "The routine: schedule_routine.page_id"):
// removing the page turns its routine off, restoring the page turns it on again, and deleting the page for good
// (Delete now, the purge of Recently removed) deletes the routine with it. The owner's actions and the upkeep call these
// after the page's own change is stored; the routine side is kept here.

const (
	// pageRoutineRunWindow is how long after a routine run starts its conversation may call page get/patch under its data grant.
	pageRoutineRunWindow = 2 * time.Hour
)

// Removed: page id went to Recently removed; its routine routineID ("" when none) stops.
func (c *Component) Removed(ctx context.Context, id, routineID string) {
	if id == "" && routineID == "" {
		return
	}
	sc, err := c.host.Schedule().LockedSchedule(ctx)
	if err != nil {
		c.host.Logf("assistant pages: stop routine %s for removed page %s: %v", routineID, id, err)
		return
	}
	now := time.Now()
	tasks := slices.Clone(sc.Tasks)
	changed := false
	for i := range tasks {
		t := &tasks[i]
		if (routineID != "" && t.ID == routineID) || (id != "" && t.PageID == id) {
			if t.Enabled {
				old := *t
				t.Enabled = false
				schedule.DisabledTransition(old, t, now)
				changed = true
			}
		}
	}
	if changed {
		if err := c.host.Schedule().SaveLocked(sc, tasks); err != nil {
			c.host.Logf("assistant pages: save stopped routine %s for page %s: %v", routineID, id, err)
			changed = false
		}
	}
	sc.Mu.Unlock()
	if changed {
		c.host.Schedule().BroadcastSchedule()
	}
}

// Restored: page id came back from Recently removed; its routine routineID ("" when none) runs again.
func (c *Component) Restored(ctx context.Context, id, routineID string) {
	c.enablePageRoutine(ctx, id, routineID, time.Now())
}

// Arm enables and arms a page's bound routine (used on Keep and on Restore).
func (c *Component) Arm(ctx context.Context, id, routineID string, now time.Time) {
	c.enablePageRoutine(ctx, id, routineID, now)
}

func (c *Component) enablePageRoutine(ctx context.Context, id, routineID string, now time.Time) {
	if id == "" && routineID == "" {
		return
	}
	sc, err := c.host.Schedule().LockedSchedule(ctx)
	if err != nil {
		c.host.Logf("assistant pages: arm routine %s for page %s: %v", routineID, id, err)
		return
	}
	tasks := slices.Clone(sc.Tasks)
	changed := false
	for i := range tasks {
		t := &tasks[i]
		if (routineID != "" && t.ID == routineID) || (id != "" && t.PageID == id) {
			if !t.Enabled {
				old := *t
				t.Enabled = true
				if t.Repeat == schedule.RepeatInterval && !t.At.After(now) {
					t.At = now.Add(time.Duration(t.EveryMinutes) * time.Minute).UTC()
				}
				schedule.Rearm(old, t, now)
				changed = true
			}
		}
	}
	if changed {
		if err := c.host.Schedule().SaveLocked(sc, tasks); err != nil {
			c.host.Logf("assistant pages: save armed routine %s for page %s: %v", routineID, id, err)
			changed = false
		}
	}
	sc.Mu.Unlock()
	if changed {
		c.host.Schedule().BroadcastSchedule()
	}
}

// Deleted: page id ("" when only the routine is known, as after a purge) is gone for good; its routine
// routineID ("" when none) goes too.
func (c *Component) Deleted(ctx context.Context, id, routineID string) {
	var ids []string
	if routineID != "" {
		ids = append(ids, routineID)
	}
	if id != "" {
		if sc, err := c.host.Schedule().LockedSchedule(ctx); err == nil {
			for _, t := range sc.Tasks {
				if t.PageID == id && !slices.Contains(ids, t.ID) {
					ids = append(ids, t.ID)
				}
			}
			sc.Mu.Unlock()
		}
	}
	for _, rid := range ids {
		if _, err := c.host.Schedule().DeleteTask(ctx, rid); err != nil {
			c.host.Logf("assistant pages: delete routine %s for page %s: %v", rid, id, err)
		}
	}
}

// Unbound clears a page's routine binding and data grant after routineID is deleted from Scheduled tasks.
func (c *Component) Unbound(ctx context.Context, routineID string) {
	if routineID == "" || !c.host.Views().PagesManager() {
		return
	}
	st, ok := c.host.Views().PageStore()
	if !ok {
		return
	}
	p, err := st.UnbindAssistantPageByRoutine(ctx, routineID, time.Now())
	if err != nil {
		c.host.Logf("assistant pages: unbind routine %s: %v", routineID, err)
		return
	}
	if p == nil {
		return
	}
	c.host.Views().PageRoutineUnbound(p.ID, routineID, p.RoutineEpoch)
	if p.Status == db.AssistantPageDraft {
		if full, err := st.AssistantPage(ctx, p.ID); err == nil {
			c.host.Views().RedrawPageOffer(ctx, full, nil)
		}
		return
	}
	c.host.Views().PageChanged(p.ID, views.PageContent)
}

// CleanOrphans removes any page-bound routine whose dashboard page no longer exists. Called at hub start-up.
func (c *Component) CleanOrphans(ctx context.Context) {
	if !c.host.Views().PagesManager() {
		return
	}
	st, ok := c.host.Views().PageStore()
	if !ok {
		return
	}
	sc, err := c.host.Schedule().LockedSchedule(ctx)
	if err != nil {
		return
	}
	type bound struct{ taskID, pageID string }
	var list []bound
	for _, t := range sc.Tasks {
		if t.PageID != "" {
			list = append(list, bound{taskID: t.ID, pageID: t.PageID})
		}
	}
	sc.Mu.Unlock()
	for _, b := range list {
		_, err := st.AssistantPage(ctx, b.pageID)
		if errors.Is(err, db.ErrAssistantPageNotFound) {
			if _, derr := c.host.Schedule().DeleteTask(ctx, b.taskID); derr != nil {
				c.host.Logf("assistant pages: delete orphan routine %s (missing page %s): %v", b.taskID, b.pageID, derr)
			}
		} else if err != nil {
			c.host.Logf("assistant pages: check orphan routine %s page %s: %v", b.taskID, b.pageID, err)
		}
	}
}

// Times is routine id's last and next run as the page shows them (TaskView) and, when its last run failed,
// when that showed (Task.LastShown; zero otherwise); false when the schedule has no such task.
func (c *Component) Times(ctx context.Context, id string) (lastRun, nextRun, failedAt time.Time, ok bool) {
	t, ok := c.host.Schedule().TaskView(ctx, id)
	if !ok {
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	if t.LastStatus == schedule.RunFailed && !t.LastPhase.Unresolved() {
		failedAt = t.LastShown()
	}
	return t.LastRun, t.NextRun, failedAt, true
}

// BusyRun is task id's running conversation when err is the schedule's RunTaskNow refusing because it runs already
// (schedule.ErrTaskBusy); false for any other err, or while the task names no conversation of its own.
func (c *Component) BusyRun(ctx context.Context, id string, err error) (proto.Session, bool) {
	if !errors.Is(err, schedule.ErrTaskBusy) {
		return proto.Session{}, false
	}
	t, ok := c.host.Schedule().TaskView(ctx, id)
	if !ok || t.RunSessionID == "" {
		return proto.Session{}, false
	}
	machine := t.RunMachineID
	if machine == "" {
		machine = t.MachineID
	}
	return proto.Session{MachineID: machine, SessionID: t.RunSessionID}, true
}

// ---- routine conversation identification and data-only grant ----

// pageRoutineCaller is the verified active run of a routine bound to a kept dashboard page.
type pageRoutineCaller struct {
	machine string
	session string
	page    *db.AssistantPageRow
}

// OriginTaskRef returns the task id recorded in origins when session was started as a scheduled task's own conversation.
func (c *Component) OriginTaskRef(ctx context.Context, machine, session string) (ref string, isTask bool) {
	if session == "" {
		return "", false
	}
	origin, recorded, ref, ok := c.host.SessionOrigin(ctx, session)
	if !ok || origin != conversationhistory.OriginTask {
		return "", false
	}
	if recorded != "" && machine != "" && !c.host.SameMachine(recorded, machine) {
		return "", false
	}
	return ref, true
}

// RoutineConversation: session on machine is a scheduled task's own conversation (Task.RunSessionID, non-source
// ScheduleRun, or OriginTask), or the schedule cannot be read.
func (c *Component) RoutineConversation(ctx context.Context, machine, session string) (bool, error) {
	sc, err := c.host.Schedule().LockedSchedule(ctx)
	if err != nil {
		return false, err
	}
	for _, t := range sc.Tasks {
		if t.RunSessionID == session && (t.RunMachineID == "" || c.host.SameMachine(t.RunMachineID, machine)) {
			sc.Mu.Unlock()
			return true, nil
		}
		if t.SessionID == "" && t.LastSessionID == session && (t.RunMachineID == "" || c.host.SameMachine(t.RunMachineID, machine)) {
			sc.Mu.Unlock()
			return true, nil
		}
	}
	for i := len(sc.Runs) - 1; i >= 0; i-- {
		r := sc.Runs[i]
		if r.Conversation != "source" && r.SessionID == session && (r.MachineID == "" || c.host.SameMachine(r.MachineID, machine)) {
			sc.Mu.Unlock()
			return true, nil
		}
	}
	sc.Mu.Unlock()
	if _, isTask := c.OriginTaskRef(ctx, machine, session); isTask {
		return true, nil
	}
	return false, nil
}

// pageRoutineTaskFor identifies the page-bound routine whose own conversation is (machine, session), if any.
func (c *Component) pageRoutineTaskFor(ctx context.Context, machine, session string) (schedule.Task, bool, error) {
	if session == "" {
		return schedule.Task{}, false, nil
	}
	tasks, runs, _, err := c.host.Schedule().PeekSchedule(ctx)
	if err != nil {
		return schedule.Task{}, false, err
	}
	byID := make(map[string]schedule.Task)
	for _, t := range tasks {
		if t.PageID == "" {
			continue
		}
		byID[t.ID] = t
		if t.RunSessionID == session && (t.RunMachineID == "" || machine == "" || c.host.SameMachine(t.RunMachineID, machine)) {
			return t, true, nil
		}
		if t.SessionID == "" && t.LastSessionID == session && (t.RunMachineID == "" || machine == "" || c.host.SameMachine(t.RunMachineID, machine)) {
			return t, true, nil
		}
	}
	if len(byID) == 0 {
		return schedule.Task{}, false, nil
	}
	for i := len(runs) - 1; i >= 0; i-- {
		r := runs[i]
		if r.Conversation == "source" || r.SessionID != session {
			continue
		}
		if r.MachineID != "" && machine != "" && !c.host.SameMachine(r.MachineID, machine) {
			continue
		}
		if t, ok := byID[r.RefID]; ok {
			return t, true, nil
		}
	}
	if ref, ok := c.OriginTaskRef(ctx, machine, session); ok && ref != "" {
		if t, found := byID[ref]; found {
			return t, true, nil
		}
	}
	return schedule.Task{}, false, nil
}

// Of is pageRoutineTaskFor for the page tool: the id of the page-bound routine whose own conversation is
// (machine, session), and its page's id.
func (c *Component) Of(ctx context.Context, machine, session string) (id, pageID string, ok bool, err error) {
	t, ok, err := c.pageRoutineTaskFor(ctx, machine, session)
	return t.ID, t.PageID, ok, err
}

// Grant is pageRoutineCallerOf for the page tool: the page the run may read and patch, and the run's
// conversation (its machine canonical).
func (c *Component) Grant(ctx context.Context, machine, session, id, routinePage, action, pageID string, listing bool) (*db.AssistantPageRow, string, string, error) {
	rc, err := c.pageRoutineCallerOf(ctx, machine, session, id, routinePage, action, pageID, listing)
	return rc.page, rc.machine, rc.session, err
}

// IsConversation reports whether (machine, session) belongs to a page-bound routine's own conversation.
func (c *Component) IsConversation(ctx context.Context, machine, session string) bool {
	_, ok, err := c.pageRoutineTaskFor(ctx, machine, session)
	return err == nil && ok
}

// IsSession reports whether session (on any machine) belongs to a page-bound routine's own conversation.
func (c *Component) IsSession(ctx context.Context, session string) bool {
	return c.IsConversation(ctx, "", session)
}

// latestPageRoutineRun returns the (machine, session, startedAt) of task t's latest started run.
func (c *Component) latestPageRoutineRun(runs []schedule.ScheduleRun, sending bool, t schedule.Task) (machine, session string, startedAt time.Time, ok bool) {
	for i := len(runs) - 1; i >= 0; i-- {
		r := runs[i]
		if r.RefID != t.ID || r.Status == schedule.RunSkipped || r.SessionID == "" || r.Conversation == "source" {
			continue
		}
		at := r.At
		if at.IsZero() {
			at = r.Of
		}
		// While a resumed run is mid-dispatch, t.LastRun has already advanced ahead of the previous run's history entry.
		if sending && t.LastRun.After(at) && r.SessionID == t.RunSessionID &&
			(r.MachineID == "" || t.RunMachineID == "" || c.host.SameMachine(r.MachineID, t.RunMachineID)) {
			at = t.LastRun
		}
		return cmp.Or(r.MachineID, t.RunMachineID), r.SessionID, at, true
	}
	if !t.LastRun.IsZero() {
		sess := cmp.Or(t.LastSessionID, t.RunSessionID)
		if sess != "" {
			return t.RunMachineID, sess, t.LastRun, true
		}
	}
	return "", "", time.Time{}, false
}

// pageRoutineCallerOf re-checks the data-only grant of a run of routine id, bound to page routinePage, from the hub's
// own records (never an argument): Dashboards on, built-in manager, not a refused conversation class, action in {get, patch} for its own
// page (when !listing), caller is the conversation of the routine's latest started run within 2 hours of start, the
// page's routine_id equals the routine, the page is kept and not paused, and the data grant row exists.
func (c *Component) pageRoutineCallerOf(ctx context.Context, machine, session, id, routinePage, action, pageID string, listing bool) (pageRoutineCaller, error) {
	if !c.host.Views().PagesManager() {
		return pageRoutineCaller{}, views.RefusePage("dashboards are the built-in assistant's; conversations of this manager do not use them.")
	}
	st, ok := c.host.Views().PageStore()
	if !ok {
		return pageRoutineCaller{}, views.RefusePage("dashboards need the assistant's database, which this process does not have.")
	}
	if !c.host.Views().DashboardsOn(ctx) {
		return pageRoutineCaller{}, views.RefusePage("Dashboards are off. Only the owner turns them on, in Settings › Assistant.")
	}
	if machine == "" || session == "" {
		return pageRoutineCaller{}, views.RefusePage("only a routine's assistant conversation may refresh a dashboard.")
	}
	if _, guest, err := c.host.GuestOf(ctx, machine, session); err != nil || guest {
		return pageRoutineCaller{}, views.RefusePage("a meeting guest does not write dashboards.")
	}
	if c.host.OutwardReader(ctx, machine, session) {
		return pageRoutineCaller{}, views.RefusePage("a conversation that writes to other people does not write dashboards.")
	}
	if c.host.IsBackground(ctx, c.host.SupervisionHoldKey(ctx, session)) {
		return pageRoutineCaller{}, views.RefusePage("the background supervisor does not write dashboards.")
	}
	if !listing {
		if sess, ok := c.host.Session(ctx, machine, session); !ok || !sess.Assistant {
			return pageRoutineCaller{}, views.RefusePage("only an assistant conversation may refresh a dashboard.")
		}
		if action != "get" && action != "patch" {
			return pageRoutineCaller{}, fmt.Errorf("forbidden: a dashboard routine may only call page get and page patch on its own page (%s)", routinePage)
		}
		if !views.PageIDPattern.MatchString(pageID) {
			return pageRoutineCaller{}, errors.New("id: the pg_ id of this routine's page is required")
		}
		if pageID != routinePage {
			return pageRoutineCaller{}, fmt.Errorf("forbidden: this routine may only access its own page (%s), not %s", routinePage, pageID)
		}
	}

	tasks, runs, sending, err := c.host.Schedule().PeekSchedule(ctx)
	if err != nil {
		return pageRoutineCaller{}, err
	}
	var cur schedule.Task
	found := false
	for _, t := range tasks {
		if t.ID == id {
			cur = t
			found = true
			break
		}
	}
	if !found || cur.PageID != routinePage {
		return pageRoutineCaller{}, errors.New("no_grant: this routine is no longer bound to this page")
	}
	runMachine, runSession, startedAt, hasRun := c.latestPageRoutineRun(runs, sending[cur.ID], cur)

	now := time.Now()
	if !hasRun || runSession != session || (runMachine != "" && !c.host.SameMachine(runMachine, machine)) || startedAt.IsZero() || now.Sub(startedAt) > pageRoutineRunWindow {
		return pageRoutineCaller{}, errors.New("not_current_run: only the routine's latest run within 2 hours of starting may update this page")
	}

	p, err := st.AssistantPage(ctx, cur.PageID)
	if err != nil {
		return pageRoutineCaller{}, views.PageWriteError(err)
	}
	if p.RoutineID != cur.ID {
		return pageRoutineCaller{}, errors.New("no_grant: this routine is not bound to this page")
	}
	switch {
	case p.Status == db.AssistantPageDraft:
		return pageRoutineCaller{}, views.PageWriteError(db.ErrAssistantPageNotKept)
	case p.Status == db.AssistantPageRemoved:
		return pageRoutineCaller{}, views.PageWriteError(db.ErrAssistantPageRemoved)
	case p.Paused:
		return pageRoutineCaller{}, views.PageWriteError(db.ErrAssistantPagePaused)
	}
	granted, err := st.HasAssistantPageDataGrant(ctx, p.ID, db.AssistantPageGrantRoutine, cur.ID)
	if err != nil {
		return pageRoutineCaller{}, err
	}
	if !granted {
		return pageRoutineCaller{}, errors.New("no_grant: this routine does not have a data grant for this page")
	}
	return pageRoutineCaller{
		machine: c.host.CanonicalMachine(machine),
		session: session,
		page:    p,
	}, nil
}

// ---- routine run preparation and skip checks ----

// PrepareRun checks whether a page-bound routine may run right now and renders its run header.
// When the page is a draft, paused, removed, missing, unbound, or lacks a grant, skipErr is non-nil and the run is
// skipped in history without pushing.
func (c *Component) PrepareRun(ctx context.Context, t schedule.Task) (header string, skipErr error) {
	if !c.host.Views().PagesManager() {
		return "", i18n.Err("assistant-page-routine.skip_unavailable")
	}
	st, ok := c.host.Views().PageStore()
	if !ok {
		return "", i18n.Err("assistant-page-routine.skip_unavailable")
	}
	p, err := st.AssistantPage(ctx, t.PageID)
	if errors.Is(err, db.ErrAssistantPageNotFound) {
		return "", i18n.Err("assistant-page-routine.skip_missing")
	}
	if err != nil {
		return "", i18n.Err("assistant-page-routine.skip_unavailable")
	}
	if p.RoutineID != t.ID {
		return "", i18n.Err("assistant-page-routine.skip_unbound")
	}
	switch {
	case p.Status == db.AssistantPageDraft:
		return "", i18n.Err("assistant-page-routine.skip_draft")
	case p.Status == db.AssistantPageRemoved:
		return "", i18n.Err("assistant-page-routine.skip_removed")
	case p.Paused:
		return "", i18n.Err("assistant-page-routine.skip_paused")
	}
	data := prompts.PageRoutineRun{PageID: p.ID}
	err = st.WithAssistantPageSlots(ctx, p.ID, t.ID, func(_ context.Context, page *db.AssistantPageRow, raw json.RawMessage) error {
		slots, err := views.EffectivePageSlots(page, raw)
		if err != nil {
			return err
		}
		data.Title = page.Title
		if len(slots.Items) > 0 {
			data.ItemTypes = string(views.PageJSON(slots.Items))
		}
		if slots.Reading {
			watch, err := wire.ParsePageWatch(page.Watch)
			if err != nil {
				return err
			}
			data.Question = watch.Question
			data.Display = string(watch.Display)
			data.Unit = watch.Unit
			data.Columns = watch.Columns
		}
		return nil
	})
	if errors.Is(err, db.ErrPageSlotDenied) {
		return "", i18n.Err("assistant-page-routine.skip_no_grant")
	}
	if err != nil {
		return "", i18n.Err("assistant-page-routine.skip_unavailable")
	}
	return prompts.RenderPageRoutineRun(data), nil
}

// ---- watch draft preview card helpers ----

// Rule is routine id's rule in the owner's words for a watch draft's preview (pageWatchScheduleText); "" or
// an id the schedule does not have is no routine.
func (c *Component) Rule(ctx context.Context, id string, l i18n.Lang) string {
	var task *schedule.Task
	if id != "" {
		if t, ok := c.host.Schedule().PeekTask(ctx, id); ok {
			task = &t
		}
	}
	return pageWatchScheduleText(task, l)
}

// pageWatchScheduleText formats a bound routine's rule in the owner's language, or "Not scheduled yet" when none is bound.
func pageWatchScheduleText(t *schedule.Task, l i18n.Lang) string {
	if t == nil {
		return views.PageRoutineWord(l, "preview_not_scheduled")
	}
	switch t.Repeat {
	case schedule.RepeatCron:
		if text := schedule.CronText(t.Cron, l); text != "" {
			return text
		}
		return t.Cron
	case schedule.RepeatInterval:
		if t.EveryMinutes%60 == 0 {
			return views.PageRoutineWord(l, "freq_every_hours", i18n.Args{"count": t.EveryMinutes / 60})
		}
		return views.PageRoutineWord(l, "freq_every_minutes", i18n.Args{"count": t.EveryMinutes})
	case schedule.RepeatDaily:
		switch {
		case len(t.Weekdays) == 0 || len(t.Weekdays) == 7:
			return views.PageRoutineWord(l, "freq_daily", i18n.Args{"time": t.Time})
		case len(t.Weekdays) == 5 && !slices.Contains(t.Weekdays, 6) && !slices.Contains(t.Weekdays, 7):
			return views.PageRoutineWord(l, "freq_weekdays", i18n.Args{"time": t.Time})
		default:
			names := make([]string, 0, len(t.Weekdays))
			for _, d := range t.Weekdays {
				if d >= 1 && d <= 7 {
					names = append(names, i18n.T(l, fmt.Sprintf("assistant-page-routine.freq_day_%d", d)))
				}
			}
			days := strings.Join(names, views.PageRoutineWord(l, "freq_day_sep"))
			return views.PageRoutineWord(l, "freq_days_at", i18n.Args{"days": days, "time": t.Time})
		}
	}
	return views.PageRoutineWord(l, "preview_not_scheduled")
}
