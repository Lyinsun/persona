//go:build !assistant_shard || assistant_task

package assistant

import (
	"context"
	"strings"
	"testing"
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
