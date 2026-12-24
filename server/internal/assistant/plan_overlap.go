package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/custody"
	"github.com/nwverse/persona/server/internal/assistant/dispatchmatch"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/deeplink"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

const (
	ownerOverlapOverrideReason = "Owner confirmed separate start"
	planOverlapCacheTTL        = 2 * time.Minute
	planOverlapRefreshDebounce = 150 * time.Millisecond
	planOverlapRefreshTimeout  = 20 * time.Second
	justLinkedAgentGrace       = 15 * time.Second
)

type planOverlapCache struct {
	version  uint64
	overlaps []assistantwire.PlanTaskOverlap
	at       time.Time
}

type planStartOptions struct {
	skipIndices         []int
	allowOverlapIndices []int
	shareDelegation     *devicewire.ShareDelegationRequest
}

func planStartOptionsFromInput(skipIndices, allowOverlapIndices []int) planStartOptions {
	return planStartOptions{
		skipIndices:         slices.Clone(skipIndices),
		allowOverlapIndices: slices.Clone(allowOverlapIndices),
	}
}

func (o planStartOptions) validate(taskCount int) (skipSet, allowSet map[int]bool, err error) {
	if len(o.skipIndices) > 0 {
		skipSet = make(map[int]bool, len(o.skipIndices))
		for _, idx := range o.skipIndices {
			if idx < 0 || idx >= taskCount {
				return nil, nil, fmt.Errorf("skip_indices contains out-of-range task index %d", idx)
			}
			skipSet[idx] = true
		}
	}
	if len(o.allowOverlapIndices) > 0 {
		allowSet = make(map[int]bool, len(o.allowOverlapIndices))
		for _, idx := range o.allowOverlapIndices {
			if idx < 0 || idx >= taskCount {
				return nil, nil, fmt.Errorf("allow_overlap_indices contains out-of-range task index %d", idx)
			}
			if skipSet[idx] {
				return nil, nil, fmt.Errorf("task index %d cannot be in both skip_indices and allow_overlap_indices", idx)
			}
			allowSet[idx] = true
		}
	}
	return skipSet, allowSet, nil
}

type planOverlapConflict struct {
	taskIndex    int
	certainty    assistantwire.PlanOverlapCertainty
	todo         wireids.TodoID
	extraTodos   []wireids.TodoID
	matching     string // every matching to-do in one line, when there are several
	todoTitle    string
	todoURL      string
	todoState    assistantwire.PlanOverlapTodoState
	hardIdentity bool
	err          error
}

type planOverlapConflictsError struct {
	plan      *TaskPlan
	conflicts []planOverlapConflict
}

func (e *planOverlapConflictsError) Error() string {
	if len(e.conflicts) == 0 {
		return "plan overlaps existing work"
	}
	if e.conflicts[0].err != nil {
		return e.conflicts[0].err.Error()
	}
	return "plan overlaps existing work"
}

func (e *planOverlapConflictsError) Unwrap() error {
	if len(e.conflicts) > 0 {
		return e.conflicts[0].err
	}
	return nil
}

type planOverlapMatch struct {
	overlap      assistantwire.PlanTaskOverlap
	hardIdentity bool
	similar      bool // picked by the semantic check, not by an id, a title or a binding
	todo         Todo
}

func (s *Service) bumpTodoOverlapVersion() uint64 {
	s.tasks.mu.Lock()
	s.tasks.todoVersion++
	v := s.tasks.todoVersion
	s.tasks.mu.Unlock()
	return v
}

func (s *Service) currentTodoOverlapVersion() uint64 {
	s.tasks.mu.Lock()
	v := s.tasks.todoVersion
	s.tasks.mu.Unlock()
	return v
}

func (s *Service) setPlanOverlapCache(planID string, version uint64, overlaps []assistantwire.PlanTaskOverlap) bool {
	if planID == "" {
		return false
	}
	cloned := slices.Clone(overlaps)
	slices.SortFunc(cloned, func(a, b assistantwire.PlanTaskOverlap) int {
		return a.TaskIndex - b.TaskIndex
	})
	s.tasks.mu.Lock()
	defer s.tasks.mu.Unlock()
	prev, had := s.tasks.overlapCache[planID]
	changed := !had || !slices.Equal(prev.overlaps, cloned)
	if len(cloned) == 0 {
		delete(s.tasks.overlapCache, planID)
		return had && len(prev.overlaps) > 0
	}
	s.tasks.overlapCache[planID] = planOverlapCache{
		version:  version,
		overlaps: cloned,
		at:       time.Now(),
	}
	return changed
}

func (s *Service) clearPlanOverlapCache(planID string) {
	if planID == "" {
		return
	}
	s.tasks.mu.Lock()
	delete(s.tasks.overlapCache, planID)
	s.tasks.mu.Unlock()
}

func (s *Service) cachedPlanOverlaps(planID string) []assistantwire.PlanTaskOverlap {
	if planID == "" {
		return nil
	}
	s.tasks.mu.Lock()
	ver := s.tasks.todoVersion
	entry, ok := s.tasks.overlapCache[planID]
	s.tasks.mu.Unlock()
	if !ok || entry.version != ver || time.Since(entry.at) > planOverlapCacheTTL {
		return nil
	}
	return slices.Clone(entry.overlaps)
}

func (s *Service) planOverlapTodoURL(ctx context.Context, id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if u := todoLink(s.webBase(ctx), id); u != "" {
		return u
	}
	return deeplink.Todo(id)
}

