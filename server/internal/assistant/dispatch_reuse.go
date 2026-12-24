package assistant

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/dispatchmatch"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// dispatchOverlap keeps the full tool guidance while allowing a task card or HTTP start response to name the
// existing task in plain language.
type dispatchOverlap struct {
	error
	todoID       string
	todoTitle    string
	taskIndex    int
	certainty    assistantwire.PlanOverlapCertainty
	todoState    assistantwire.PlanOverlapTodoState
	hardIdentity bool
	extraTodos   []wireids.TodoID
}

func (e dispatchOverlap) Unwrap() error { return e.error }

// checkDispatchOverlaps requires a choice for every exact match, shared repository link or high-confidence overlap
// before task_plan or agent_start dispatches anything. The answer carries what may proceed with a word of warning.
// request is read only when a task is new work.
func (s *Service) checkDispatchOverlaps(ctx context.Context, self string, tasks []PlanTask, request func() *BriefRequest) ([]string, error) {
	conflicts, warnings, err := s.checkPlanRepositoryDuplicatesAll(ctx, tasks, nil, s.modelLedOrchestration(ctx))
	if err != nil {
		return nil, err
	}
	repo := conflictsByTask(conflicts)
	for i, task := range tasks {
		if task.Continues != "" || task.ReuseTodo != "" {
			continue
		}
		conflict, notice, err := s.taskOverlapConflict(ctx, self, "", i, task, request(), nil, repo[i])
		if err != nil {
			return nil, err
		}
		if conflict != nil {
			return nil, conflict.err
		}
		if notice != "" {
			warnings = append(warnings, notice)
		}
	}
	return warnings, nil
}

// dispatchReuseMatches adds to known (what another matcher already found for this task) every to-do the caller has not
// declared separate: repeated titles, to-dos bound to the same Inbox item, the one the semantic check picks when nothing
// else blocks, and the to-dos the request names. Several named to-dos alone are only context, but they join a refusal
// that is given anyway. All of them come back at once so one refusal can name them all, strongest first. The notice
// names same-message siblings; it never blocks and is returned beside the matches because an owner may still allow those.
func (s *Service) dispatchReuseMatches(ctx context.Context, self, excludePlanID string, taskIndex int, task PlanTask, request *BriefRequest, known []planOverlapMatch) ([]planOverlapMatch, string, error) {
	if task.Skipped || task.ReuseTodo != "" || strings.TrimSpace(task.Continues) != "" || self == "" {
		return orderOverlapMatches(known), "", nil
	}
	if request == nil && task.InboxItem == "" && task.Title == "" && task.Goal == "" && task.Prompt == "" {
		return orderOverlapMatches(known), "", nil
	}
	if err := s.ensureTodosLoaded(ctx); err != nil {
		return nil, "", fmt.Errorf("cannot check the existing task: %w; nothing was dispatched", err)
	}

	var tokens []string
	if request != nil {
		tokens = strings.FieldsFunc(request.Text, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
		})
	}
	s.todos.mu.RLock()
	var eligible []Todo
	for _, todo := range s.todos.todos {
		if todo.Cancelled() || todo.failedStart() || (excludePlanID != "" && todo.PlanID == excludePlanID) {
			continue
		}
		if todo.Origin == self || todo.Supervision != nil && todo.Supervision.Supervisor == self {
			eligible = append(eligible, copyTodoLocked(todo))
		}
	}
	s.todos.mu.RUnlock()
	slices.SortFunc(eligible, newestTodoFirst)

	matches := slices.Clone(known)
	reasons := distinctReasonMap(task)
	add := func(todo Todo, certainty assistantwire.PlanOverlapCertainty, hardIdentity, similar bool) {
		if s.declaredSeparate(ctx, reasons, todo) {
			return
		}
		match := s.makeOverlapMatch(ctx, taskIndex, certainty, hardIdentity, todo)
		match.similar = similar
		matches = append(matches, match)
	}

	// Exact active/reusable title matches are deterministic evidence; a declaration alone creates no match. A
	// declaration clears only its own candidate, never request, Inbox or semantic matches of another one.
	remaining := eligible[:0]
	for _, todo := range eligible {
		titleMatch := dispatchmatch.SameTitle(task.Title, todo.Title)
		sameRequest := titleMatch && s.sameDispatchRequest(request, todo)
		activeSameTitle := titleMatch && todo.DoneAt == nil && s.todoHasActiveAgent(ctx, todo)
		reusableSameTitle := titleMatch && (todo.DoneAt == nil || time.Since(*todo.DoneAt) <= dispatchRecentClose) && s.reusableDispatchAgent(ctx, todo)
		if !activeSameTitle && !reusableSameTitle && !sameRequest {
			remaining = append(remaining, todo)
			continue
		}
		certainty := assistantwire.PlanOverlapCertaintySuspected
		sameInbox := sameInboxItem(task, todo)
		if todo.DoneAt == nil && (sameInbox || sameRequest || sameOriginOrDirection(self, task, todo) && s.effectiveScopeMatches(ctx, self, task, todo)) {
			certainty = assistantwire.PlanOverlapCertaintyConfirmed
		}
		add(todo, certainty, sameInbox, false)
	}
	eligible = remaining

	var named, bound, siblings []Todo
	for _, todo := range eligible {
		explicit := requestNamesTodo(tokens, todo)
		if explicit {
			named = append(named, todo)
		}
		switch {
		case sameInboxItem(task, todo):
			bound = append(bound, todo)
		case !explicit && s.sameDispatchRequest(request, todo):
			// A different task split from the same user message is a sibling, not an identity match. Keep it for
			// the semantic check below and remind the caller.
			siblings = append(siblings, todo)
		}
	}
	notice := dispatchSiblingNotice(siblings)
	for _, todo := range bound {
		add(todo, assistantwire.PlanOverlapCertaintyConfirmed, true, false)
	}
	// One identity the caller declared separate settles the question; several IDs can be mentioned for context, so the
	// proposed work itself is still compared.
	if len(matches) == 0 && (len(named) > 1 || len(named) == 0 && len(bound) != 1) {
		if todo, found := s.similarDispatch(ctx, task, request, eligible); found {
			add(todo, assistantwire.PlanOverlapCertaintySuspected, false, true)
		}
	}
	if len(named) == 1 || len(matches) > 0 {
		for _, todo := range named {
			add(todo, assistantwire.PlanOverlapCertaintySuspected, false, false)
		}
	}
	return orderOverlapMatches(matches), notice, nil
}

