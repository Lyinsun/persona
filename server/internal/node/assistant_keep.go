package node

import (
	"log"
	"maps"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/execpolicy"
	"github.com/nwverse/persona/server/internal/osproc"
)

// A resident node keeps its headless conversations when the hub's connection ends (docs/operations/hub-restart.md "Chats not interrupted: hosting by the resident node"):
// a hub restart or a reconnect replaces the connection, and with it the Node serving it (attach.go), but the assistant
// processes go on — their turn, their background tasks and monitors — and the Node serving the next connection takes
// them over: what they say from then on reaches the new hub, the answer being generated included. Without a resident
// node (`node --stdio` serving the hub itself) the process ends with the connection, and so do they: Serve returns
// only once reapAssistants has stopped them and they have exited (stopAndWait), or they would go on without a node
// beside the processes the next node starts for the same conversations (#4259).

// liveAssistants is every headless assistant this process runs, whichever Node it reports to (AssistantsBusy).
var liveAssistants sync.Map // *assistantProc -> struct{}

// busyAssistant describes one live headless assistant that is answering, compacting or waiting on background work.
type busyAssistant struct {
	id         string
	busy       bool
	compacting bool
	tasks      int
}

// busyAssistants lists the live headless assistants whose turn, compaction or background work is active. It is a
// read-only activity inventory: the session-host handover never waits for these to clear before an update, because
// the conversations live in detached hosts and are handed over at the exit.
func busyAssistants() []busyAssistant {
	var out []busyAssistant
	liveAssistants.Range(func(k, _ any) bool {
		p := k.(*assistantProc)
		p.mu.Lock()
		if p.alive() && (p.busy || p.compacting || len(p.tasks) > 0) {
			out = append(out, busyAssistant{
				id:         p.id,
				busy:       p.busy,
				compacting: p.compacting,
				tasks:      len(p.tasks),
			})
		}
		p.mu.Unlock()
		return true
	})
	return out
}

// AssistantsBusy reports whether any live headless assistant is answering or waiting on its background tasks or
// monitors. It is a read-only activity signal for diagnostics and tests; the update and reload paths no longer block
// on it because runner-hosted conversations are handed over instead of being stopped.
func AssistantsBusy() bool {
	return len(busyAssistants()) > 0
}

// keeperStopGrace is how long stopAndWait gives conversations to end on SIGTERM before it kills their process
// groups; keeperKillWait bounds the wait after that SIGKILL. Variables so tests can shorten them.
var (
	keeperStopGrace = 5 * time.Second
	keeperKillWait  = 2 * time.Second
)

// stopAll ends what is kept: the resident node itself is ending (stopAndWait).
//
// At a hot exit (ArmRunnerHandover) the runner-hosted conversations go to the next node process instead, through the
// handover state machine (handOffRunners), before the cache pool closes: closing a runner's cache would stop its runner.
func (k *assistantKeeper) stopAll() {
	k.mu.Lock()
	kept := k.procs
	k.procs = map[string]*assistantProc{}
	k.recoveryOwners = map[string]*recoverySource{}
	warm := k.cacheWarm
	k.mu.Unlock()
	procs := make([]*assistantProc, 0, len(kept))
	for _, p := range kept {
		procs = append(procs, p)
	}
	procs = k.handOffRunners(procs)
	if warm != nil {
		warm.close()
	}
	if left := stopAndWait(procs); left > 0 {
		log.Printf("node: %d kept conversations still running after SIGKILL", left)
	}
}

// stopAndWait stops procs and returns once they have exited; the number still running after SIGKILL. Its caller's
// process ends right after (a resident node exiting or exec'ing, nodecmd runResident; a node whose connection ended,
// Serve), and the SIGKILL fallback stop() leaves to a goroutine goes with it, so a conversation that ignores SIGTERM
// would go on orphaned, holding its gate and files. Nothing else will finish the job: it waits for them, kills the
// process groups of those still running after keeperStopGrace, and waits for those too.
func stopAndWait(procs []*assistantProc) int {
	var running []*assistantProc
	for _, p := range procs {
		p.stop()
		if p.exited != nil && (p.runner != nil || p.cmd != nil && p.cmd.Process != nil) { // never started: nothing to wait for
			running = append(running, p)
		}
	}
	left := waitExited(running, keeperStopGrace)
	for _, p := range left {
		if p.runner != nil {
			_ = p.runner.signal(true)
		} else {
			_ = osproc.StopGroup(p.cmd.Process.Pid, true)
		}
	}
	return len(waitExited(left, keeperKillWait))
}