func (s *Service) todoOverlapState(ctx context.Context, t Todo) assistantwire.PlanOverlapTodoState {
	if t.DoneAt != nil && !t.failedStart() {
		return assistantwire.PlanOverlapTodoStateDone
	}
	working := false
	for _, a := range t.Agents {
		if a.ReleasedAt != nil || a.DismissedAt != nil || a.StartError != "" {
			continue
		}
		_, c, err := s.findAgent(ctx, a.MachineID, a.SessionID)
		if err != nil {
			if errors.Is(err, errAgentStateUnknown) || (!a.LinkedAt.IsZero() && time.Since(a.LinkedAt) <= justLinkedAgentGrace && t.PlanID != "") {
				working = true
			}
			continue
		}
		if c.State == proto.StateNeedsYou {
			return assistantwire.PlanOverlapTodoStateNeedsYou
		}
		if c.Status == proto.StatusWorking || c.State == proto.StateWorking {
			working = true
		}
	}
	if working {
		return assistantwire.PlanOverlapTodoStateWorking
	}
	if t.Supervision != nil && t.Supervision.state(t) == reviewUserCheck {
		return assistantwire.PlanOverlapTodoStateNeedsYou
	}
	return assistantwire.PlanOverlapTodoStateWaiting
}

// todoHasActiveAgent reports whether t is an open, non-cancelled, non-failed-start to-do with a live working or
// waiting-on-user agent (fixing the gap where reusableDispatchAgent excluded StateWorking).
func (s *Service) todoHasActiveAgent(ctx context.Context, t Todo) bool {
	if t.DoneAt != nil || t.Cancelled() || t.failedStart() {
		return false
	}
	for _, a := range t.Agents {
		if a.ReleasedAt != nil || a.DismissedAt != nil || a.StartError != "" {
			continue
		}
		_, c, err := s.findAgent(ctx, a.MachineID, a.SessionID)
		if err != nil {
			// During the brief window between linkTodoAgent and the node's session-list push, or when the
			// agent's live state is unknown, fail closed and treat the task as still having an active agent.
			if errors.Is(err, errAgentStateUnknown) || (!a.LinkedAt.IsZero() && time.Since(a.LinkedAt) <= justLinkedAgentGrace && t.PlanID != "") {
				return true
			}
			continue
		}
		if c.Status == proto.StatusWorking || c.State == proto.StateWorking || c.State == proto.StateNeedsYou {
			return true
		}
	}
	return false
}

func (s *Service) cachedTaskRepo(machine, dir string) string {
	machine = strings.TrimSpace(machine)
	dir = strings.TrimSpace(dir)
	if machine == "" || dir == "" {
		return ""
	}
	key := taskDirCacheKey(machine, dir)
	now := s.taskMetaNow()
	s.tasks.dirMeta.worktree.mu.Lock()
	entry, ok := s.tasks.dirMeta.worktree.entries[key]
	s.tasks.dirMeta.worktree.mu.Unlock()
	if !ok || (!entry.exp.IsZero() && now.After(entry.exp)) {
		return ""
	}
	return strings.TrimSpace(repoOfStatus(entry.val))
}

func cleanScopePath(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	if strings.Contains(dir, "\\") && !strings.HasPrefix(dir, "/") {
		return strings.ToLower(filepath.Clean(dir))
	}
	return path.Clean(strings.ReplaceAll(dir, "\\", "/"))
}

func isScratchDir(dir string) bool {
	if dir == "" {
		return false
	}
	clean := strings.ReplaceAll(strings.TrimSpace(dir), "\\", "/")
	return strings.Contains(clean, "/scratch/todo_")
}

func (s *Service) samePlanScopeMachine(ctx context.Context, a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if s.sameMachine(a, b) || strings.EqualFold(a, b) {
		return true
	}
	ma, okA := s.machineByName(ctx, a)
	mb, okB := s.machineByName(ctx, b)
	if okA && okB && ma.ID != "" && ma.ID == mb.ID {
		return true
	}
	if okA && strings.EqualFold(ma.ID, b) {
		return true
	}
	if okB && strings.EqualFold(mb.ID, a) {
		return true
	}
	return false
}

func sameOriginOrDirection(self string, task PlanTask, todo Todo) bool {
	taskDir := strings.TrimSpace(task.DirectionID)
	todoDir := strings.TrimSpace(todo.DirectionID)
	if taskDir != "" && todoDir != "" {
		return taskDir == todoDir
	}
	if self != "" && todo.Origin == self {
		return true
	}
	if self != "" && todoDir != "" && todoDir == self {
		return true
	}
	if taskDir != "" && todo.Origin == taskDir {
		return true
	}
	return false
}