// requestNamesTodo reports whether the request text holds the to-do's id, or one of its Agents' session ids.
func requestNamesTodo(tokens []string, todo Todo) bool {
	return slices.ContainsFunc(tokens, func(token string) bool {
		return token == todo.ID || slices.ContainsFunc(todo.Agents, func(agent TodoAgent) bool {
			return agent.DismissedAt == nil && agent.SessionID != "" &&
				(token == agent.SessionID || dispatchmatch.SessionIDPrefix(token, agent.SessionID))
		})
	})
}

func sameInboxItem(task PlanTask, todo Todo) bool {
	return task.InboxItem != "" && todo.DoneAt == nil && todo.InboxItem == task.InboxItem
}

func (s *Service) sameDispatchRequest(request *BriefRequest, todo Todo) bool {
	if request == nil || request.MessageID == "" || request.Conversation == "" || todo.DoneAt != nil {
		return false
	}
	brief, ok := s.briefOfTodo(todo.ID)
	return ok && brief.Request != nil && brief.Request.Conversation == request.Conversation && brief.Request.MessageID == request.MessageID
}

func dispatchSiblingNotice(siblings []Todo) string {
	if len(siblings) == 0 {
		return ""
	}
	return "Reminder: this same message already produced these separate to-dos: " + listOverlapTodos(siblings) +
		". This is only a reminder; if the new dispatch is actually the same work, use continues or agent_send instead."
}

// listOverlapTodos names to-dos in id order, whatever order they were found in.
func listOverlapTodos(todos []Todo) string {
	sorted := slices.SortedFunc(slices.Values(todos), func(a, b Todo) int { return strings.Compare(a.ID, b.ID) })
	listed := make([]string, 0, len(sorted))
	for _, todo := range sorted {
		listed = append(listed, fmt.Sprintf("%s (%q)", todo.ID, todo.Title))
	}
	return strings.Join(listed, "; ")
}

