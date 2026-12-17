package assistant

import (
	"context"
	"strings"

	"github.com/nwverse/persona/server/internal/assistant/autonomy"
	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// todoItemType validates an optional explicit item_type: "", "personal", or "task" (#15758).
func todoItemType(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if err := db.ValidateTodoItemType(trimmed); err != nil {
		return "", err
	}
	return trimmed, nil
}

// effectiveTodoItemType returns the explicit 2-type classification ("personal" or "task") of t (#15758).
// When t.ItemType is explicitly set to "personal" or "task", that value wins.
// Otherwise, it infers "task" when t carries task signals (bound agents, a plan, done_when criteria, a part_of parent,
// prerequisites or a waiting_kind, which the personal checklist cannot show (#26743), a task origin conversation, bound
// repositories, task kind, or a supervisor), and "personal" otherwise (leaving internal Kind values such as "concern").
func effectiveTodoItemType(t Todo, hasRepoLinks bool) string {
	switch strings.TrimSpace(t.ItemType) {
	case db.ItemTypePersonal:
		return db.ItemTypePersonal
	case db.ItemTypeTask:
		return db.ItemTypeTask
	}
	if todoHasTaskWork(t, hasRepoLinks) {
		return db.ItemTypeTask
	}
	return db.ItemTypePersonal
}

func todoHasTaskWork(t Todo, hasRepoLinks bool) bool {
	return len(t.Agents) > 0 || t.PlanID != "" || t.PartOf != "" || len(t.After) > 0 || t.WaitingKind != "" || t.Origin != "" || hasRepoLinks || t.Kind == db.ItemTypeTask ||
		(t.Supervision != nil && (len(t.Supervision.DoneWhen) > 0 || strings.TrimSpace(t.Supervision.Supervisor) != "")) || (t.Brief != nil && len(t.Brief.DoneWhen) > 0)
}

func workspaceHasTaskWork(t Todo, hasRepoLinks bool) bool {
	return t.ItemType == db.ItemTypeTask || t.ExternalRun != nil || todoHasTaskWork(t, hasRepoLinks)
}

func populateTodoItemTypes(list []listedTodo, reposByTodo map[string][]repository.TaskRepository) {
	for i := range list {
		list[i].ItemType = effectiveTodoItemType(list[i].Todo, len(reposByTodo[list[i].ID]) > 0)
	}
}

func (s *Service) todoHasActiveAgents(ctx context.Context, t Todo) bool {
	active, lookupErr := s.todoActiveAgentsState(ctx, t)
	return active || lookupErr
}

func (s *Service) todoActiveAgentsState(ctx context.Context, t Todo) (active, lookupErr bool) {
	for machine, ids := range autonomy.GroupAgentSessionsByMachine(activeTodoAgentSlots(t.Agents)) {
		sessions, err := s.todoRunSessionsOpt(ctx, machine, ids, true)
		if err != nil {
			lookupErr = true
			continue
		}
		for _, c := range sessions {
			if c.Status != proto.StatusOffline && c.Status != proto.StatusInterrupted && c.State != proto.StateOffline && c.ReadOnlyReason != "stopped" && !stoppedAgent(c) {
				active = true
			}
		}
	}
	return active, lookupErr
}