// effectiveScopeMatches reports whether task and todo target the same effective workspace scope:
//   - Same resolved Git Repo when both sides have one
//   - Same Machine + Cwd when both target non-scratch folders
//   - Same Project + Direction/Origin (and Machine when set) when both use scratch workspaces or neither names a folder
//
// Cross-repo and cross-folder matches return false so they remain suspected rather than auto-dismissed. So does a
// host directory (hostDir: the home, "/", /tmp), where unrelated work starts: it is no folder scope, and a repository
// rooted at one (a home kept in Git) is no repository scope.
func (s *Service) effectiveScopeMatches(ctx context.Context, self string, task PlanTask, todo Todo) bool {
	isHost := s.hostDirs(ctx)
	taskMachine := strings.TrimSpace(task.Machine)
	taskDir := cleanScopePath(taskRunDir(task))
	taskScratch := task.scratchWorkspace() || isScratchDir(taskDir)
	taskHost := !taskScratch && taskDir != "" && isHost(taskMachine, taskDir)
	taskRepo := cleanScopePath(task.Repo)
	if taskRepo == "" && !taskScratch && taskDir != "" {
		taskRepo = cleanScopePath(s.cachedTaskRepo(taskMachine, taskDir))
	}
	if taskHost || taskRepo != "" && isHost(taskMachine, taskRepo) {
		taskRepo = ""
	}

	type machineDir struct {
		machine string
		dir     string
		host    bool
	}
	var todoRepos []string
	var todoDirs []machineDir
	var todoMachines []string
	todoHasScratch := false
	for _, a := range todo.Agents {
		if a.ReleasedAt != nil || a.DismissedAt != nil || a.StartError != "" {
			continue
		}
		m := strings.TrimSpace(a.MachineID)
		if m != "" {
			todoMachines = append(todoMachines, m)
		}
		d := cleanScopePath(a.Cwd)
		if d == "" {
			continue
		}
		if isScratchDir(d) {
			todoHasScratch = true
			continue
		}
		todoDirs = append(todoDirs, machineDir{machine: m, dir: d, host: isHost(m, d)})
		if r := cleanScopePath(s.cachedTaskRepo(m, d)); r != "" && !isHost(m, r) {
			todoRepos = append(todoRepos, r)
		}
	}

	// 1. Resolved Git repository scope takes precedence when both sides know their repo.
	if taskRepo != "" && len(todoRepos) > 0 {
		return slices.Contains(todoRepos, taskRepo)
	}

	// 2. Both tasks run in per-todo scratch folders: match on project + direction/origin (+ machine if set).
	if taskScratch && todoHasScratch {
		if !strings.EqualFold(strings.TrimSpace(task.Project), strings.TrimSpace(todo.Project)) {
			return false
		}
		if !sameOriginOrDirection(self, task, todo) {
			return false
		}
		if taskMachine != "" && len(todoMachines) > 0 {
			return slices.ContainsFunc(todoMachines, func(m string) bool { return s.samePlanScopeMachine(ctx, taskMachine, m) })
		}
		return true
	}

	// 3. Both tasks name concrete non-scratch folders: require matching directory (and machine when known). A host
	//    directory on either side matches nothing; rule 4 still does not apply, since a folder was named.
	if !taskScratch && taskDir != "" && len(todoDirs) > 0 {
		for _, td := range todoDirs {
			if taskHost || td.host || td.dir != taskDir {
				continue
			}
			if taskMachine == "" || td.machine == "" || s.samePlanScopeMachine(ctx, taskMachine, td.machine) {
				return true
			}
		}
		return false
	}

	// 4. Neither side has concrete folder/repo scope: match on project + direction/origin (+ machine if set).
	if !taskScratch && taskRepo == "" && taskDir == "" && !todoHasScratch && len(todoRepos) == 0 && len(todoDirs) == 0 {
		if !strings.EqualFold(strings.TrimSpace(task.Project), strings.TrimSpace(todo.Project)) {
			return false
		}
		if !sameOriginOrDirection(self, task, todo) {
			return false
		}
		if taskMachine != "" && len(todoMachines) > 0 {
			return slices.ContainsFunc(todoMachines, func(m string) bool { return s.samePlanScopeMachine(ctx, taskMachine, m) })
		}
		return true
	}

	return false
}

func (s *Service) overlapCandidateTodos(ctx context.Context) []Todo {
	if s.ensureTodosLoaded(ctx) != nil {
		return nil
	}
	s.todos.mu.RLock()
	todos := make([]Todo, 0, len(s.todos.todos))
	for _, t := range s.todos.todos {
		if isAskTodo(t.ID) || t.Cancelled() || t.failedStart() {
			continue
		}
		if t.DoneAt != nil && time.Since(*t.DoneAt) > dispatchRecentClose {
			continue
		}
		todos = append(todos, copyTodoLocked(t))
	}
	s.todos.mu.RUnlock()
	slices.SortFunc(todos, newestTodoFirst)
	return todos
}

func newestTodoFirst(a, b Todo) int {
	return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), strings.Compare(a.ID, b.ID))
}

func (s *Service) makeOverlapMatch(ctx context.Context, taskIndex int, certainty assistantwire.PlanOverlapCertainty, hardIdentity bool, todo Todo) planOverlapMatch {
	return planOverlapMatch{
		overlap: assistantwire.PlanTaskOverlap{
			TaskIndex: taskIndex,
			Certainty: certainty,
			TodoID:    wireids.TodoID(todo.ID),
			TodoTitle: strings.TrimSpace(todo.Title),
			TodoURL:   s.planOverlapTodoURL(ctx, todo.ID),
			TodoState: s.todoOverlapState(ctx, todo),
		},
		hardIdentity: hardIdentity,
		todo:         todo,
	}
}

// deterministicTaskOverlap is the strongest of deterministicTaskOverlaps, or nil.
func (s *Service) deterministicTaskOverlap(ctx context.Context, self, excludePlanID string, taskIndex int, task PlanTask, candidates []Todo) *planOverlapMatch {
	if matches := s.deterministicTaskOverlaps(ctx, self, excludePlanID, taskIndex, task, candidates); len(matches) > 0 {
		return &matches[0]
	}
	return nil
}

