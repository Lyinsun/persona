package assistant

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// Stopping the agents of finished tasks (docs/assistant/todos.md "Stop Agents of completed tasks"). Once a task opened from an
// assistant conversation is done — by the user or by the assistant's judge (done.go) — its agents that have stayed
// still for a while are stopped: the node quits the agent process and keeps its terminal, the shell it ran in (node
// retire.go, session.stop; #4754). Once that session is offline, or was already offline when the task completed, this
// sweep separately asks the node to close only the same task tab's verified idle shell (agent_terminal_close.go),
// regardless of close_ended_terminals. The todo keeps the agents (machine, session id, directory) and the node keeps
// how each was started (launcher, model, modes), so reading one goes on from its transcript and its terminal can be
// reopened by Resume.
//
// A done task's never-started agent can also be stopped at a startup screen. Agents that have run and wait for the
// user, those with background work, and those still linked to an open task are kept.

var (
	// taskCloseIdle is how long a done task's agent must have been still (and the task done) before it is closed.
	taskCloseIdle = taskUserIdle
	// taskCloseEvery is how often the assistant looks for agents to close (tests shorten them).
	taskCloseEvery = time.Minute
	// taskCloseRetry is how long a node's refusal stands for an agent that did not change: a node updated meanwhile
	// may close it now (a deploy restarts the hub first and the resident node once it is idle: the old one is asked,
	// which does not know session.retire).
	taskCloseRetry = 10 * time.Minute
	// taskCloseTerminalBatch bounds the inventory confirmations and retire requests the ended-terminal part of one
	// sweep can start. Candidates are ordered by when they were last checked, so repeated failures cannot starve the rest.
	taskCloseTerminalBatch = 5
)

// taskCloseRefusal is a node's refusal to close an agent: the session's updated_at then, when, and why.
type taskCloseRefusal struct {
	updated, at time.Time
	why         string
}

// taskCloseRefused: (machine, session) → its node's last refusal, so it is not asked every minute while nothing
// changed.
type taskCloseRefused map[[2]string]taskCloseRefusal

// doneSeen: (machine, session) → what the pass saw of a done task's agent since the task was done (#10311).
// Observation clocks start over at a manager restart. The stop evidence is loaded separately.
type doneSeen map[[2]string]doneSeenAgent

// doneSeenAgent is what the pass saw of one agent of a task done at done.
type doneSeenAgent struct {
	done time.Time // the task's done time it is about: a task done again later starts over
	// running is when the pass first saw it running in a pane, zero while it is stopped: its stillness counts from
	// no earlier, so an agent resumed with no message (its last step is old) is not stopped on the next pass.
	running time.Time
	stopped bool // seen stopped since the task was done, or stopped by this pass
	// lastStop is when this pass last confirmed a stop. A stale row older than it is retired for workspace cleanup;
	// newer activity is a resume and keeps the workspace open.
	lastStop time.Time
	// resumed: running again after that. Someone brought it back on purpose (the owner's Resume, a message that
	// resumed it): this pass leaves it to the idle rule (tasks_idle.go), which covers resumed agents.
	resumed bool
	// terminalClosed: this completion's ended shell was closed; do not ask again while the stale offline row remains.
	// Seeing the Agent running again starts a new end and clears it.
	terminalClosed bool
	// terminalMissing: the node confirmed with closed=false that no shell it can close remains. Like terminalClosed,
	// this lasts for this completion and is cleared when the Agent runs again.
	terminalMissing bool
	// terminalCheckedAt rotates the bounded terminal batch across all candidates, including ones whose owner was
	// active or whose fresh inventory failed; a few persistent failures never hold the queue at the front.
	terminalCheckedAt time.Time
}