// waitExited waits up to within for every process in procs to exit and returns the ones still running. exited closes
// only after cmd.Wait has reaped the process, so the pid of one still running, and with it its process group, cannot
// have been reused: killing that group reaches nobody else.
func waitExited(procs []*assistantProc, within time.Duration) (left []*assistantProc) {
	if len(procs) == 0 {
		return nil
	}
	timer := time.NewTimer(within)
	defer timer.Stop()
	for i, p := range procs {
		select {
		case <-p.exited:
		case <-timer.C:
			for _, q := range procs[i:] {
				if q.alive() {
					left = append(left, q)
				}
			}
			return left
		}
	}
	return nil
}

// assistantKeeper holds the conversations between two connections of a resident node.
type recoverySource struct {
	mu         *sync.Mutex
	recoveries map[string]*assistantTurnRecovery
}

type assistantKeeper struct {
	cacheWarm      *assistantCachePool
	mu             sync.Mutex
	procs          map[string]*assistantProc
	stoppedTasks   map[string]*assistantProc
	recoveryOwners map[string]*recoverySource    // each kept process's previous Node, holding any recovery under its mu
	fallbacks      map[string]*assistantFallback // the conversations' holds on a fallback (assistant_fallback_hold.go)
	unavailable    map[string]time.Time          // models a recovery found the gateway does not serve, by launcher

	policy   *execpolicy.Snapshot
	launches execpolicy.Launches

	// gp is the process's gate proxy: the conversations kept hold their addresses at it (Node.gates, gateproxy.go).
	gp *gateProxy
}

func newAssistantKeeper() *assistantKeeper {
	return &assistantKeeper{procs: map[string]*assistantProc{}, recoveryOwners: map[string]*recoverySource{}}
}

// keep takes the conversations of a Node whose connection ended; the ones it cannot keep are returned, to be stopped.
// Recovery stays in the old Node's closed map until adopt, so a result in the gap can still be queued without a data race.
func (k *assistantKeeper) keep(owner *Node, procs map[string]*assistantProc) (stop []*assistantProc) {
	k.mu.Lock()
	defer k.mu.Unlock()
	// handOverAssistants holds owner.mu. Preserve recognition of existing gate and CLI commands, but none of their allows.
	// A first failure can arrive between keep and adopt. Share the same
	// recovery table even when the conversation had no failure at disconnect.
	if owner.recoveries == nil {
		owner.recoveries = map[string]*assistantTurnRecovery{}
	}
	source := &recoverySource{&owner.mu, owner.recoveries}
	owner.policy.Invalidate()
	snapshot := owner.policy.Snapshot()
	k.policy = &snapshot
	k.launches.Merge(owner.policy.Launches())
	for id, p := range procs {
		if (p.agent == "claude" || p.agent == "codex" || p.agent == traexAgent) && p.attributable() {
			k.procs[id] = p
			k.recoveryOwners[id] = source
		} else {
			k.rememberPendingTaskStopLocked(p)
			keepLaunch(&k.launches, p)
			stop = append(stop, p)
			delete(k.recoveryOwners, id)
		}
	}
	return stop
}

// keepFallbacks takes an ended connection's holds on a fallback, and the models found unavailable, for the next one:
// a hub restart does not move the conversations back onto a model that refused them or does not exist. The caller holds the owner's mu (the order keep takes them in).
func (k *assistantKeeper) keepFallbacks(fallbacks map[string]*assistantFallback, unavailable map[string]time.Time) {
	if len(fallbacks) == 0 && len(unavailable) == 0 {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(fallbacks) > 0 && k.fallbacks == nil {
		k.fallbacks = map[string]*assistantFallback{}
	}
	for id, f := range fallbacks {
		k.fallbacks[id] = f
	}
	if len(unavailable) > 0 && k.unavailable == nil {
		k.unavailable = map[string]time.Time{}
	}
	for key, until := range unavailable {
		k.unavailable[key] = until
	}
}

// carryRecovery checks whether the next adoption will take p's recovery from owner's closed map. owner.mu is held.
func (k *assistantKeeper) carryRecovery(p *assistantProc, owner *Node) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	src := k.recoveryOwners[p.id]
	return k.procs[p.id] == p && src != nil && src.mu == &owner.mu
}