// deterministicTaskOverlaps is the O(N) in-memory matcher: confirmed overlaps may auto-reconcile, suspected ones need
// review. A task that names the to-do it reuses is checked against that one only; any other gets every reserved, Inbox
// and same-title match, strongest first (orderOverlapMatches).
func (s *Service) deterministicTaskOverlaps(ctx context.Context, self, excludePlanID string, taskIndex int, task PlanTask, candidates []Todo) []planOverlapMatch {
	if task.Skipped || strings.TrimSpace(task.Continues) != "" {
		return nil
	}

	// 1. Explicit ReuseTodo: only confirmed overlap if reusableTodo rejects it because the target is already active
	//    or closed for good (never flag an unstarted open todo that ReuseTodo is meant to take over).
	if reuseID := strings.TrimSpace(task.ReuseTodo); reuseID != "" {
		todo, ok, err := s.todo(ctx, reuseID)
		if err == nil && ok && !todo.Cancelled() && !todo.failedStart() {
			if _, reuseErr := s.reusableTodo(ctx, self, reuseID, false); reuseErr != nil {
				if todo.closedForGood() || s.todoHasActiveAgent(ctx, todo) {
					return []planOverlapMatch{s.makeOverlapMatch(ctx, taskIndex, assistantwire.PlanOverlapCertaintyConfirmed, true, todo)}
				}
			}
		}
		return nil
	}

	var matches []planOverlapMatch

	// 2. ReservedTodoID already exists as a live or completed non-cancelled to-do outside this plan.
	if reservedID := strings.TrimSpace(task.ReservedTodoID); reservedID != "" {
		todo, ok, err := s.todo(ctx, reservedID)
		if err == nil && ok && !todo.Cancelled() && !todo.failedStart() && (excludePlanID == "" || todo.PlanID != excludePlanID) {
			matches = append(matches, s.makeOverlapMatch(ctx, taskIndex, assistantwire.PlanOverlapCertaintyConfirmed, true, todo))
		}
	}

	// 3. Strong InboxItem identity match against an open non-cancelled to-do.
	if inboxID := strings.TrimSpace(task.InboxItem); inboxID != "" {
		for _, todo := range candidates {
			if todo.DoneAt != nil || (excludePlanID != "" && todo.PlanID == excludePlanID) {
				continue
			}
			if todo.InboxItem == inboxID {
				matches = append(matches, s.makeOverlapMatch(ctx, taskIndex, assistantwire.PlanOverlapCertaintyConfirmed, true, todo))
			}
		}
	}

	var req *BriefRequest
	if task.Brief != nil {
		req = task.Brief.Request
	}
	distinct := distinctReasonMap(task)
	for _, todo := range candidates {
		if excludePlanID != "" && todo.PlanID == excludePlanID {
			continue
		}
		if dispatchmatch.Covered(todo.ID, distinct) {
			continue
		}

		// 4. Same originating user message (conversation, message_id): only a same-title repeat is an overlap.
		// Different tasks split from one message are siblings; dispatch_reuse carries their nonblocking reminder.
		if s.sameDispatchRequest(req, todo) {
			if dispatchmatch.SameTitle(task.Title, todo.Title) {
				matches = append(matches, s.makeOverlapMatch(ctx, taskIndex, assistantwire.PlanOverlapCertaintyConfirmed, false, todo))
			}
			continue
		}

		// 5. Exact normalized title match against an active or recently done reusable to-do.
		if !dispatchmatch.SameTitle(task.Title, todo.Title) {
			continue
		}
		if todo.DoneAt == nil {
			active := s.todoHasActiveAgent(ctx, todo)
			reusable := !active && s.reusableDispatchAgent(ctx, todo)
			if !active && !reusable {
				continue
			}
			certainty := assistantwire.PlanOverlapCertaintySuspected
			if sameOriginOrDirection(self, task, todo) && s.effectiveScopeMatches(ctx, self, task, todo) {
				certainty = assistantwire.PlanOverlapCertaintyConfirmed
			}
			matches = append(matches, s.makeOverlapMatch(ctx, taskIndex, certainty, false, todo))
		} else if time.Since(*todo.DoneAt) <= dispatchRecentClose && s.reusableDispatchAgent(ctx, todo) {
			matches = append(matches, s.makeOverlapMatch(ctx, taskIndex, assistantwire.PlanOverlapCertaintySuspected, false, todo))
		}
	}
	return orderOverlapMatches(matches)
}

// planOverlaps computes per-task overlaps for an open plan using strictly O(N) in-memory deterministic checks merged
// with any fresh cached suspected overlaps (from background refresh or a prior start conflict). Never invokes an LLM.
func (s *Service) planOverlaps(ctx context.Context, p *TaskPlan) []assistantwire.PlanTaskOverlap {
	if p == nil || p.State != planOpen || len(p.Tasks) == 0 {
		return nil
	}
	candidates := s.overlapCandidateTodos(ctx)
	byIdx := map[int]assistantwire.PlanTaskOverlap{}
	for i, task := range p.Tasks {
		if task.Skipped {
			continue
		}
		if match := s.deterministicTaskOverlap(ctx, p.Conversation, p.ID, i, task, candidates); match != nil {
			byIdx[i] = match.overlap
		}
	}
	for _, cached := range s.cachedPlanOverlaps(p.ID) {
		if cached.TaskIndex < 0 || cached.TaskIndex >= len(p.Tasks) || p.Tasks[cached.TaskIndex].Skipped {
			continue
		}
		if _, exists := byIdx[cached.TaskIndex]; exists {
			continue
		}
		if cached.TodoID != "" {
			todo, ok := s.todoNow(string(cached.TodoID))
			if !ok || todo.Cancelled() || todo.failedStart() {
				continue
			}
			cached.TodoState = s.todoOverlapState(ctx, todo)
			if cached.TodoTitle == "" {
				cached.TodoTitle = strings.TrimSpace(todo.Title)
			}
			cached.TodoURL = s.planOverlapTodoURL(ctx, todo.ID)
		}
		byIdx[cached.TaskIndex] = cached
	}
	if len(byIdx) == 0 {
		return nil
	}
	out := make([]assistantwire.PlanTaskOverlap, 0, len(byIdx))
	for _, ov := range byIdx {
		out = append(out, ov)
	}
	slices.SortFunc(out, func(a, b assistantwire.PlanTaskOverlap) int {
		return a.TaskIndex - b.TaskIndex
	})
	return out
}

