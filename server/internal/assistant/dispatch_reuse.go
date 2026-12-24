package assistant

import (
	"context"
	"fmt"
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

func (e dispatchOverlap) certaintyOrDefault() assistantwire.PlanOverlapCertainty {
	if e.certainty == assistantwire.PlanOverlapCertaintyConfirmed || e.certainty == assistantwire.PlanOverlapCertaintySuspected {
		return e.certainty
	}
	return assistantwire.PlanOverlapCertaintySuspected
}

// checkDispatchReuse requires a choice for an exact match or a high-confidence overlap before dispatch.
func (s *Service) checkDispatchReuse(ctx context.Context, self string, task PlanTask, request *BriefRequest) error {
	_, err := s.checkDispatchReuseNoticeAt(ctx, self, "", 0, task, request)
	return err
}

func (s *Service) checkDispatchReuseNotice(ctx context.Context, self string, task PlanTask, request *BriefRequest) (string, error) {
	return s.checkDispatchReuseNoticeAt(ctx, self, "", 0, task, request)
}

func (s *Service) checkDispatchReuseAt(ctx context.Context, self, excludePlanID string, taskIndex int, task PlanTask, request *BriefRequest) error {
	_, err := s.checkDispatchReuseNoticeAt(ctx, self, excludePlanID, taskIndex, task, request)
	return err
}

func (s *Service) checkDispatchReuseNoticeAt(ctx context.Context, self, excludePlanID string, taskIndex int, task PlanTask, request *BriefRequest) (string, error) {
	if task.Skipped || task.ReuseTodo != "" || strings.TrimSpace(task.Continues) != "" || self == "" {
		return "", nil
	}
	if request == nil && task.InboxItem == "" && task.Title == "" && task.Goal == "" && task.Prompt == "" {
		return "", nil
	}
	if err := s.ensureTodosLoaded(ctx); err != nil {
		return "", fmt.Errorf("cannot check the existing task: %w; nothing was dispatched", err)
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

	// Exact active/reusable title matches are deterministic evidence; a declaration alone creates no match.
	remaining := eligible[:0]
	distinct := distinctReasonMap(task)
	var firstOverlap error
	var overlapTodos []Todo
	var missing []string
	for _, todo := range eligible {
		titleMatch := strings.TrimSpace(task.Title) != "" && dispatchmatch.SameTitle(task.Title, todo.Title)
		sameRequest := titleMatch && s.sameDispatchRequest(request, todo)
		activeSameTitle := titleMatch && todo.DoneAt == nil && s.todoHasActiveAgent(ctx, todo)
		reusableSameTitle := titleMatch && (todo.DoneAt == nil || time.Since(*todo.DoneAt) <= dispatchRecentClose) && s.reusableDispatchAgent(ctx, todo)
		sameTitle := activeSameTitle || reusableSameTitle || sameRequest
		if !sameTitle {
			remaining = append(remaining, todo)
			continue
		}
		certainty := assistantwire.PlanOverlapCertaintySuspected
		if sameTitle && todo.DoneAt == nil && (sameRequest || sameOriginOrDirection(self, task, todo) && s.effectiveScopeMatches(ctx, self, task, todo)) {
			certainty = assistantwire.PlanOverlapCertaintyConfirmed
		}
		if err := s.checkMatchedDispatchReuseAt(ctx, self, taskIndex, task, todo, false, certainty, false); err != nil {
			if firstOverlap == nil {
				firstOverlap = err
			}
			overlapTodos = append(overlapTodos, todo)
			if !dispatchmatch.Covered(todo.ID, distinct) {
				missing = append(missing, todo.ID)
			}
		}
	}
	if firstOverlap != nil {
		return "", aggregateDispatchOverlap(firstOverlap, overlapTodos, missing)
	}
	// A declaration clears only its own candidate, never request, Inbox or semantic matches.
	eligible = remaining

	var exact, bound, siblings []Todo
	boundCertainty := map[wireids.TodoID]assistantwire.PlanOverlapCertainty{}
	boundHard := map[wireids.TodoID]bool{}
	for _, todo := range eligible {
		explicit := false
		for _, token := range tokens {
			if token == todo.ID {
				explicit = true
				break
			}
			for _, agent := range todo.Agents {
				if agent.DismissedAt == nil && agent.SessionID != "" &&
					(token == agent.SessionID || dispatchmatch.SessionIDPrefix(token, agent.SessionID)) {
					explicit = true
					break
				}
			}
		}
		if explicit {
			exact = append(exact, todo)
		}
		if todo.DoneAt != nil {
			continue
		}
		sameRequest := s.sameDispatchRequest(request, todo)
		sameInbox := task.InboxItem != "" && todo.InboxItem == task.InboxItem
		switch {
		case sameInbox:
			bound = append(bound, todo)
			id := wireids.TodoID(todo.ID)
			boundCertainty[id] = assistantwire.PlanOverlapCertaintyConfirmed
			boundHard[id] = true
		case sameRequest && !explicit:
			// A different task split from the same user message is a sibling, not an identity match. Keep it for
			// the semantic check below and remind the caller once all hard checks have passed.
			siblings = append(siblings, todo)
		}
	}
	if len(exact) == 0 {
		exact = bound
	}
	var todo Todo
	similar := false
	certainty := assistantwire.PlanOverlapCertaintySuspected
	hardIdentity := false
	if len(exact) == 1 {
		todo = exact[0]
		id := wireids.TodoID(todo.ID)
		if c, ok := boundCertainty[id]; ok {
			certainty = c
		}
		hardIdentity = boundHard[id]
	} else {
		// Several IDs can be mentioned for context. Still check whether the proposed work overlaps a task.
		var found bool
		todo, found = s.similarDispatch(ctx, task, request, eligible)
		if !found {
			return dispatchSiblingNotice(siblings), nil
		}
		similar = true
	}
	if err := s.checkMatchedDispatchReuseAt(ctx, self, taskIndex, task, todo, similar, certainty, hardIdentity); err != nil {
		return "", err
	}
	return dispatchSiblingNotice(siblings), nil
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
	matches := make([]string, 0, len(siblings))
	for _, todo := range siblings {
		matches = append(matches, fmt.Sprintf("%s (%q)", todo.ID, todo.Title))
	}
	return "Reminder: this same message already produced these separate to-dos: " + strings.Join(matches, "; ") +
		". This is only a reminder; if the new dispatch is actually the same work, use continues or agent_send instead."
}

func aggregateDispatchOverlap(first error, matches []Todo, missing []string) error {
	ov, ok := first.(dispatchOverlap)
	if !ok {
		if len(missing) > 1 {
			return fmt.Errorf("%w %s", first, dispatchmatch.NeedsReason(missing))
		}
		return first
	}
	var details []string
	if len(matches) > 1 {
		listed := make([]string, 0, len(matches))
		for _, todo := range matches {
			listed = append(listed, fmt.Sprintf("%s (%q)", todo.ID, todo.Title))
		}
		details = append(details, "All matching to-dos: "+strings.Join(listed, "; ")+".")
		for _, todo := range matches[1:] {
			ov.extraTodos = append(ov.extraTodos, wireids.TodoID(todo.ID))
		}
	}
	if len(missing) > 1 {
		details = append(details, dispatchmatch.NeedsReason(missing))
	}
	if len(details) > 0 {
		ov.error = fmt.Errorf("%w %s", ov.error, strings.Join(details, " "))
	}
	return ov
}

func distinctReasonMap(task PlanTask) map[string]string {
	reasons := make(map[string]string, len(task.DistinctFrom))
	for _, d := range task.DistinctFrom {
		reasons[strings.TrimSpace(d.TodoID)] = strings.TrimSpace(d.Reason)
	}
	return reasons
}

func (s *Service) checkMatchedDispatchReuseAt(ctx context.Context, caller string, taskIndex int, task PlanTask, todo Todo, similar bool, certainty assistantwire.PlanOverlapCertainty, hardIdentity bool) error {
	reasons := distinctReasonMap(task)
	if dispatchmatch.Covered(todo.ID, reasons) {
		// Only an owner Start may use the internal override wording. Another caller cannot mint it by quoting it.
		if reasons[todo.ID] != ownerOverlapOverrideReason || ownerStarts(ctx) ||
			!s.todoHasActiveAgent(ctx, todo) && !s.reusableDispatchAgent(ctx, todo) {
			return nil
		}
	}
	target, canSend := s.overlapAuthorizedAgentSendTarget(ctx, caller, todo)
	if s.todoStages(ctx)[todo.ID].Readonly && !task.Readonly { // read-only follow-ups still go to the original Agent
		return dispatchOverlap{error: i18n.Err("assistant-tasks.readonly_overlap", i18n.Args{"todo": todo.ID}),
			todoID: todo.ID, todoTitle: todo.Title, taskIndex: taskIndex, certainty: certainty,
			todoState: s.todoOverlapState(ctx, todo), hardIdentity: hardIdentity}
	}
	match := "matches this request"
	if similar {
		match = "has high overlap with this dispatch"
	}
	err := dispatchmatch.ExistingTodoError(todo.ID, todo.Title, match, target, canSend,
		dispatchmatch.Missing([]string{todo.ID}, reasons))
	return dispatchOverlap{
		error:        err,
		todoID:       todo.ID,
		todoTitle:    todo.Title,
		taskIndex:    taskIndex,
		certainty:    certainty,
		todoState:    s.todoOverlapState(ctx, todo),
		hardIdentity: hardIdentity,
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