// adopt hands what is kept to the Node serving the new connection, including the remaining per-model retry budget.
func (k *assistantKeeper) adopt(n *Node) []*assistantProc {
	k.mu.Lock()
	kept := maps.Clone(k.procs)
	recoveryOwners := maps.Clone(k.recoveryOwners)
	fallbacks, unavailable := k.fallbacks, k.unavailable
	k.fallbacks, k.unavailable = nil, nil
	snapshot := k.policy
	k.policy = nil
	k.mu.Unlock()
	if snapshot != nil {
		n.policy.Handover(*snapshot)
	}
	if len(unavailable) > 0 {
		n.mu.Lock()
		if n.unavailable == nil {
			n.unavailable = map[string]time.Time{}
		}
		for key, until := range unavailable {
			n.unavailable[key] = until
		}
		n.mu.Unlock()
	}
	if len(fallbacks) > 0 {
		n.mu.Lock()
		if n.fallbacks == nil {
			n.fallbacks = map[string]*assistantFallback{}
		}
		for id, f := range fallbacks {
			n.fallbacks[id] = f
		}
		n.mu.Unlock()
	}
	var out []*assistantProc
	var resume []adoptedFailure
	for id, p := range kept {
		previous := recoveryOwners[id]
		if previous != nil && previous.mu == &n.mu {
			previous = nil // tests and embedders do not normally readopt into the same Node
		}
		if previous != nil {
			previous.mu.Lock()
		}
		n.mu.Lock()
		k.mu.Lock()
		if k.procs[id] != p || !p.attributable() {
			if k.procs[id] == p {
				k.rememberPendingTaskStopLocked(p)
				keepLaunch(&n.policy, p)
				delete(k.procs, id)
				delete(k.recoveryOwners, id)
			}
			k.mu.Unlock()
			n.mu.Unlock()
			if previous != nil {
				previous.mu.Unlock()
			}
			continue
		}
		var r *assistantTurnRecovery
		var pending *assistantPendingFailure
		if previous != nil {
			r = previous.recoveries[id]
			if r != nil {
				pending = r.pending
				p.mu.Lock()
				busy := p.busy
				p.mu.Unlock()
				if r.finished || (!busy && pending == nil) {
					r = nil // a result completed between handover and adoption; there is nothing left to recover
				} else {
					r.running, r.done, r.proc = false, nil, p // pending stays until resumeAdoptedFailures: it still holds the turn
				}
				delete(previous.recoveries, id)
			}
		}
		installed := n.installAdoptedLocked(id, p, r)
		if !installed {
			k.rememberPendingTaskStopLocked(p)
			keepLaunch(&n.policy, p)
		}
		delete(k.procs, id)
		delete(k.recoveryOwners, id)
		k.mu.Unlock()
		n.mu.Unlock()
		if !installed && r != nil {
			previous.recoveries[id] = r // left where it was, as for a process found dead before the handover
		}
		if previous != nil {
			previous.mu.Unlock()
		}
		if !installed {
			continue
		}
		out = append(out, p)
		if pending != nil && r != nil {
			resume = append(resume, adoptedFailure{p, r, pending})
		}
	}
	n.mu.Lock()
	k.mu.Lock()
	// Last, so a process that exited while this ran (forget) is in it too.
	// The keeper's, from this process's own connections, goes first over what the new Node read from the record.
	n.policy.Adopt(&k.launches)
	k.mu.Unlock()
	n.adoptedFailures = append(n.adoptedFailures, resume...)
	n.mu.Unlock()
	return out
}

// installAdoptedLocked makes n the owner of a kept process and puts it in n's tables, with r its turn recovery (nil
// for none), unless it has exited meanwhile: false then, and nothing of it is in n's tables. n.mu is held.
//
// The process may exit at any point of adopt. Its exit (detachReaped) marks it reaped before it reads its owner, and
// this reads reaped after storing the owner: either this sees it reaped and leaves it out, or the exit sees n and takes
// it out of n's tables once n.mu is free. A dead process never stays in the process directory or the provisional index, where its pid, once the
// system gives it to another process, would name the conversation (localAssistantRoots).
func (n *Node) installAdoptedLocked(id string, p *assistantProc, r *assistantTurnRecovery) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.owner.Bind(n)
	if !p.attributable() {
		return false
	}
	var key string
	if p.cx != nil {
		key = p.cx.key
	}
	n.processes.Register(id, key, p)
	if r != nil {
		if n.recoveries == nil {
			n.recoveries = map[string]*assistantTurnRecovery{}
		}
		n.recoveries[id] = r
	}
	return true
}

// adoptedFailure is a failed turn a handover carried, with its recovery and the result to resume it from.
type adoptedFailure struct {
	p       *assistantProc
	r       *assistantTurnRecovery
	failure *assistantPendingFailure
}

// resumeAdoptedFailures goes on with the failures adopt carried, once the session state has loaded (startState): a
// send before it would read an empty state (no guest restrictions, no main flag, no launcher) and write it back (#3495).
// Without the state, or when one cannot go on, the failure is published as final.
func (n *Node) resumeAdoptedFailures(loaded bool) {
	n.mu.Lock()
	resume := n.adoptedFailures
	n.adoptedFailures = nil
	n.mu.Unlock()
	for _, item := range resume {
		n.mu.Lock()
		if n.recoveries[item.p.id] == item.r {
			item.r.pending = nil // going on from it now
		}
		n.mu.Unlock()
		if !loaded || !n.recoverAssistantResultFor(item.p, item.r, true, item.failure.text, item.failure.kinds...) {
			n.finishAssistantRecovery(item.p, item.r)
		}
	}
}