func (s *Service) taskCloseLoop(ctx context.Context) {
	// A slow or disconnected node must not delay agent retirement.
	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		s.managedWorkspace().RunReclaim(ctx, &s.todos.reclaimWake, taskCloseEvery)
	}()
	defer func() { <-cleanupDone }()
	t := time.NewTicker(taskCloseEvery)
	defer t.Stop()
	refused := taskCloseRefused{}
	doneAgents := doneSeen{}
	spawnedAgents := doneSeen{}
	a2aDoneAgents := doneSeen{}
	idleSeen := idleSeen{}
	endedSeen := endedSeen{}
	var archived time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.closeDoneTaskAgents(ctx, refused, doneAgents)
		s.closeDoneSpawnedAgents(ctx, refused, spawnedAgents)
		s.closeDoneA2ASubagents(ctx, refused, a2aDoneAgents)
		s.closeIdleAgents(ctx, refused, doneAgents, idleSeen)
		s.closeEndedAgentTerminals(ctx, endedSeen) // Agents that quit, with close_ended_terminals on (agent_terminal_close.go)
		s.orphanWatch(ctx, time.Now())             // open to-dos whose agents are all gone (tasks_orphan.go)
		if now := time.Now(); now.Sub(archived) >= autoArchiveEvery {
			archived = now
			s.archiveClosedSessions(ctx, now) // closed sessions idle for days (agent_archive_auto.go)
		}
	}
}

// doneTaskAgent is an agent of a done task, with when the task was done.
type doneTaskAgent struct {
	todo, machine, session string
	doneAt                 time.Time
	// superseded: a later agent of the task took it over before the task was done (tasks_close_superseded.go).
	superseded bool
}

// doneTaskAgents are the agents still linked to tasks that are done, except those that count for an open todo now.
func (s *Service) doneTaskAgents() []doneTaskAgent {
	s.todos.mu.RLock()
	defer s.todos.mu.RUnlock()
	var out []doneTaskAgent
	for _, t := range s.todos.todos {
		if t.Origin == "" || t.DoneAt == nil {
			continue
		}
		for _, a := range t.Agents {
			if a.ReleasedAt != nil || a.DismissedAt != nil {
				continue
			}
			if _, open := s.todos.activeBySession[[2]string{a.MachineID, a.SessionID}]; open {
				continue
			}
			out = append(out, doneTaskAgent{todo: t.ID, machine: a.MachineID, session: a.SessionID, doneAt: *t.DoneAt})
		}
	}
	return out
}

// retirable says whether s, an agent of a task done at doneAt, may be closed now: running in a pane of the engine,
// still since both the task was done and its last step at least taskCloseIdle ago, and with nothing going on.
func retirable(s proto.Session, doneAt, now time.Time) bool {
	return retirableAfter(s, doneAt, now, taskCloseIdle)
}

// retirableAfter is retirable with the time the agent must have been still.
func retirableAfter(s proto.Session, doneAt, now time.Time, idle time.Duration) bool {
	isRuntime := runtimeCanClose(s)
	switch {
	case s.Assistant, s.Starting, !s.StartedByPersona, s.Archived:
		return false
	case !isRuntime && s.SourceKind != "":
		return false
	case s.Status == proto.StatusOffline || (!isRuntime && s.PaneID == ""):
		return false // not running: nothing to close
	case s.Status == proto.StatusWorking || s.Status == proto.StatusBlocked || s.Status == proto.StatusUnknown:
		return false // working, waiting, or the engine cannot tell
	case s.State == proto.StateWorking || s.State == proto.StateNeedsYou || s.PendingInteractions > 0:
		return false
	case taskAgentHasUnfinishedWork(s):
		return false // more to come, or something it runs that the user may be using
	}
	// Only agents a node quits with Ctrl+C in their pane (node retire.go stoppable), or runtime-backed sessions with
	// an explicit close capability (session.retire close_terminal). agy quits in panes too (#11087).
	if !isRuntime && s.Agent != "" && s.Agent != "claude" && s.Agent != "codex" && s.Agent != "traex" && s.Agent != "agy" {
		return false
	}
	last := doneAt
	if s.UpdatedAt.After(last) {
		last = s.UpdatedAt
	}
	return now.Sub(last) >= idle
}

func taskAgentHasUnfinishedWork(c proto.Session) bool {
	if len(c.Queued) > 0 || len(c.Background) > 0 || c.Loop != nil || len(c.Ports) > 0 {
		return true
	}
	for _, sa := range c.Subagents {
		if sa.Running {
			return true
		}
	}
	for _, w := range c.Workflows {
		if w.Running {
			return true
		}
	}
	return false
}

