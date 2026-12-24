//go:build !assistant_shard || assistant_task

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

func bindTodoToRequest(t *testing.T, s *Service, todo Todo, request BriefRequest) {
	t.Helper()
	record := briefRecord{Request: &request, StartedBy: briefByOwner, Conversation: request.Conversation}
	if err := s.briefFor(context.Background(), record, todo, nil, 0); err != nil {
		t.Fatalf("bind %s to the request: %v", todo.ID, err)
	}
}

func TestDispatchReuseSameMessageSiblingIsOnlyAReminder(t *testing.T) {
	s, _, _ := briefService(t, "Prepare the release notes and investigate the login crash")
	sibling, err := s.createTodo(t.Context(), "Investigate the login crash", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	request := BriefRequest{Text: "Prepare the release notes and investigate the login crash", Conversation: "conv1", MessageID: "m1"}
	bindTodoToRequest(t, s, sibling, request)
	other, err := s.createTodo(t.Context(), "Rotate the signing certificate", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	bindTodoToRequest(t, s, other, request)

	args := briefTask(map[string]any{
		"title": "Prepare the release notes", "prompt": "Draft the release notes for this week",
		"goal": "The release notes are drafted", "done_when": []string{"release notes are drafted"},
		"owner_step": "outward",
	})
	got, refused := tool(t, s, "task_plan", args)
	if refused {
		t.Fatalf("a different task from the same message was hard-blocked: %s", got)
	}
	for _, todo := range []Todo{sibling, other} {
		if !strings.Contains(got, todo.ID) || !strings.Contains(got, todo.Title) || !strings.Contains(strings.ToLower(got), "same message") {
			t.Errorf("plan output did not retain the sibling reminder %s (%q): %s", todo.ID, todo.Title, got)
		}
	}
}

func TestDispatchReuseSameMessageSiblingRemindsDirectStart(t *testing.T) {
	s, f, _ := briefService(t, "Prepare the release notes and investigate the login crash")
	sibling, err := s.createTodo(t.Context(), "Investigate the login crash", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	request := BriefRequest{Text: "Prepare the release notes and investigate the login crash", Conversation: "conv1", MessageID: "m1"}
	bindTodoToRequest(t, s, sibling, request)

	got, refused := tool(t, s, "agent_start", map[string]any{"machine": "box", "cwd": "/code/app", "prompt": "Draft the release notes for this week"})
	if refused || len(f.started()) != 1 {
		t.Fatalf("a different task from the same message did not start: starts=%d %s", len(f.started()), got)
	}
	if !strings.Contains(got, sibling.ID) || !strings.Contains(got, sibling.Title) || !strings.Contains(strings.ToLower(got), "same message") {
		t.Fatalf("start output did not retain the sibling reminder %s (%q): %s", sibling.ID, sibling.Title, got)
	}
}

func TestDispatchReuseSameMessageSameTitleStillBlocksAndListsAll(t *testing.T) {
	s, _, _ := briefService(t, "Fix the login crash")
	request := BriefRequest{Text: "Fix the login crash", Conversation: "conv1", MessageID: "m1"}
	first, err := s.createTodo(t.Context(), "Fix login crash", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.createTodo(t.Context(), "fix  login crash", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	bindTodoToRequest(t, s, first, request)
	bindTodoToRequest(t, s, second, request)

	task := PlanTask{Title: "FIX login crash", Prompt: "Fix the login crash"}
	err = s.checkDispatchReuse(t.Context(), "conv1", task, &request)
	if err == nil {
		t.Fatal("same-title tasks from one message were allowed without distinct_from")
	}
	for _, id := range []string{first.ID, second.ID} {
		if !strings.Contains(err.Error(), id) {
			t.Errorf("overlap error does not list %s: %v", id, err)
		}
	}

	task.DistinctFrom = []TaskDistinctFrom{{TodoID: first.ID, Reason: "independent first fix"}, {TodoID: second.ID, Reason: "independent second fix"}}
	if err := s.checkDispatchReuse(t.Context(), "conv1", task, &request); err != nil {
		t.Fatalf("distinct_from did not cover all same-title matches: %v", err)
	}
}

// waitingReusePlan saves a plan that waits for Start and returns its id.
func waitingReusePlan(t *testing.T, s *Service, args map[string]any) string {
	t.Helper()
	args["owner_step"] = "outward"
	got, refused := tool(t, s, "task_plan", briefTask(args))
	id := planIDRe.FindString(got)
	if refused || id == "" {
		t.Fatalf("no waiting plan: refused=%v %s", refused, got)
	}
	return id
}

func startReusePlanHTTP(t *testing.T, s *Service, id, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/task-plans/"+id+"/start", strings.NewReader(body)))
	return rec
}

// linkedReuseTodo creates a to-do whose idle Agent runs in cwd.
func linkedReuseTodo(t *testing.T, s *Service, title, session, cwd string) Todo {
	t.Helper()
	todo, err := s.createTodo(t.Context(), title, "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.linkTodoAgent(t.Context(), todo.ID, "box", session, title, cwd, "claude"); err != nil {
		t.Fatal(err)
	}
	return todo
}

// assertCompleteRefusalText checks that one refusal names every to-do, asking for the missing reasons exactly once. It
// returns the ids in order.
func assertCompleteRefusalText(t *testing.T, got string, todos ...Todo) []string {
	t.Helper()
	const ask = "distinct_from needs a nonempty reason for todo_id(s) "
	if n := strings.Count(got, ask); n != 1 {
		t.Fatalf("missing reasons are asked for %d times, want once: %s", n, got)
	}
	_, list, _ := strings.Cut(got, ask)
	list, _, _ = strings.Cut(list, ".")
	ids := make([]string, 0, len(todos))
	for _, todo := range todos {
		ids = append(ids, todo.ID)
	}
	slices.Sort(ids)
	if list != strings.Join(ids, ", ") {
		t.Fatalf("missing reasons = %q, want %v", list, ids)
	}
	assertNamesTodos(t, got, todos...)
	return ids
}

func assertNamesTodos(t *testing.T, got string, todos ...Todo) {
	t.Helper()
	for _, todo := range todos {
		if !strings.Contains(got, todo.ID) || !strings.Contains(got, todo.Title) {
			t.Fatalf("%s (%q) is missing from: %s", todo.ID, todo.Title, got)
		}
	}
}

// assertCompleteRefusal is assertCompleteRefusalText for the typed refusal and the to-dos it hands to Start.
func assertCompleteRefusal(t *testing.T, err error, todos ...Todo) dispatchOverlap {
	t.Helper()
	var overlap dispatchOverlap
	if !errors.As(err, &overlap) {
		t.Fatalf("no overlap refusal: %v", err)
	}
	ids := assertCompleteRefusalText(t, err.Error(), todos...)
	named := append([]wireids.TodoID{wireids.TodoID(overlap.todoID)}, overlap.extraTodos...)
	slices.Sort(named)
	if len(named) != len(ids) || !slices.EqualFunc(named, ids, func(a wireids.TodoID, b string) bool { return string(a) == b }) {
		t.Fatalf("conflict names %v, want %v", named, ids)
	}
	return overlap
}

func TestDispatchReuseStartReportsSiblingsBoundAfterThePlan(t *testing.T) {
	const text = "Prepare the release notes, investigate the login crash and rotate the certificate"
	s, f, _ := briefService(t, text)
	id := waitingReusePlan(t, s, map[string]any{"title": "Prepare the release notes", "prompt": "Draft the release notes for this week"})
	request := BriefRequest{Text: text, Conversation: "conv1", MessageID: "m1"}
	var siblings []Todo
	for _, title := range []string{"Investigate the login crash", "Rotate the signing certificate"} {
		todo, err := s.createTodo(t.Context(), title, "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		bindTodoToRequest(t, s, todo, request)
		siblings = append(siblings, todo)
	}

	rec := startReusePlanHTTP(t, s, id, `{}`)
	var out struct {
		Plan     *TaskPlan `json:"plan"`
		Warnings []string  `json:"warnings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK || out.Plan == nil {
		t.Fatalf("Start = %d %s (%v)", rec.Code, rec.Body, err)
	}
	if out.Plan.State != planStarted || out.Plan.Tasks[0].Skipped || out.Plan.Tasks[0].TodoID == "" {
		t.Fatalf("a sibling kept the task from starting: %+v", out.Plan)
	}
	if len(out.Warnings) != 1 {
		t.Fatalf("Start warnings = %q, want the one reminder", out.Warnings)
	}
	for _, todo := range siblings {
		if !strings.Contains(out.Warnings[0], todo.ID) || !strings.Contains(out.Warnings[0], todo.Title) {
			t.Errorf("Start reminder misses %s (%q): %q", todo.ID, todo.Title, out.Warnings[0])
		}
	}
	if cached := s.cachedPlanOverlaps(id); len(cached) != 0 {
		t.Errorf("the reminder was cached as a blocking overlap: %+v", cached)
	}
	waitFor(t, "the plan's Agent start", func() bool { return len(f.started()) == 1 })
}

// A plan that starts at once checks twice in one call; the caller reads the reminder once.
func TestDispatchReuseAutomaticStartRemindsOnce(t *testing.T) {
	const text = "Prepare the release notes and investigate the login crash"
	s, f, _ := briefService(t, text)
	sibling, err := s.createTodo(t.Context(), "Investigate the login crash", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	bindTodoToRequest(t, s, sibling, BriefRequest{Text: text, Conversation: "conv1", MessageID: "m1"})
	got, refused := tool(t, s, "task_plan", briefTask(map[string]any{"title": "Prepare the release notes", "prompt": "Draft the release notes", "user_requested": true}))
	if refused {
		t.Fatalf("sibling blocked the plan: %s", got)
	}
	waitFor(t, "the plan's automatic Agent start", func() bool { return len(f.started()) == 1 })
	if n := strings.Count(got, "Reminder: this same message"); n != 1 || !strings.Contains(got, sibling.ID) {
		t.Fatalf("reminder given %d times, want once: %s", n, got)
	}
}

func TestDispatchReuseSameMessageExplicitIDStillBlocks(t *testing.T) {
	const session = "01a20000-0000-7000-8000-000000000001"
	for _, entry := range []string{"task_plan", "agent_start", "Start"} {
		for _, by := range []string{"todo", "session", "session prefix"} {
			t.Run(entry+"/"+by, func(t *testing.T) {
				s, f, _ := briefService(t, "")
				todo := linkedReuseTodo(t, s, "Investigate the login crash", session, "/code/other")
				reference := map[string]string{"todo": todo.ID, "session": session, "session prefix": session[:8]}[by]
				text := "Prepare the release notes, see " + reference
				f.setItems(proto.Item{ID: "m1", Role: "user", Kind: proto.KindText, Text: text})
				request := BriefRequest{Text: text, Conversation: "conv1", MessageID: "m1"}
				task := map[string]any{"title": "Prepare the release notes", "prompt": "Draft the release notes for this week"}

				var err error
				switch entry {
				case "Start":
					// Planned while the to-do belonged elsewhere: only the recheck can see it.
					s.todos.mu.Lock()
					s.todos.todos[todo.ID].Origin = "elsewhere"
					s.todos.mu.Unlock()
					id := waitingReusePlan(t, s, task)
					s.todos.mu.Lock()
					s.todos.todos[todo.ID].Origin = "conv1"
					s.todos.mu.Unlock()
					bindTodoToRequest(t, s, todo, request)
					_, err = s.startPlan(t.Context(), id, nil, false)
				default:
					bindTodoToRequest(t, s, todo, request)
					args := any(map[string]any{"machine": "box", "cwd": "/code/app", "prompt": "Draft the release notes for this week"})
					if entry == "task_plan" {
						args = briefTask(task)
					}
					if got, refused := tool(t, s, entry, args); refused {
						err = errors.New(got)
					}
				}
				if err == nil || !strings.Contains(err.Error(), todo.ID) || !strings.Contains(err.Error(), "distinct_from needs a nonempty reason") {
					t.Fatalf("a to-do the message names was treated as a sibling: %v", err)
				}
				if todoCount(s) != 1 || len(f.started()) != 0 {
					t.Fatalf("refusal changed state: todos=%d starts=%d", todoCount(s), len(f.started()))
				}
			})
		}
	}
}

func TestDispatchReuseSameMessageSameInboxBlocksAndListsAll(t *testing.T) {
	s, _, _ := briefService(t, "Handle this mail")
	request := BriefRequest{Text: "Handle this mail", Conversation: "conv1", MessageID: "m1"}
	var todos []Todo
	for _, title := range []string{"Answer the customer", "File the invoice"} {
		todo, err := s.createTodo(t.Context(), title, "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		bindTodoToRequest(t, s, todo, request)
		s.todos.mu.Lock()
		s.todos.todos[todo.ID].InboxItem = "in_1"
		s.todos.mu.Unlock()
		todos = append(todos, todo)
	}
	task := PlanTask{Title: "Schedule the follow-up call", Prompt: "Schedule it", InboxItem: "in_1"}
	overlap := assertCompleteRefusal(t, s.checkDispatchReuse(t.Context(), "conv1", task, &request), todos...)
	if !overlap.hardIdentity || overlap.certainty != assistantwire.PlanOverlapCertaintyConfirmed {
		t.Fatalf("the same Inbox item is no longer a hard match: %+v", overlap)
	}

	// The Start matcher finds the same to-dos, so a saved plan is covered rather than started again.
	matches := s.deterministicTaskOverlaps(t.Context(), "conv1", "", 0, task, s.overlapCandidateTodos(t.Context()))
	if len(matches) != 2 || !matches[0].hardIdentity || !matches[1].hardIdentity {
		t.Fatalf("Start matches = %+v, want both Inbox to-dos", matches)
	}

	task.DistinctFrom = []TaskDistinctFrom{{TodoID: todos[0].ID, Reason: "another step"}}
	assertCompleteRefusal(t, s.checkDispatchReuse(t.Context(), "conv1", task, &request), todos[1])
}

func TestDispatchReuseSameMessageHighOverlapStillBlocks(t *testing.T) {
	s, f, _ := briefService(t, "")
	old := linkedReuseTodo(t, s, "Fix the landscape crash on login", "previous", "/code/other")
	other, err := s.createTodo(t.Context(), "Update the billing receipts", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.dispatchMatch = similarityReply
	f.mu.Unlock()
	intent := "Reproduce the landscape login crash on a rotated phone"

	request := BriefRequest{Text: "Look at the login page", Conversation: "conv1", MessageID: "m1"}
	bindTodoToRequest(t, s, old, request)
	task := PlanTask{Title: intent, Prompt: intent}
	err = s.checkDispatchReuse(t.Context(), "conv1", task, &request)
	assertCompleteRefusal(t, err, old)
	if !strings.Contains(err.Error(), "high overlap") {
		t.Fatalf("a same-message semantic repeat was not reported as one: %v", err)
	}

	// The judge returns one candidate; the refusal still carries the other to-do the request names.
	request.Text = "Compare " + other.ID + " with " + old.ID
	err = s.checkDispatchReuse(t.Context(), "conv1", task, &request)
	if overlap := assertCompleteRefusal(t, err, old, other); overlap.todoID != old.ID {
		t.Fatalf("refusal leads with %s, want the overlapping %s: %v", overlap.todoID, old.ID, err)
	}
}

func TestDispatchReuseSameMessageHighOverlapBlocksEveryEntry(t *testing.T) {
	const intent = "Reproduce the landscape login crash on a rotated phone"
	for _, entry := range []string{"task_plan", "agent_start", "Start"} {
		t.Run(entry, func(t *testing.T) {
			s, f, _, want := mixedReuseService(t)
			args := map[string]any{"title": intent, "prompt": intent}
			var id string
			if entry == "Start" {
				id = waitingReusePlan(t, s, args)
			}
			old := linkedReuseTodo(t, s, "Fix the landscape crash on login", "previous", "/code/other")
			bindTodoToRequest(t, s, old, BriefRequest{Text: "one message", Conversation: "conv1", MessageID: "m1"})
			f.mu.Lock()
			f.dispatchMatch = similarityReply
			f.mu.Unlock()
			var got string
			refused := false
			switch entry {
			case "Start":
				if _, err := s.startPlan(t.Context(), id, nil, false); err != nil {
					got, refused = err.Error(), true
				}
			case "agent_start":
				got, refused = tool(t, s, entry, map[string]any{"machine": "box", "cwd": "/code/app", "prompt": intent})
			default:
				got, refused = tool(t, s, entry, briefTask(args))
			}
			if !refused || !strings.Contains(got, "high overlap") {
				t.Fatalf("a same-message semantic repeat was not refused: %v %s", refused, got)
			}
			assertCompleteRefusalText(t, got, append(want, old)...)
			if todoCount(s) != 3 || len(f.started()) != 0 {
				t.Fatalf("refusal changed state: todos=%d starts=%d", todoCount(s), len(f.started()))
			}
		})
	}
}

const reuseIssueLink = "https://github.com/example/project/issues/101"

// mixedReuseService has a message that names two to-dos for context, and a store that can bind to-dos to an issue.
func mixedReuseService(t *testing.T) (s *Service, f *fakeHub, links map[string][]string, named []Todo) {
	t.Helper()
	st := &fakeRepoDupStore{planMemStore: &planMemStore{memStore: &memStore{}, plans: map[string]db.TaskPlanRow{}}, links: map[string][]string{}}
	s, f, _ = briefServiceOn(t, st, "")
	text := "Do the independent work, unlike"
	for _, title := range []string{"Update the billing receipts", "Rotate the signing certificate"} {
		todo, err := s.createTodo(t.Context(), title, "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		named = append(named, todo)
		text += " " + todo.ID
	}
	f.setItems(proto.Item{ID: "m1", Role: "user", Kind: proto.KindText, Text: text})
	return s, f, st.links, named
}

func boundReuseTodo(t *testing.T, s *Service, links map[string][]string) Todo {
	t.Helper()
	todo, err := s.createTodo(t.Context(), "Triage the issue", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	links[todo.ID] = []string{reuseIssueLink}
	return todo
}

func distinctFromAll(todos []Todo) []TaskDistinctFrom {
	var out []TaskDistinctFrom
	for _, todo := range todos {
		out = append(out, TaskDistinctFrom{TodoID: todo.ID, Reason: "separate work"})
	}
	return out
}

// Two named to-dos alone are context; next to any other match they belong to the one refusal, and answering that one
// refusal is enough.
func TestDispatchReuseFirstCheckListsEveryMatchOnce(t *testing.T) {
	for _, tc := range []struct {
		name, entry        string
		title, repo, inbox bool
	}{
		{name: "title", entry: "task_plan", title: true},
		{name: "repo", entry: "task_plan", repo: true},
		{name: "title and repo", entry: "task_plan", title: true, repo: true},
		{name: "inbox and repo", entry: "task_plan", inbox: true, repo: true},
		{name: "repo", entry: "agent_start", repo: true},
	} {
		t.Run(tc.entry+"/"+tc.name, func(t *testing.T) {
			s, f, links, want := mixedReuseService(t)
			args := map[string]any{"title": "Independent work", "prompt": "Work on " + reuseIssueLink, "owner_step": "outward"}
			if tc.title {
				want = append(want, linkedReuseTodo(t, s, "Independent work", "sess-title", "/code/other"))
				f.setSessions("box", proto.Session{SessionID: "sess-title", MachineID: "box", Status: proto.StatusIdle, State: proto.StateUnread})
			}
			if tc.repo {
				want = append(want, boundReuseTodo(t, s, links))
			}
			if tc.inbox {
				item := taskInboxItem(t, s, "example:reuse", "server", "conv1")
				todo, err := s.createTodo(t.Context(), "Answer the customer", "", "conv1", "")
				if err != nil {
					t.Fatal(err)
				}
				s.todos.mu.Lock()
				s.todos.todos[todo.ID].InboxItem = item.ID
				s.todos.mu.Unlock()
				args["inbox_item"] = item.ID
				want = append(want, todo)
			}
			call := func() (string, bool) {
				if tc.entry == "agent_start" {
					return tool(t, s, tc.entry, map[string]any{"machine": "box", "cwd": "/code/app", "prompt": args["prompt"], "distinct_from": args["distinct_from"]})
				}
				return tool(t, s, tc.entry, briefTask(args))
			}
			before := todoCount(s)
			got, refused := call()
			if !refused {
				t.Fatalf("overlapping work was accepted: %s", got)
			}
			assertCompleteRefusalText(t, got, want...)
			if todoCount(s) != before || len(f.started()) != 0 {
				t.Fatalf("refusal changed state: todos=%d starts=%d", todoCount(s), len(f.started()))
			}
			args["distinct_from"] = distinctFromAll(want)
			if got, refused = call(); refused {
				t.Fatalf("answering the one refusal was not enough: %s", got)
			}
		})
	}
}

// Everything already known about a waiting task is refused at once, and one owner override settles all of it.
func TestDispatchReuseStartListsEveryMatchOnce(t *testing.T) {
	for _, titles := range []int{0, 2} {
		t.Run(map[int]string{0: "repo", 2: "titles and repo"}[titles], func(t *testing.T) {
			s, f, links, want := mixedReuseService(t)
			id := waitingReusePlan(t, s, map[string]any{"title": "Independent work", "prompt": "Work on " + reuseIssueLink, "user_requested": true})
			var sessions []proto.Session
			for _, session := range []string{"sess-first", "sess-second"}[:titles] {
				want = append(want, linkedReuseTodo(t, s, "independent  work", session, "/code/"+session))
				sessions = append(sessions, proto.Session{SessionID: session, MachineID: "box", Status: proto.StatusIdle, State: proto.StateUnread})
			}
			f.setSessions("box", sessions...)
			want = append(want, boundReuseTodo(t, s, links))
			before := todoCount(s)

			_, err := s.startPlan(t.Context(), id, nil, false)
			var conflicts *planOverlapConflictsError
			if !errors.As(err, &conflicts) || len(conflicts.conflicts) != 1 {
				t.Fatalf("Start = %v, want one conflict for the task", err)
			}
			assertCompleteRefusal(t, conflicts.conflicts[0].err, want...)
			if extra := conflicts.conflicts[0].extraTodos; len(extra) != len(want)-1 || !slices.IsSorted(extra) {
				t.Fatalf("extra to-dos = %v, want the %d others in id order", extra, len(want)-1)
			}
			if todoCount(s) != before || len(f.started()) != 0 {
				t.Fatalf("refusal changed state: todos=%d starts=%d", todoCount(s), len(f.started()))
			}

			rec := startReusePlanHTTP(t, s, id, `{"allow_overlap_indices":[0]}`)
			var out struct {
				Plan *TaskPlan `json:"plan"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK || out.Plan == nil || out.Plan.Tasks[0].TodoID == "" {
				t.Fatalf("owner override = %d %s (%v)", rec.Code, rec.Body, err)
			}
			reasons := distinctReasonMap(out.Plan.Tasks[0])
			for _, todo := range want {
				if reasons[todo.ID] != ownerOverlapOverrideReason {
					t.Errorf("owner override did not record %s: %v", todo.ID, reasons)
				}
			}
			if len(reasons) != len(want) {
				t.Errorf("owner override recorded %v, want %d to-dos", reasons, len(want))
			}
			waitFor(t, "the overridden Agent start", func() bool { return len(f.started()) == 1 })
		})
	}
}

// A confirmed match covers the task, but it hides none of the others from the answer.
func TestDispatchReuseConfirmedStartStillNamesEveryMatch(t *testing.T) {
	for _, by := range []string{"title", "inbox"} {
		t.Run(by, func(t *testing.T) {
			s, f, links, want := mixedReuseService(t)
			args := map[string]any{"title": "Independent work", "prompt": "Work on " + reuseIssueLink, "user_requested": true}
			var item *InboxItem
			if by == "inbox" {
				item = taskInboxItem(t, s, "example:reuse", "server", "conv1")
				args["inbox_item"] = item.ID
			}
			id := waitingReusePlan(t, s, args)

			// Same title, same directory, its Agent still running.
			title := linkedReuseTodo(t, s, "Independent work", "sess-title", "/code/app")
			f.setSessions("box", proto.Session{SessionID: "sess-title", MachineID: "box", Status: proto.StatusWorking, State: proto.StateWorking})
			covering := title
			want = append(want, title, boundReuseTodo(t, s, links))
			if by == "inbox" {
				var err error
				if covering, err = s.createTodo(t.Context(), "Answer the customer", "", "conv1", ""); err != nil {
					t.Fatal(err)
				}
				s.todos.mu.Lock()
				s.todos.todos[covering.ID].InboxItem = item.ID
				s.todos.mu.Unlock()
				want = append(want, covering)
			}
			before := todoCount(s)

			// Even an owner's override does not start a second copy of confirmed work.
			rec := startReusePlanHTTP(t, s, id, `{"allow_overlap_indices":[0]}`)
			var out struct {
				Plan        *TaskPlan `json:"plan"`
				AutoCovered bool      `json:"auto_covered"`
				Warnings    []string  `json:"warnings"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK || out.Plan == nil {
				t.Fatalf("Start = %d %s (%v)", rec.Code, rec.Body, err)
			}
			cover := out.Plan.Tasks[0].CoveredBy
			if !out.AutoCovered || out.Plan.State != planDismissed || cover == nil || string(cover.TodoID) != covering.ID {
				t.Fatalf("plan = %+v, want it covered by %s", out.Plan, covering.ID)
			}
			if len(out.Warnings) != 1 {
				t.Fatalf("warnings = %q, want one line", out.Warnings)
			}
			assertNamesTodos(t, out.Warnings[0], want...)
			if todoCount(s) != before || len(f.started()) != 0 {
				t.Fatalf("covered work started again: todos=%d starts=%d", todoCount(s), len(f.started()))
			}
		})
	}
}
