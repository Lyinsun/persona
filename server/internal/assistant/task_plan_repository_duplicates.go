package assistant

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/wireids"
)

var (
	unsafePlanRepositoryURL = errors.New("unsafe repository issue/PR URL: remove credentials or invalid query parameters; nothing was dispatched")
	// A malformed authority, path or fragment may keep net/url from exposing the link's route.
	planRepositoryURLShape = lazyre.New(`(?i)^https?://[^/]+/(?:[^/]+/[^/]+/(?:issues|pull)|(?:[^/]+/){2,}(?:-/)?merge_requests|(?:[^/]+/){2,}-/issues)/[1-9][0-9]{0,19}/?$`)
)

// TaskDistinctFrom explains why a new task is separate from an existing to-do
// whose repository links it references. The declaration stays in its brief.
type TaskDistinctFrom struct {
	TodoID string `json:"todo_id"`
	Reason string `json:"reason"`
}

func planRepositoryReferences(t PlanTask) (map[string]bool, error) {
	refs := map[string]bool{}
	for _, raw := range inboxTaskURL.FindAllString(t.Title+"\n"+t.Goal+"\n"+t.Prompt, -1) {
		raw = strings.TrimRight(raw, ".,;:!?)]}，。；：！）》」』") // i18n-ignore: URL punctuation, not displayed text
		u, err := url.Parse(raw)
		if err != nil {
			address := raw
			if i := strings.IndexAny(raw, "?#"); i >= 0 {
				address = raw[:i]
			}
			if planRepositoryURLShape.MatchString(address) {
				return nil, unsafePlanRepositoryURL
			}
			continue
		}
		// Identify the link without credentials, then validate the original before admitting it.
		u.User = nil
		u.RawQuery, u.Fragment, u.RawFragment, u.ForceQuery = "", "", "", false
		u.Path = strings.TrimRight(u.Path, "/")
		identity, link, err := repository.ParseTaskLink(u.String())
		if err != nil {
			continue
		}
		if _, err := repository.Parse(raw, identity.Provider); err != nil {
			return nil, unsafePlanRepositoryURL
		}
		refs[link.CanonicalURL] = true
	}
	return refs, nil
}