// closeDoneTaskAgents stops eligible agents of done tasks; refused remembers the sessions a node would not close,
// seen what each agent did since its task was done.
func (s *Service) closeDoneTaskAgents(ctx context.Context, refused taskCloseRefused, seen doneSeen) {
	if !s.todosLoaded() {
		return
	}
	defer s.archiveSupersededTaskAgents(ctx, time.Now()) // the agents a later agent took a task over from (tasks_close_superseded.go)
	if err := s.loadTaskCloseStops(ctx); err != nil {
		s.logf("completed task agents: load stop evidence: %v", err)
		return
	}
	defer s.closeDoneTaskSpaces(ctx, time.Now(), seen)
	defer s.saveTaskCloseStops(ctx)
	stops := &s.taskCloseStops
	agents := s.doneTaskAgents()
	if len(agents) == 0 {
		clear(seen)
		stops.prune(nil)
		return
	}
	now := time.Now()
	reachable := map[string]bool{}
	for _, d := range s.devices(ctx) {
		reachable[d.ID] = d.Reachable
	}
	lists := map[string]map[string]proto.Session{}
	terminalLists := map[string]doneTaskTerminalInventory{}
	var terminalCandidates []doneTaskTerminalCandidate
	terminalQueued := map[[2]string]bool{}
	done := make(map[[2]string]bool, len(agents))
	completions := make(map[string]time.Time, len(agents))
	for _, a := range agents {
		key := [2]string{a.machine, a.session}
		done[key] = true // an unreachable machine keeps what was seen
		id := a.stopKey()
		completions[id] = a.doneAt
		if !reachable[a.machine] {
			continue
		}
		c, ok := s.doneTaskAgentRow(ctx, lists, a)
		if !ok {
			continue
		}
		stopped := sameTaskCompletion(stops.completions[id], a.doneAt) || s.archivedStopAfterTaskDone(a)
		w := seen.see(key, a.doneAt, c, now, stopped)
		if w.stopped {
			stops.note(id, a.doneAt)
		}
		if doneTaskEndedTerminal(c) {
			if !w.terminalClosed && !w.terminalMissing && s.doneTaskAgentStillLinked(a) && !terminalQueued[key] {
				if r, ok := refused[key]; ok && r.updated.Equal(c.UpdatedAt) && now.Sub(r.at) < taskCloseRetry {
					continue
				}
				terminalCandidates = append(terminalCandidates, doneTaskTerminalCandidate{a: a, c: c, checkedAt: w.terminalCheckedAt})
				terminalQueued[key] = true
			}
			continue
		}
		if w.resumed || w.running.IsZero() {
			continue
		}
		since := a.doneAt
		if w.running.After(since) {
			since = w.running
		}
		startupBlocked := now.Sub(a.doneAt) >= taskCloseIdle && blockedAtTaskStartup(c)
		if !startupBlocked && (!retirable(c, since, now) || (runtimeCanClose(c) && !s.closeEndedTerminals(ctx))) {
			continue
		}
		if s.sessionActivityReason(ctx, a.machine, a.session, now) != "" {
			continue
		}
		if r, ok := refused[key]; ok && r.updated.Equal(c.UpdatedAt) && now.Sub(r.at) < taskCloseRetry {
			continue
		}
		if !s.doneTaskAgentStillLinked(a) {
			continue
		}
		if startupBlocked {
			cards := s.taskStartupScreenCards(a.machine, a.session)
			if len(cards) == 0 || len(cards) < c.PendingInteractions || !s.stopTaskStartup(ctx, refused, a, c, cards, now) {
				continue
			}
		} else if !s.retireAgent(ctx, refused, "task "+a.todo, a.machine, c, now) {
			continue
		}
		// Stopped by this pass: running again before a pass sees it stopped is a resume too.
		w.stopped, w.running, w.lastStop = true, time.Time{}, now
		seen[key] = w
		stops.note(id, a.doneAt)
		s.saveTaskCloseStops(ctx)
		if !startupBlocked {
			s.archiveRetiredTaskAgent(ctx, a, c)
		}
	}
	s.closeDoneTaskTerminalCandidates(ctx, now, refused, seen, terminalCandidates, terminalLists)
	for k := range seen {
		if !done[k] { // its task reopened, or the agent left it
			delete(seen, k)
		}
	}
	stops.prune(completions)
}

