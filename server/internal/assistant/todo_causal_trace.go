package assistant

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/freshness"
	"github.com/nwverse/persona/server/internal/assistant/todo/journey"
	todoruntime "github.com/nwverse/persona/server/internal/assistant/todo/runtime"
	todovisual "github.com/nwverse/persona/server/internal/assistant/todo/visual"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
)

type todoDecisionLister interface {
	ListTodoDecisions(ctx context.Context, todoID string, all bool) ([]db.TodoDecisionRow, error)
}

type todoCausalTraceEvent = journey.TraceEvent

type todoCausalTraceResponse struct {
	TodoID string                 `json:"todo_id"`
	Title  string                 `json:"title"`
	Events []todoCausalTraceEvent `json:"events"`
	Count  int                    `json:"count"`
}

// todoCausalTraceRoutes keeps the legacy endpoint as a thin delegate of todo/journey's event synthesizer.
func (s *Service) todoCausalTraceRoutes() {
	s.handle("GET /api/v1/todos/{id}/trace", func(w http.ResponseWriter, r *http.Request) {
		todo, ok := s.todoTraceRead(w, r)
		if !ok {
			return
		}
		resp, err := s.buildTodoCausalTrace(r.Context(), todo)
		if err != nil {
			apierr.Write(w, http.StatusInternalServerError, err)
			return
		}
		apierr.WriteJSON(w, resp)
	})
}

// todoJourneyRoutes registers the on-demand read projection through the same todo scope middleware as /trace.
func (s *Service) todoJourneyRoutes() {
	s.handle(assistantwire.RouteTodoVisual, todovisual.HTTPHandler(s.store, s.todoViewNow))
	s.handle(assistantwire.RouteTodoJourney, func(w http.ResponseWriter, r *http.Request) {
		todo, ok := s.todoTraceRead(w, r)
		if !ok {
			return
		}
		resp, err := s.buildTodoJourney(r.Context(), todo, fullRole(r), r.Header.Get(RoleHeader) == roleExtension)
		if err != nil {
			apierr.Write(w, http.StatusInternalServerError, err)
			return
		}
		apierr.WriteJSON(w, resp)
	})
}

func (s *Service) todoTraceRead(w http.ResponseWriter, r *http.Request) (Todo, bool) {
	ctx := r.Context()
	if err := s.ensureTodosLoaded(ctx); err != nil {
		apierr.Write(w, http.StatusServiceUnavailable, errTodosUnavailable)
		return Todo{}, false
	}
	id := strings.TrimSpace(r.PathValue("id"))
	todo, ok := s.todoNow(id)
	if !ok {
		apierr.WriteCode(w, http.StatusNotFound, "todo_not_found", i18n.Err("assistant-todos.not_found"))
		return Todo{}, false
	}
	if r.Header.Get(RoleHeader) == roleExtension && s.todosHidden(ctx, []string{id}, nil)[id] {
		apierr.WriteCode(w, http.StatusNotFound, "todo_not_found", i18n.Err("assistant-todos.not_found"))
		return Todo{}, false
	}
	return todo, true
}

func (s *Service) buildTodoCausalTrace(ctx context.Context, todo Todo) (todoCausalTraceResponse, error) {
	in, err := s.todoJourneyInput(ctx, todo, false, false)
	if err != nil {
		return todoCausalTraceResponse{}, err
	}
	events := journey.BuildTrace(in)
	return todoCausalTraceResponse{TodoID: todo.ID, Title: todo.Title, Events: events, Count: len(events)}, nil
}

func (s *Service) buildTodoJourney(ctx context.Context, todo Todo, full, extension bool) (assistantwire.TodoJourney, error) {
	in, err := s.todoJourneyInput(ctx, todo, true, extension)
	if err != nil {
		return assistantwire.TodoJourney{}, err
	}
	in.Now = s.todoViewNow().UTC()
	in.AdaptiveVisual, in.FreshnessSignals = todovisual.ReadAuxiliary(ctx, s.store(), in.Todo, full, s.logf), freshness.ReadAuxiliary(ctx, s.store(), todo.ID, full, s.logf)
	return journey.Build(in), nil
}