// orderOverlapMatches puts the strongest match first (a hard identity, then a confirmed one, then the first found),
// the rest in id order, each to-do once.
func orderOverlapMatches(matches []planOverlapMatch) []planOverlapMatch {
	if len(matches) < 2 {
		return matches
	}
	rank := func(m planOverlapMatch) int {
		switch {
		case m.hardIdentity:
			return 0
		case m.overlap.Certainty == assistantwire.PlanOverlapCertaintyConfirmed:
			return 1
		default:
			return 2
		}
	}
	sorted := slices.Clone(matches)
	slices.SortStableFunc(sorted, func(a, b planOverlapMatch) int { return cmp.Compare(rank(a), rank(b)) })
	seen := make(map[string]bool, len(sorted))
	sorted = slices.DeleteFunc(sorted, func(m planOverlapMatch) bool {
		dup := seen[m.todo.ID]
		seen[m.todo.ID] = true
		return dup
	})
	slices.SortFunc(sorted[1:], func(a, b planOverlapMatch) int { return strings.Compare(a.todo.ID, b.todo.ID) })
	return sorted
}

func distinctReasonMap(task PlanTask) map[string]string {
	reasons := make(map[string]string, len(task.DistinctFrom))
	for _, d := range task.DistinctFrom {
		reasons[strings.TrimSpace(d.TodoID)] = strings.TrimSpace(d.Reason)
	}
	return reasons
}

// declaredSeparate reports whether the caller gave this to-do a reason of its own in distinct_from.
func (s *Service) declaredSeparate(ctx context.Context, reasons map[string]string, todo Todo) bool {
	// Only an owner Start may use the internal override wording. Another caller cannot mint it by quoting it.
	return dispatchmatch.Covered(todo.ID, reasons) &&
		(reasons[todo.ID] != ownerOverlapOverrideReason || ownerStarts(ctx) ||
			!s.todoHasActiveAgent(ctx, todo) && !s.reusableDispatchAgent(ctx, todo))
}

// dispatchOverlapError is the one refusal for a task's matches (orderOverlapMatches, never empty): the guidance for the
// strongest one, and a single list of every to-do that still needs a distinct_from reason.
func (s *Service) dispatchOverlapError(ctx context.Context, caller string, task PlanTask, matches []planOverlapMatch) error {
	first := matches[0]
	todos := make([]Todo, 0, len(matches))
	ids := make([]string, 0, len(matches))
	var extra []wireids.TodoID
	for i, m := range matches {
		todos = append(todos, m.todo)
		ids = append(ids, m.todo.ID)
		if i > 0 {
			extra = append(extra, wireids.TodoID(m.todo.ID))
		}
	}
	slices.Sort(ids)
	missing := dispatchmatch.Missing(ids, distinctReasonMap(task))

	var err error
	if s.todoStages(ctx)[first.todo.ID].Readonly && !task.Readonly { // read-only follow-ups still go to the original Agent
		err = i18n.Err("assistant-tasks.readonly_overlap", i18n.Args{"todo": first.todo.ID})
		if len(matches) > 1 {
			err = fmt.Errorf("%w %s", err, dispatchmatch.NeedsReason(missing))
		}
	} else {
		target, canSend := s.overlapAuthorizedAgentSendTarget(ctx, caller, first.todo)
		match := "matches this request"
		if first.similar {
			match = "has high overlap with this dispatch"
		}
		err = dispatchmatch.ExistingTodoError(first.todo.ID, first.todo.Title, match, target, canSend, missing)
	}
	if len(matches) > 1 {
		err = fmt.Errorf("%w All matching to-dos: %s.", err, listOverlapTodos(todos))
	}
	return dispatchOverlap{
		error:        err,
		todoID:       first.todo.ID,
		todoTitle:    first.todo.Title,
		taskIndex:    first.overlap.TaskIndex,
		certainty:    first.overlap.Certainty,
		todoState:    first.overlap.TodoState,
		hardIdentity: first.hardIdentity,
		extraTodos:   extra,
	}
}

// A reusable original conversation keeps the agent's context; a full compactable context remains reusable.
func (s *Service) reusableDispatchAgent(ctx context.Context, t Todo) bool {
	for _, a := range t.Agents {
		if a.DismissedAt != nil || a.SessionID == "" || !a.active() && (t.DoneAt == nil || time.Since(*t.DoneAt) > dispatchRecentClose) {
			continue
		}
		m, c, err := s.findAgent(ctx, a.MachineID, a.SessionID)
		if err != nil || !m.Reachable || c.Archived || c.IsDeleted() || contextFull(c) && !compactable(c) {
			continue
		}
		if c.Capabilities != nil && !c.Capabilities.StopCause.SupervisorMayResume() {
			continue
		}
		if (c.Status == proto.StatusIdle || c.Status == proto.StatusDone) && c.State != proto.StateWorking && c.State != proto.StateNeedsYou || stoppedAgent(c) && c.Capabilities != nil {
			return true
		}
	}
	return false
}