func blockedAtTaskStartup(c proto.Session) bool {
	return c.StartedByPersona && !c.Assistant && c.SourceKind == "" && !c.Starting && c.PaneID != "" &&
		c.Status == proto.StatusBlocked && c.State != proto.StateWorking && c.UpdatedAt.IsZero() &&
		!c.BackgroundWorking && !c.BackgroundWaiting && !taskAgentHasUnfinishedWork(c)
}

// doneTaskAgentStillLinked rechecks ownership after fetching the agent's row.
func (s *Service) doneTaskAgentStillLinked(a doneTaskAgent) bool {
	s.todos.mu.RLock()
	defer s.todos.mu.RUnlock()
	t := s.todos.todos[a.todo]
	_, open := s.todos.activeBySession[[2]string{a.machine, a.session}]
	if open || t == nil || t.Origin == "" || t.DoneAt == nil || !sameTaskCompletion(*t.DoneAt, a.doneAt) {
		return false
	}
	for _, link := range t.Agents {
		if link.MachineID == a.machine && link.SessionID == a.session && link.ReleasedAt == nil && link.DismissedAt == nil {
			return true
		}
	}
	return false
}

// taskStartupScreenCards requires positive evidence of a startup screen and preserves work or sensitive cards.
func (s *Service) taskStartupScreenCards(machine, session string) []string {
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	var ids []string
	for id, p := range s.fleet.interactions {
		ix := p.ix
		if ix.SessionID != session || !s.sameMachine(ix.MachineID, machine) {
			continue
		}
		if ix.Kind != proto.IxScreen || ix.Private || ix.Secret || len(ix.Fields) > 0 || p.claimed || p.prepared != nil {
			return nil
		}
		ids = append(ids, id)
	}
	return ids
}

func (s *Service) stopTaskStartup(ctx context.Context, refused taskCloseRefused, a doneTaskAgent, c proto.Session, cards []string, now time.Time) bool {
	cctx, cancel := s.retirementContext(ctx, a.machine, a.session)
	defer cancel()
	if cctx.Err() != nil {
		return false
	}
	params := map[string]any{"session_id": a.session}
	if err := s.call(cctx, a.machine, deviceSessionStop, params, nil); err != nil && !retirementPaneMissing(err) {
		s.noteTaskCloseError(refused, "task "+a.todo, a.machine, c, now, err)
		return false
	}
	delete(refused, [2]string{a.machine, a.session})
	s.endSessionCards(a.machine, a.session, cards...)
	s.logf("task %s: stopped agent %s/%s at its startup screen", a.todo, a.machine, a.session)
	return true
}

// see notes c, the row of an agent of a task done at done, and returns what has been seen of it by now.
func (seen doneSeen) see(key [2]string, done time.Time, c proto.Session, now time.Time, stopped bool) doneSeenAgent {
	w := seen[key]
	if !sameTaskCompletion(w.done, done) {
		w = doneSeenAgent{done: done}
	}
	w.stopped = w.stopped || stopped
	switch {
	case c.Starting: // still launching (the task was done before it started, #2954): neither stopped nor running yet
		w.terminalClosed, w.terminalMissing = false, false
	case c.Status == proto.StatusOffline || (!runtimeCanClose(c) && c.PaneID == ""):
		w.stopped, w.running = true, time.Time{}
	default:
		if w.stopped {
			w.resumed = true
		}
		w.terminalClosed, w.terminalMissing = false, false
		if w.running.IsZero() {
			w.running = now
		}
	}
	seen[key] = w
	return w
}

// doneTaskTerminalCandidate is one still-unsettled offline task agent. The cached row only earns it a place in the
// batch; a second inventory snapshot confirms it before any close request.
type doneTaskTerminalCandidate struct {
	a         doneTaskAgent
	c         proto.Session
	checkedAt time.Time
}