// todoJourneyInput is the manager's only I/O adapter. In particular lifecycle observation is not present on Todo:
// read it explicitly from db.TodoRow rather than pretending the detail DTO carries it.
func (s *Service) todoJourneyInput(ctx context.Context, todo Todo, lifecycleAndGraph, extension bool) (journey.Input, error) {
	in, err := journey.DecodeInput(todo)
	if err != nil {
		return journey.Input{}, err
	}
	in.Todo.ID, in.Todo.Title = assistantwire.TodoJourneyID(todo.ID), todo.Title
	for _, plan := range s.queueCandidatePlans(ctx) {
		if plan == nil {
			continue
		}
		for i, task := range plan.Tasks {
			if task.TodoID != todo.ID || task.Queue == nil {
				continue
			}
			in.Queue = append(in.Queue, journey.QueueItem{PlanID: assistantwire.TodoJourneyID(plan.ID), PlanUpdatedAt: plan.UpdatedAt, TaskIndex: i, TodoID: assistantwire.TodoJourneyID(task.TodoID),
				Queue: &journey.Queue{Key: task.Queue.Key, Reason: task.Queue.Reason, QueuedAt: task.Queue.QueuedAt, Blockers: slices.Clone(task.Queue.Blockers)}})
		}
	}
	if st := s.todoBlockerDB(); st != nil {
		if rows, readErr := st.ListTodoBlockersByTodo(ctx, todo.ID); readErr == nil {
			for _, row := range rows {
				in.Blockers = append(in.Blockers, journey.Blocker{ID: assistantwire.TodoJourneyID(row.ID), Kind: assistantwire.TodoJourneyBlockerKind(row.Kind), TargetRef: row.TargetRef, State: assistantwire.TodoJourneyBlockerState(row.State),
					Attempts: row.Attempts, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, ResolvedAt: timeOrZero(row.ResolvedAt)})
			}
		}
	}
	if st, ok := s.store().(interface {
		GetTodoRecoveryState(context.Context, string) (db.TodoRecoveryState, bool, error)
	}); ok {
		if row, found, readErr := st.GetTodoRecoveryState(ctx, todo.ID); readErr == nil && found {
			in.Recovery = &journey.Recovery{MachineID: assistantwire.TodoJourneyID(row.MachineID), SessionID: assistantwire.TodoJourneyID(row.SessionID), LastActiveBootEpoch: row.LastActiveBootEpoch,
				RecoveryAttempts: row.RecoveryAttempts, LastRecoveredAt: timeOrZero(row.LastRecoveredAt), UpdatedAt: row.UpdatedAt}
		}
	}
	if st, ok := s.store().(todoDecisionLister); ok && st != nil {
		if rows, readErr := st.ListTodoDecisions(ctx, todo.ID, true); readErr == nil {
			for _, row := range rows {
				in.Decisions = append(in.Decisions, journey.Decision{ID: assistantwire.TodoJourneyID(row.ID), Question: row.Question, Choice: row.Choice, Source: row.Source, CreatedAt: row.CreatedAt})
			}
		}
	}
	if !lifecycleAndGraph {
		return in, nil
	}
	todoruntime.ObserveJourneyRuns(ctx, &in, s.todoRunSessions)
	if ask, ok := s.askCopy(todo.ID); ok && (decisionOpen(&ask, todo) || s.outsideBackingPending(todo.ID)) {
		in.AskWaiting, in.AskAskedAt = true, ask.AskedAt
	} else if a, ok := s.askTodoOf(ctx, todo.ID); ok && todo.DoneAt == nil && !a.ByDefault && a.AnsweredAt.IsZero() && a.DroppedAt.IsZero() && !a.Held(time.Now(), askClaimHold) {
		in.AskWaiting, in.AskAskedAt = true, a.AskedAt
	}
	if st, ok := s.store().(interface {
		GetTodo(context.Context, string) (*db.TodoRow, error)
	}); ok {
		if row, readErr := st.GetTodo(ctx, todo.ID); readErr == nil && row != nil {
			in.Todo.ContentHash = db.TodoMaterialHash(row)
			in.Todo.LifecycleState = assistantwire.TodoJourneyLifecycleState(row.LifecycleState)
			in.Todo.LastReviewedAt = timeOrZero(row.LastReviewedAt)
			in.Todo.ReviewCount = row.ReviewCount
			in.Todo.ReviewAt = timeOrZero(row.ReviewAt)
			in.Todo.ExpiresAt = timeOrZero(row.ExpiresAt)
			in.Todo.ReviewIntervalSec = row.ReviewIntervalSec
		}
	}
	neighbors := s.todoJourneyNeighbors(todo)
	if extension && len(neighbors) > 0 {
		ids := make([]string, len(neighbors))
		for i := range neighbors {
			ids[i] = neighbors[i].ID
		}
		hidden := s.todosHidden(ctx, ids, nil)
		neighbors = slices.DeleteFunc(neighbors, func(neighbor Todo) bool { return hidden[neighbor.ID] })
	}
	for _, neighbor := range neighbors {
		decoded, decodeErr := journey.DecodeTodo(neighbor)
		if decodeErr != nil {
			return journey.Input{}, decodeErr
		}
		in.Neighbors = append(in.Neighbors, decoded)
	}
	return in, nil
}

func timeOrZero(value *time.Time) time.Time {
	if value == nil {
		return time.Time{}
	}
	return value.UTC()
}

// todoJourneyNeighbors returns only current one-hop relations; invisible extension neighbors are removed by the caller.
func (s *Service) todoJourneyNeighbors(todo Todo) []Todo {
	s.todos.mu.RLock()
	defer s.todos.mu.RUnlock()
	ids := map[string]bool{}
	for _, id := range append(slices.Clone(todo.After), todo.PartOf, todo.SplitFrom, todo.MergedInto) {
		if id != "" {
			ids[id] = true
		}
	}
	for id, other := range s.todos.todos {
		if id == todo.ID {
			continue
		}
		if other.PartOf == todo.ID || other.SplitFrom == todo.ID || other.MergedInto == todo.ID || slices.Contains(other.After, todo.ID) {
			ids[id] = true
		}
	}
	out := make([]Todo, 0, len(ids))
	for id := range ids {
		if neighbor := s.todos.todos[id]; neighbor != nil {
			out = append(out, copyTodoLocked(neighbor))
		}
	}
	slices.SortFunc(out, func(a, b Todo) int { return strings.Compare(a.ID, b.ID) })
	return out
}