func (s *Service) movePlanCAS(ctx context.Context, p *TaskPlan, from string, previous time.Time) (bool, error) {
	st := s.store()
	if st == nil {
		return s.movePlanVersion(ctx, p, from, &previous)
	}
	if _, ok := st.(interface {
		UpdateTaskPlanIfUnchanged(context.Context, string, string, string, json.RawMessage, time.Time, time.Time) (bool, error)
	}); ok {
		return s.movePlanVersion(ctx, p, from, &previous)
	}
	return s.movePlan(ctx, p, from)
}

// reconcileOpenPlansForTodo automatically marks confirmed-covered tasks on any open plan when a covering to-do
// starts or links an agent. If every task on an open plan is now covered, the plan transitions to dismissed with
// resolution="covered" and is broadcast so clients immediately remove it from "Needs you".
func (s *Service) reconcileOpenPlansForTodo(ctx context.Context, todo Todo) {
	if todo.ID == "" || todo.Cancelled() || todo.failedStart() {
		return
	}
	plans, err := s.openTaskPlans(ctx)
	if err != nil || len(plans) == 0 {
		return
	}
	single := []Todo{todo}
	var allCandidates []Todo
	for _, p := range plans {
		if p == nil || p.State != planOpen || len(p.Tasks) == 0 || (todo.PlanID != "" && p.ID == todo.PlanID) {
			continue
		}
		hasMatch := false
		for i, task := range p.Tasks {
			if task.Skipped {
				continue
			}
			if m := s.deterministicTaskOverlap(ctx, p.Conversation, p.ID, i, task, single); m != nil && m.overlap.Certainty == assistantwire.PlanOverlapCertaintyConfirmed {
				hasMatch = true
				break
			}
		}
		if !hasMatch {
			continue
		}
		if allCandidates == nil {
			allCandidates = s.overlapCandidateTodos(ctx)
		}
		s.tasks.planEdits.acquire(p.ID)
		cur, loadErr := s.loadPlan(ctx, p.ID)
		if loadErr != nil || cur == nil || cur.State != planOpen {
			s.tasks.planEdits.release(p.ID)
			continue
		}
		changed := false
		for i := range cur.Tasks {
			if cur.Tasks[i].Skipped {
				continue
			}
			m := s.deterministicTaskOverlap(ctx, cur.Conversation, cur.ID, i, cur.Tasks[i], allCandidates)
			if m != nil && m.overlap.Certainty == assistantwire.PlanOverlapCertaintyConfirmed {
				cur.Tasks[i].Skipped = true
				cur.Tasks[i].CoveredBy = &assistantwire.PlanTaskCoveredBy{
					TodoID:    m.overlap.TodoID,
					TodoTitle: m.overlap.TodoTitle,
					TodoURL:   m.overlap.TodoURL,
					Auto:      true,
				}
				changed = true
			}
		}
		if !changed {
			s.tasks.planEdits.release(p.ID)
			continue
		}
		allSkipped := true
		for _, t := range cur.Tasks {
			if !t.Skipped {
				allSkipped = false
				break
			}
		}
		if allSkipped {
			cur.State = planDismissed
			cur.Resolution = planResolution(cur)
		}
		prevUpdated := cur.UpdatedAt
		now := time.Now()
		if !now.After(prevUpdated) {
			now = prevUpdated.Add(time.Nanosecond)
		}
		cur.UpdatedAt = now
		moved, moveErr := s.movePlanCAS(ctx, cur, planOpen, prevUpdated)
		if moveErr == nil && moved {
			if cur.State != planOpen {
				s.clearPlanOverlapCache(cur.ID)
			}
			s.publishTaskPlan(ctx, cur)
		}
		s.tasks.planEdits.release(p.ID)
	}
}

// scheduleOpenPlanSuspectedRefresh triggers a bounded, debounced background refresh of slow suspected overlaps
// (repository link duplicates and semantic similarity) for open plans in conversation, deduplicated by
// (conversation, todoVersion). Only runs while s.running is active so unit tests never leak background goroutines.
func (s *Service) scheduleOpenPlanSuspectedRefresh(conversation string) {
	conversation = strings.TrimSpace(conversation)
	if conversation == "" {
		return
	}
	runCtxPtr := s.running.Load()
	if runCtxPtr == nil || *runCtxPtr == nil {
		return
	}
	baseCtx := *runCtxPtr
	s.tasks.mu.Lock()
	ver := s.tasks.todoVersion
	if last, ok := s.tasks.overlapRefresh[conversation]; ok && last == ver {
		s.tasks.mu.Unlock()
		return
	}
	s.tasks.overlapRefresh[conversation] = ver
	s.tasks.mu.Unlock()

	go func() {
		timer := time.NewTimer(planOverlapRefreshDebounce)
		defer timer.Stop()
		select {
		case <-baseCtx.Done():
			return
		case <-timer.C:
		}
		ctx, cancel := context.WithTimeout(baseCtx, planOverlapRefreshTimeout)
		defer cancel()
		s.refreshOpenPlanSuspectedOverlaps(ctx, conversation, ver)
	}()
}