// closeDoneTaskTerminalCandidates handles at most taskCloseTerminalBatch candidates per sweep. Ordering by the last
// check, then by stable session identity, advances through the whole backlog even when the first candidates always
// fail. The inventory cache is local to this sweep and is populated only for candidates actually selected. On the
// fleet path it is the manager's latest node-list snapshot, not a new node request; the node's own pre-close check is
// the final authority.
func (s *Service) closeDoneTaskTerminalCandidates(ctx context.Context, now time.Time, refused taskCloseRefused,
	seen doneSeen, candidates []doneTaskTerminalCandidate, lists map[string]doneTaskTerminalInventory) {
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].checkedAt.Equal(candidates[j].checkedAt) {
			return candidates[i].checkedAt.Before(candidates[j].checkedAt)
		}
		if candidates[i].a.machine != candidates[j].a.machine {
			return candidates[i].a.machine < candidates[j].a.machine
		}
		return candidates[i].a.session < candidates[j].a.session
	})
	if len(candidates) > taskCloseTerminalBatch {
		candidates = candidates[:taskCloseTerminalBatch]
	}
	for _, candidate := range candidates {
		a := candidate.a
		key := [2]string{a.machine, a.session}
		w := seen[key]
		w.terminalCheckedAt = now
		seen[key] = w

		listed, found := s.doneTaskListedTerminalRow(ctx, a.machine, a.session, lists)
		if err := lists[a.machine].err; err != nil {
			refused[key] = taskCloseRefusal{updated: candidate.c.UpdatedAt, at: now, why: err.Error()}
			continue
		}
		if !found {
			// A complete list without this row is not the node's authoritative closed=false. Leave it unsettled; the
			// next pass can confirm it again if the row reappears.
			continue
		}
		if !doneTaskEndedTerminal(listed) {
			// The listed row may show a resume or changed provenance; update the completion state from it rather than
			// letting the stale cached row select the same candidate again on every pass.
			seen.see(key, a.doneAt, listed, now, false)
			continue
		}
		c := listed
		if r, ok := refused[key]; ok && r.updated.Equal(c.UpdatedAt) && now.Sub(r.at) < taskCloseRetry {
			continue
		}
		closed, attempted, err := s.closeDoneTaskTerminalIfStillSafe(ctx, a, c)
		if !attempted {
			continue
		}
		if err != nil {
			s.noteTaskCloseError(refused, "task "+a.todo, a.machine, c, now, err)
			// Network failures back off too; they must not become a request and log line every minute.
			refused[key] = taskCloseRefusal{updated: c.UpdatedAt, at: now, why: err.Error()}
			continue
		}
		delete(refused, key)
		w = seen[key]
		if closed {
			w.terminalClosed = true
			s.logf("task %s: closed agent %s/%s's ended terminal", a.todo, a.machine, a.session)
		} else {
			// The node authoritatively found no closeable shell. Do not ask again for this completion; a resume clears
			// terminalMissing through see and allows the next shell to be handled.
			w.terminalMissing = true
		}
		seen[key] = w
	}
}

// closeDoneTaskTerminalIfStillSafe closes an ended shell only when its task ownership and the owner's activity still
// allow it. The to-do writer protects the ownership recheck and fence installation; no storage read or node RPC runs
// under it. The fence stays held until the close returns so a reopen, reassignment or responsible-session write waits
// for the irreversible operation. Owner messages do not take that writer, hence the second activity read after the
// fence and immediately before the RPC; the node's recovery/input locks and exact shell checks guard the RPC itself.
func (s *Service) closeDoneTaskTerminalIfStillSafe(ctx context.Context, a doneTaskAgent, c proto.Session) (closed, attempted bool, err error) {
	if !s.doneTaskAgentStillLinked(a) || s.sessionActivityReason(ctx, a.machine, a.session, time.Now()) != "" {
		return false, false, nil
	}
	candidates := sessionCandidateIDs(a.session, c, true, c, true)
	s.todos.writing.Lock()
	if !s.doneTaskAgentStillLinked(a) {
		s.todos.writing.Unlock()
		return false, false, nil
	}
	release, _, ok := s.acquireIdleCloseFenceLocked(a.machine, candidates)
	s.todos.writing.Unlock()
	if !ok {
		return false, false, nil
	}
	defer release()
	if s.sessionActivityReason(ctx, a.machine, a.session, time.Now()) != "" {
		return false, false, nil
	}
	closed, err = s.closeEndedTerminal(ctx, a.machine, a.session, proto.StopUnknown)
	return closed, true, err
}