// forget drops a kept process that exited between two connections.
func (k *assistantKeeper) forget(p *assistantProc) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.procs[p.id] == p {
		k.rememberPendingTaskStopLocked(p)
		keepLaunch(&k.launches, p)
		delete(k.procs, p.id)
		delete(k.recoveryOwners, p.id)
	}
}

func (k *assistantKeeper) rememberPendingTaskStopLocked(p *assistantProc) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.taskStopPending {
		k.rememberTaskStopLocked(p)
	}
}

func (k *assistantKeeper) rememberTaskStopLocked(p *assistantProc) {
	if k.stoppedTasks == nil {
		k.stoppedTasks = make(map[string]*assistantProc)
	}
	k.stoppedTasks[p.id] = p
}

// ownerOr is the Node a process reports to: the one serving the hub now if it was taken over, else n (which started
// it).
func (p *assistantProc) ownerOr(n *Node) *Node {
	if o := p.owner.Load(); o != nil {
		return o
	}
	return n
}

// resumeAssistants: the Node serving a new connection took kept conversations over. Their state goes to the hub
// (which lost nothing it had been told, but this Node's state starts from what the hub has), and the text being
// generated is sent again so an app that reconnects sees the answer go on where it was.
func (n *Node) resumeAssistants(adopted []*assistantProc) {
	n.persistAdoptedCodexTasks(adopted)
	for _, p := range adopted {
		p.mu.Lock()
		tasks := append([]string(nil), p.tasks...)
		text := p.partial.String()
		busy := p.busy
		p.mu.Unlock()
		if p.cx != nil {
			p.cx.scheduleTaskSync(false)
		} else {
			n.rememberTasks(p.id, tasks)
		}
		if busy && text != "" {
			n.emitDelta(p.id, text)
		}
	}
	if len(adopted) > 0 {
		n.logger.Printf("took over %d running conversations from the last hub connection", len(adopted))
		n.notifySessions()
	}
}

func (n *Node) persistAdoptedCodexTasks(adopted []*assistantProc) {
	for _, p := range adopted {
		if p.cx != nil {
			p.cx.updateTaskInventory(func(owner *Node, current, _ bool) bool {
				return current && owner == n && !p.stopped.Load() && !p.taskStopPending &&
					(p.tasksObserved || p.tasks != nil || p.turnInterrupted)
			})
		}
	}
}

func (n *Node) clearKeptStopTaskInventories() {
	k := n.keeper
	if k == nil {
		return
	}
	n.state.persistMu.Lock()
	defer n.state.persistMu.Unlock()
	n.mu.Lock()
	if n.recoveryClosed {
		n.mu.Unlock()
		return
	}
	k.mu.Lock()
	stopped := k.stoppedTasks
	k.stoppedTasks = nil
	for id, p := range stopped {
		if n.processes.Session(id) != nil && n.processes.Session(id) != p {
			delete(stopped, id)
		}
	}
	k.mu.Unlock()
	n.mu.Unlock()
	for id, p := range stopped {
		n.state.updatePersistLocked(id, backgroundTaskState(p, nil))
	}
}

// handOverAssistants leaves this Node's conversations to the next connection (Serve's end, before the next one
// starts: attach.go waits for it) and stops what cannot be kept.
func (n *Node) handOverAssistants() {
	n.mu.Lock()
	n.recoveryClosed = true
	recovering := make([]string, 0, len(n.recoveries))
	for id := range n.recoveries {
		recovering = append(recovering, id)
	}
	n.mu.Unlock()
	for _, id := range recovering {
		for {
			n.mu.Lock()
			r := n.recoveries[id]
			var done chan struct{}
			if r != nil {
				done = r.done
			}
			n.mu.Unlock()
			if r == nil || done == nil {
				break
			}
			<-done // the active send has delivered or the chain has published its final state; no old sender remains
		}
		// Also serialize with any ordinary in-flight send before the process changes owner.
		unlock := n.execution().Writes().Take(id)
		unlock()
	}
	n.mu.Lock()
	stop := n.keeper.keep(n, n.processes.Drain())
	n.keeper.keepFallbacks(n.fallbacks, n.unavailable)
	n.fallbacks, n.unavailable = nil, nil

	n.mu.Unlock()
	for _, p := range stop {
		p.stop()
	}
}