// checkPlanRepositoryDuplicatesAll returns one conflict per task that shares links with open to-dos, and the advisories a
// model-led plan gets instead. It uses saved associations only, never the legacy import-on-read path, title similarity,
// agent activity or bare issue numbers.
func (s *Service) checkPlanRepositoryDuplicatesAll(ctx context.Context, tasks []PlanTask, skip map[int]bool, modelLed bool) ([]planOverlapConflict, []string, error) {
	var warnings []string
	var foundConflicts []planOverlapConflict
	type linkedTodo struct {
		todo Todo
		refs []string
	}
	var linked []linkedTodo
	loaded := false
	for i := range tasks {
		t := &tasks[i]
		if (skip != nil && skip[i]) || t.Skipped {
			continue
		}
		refs, err := planRepositoryReferences(*t)
		if err != nil {
			return nil, nil, fmt.Errorf("task %d: %w", i+1, err)
		}
		if strings.TrimSpace(t.Continues) != "" || t.ReuseTodo != "" {
			if len(t.DistinctFrom) != 0 {
				return nil, nil, fmt.Errorf("task %d: distinct_from is only for new tasks without continues or todo_id", i+1)
			}
			continue
		}
		distinct := map[string]bool{}
		for j := range t.DistinctFrom {
			d := &t.DistinctFrom[j]
			d.TodoID, d.Reason = strings.TrimSpace(d.TodoID), strings.TrimSpace(d.Reason)
			if d.TodoID == "" || d.Reason == "" || distinct[d.TodoID] {
				return nil, nil, fmt.Errorf("task %d: distinct_from for todo_id %q needs a unique todo_id and a nonempty reason", i+1, d.TodoID)
			}
			distinct[d.TodoID] = true
		}
		if len(refs) == 0 {
			continue
		}
		if !loaded {
			s.todos.mu.RLock()
			var open []Todo
			for _, todo := range s.todos.todos {
				if todo.DoneAt == nil && !todo.Cancelled() {
					open = append(open, copyTodoLocked(todo))
				}
			}
			s.todos.mu.RUnlock()
			slices.SortFunc(open, func(a, b Todo) int { return strings.Compare(a.ID, b.ID) })
			for _, todo := range open {
				st, ok := s.store().(todoRepositoryStore)
				if !ok {
					return nil, nil, fmt.Errorf("task %d: repository links are unavailable; nothing was dispatched", i+1)
				}
				set, err := st.TodoRepositories(ctx, todo.ID)
				if err != nil {
					return nil, nil, fmt.Errorf("task %d: read repository links for to-do %s: %w; nothing was dispatched", i+1, todo.ID, err)
				}
				row := linkedTodo{todo: todo}
				for _, repo := range set.Repositories {
					for _, link := range repo.Links {
						row.refs = append(row.refs, link.CanonicalURL)
					}
				}
				linked = append(linked, row)
			}
			loaded = true
		}
		var conflicts []string
		var firstConflict Todo
		var extraConflictIDs []wireids.TodoID
		for _, row := range linked {
			var shared []string
			for _, ref := range row.refs {
				if refs[ref] {
					shared = append(shared, ref)
				}
			}
			if len(shared) == 0 {
				continue
			}
			if distinct[row.todo.ID] {
				delete(distinct, row.todo.ID)
				continue
			}
			if firstConflict.ID == "" {
				firstConflict = row.todo
			} else {
				extraConflictIDs = append(extraConflictIDs, wireids.TodoID(row.todo.ID))
			}
			conflicts = append(conflicts, fmt.Sprintf("to-do %s (%q): %s", row.todo.ID, row.todo.Title, strings.Join(shared, ", ")))
		}
		if len(conflicts) != 0 {
			if modelLed {
				label := fmt.Sprintf("task %d (%s)", i+1, t.Title)
				if strings.TrimSpace(t.Title) == "" {
					label = fmt.Sprintf("task %d", i+1)
				}
				warn := fmt.Sprintf("Advisory: %s references repository links already bound to open %s.",
					label, strings.Join(conflicts, "; "))
				for _, c := range conflicts {
					if !slices.Contains(t.RepositoryDuplicateWarnings, c) {
						t.RepositoryDuplicateWarnings = append(t.RepositoryDuplicateWarnings, c)
					}
				}
				warnings = append(warnings, warn)
				continue
			}
			ovErr := dispatchOverlap{
				error: fmt.Errorf("task %d (%s): repository references already belong to open %s. For the same work, send to its Agent with agent_send if available, or use continues "+
					"with continues_why, or todo_id, naming that to-do; do not create another one. For different work, give "+
					"distinct_from: [{\"todo_id\":\"<existing to-do>\",\"reason\":\"<why this is separate work>\"}] for every "+
					"conflicting to-do; the reasons are kept in the new task's brief. Nothing was dispatched",
					i+1, t.Title, strings.Join(conflicts, "; ")),
				todoID:    firstConflict.ID,
				todoTitle: firstConflict.Title,
				taskIndex: i,
				certainty: assistantwire.PlanOverlapCertaintySuspected,
				todoState: s.todoOverlapState(ctx, firstConflict),
			}
			conflict := planOverlapConflict{
				taskIndex:  i,
				certainty:  assistantwire.PlanOverlapCertaintySuspected,
				todo:       wireids.TodoID(firstConflict.ID),
				extraTodos: extraConflictIDs,
				todoTitle:  firstConflict.Title,
				todoURL:    s.planOverlapTodoURL(ctx, firstConflict.ID),
				todoState:  ovErr.todoState,
				err:        ovErr,
			}
			foundConflicts = append(foundConflicts, conflict)
		}
	}
	return foundConflicts, warnings, nil
}