// doneTaskTerminalInventory is one complete machine inventory snapshot used to confirm stopped shells in a pass.
// On the fleet path this is the manager's cached node list, not a fresh node request; errors and a missing row remain
// unknown, never evidence that a terminal is safe to close.
type doneTaskTerminalInventory struct {
	rows map[string]proto.Session
	err  error
}

// doneTaskListedTerminalRow reloads a stopped task agent from the inventory snapshot for this pass. On the fleet path
// that snapshot is the manager's latest decorated node list; outside fleet it is a sessions.list RPC. It is a second
// local confirmation only, not proof of the node's current shell: closeEndedTerminal's node-side recheck is final.
// The caller inspects the inventory error and settles only the request, not a successful close.
func (s *Service) doneTaskListedTerminalRow(ctx context.Context, machine, session string,
	cache map[string]doneTaskTerminalInventory) (proto.Session, bool) {
	inv, loaded := cache[machine]
	if !loaded {
		list, err := s.listedSessions(ctx, machine)
		inv = doneTaskTerminalInventory{rows: make(map[string]proto.Session, len(list)), err: err}
		for _, c := range list {
			inv.rows[c.SessionID] = c
		}
		cache[machine] = inv
	}
	if inv.err != nil {
		return proto.Session{}, false
	}
	c, ok := inv.rows[session]
	return c, ok
}

// doneTaskAgentRow is a's session as the apps get it (the state and the cards waiting count). With the fleet in this
// process it is the row a's node lists, decorated alone (listedSession): one only the archive keeps is offline, never
// retirable, so a task done long ago whose agent's session is gone costs a lookup each pass, not its machine's whole
// list (#3197). Otherwise each machine is listed once a pass, into lists.
func (s *Service) doneTaskAgentRow(ctx context.Context, lists map[string]map[string]proto.Session, a doneTaskAgent) (proto.Session, bool) {
	if s.fleetOn() && a.machine != DeviceAll {
		m, ok := s.fleetMachine(a.machine)
		if !ok {
			return proto.Session{}, false // sessions.list: no such machine, no sessions
		}
		return s.listedSession(m.ID, a.session)
	}
	list, ok := lists[a.machine]
	if !ok {
		list = map[string]proto.Session{}
		got, _ := s.sessions(ctx, a.machine)
		for _, c := range got {
			list[c.SessionID] = c
		}
		lists[a.machine] = list
	}
	c, ok := list[a.session]
	return c, ok
}

// retireAgent asks c's node for a guarded automatic stop and remembers a
// refusal; who names the reason in the log. True when the node confirmed the agent is no longer running.
func (s *Service) retireAgent(ctx context.Context, refused taskCloseRefused, who, machine string, c proto.Session, now time.Time) bool {
	key := [2]string{machine, c.SessionID}
	var res struct {
		Stopped bool `json:"stopped"`
		Closed  bool `json:"closed"`
	}
	cctx, cancel := s.retirementContext(ctx, machine, c.SessionID)
	defer cancel()
	cause := proto.StopTaskCompleted
	if who == "idle" {
		cause = proto.StopIdle
	}
	if cctx.Err() != nil {
		return false
	}
	if runtimeCanClose(c) {
		if agentCloseBusy(c) || !s.closeEndedTerminals(ctx) {
			return false
		}
		closed, err := s.closeEndedTerminal(cctx, machine, c.SessionID, cause)
		if err != nil {
			s.noteTaskCloseError(refused, who, machine, c, now, err)
			return false
		}
		if !closed {
			return false
		}
		delete(refused, key)
		s.logf("%s: closed runtime agent %s/%s via session.retire (close_ended_terminals)", who, machine, c.SessionID)
		return true
	}
	// Both task and long-idle retirement honor close-on-end (#10355) through the guarded stop RPC.
	closeIt := !agentCloseBusy(c) && s.closeEndedTerminals(ctx)
	params := map[string]any{"session_id": c.SessionID, "retire": true, "stop_cause": cause}
	if closeIt {
		params["close_terminal"] = true
	}
	if err := s.call(cctx, machine, nodeproto.StopIfIdle, params, &res); err != nil && !retirementPaneMissing(err) {
		s.noteTaskCloseError(refused, who, machine, c, now, err)
		return false
	}
	delete(refused, key)
	switch {
	case res.Closed:
		s.logf("%s: closed agent %s/%s and its terminal (close_ended_terminals)", who, machine, c.SessionID)
	case res.Stopped:
		s.logf("%s: stopped agent %s/%s (its terminal stays)", who, machine, c.SessionID)
	}
	return true
}