func (s *Service) refreshOpenPlanSuspectedOverlaps(ctx context.Context, conversation string, version uint64) {
	plans, err := s.conversationPlans(ctx, conversation)
	if err != nil {
		return
	}
	candidates := s.overlapCandidateTodos(ctx)
	for _, p := range plans {
		if p == nil || p.State != planOpen || len(p.Tasks) == 0 {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		skip := make(map[int]bool, len(p.Tasks))
		for i, t := range p.Tasks {
			if t.Skipped {
				skip[i] = true
				continue
			}
			if s.deterministicTaskOverlap(ctx, p.Conversation, p.ID, i, t, candidates) != nil {
				skip[i] = true
			}
		}
		var suspected []assistantwire.PlanTaskOverlap
		if repoConflicts, _, repoErr := s.checkPlanRepositoryDuplicatesAll(ctx, p.Tasks, skip, false); repoErr == nil && len(repoConflicts) > 0 {
			for _, c := range repoConflicts {
				skip[c.taskIndex] = true
				suspected = append(suspected, assistantwire.PlanTaskOverlap{
					TaskIndex: c.taskIndex,
					Certainty: assistantwire.PlanOverlapCertaintySuspected,
					TodoID:    c.todo,
					TodoTitle: c.todoTitle,
					TodoURL:   c.todoURL,
					TodoState: c.todoState,
				})
			}
		}
		for i, t := range p.Tasks {
			if skip[i] || strings.TrimSpace(t.Continues) != "" || strings.TrimSpace(t.ReuseTodo) != "" {
				continue
			}
			var req *BriefRequest
			if t.Brief != nil {
				req = t.Brief.Request
			}
			// The cache holds blocking overlaps only: a sibling reminder is given again when the plan starts.
			if matches, _, err := s.dispatchReuseMatches(ctx, p.Conversation, p.ID, i, t, req, nil); err == nil && len(matches) > 0 {
				suspected = append(suspected, matches[0].overlap)
			}
		}
		if s.currentTodoOverlapVersion() != version {
			return
		}
		if s.setPlanOverlapCache(p.ID, version, suspected) {
			s.publishTaskPlan(ctx, p)
		}
	}
}

func (s *Service) planConflictsToOverlaps(ctx context.Context, conflicts []planOverlapConflict) []assistantwire.PlanTaskOverlap {
	return s.planConflictsToOverlapsHelper(ctx, conflicts)
}

func (s *Service) planConflictsToOverlapsHelper(ctx context.Context, conflicts []planOverlapConflict) []assistantwire.PlanTaskOverlap {
	if len(conflicts) == 0 {
		return nil
	}
	out := make([]assistantwire.PlanTaskOverlap, 0, len(conflicts))
	for _, c := range conflicts {
		u := c.todoURL
		if u == "" && c.todo != "" {
			u = s.planOverlapTodoURL(ctx, string(c.todo))
		}
		out = append(out, assistantwire.PlanTaskOverlap{
			TaskIndex: c.taskIndex,
			Certainty: c.certainty,
			TodoID:    c.todo,
			TodoTitle: strings.TrimSpace(c.todoTitle),
			TodoURL:   u,
			TodoState: c.todoState,
		})
	}
	slices.SortFunc(out, func(a, b assistantwire.PlanTaskOverlap) int {
		return a.TaskIndex - b.TaskIndex
	})
	return out
}

// overlapAuthorizedAgentSendTarget returns the agent_send target label and whether caller is authorized to send to
// todo's active agent(s) (design G12). Callers without authorization are not advised to use agent_send.
func (s *Service) overlapAuthorizedAgentSendTarget(ctx context.Context, caller string, todo Todo) (string, bool) {
	var active []TodoAgent
	for _, agent := range todo.Agents {
		if agent.DismissedAt == nil && agent.SessionID != "" && (agent.active() || todo.DoneAt != nil && time.Since(*todo.DoneAt) <= dispatchRecentClose) {
			active = append(active, agent)
		}
	}
	if caller == "" {
		if len(active) == 1 {
			return fmt.Sprintf("machine=%s session_id=%s", active[0].MachineID, active[0].SessionID), true
		}
		return "its Agent", true
	}
	var allowed []TodoAgent
	for _, agent := range active {
		targetSpace := ""
		if row, ok := s.session(ctx, agent.MachineID, agent.SessionID); ok {
			targetSpace = runSpace(row)
		}
		if s.custodyAuthorize(ctx, "", caller, agent.MachineID, agent.SessionID, targetSpace, custody.ActionSend()).Allows() {
			allowed = append(allowed, agent)
		}
	}
	if len(allowed) == 0 {
		return "", false
	}
	if len(allowed) == 1 {
		return fmt.Sprintf("machine=%s session_id=%s", allowed[0].MachineID, allowed[0].SessionID), true
	}
	return "its Agent", true
}

// taskOverlapConflict collects everything a new task overlaps, as at most one conflict that names every match, and the
// reminder the task carries if it may start. Every matcher runs whatever the others found: only then does the strongest
// match decide between covering the task and refusing it. found holds the deterministic matches the caller already has,
// repo the task's repository-link conflict.
func (s *Service) taskOverlapConflict(ctx context.Context, self, excludePlanID string, i int, task PlanTask, request *BriefRequest, found []planOverlapMatch, repo *planOverlapConflict) (*planOverlapConflict, string, error) {
	known := slices.Clone(found)
	if repo != nil {
		for _, id := range append([]wireids.TodoID{repo.todo}, repo.extraTodos...) {
			if todo, ok := s.todoNow(string(id)); ok {
				known = append(known, s.makeOverlapMatch(ctx, i, repo.certainty, repo.hardIdentity, todo))
			}
		}
	}
	matches, notice, err := s.dispatchReuseMatches(ctx, self, excludePlanID, i, task, request, known)
	if err != nil {
		return nil, "", err
	}
	if repo != nil && len(found) == 0 && len(matches) == len(known) {
		return repo, notice, nil // nothing beyond the shared links: its own wording names them
	}
	if len(matches) == 0 {
		return nil, notice, nil
	}
	first := matches[0]
	conflict := &planOverlapConflict{
		taskIndex:    i,
		certainty:    first.overlap.Certainty,
		todo:         first.overlap.TodoID,
		todoTitle:    first.overlap.TodoTitle,
		todoURL:      first.overlap.TodoURL,
		todoState:    first.overlap.TodoState,
		hardIdentity: first.hardIdentity,
		err:          s.dispatchOverlapError(ctx, self, task, matches),
	}
	if len(matches) > 1 {
		todos := make([]Todo, 0, len(matches))
		for _, m := range matches {
			todos = append(todos, m.todo)
		}
		conflict.matching = listOverlapTodos(todos)
		for _, m := range matches[1:] {
			conflict.extraTodos = append(conflict.extraTodos, m.overlap.TodoID)
		}
	}
	return conflict, notice, nil
}

func conflictsByTask(conflicts []planOverlapConflict) map[int]*planOverlapConflict {
	byIdx := make(map[int]*planOverlapConflict, len(conflicts))
	for i := range conflicts {
		byIdx[conflicts[i].taskIndex] = &conflicts[i]
	}
	return byIdx
}

// warnTask puts one line for the caller of Start on the task (the HTTP answer) and into the tool call's warnings.
func warnTask(ctx context.Context, task *PlanTask, warning string) {
	task.schedulerWarnings = append(task.schedulerWarnings, warning)
	addPlacementWarning(ctx, warning)
}

func appendDistinctFrom(task *PlanTask, todoID, reason string) {
	if task == nil || todoID == "" || reason == "" {
		return
	}
	for _, existing := range task.DistinctFrom {
		if strings.TrimSpace(existing.TodoID) == todoID {
			return
		}
	}
	task.DistinctFrom = append(task.DistinctFrom, TaskDistinctFrom{TodoID: todoID, Reason: reason})
}

func (s *Service) resolvePlanStartOverlaps(ctx context.Context, p *TaskPlan, from string, retryVersion *time.Time, opts planStartOptions) (settled bool, _ *TaskPlan, _ error) {
	skipSet, allowSet, optErr := opts.validate(len(p.Tasks))
	if optErr != nil {
		return false, nil, planInvalid{optErr}
	}
	prevUpdated := p.UpdatedAt
	if retryVersion != nil {
		prevUpdated = *retryVersion
	}
	candidates := s.overlapCandidateTodos(ctx)
	cachedByIdx := map[int]assistantwire.PlanTaskOverlap{}
	for _, ov := range s.cachedPlanOverlaps(p.ID) {
		cachedByIdx[ov.TaskIndex] = ov
	}

	for i := range p.Tasks {
		if !skipSet[i] || p.Tasks[i].Skipped {
			continue
		}
		if p.Tasks[i].CoveredBy == nil {
			if m := s.deterministicTaskOverlap(ctx, p.Conversation, p.ID, i, p.Tasks[i], candidates); m != nil {
				p.Tasks[i].CoveredBy = &assistantwire.PlanTaskCoveredBy{
					TodoID:    m.overlap.TodoID,
					TodoTitle: m.overlap.TodoTitle,
					TodoURL:   m.overlap.TodoURL,
					Auto:      false,
				}
			} else if ov, ok := cachedByIdx[i]; ok && ov.TodoID != "" {
				p.Tasks[i].CoveredBy = &assistantwire.PlanTaskCoveredBy{
					TodoID:    ov.TodoID,
					TodoTitle: ov.TodoTitle,
					TodoURL:   ov.TodoURL,
					Auto:      false,
				}
			}
		}
		p.Tasks[i].Skipped = true
	}

	repoConflicts, _, repoErr := s.checkPlanRepositoryDuplicatesAll(ctx, p.Tasks, nil, s.modelLedOrchestration(ctx))
	if repoErr != nil {
		return false, nil, planInvalid{repoErr}
	}
	repoByIdx := conflictsByTask(repoConflicts)

	var conflicts []planOverlapConflict
	notices := make([]string, len(p.Tasks))
	for i := range p.Tasks {
		if p.Tasks[i].Skipped {
			continue
		}
		var req *BriefRequest
		if p.Tasks[i].Brief != nil {
			req = p.Tasks[i].Brief.Request
		}
		found := s.deterministicTaskOverlaps(ctx, p.Conversation, p.ID, i, p.Tasks[i], candidates)
		conflict, notice, err := s.taskOverlapConflict(ctx, p.Conversation, p.ID, i, p.Tasks[i], req, found, repoByIdx[i])
		if err != nil {
			return false, nil, err
		}
		notices[i] = notice
		if conflict != nil {
			conflicts = append(conflicts, *conflict)
		}
	}

	autoCoveredAny := false
	var blocking []planOverlapConflict
	for _, c := range conflicts {
		if c.certainty == assistantwire.PlanOverlapCertaintyConfirmed {
			p.Tasks[c.taskIndex].Skipped = true
			p.Tasks[c.taskIndex].CoveredBy = &assistantwire.PlanTaskCoveredBy{
				TodoID:    c.todo,
				TodoTitle: c.todoTitle,
				TodoURL:   c.todoURL,
				Auto:      true,
			}
			if c.matching != "" { // the card names one covering to-do; the answer names the rest
				warnTask(ctx, &p.Tasks[c.taskIndex], fmt.Sprintf("Task %d (%s) was not started: to-do %s (%q) already covers it. All matching to-dos: %s.",
					c.taskIndex+1, p.Tasks[c.taskIndex].Title, c.todo, c.todoTitle, c.matching))
			}
			autoCoveredAny = true
			continue
		}
		if allowSet[c.taskIndex] && ownerStarts(ctx) && !c.hardIdentity && c.todo != "" {
			appendDistinctFrom(&p.Tasks[c.taskIndex], string(c.todo), ownerOverlapOverrideReason)
			for _, extraID := range c.extraTodos {
				if extraID != "" {
					appendDistinctFrom(&p.Tasks[c.taskIndex], string(extraID), ownerOverlapOverrideReason)
				}
			}
			continue
		}
		blocking = append(blocking, c)
	}

	if len(blocking) > 0 {
		s.setPlanOverlapCache(p.ID, s.currentTodoOverlapVersion(), s.planConflictsToOverlaps(ctx, blocking))
		if autoCoveredAny && from == planOpen {
			now := time.Now()
			if !now.After(prevUpdated) {
				now = prevUpdated.Add(time.Nanosecond)
			}
			p.UpdatedAt = now
			if moved, moveErr := s.movePlanCAS(ctx, p, from, prevUpdated); moveErr == nil && moved {
				s.publishTaskPlan(ctx, p)
			}
		}
		return false, nil, planInvalid{&planOverlapConflictsError{
			plan:      s.planWithSpace(ctx, p),
			conflicts: blocking,
		}}
	}

	remaining := 0
	for i := range p.Tasks {
		if p.Tasks[i].Skipped {
			continue
		}
		remaining++
		// Same-message siblings bound since the plan was saved: the task starts, the Start result says so.
		if notices[i] != "" {
			warnTask(ctx, &p.Tasks[i], notices[i])
		}
	}
	if remaining == 0 {
		p.State = planDismissed
		p.Resolution = planResolution(p)
		now := time.Now()
		if !now.After(prevUpdated) {
			now = prevUpdated.Add(time.Nanosecond)
		}
		p.UpdatedAt = now
		moved, moveErr := s.movePlanCAS(ctx, p, from, prevUpdated)
		if moveErr != nil {
			return false, nil, moveErr
		}
		if !moved {
			if ownerStarts(ctx) {
				current, loadErr := s.loadPlan(ctx, p.ID)
				if loadErr == nil && current != nil && current.State == planDismissed && current.Resolution == planResolutionCovered {
					return true, current, nil
				}
			}
			return false, nil, errPlanNotOpen
		}
		s.clearPlanOverlapCache(p.ID)
		s.publishTaskPlan(ctx, p)
		return true, p, nil
	}

	return false, nil, nil
}

// rewriteSkippedIntraPlanDeps rebinds or drops intra-plan After and PartOf references pointing to skipped tasks'
// ReservedTodoIDs so downstream tasks do not wait forever on tasks that were never created.
func rewriteSkippedIntraPlanDeps(tasks []PlanTask) {
	if len(tasks) == 0 {
		return
	}
	// Map each skipped task's ReservedTodoID to its replacement covering TodoID (or "" to drop).
	replacements := map[string]string{}
	for _, t := range tasks {
		if !t.Skipped || strings.TrimSpace(t.ReservedTodoID) == "" {
			continue
		}
		rep := ""
		if t.CoveredBy != nil && t.CoveredBy.TodoID != "" {
			rep = string(t.CoveredBy.TodoID)
		}
		replacements[strings.TrimSpace(t.ReservedTodoID)] = rep
	}
	if len(replacements) == 0 {
		return
	}
	for i := range tasks {
		if tasks[i].Skipped {
			continue
		}
		if po := strings.TrimSpace(tasks[i].PartOf); po != "" {
			if rep, skipped := replacements[po]; skipped {
				tasks[i].PartOf = rep
			}
		}
		if len(tasks[i].After) > 0 {
			next := make([]string, 0, len(tasks[i].After))
			seen := make(map[string]bool, len(tasks[i].After))
			for _, id := range tasks[i].After {
				trimmed := strings.TrimSpace(id)
				if trimmed == "" {
					continue
				}
				if rep, skipped := replacements[trimmed]; skipped {
					if rep == "" || seen[rep] {
						continue
					}
					seen[rep] = true
					next = append(next, rep)
					continue
				}
				if seen[trimmed] {
					continue
				}
				seen[trimmed] = true
				next = append(next, trimmed)
			}
			tasks[i].After = next
		}
	}
}