func retirementPaneMissing(err error) bool {
	var re *rpc.Error
	if !errors.As(err, &re) {
		return false
	}
	if re.Code != "" {
		return re.Code == "pane_not_found"
	}
	// Older nodes sent herdr.Error as an uncoded RPC error, starting with the engine's exact code.
	return strings.HasPrefix(re.Message, "pane_not_found: ")
}

func (s *Service) noteTaskCloseError(refused taskCloseRefused, who, machine string, c proto.Session, now time.Time, err error) {
	var re *rpc.Error
	if errors.As(err, &re) { // a refusal, including an old peer without guarded stop: not again for a while
		key := [2]string{machine, c.SessionID}
		if prev, ok := refused[key]; !ok || prev.why != err.Error() {
			s.logf("%s: agent %s/%s left open: %v", who, machine, c.SessionID, err)
		}
		refused[key] = taskCloseRefusal{updated: c.UpdatedAt, at: now, why: err.Error()}
	} else {
		s.logf("%s: close agent %s/%s: %v", who, machine, c.SessionID, err)
	}
}

func (s *Service) archiveRetiredTaskAgent(ctx context.Context, a doneTaskAgent, c proto.Session) {
	// The inventory row predates session.stop. Read the node's saved result before
	// native archival removes that row; neither the request nor task closure proves a stop cause.
	var info struct {
		StopCause proto.StopCause `json:"stop_cause"`
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := s.call(cctx, a.machine, "session.info", map[string]any{"session_id": a.session}, &info)
	cancel()
	caps := &proto.SessionCapabilities{Read: true}
	if c.Capabilities != nil {
		caps.Terminal = c.Capabilities.Terminal
	}
	if err == nil {
		caps.StopCause = info.StopCause
	} else {
		s.logf("closed task agent %s/%s: stop provenance unavailable: %v", a.machine, short(a.session), err)
	}
	c.Capabilities = caps

	// session.stop can take seconds; new ownership or owner activity wins over
	// archiving the session the earlier snapshot said was safe to retire, including during the provenance read.
	t, ok := s.todoNow(a.todo)
	if !ok || t.DoneAt == nil || !sameTaskCompletion(*t.DoneAt, a.doneAt) {
		return
	}
	if open, _, _ := s.openTaskOf([2]string{a.machine, a.session}); open {
		return
	}
	if s.sessionActivityReason(ctx, a.machine, a.session, time.Now()) != "" {
		return
	}
	if !a.superseded { // the takeover stopped it, not the task's close: its row says what it says
		c.ReadOnlyReason = i18n.T(s.lang(ctx), "hub-agent_archives.task_closed")
	}
	rctx := withArchiveSource(ctx, &proto.ArchiveSource{
		Kind:   proto.ArchiveSourceTaskRetired,
		Action: proto.ArchiveActionTaskRetired,
		TodoID: proto.ArchiveTodoID(a.todo),
	})
	changedAt, err := s.noteAgentArchiveAt(rctx, c, true)
	if err != nil {
		s.logf("closed task agent %s/%s: archive: %v", c.MachineID, short(c.SessionID), err)
		return
	}
	c.ArchiveChangedAt = archiveChangedAt(changedAt)
	publishMark, err := s.noteAgentArchiveClosed(ctx, c, time.Now().UTC(), false)
	if err != nil {
		s.logf("closed task agent %s/%s: archive close reason: %v", c.MachineID, short(c.SessionID), err)
		s.publishList(c.MachineID) // the archive committed even when recording its close metadata failed
	} else if publishMark != 0 {
		s.publishListAtArchiveMark(c.MachineID, publishMark)
	}
}
