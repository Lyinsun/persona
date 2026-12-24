//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/db"
)

func TestAcceptedReviewLinksUnlinkedFollowUpWithoutDeferredScope(t *testing.T) {
	s, todo, checks := testContractReviewTask(t, "work_mode", "research", "The hypothesis was evaluated.", false)
	follow := createRequestAndPiece(t, s, "conv1", "Analyze the remaining sample", "", "", nil)
	raw := reviewRaw(t, todo.ID, map[string]any{
		"verdict": reviewAccepted, "checks": checks, "follow_up_todo_id": follow.ID,
	})
	result, err := s.runTool(t.Context(), "server", "conv1", "task_review", raw)
	if err != nil {
		t.Fatalf("accepted review with an open unlinked follow-up: %s, %v", result, err)
	}
	linked := todoNow(s, follow.ID)
	if linked.PartOf != "" && linked.PartOf != todo.ID || linked.PartOf == "" && !slices.Contains(linked.After, todo.ID) {
		t.Fatalf("follow-up was not linked after acceptance: part_of=%q after=%v", linked.PartOf, linked.After)
	}
	cur := todoNow(s, todo.ID)
	review := triageLatestReview(cur.Supervision)
	if review.FollowUpTodoID != follow.ID || strings.TrimSpace(review.DeferredScope) == "" {
		t.Fatalf("review did not persist the follow-up and derived scope: %+v", review)
	}
	if _, err := s.runTool(t.Context(), "server", "conv1", "task_review", raw); err != nil {
		t.Fatalf("repeating an accepted review should remain idempotent: %v", err)
	}
}

func TestAcceptedReviewFollowUpAloneDoesNotBypassCriterionGap(t *testing.T) {
	s, todo, checks := testContractReviewTask(t, "work_mode", "research", "The hypothesis was evaluated.", false)
	checks[0].Met = false
	checks[0].Evidence = "The remaining sample was not analyzed"
	follow := createRequestAndPiece(t, s, "conv1", "Update the release notes", "", "", nil)
	raw := reviewRaw(t, todo.ID, map[string]any{
		"verdict": reviewAccepted, "checks": checks, "follow_up_todo_id": follow.ID,
	})
	_, err := s.runTool(t.Context(), "server", "conv1", "task_review", raw)
	if err == nil || strings.Contains(err.Error(), "follow_up_todo_id requires deferred_scope") {
		t.Fatalf("empty explicit scope was rejected before criterion validation: %v", err)
	}
	cur := todoNow(s, todo.ID)
	if len(cur.Supervision.Reviews) != 0 || cur.DoneAt != nil {
		t.Fatalf("unmet criterion was accepted: reviews=%d done=%v", len(cur.Supervision.Reviews), cur.DoneAt)
	}
	if linked := todoNow(s, follow.ID); slices.Contains(linked.After, todo.ID) {
		t.Fatal("failed review still linked the follow-up")
	}
}

// A write that lands between the link's first read and its own must survive it, and a removal must stay removed.
func TestAcceptedReviewFollowUpKeepsConcurrentPrerequisiteChanges(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run(map[bool]string{false: "added", true: "removed"}[removed], func(t *testing.T) {
			s, todo, checks := testContractReviewTask(t, "work_mode", "research", "The hypothesis was evaluated.", false)
			first := createRequestAndPiece(t, s, "conv1", "Collect the first sample", "", "", nil)
			second := createRequestAndPiece(t, s, "conv1", "Collect the second sample", "", "", nil)
			follow := createRequestAndPiece(t, s, "conv1", "Analyze the remaining sample", "", "", []string{first.ID})
			concurrent, want := []string{first.ID, second.ID}, []string{first.ID, second.ID, todo.ID}
			if removed {
				concurrent, want = []string{}, []string{todo.ID}
			}
			s.pieceWriteHook = func(id string) {
				if id != follow.ID {
					return
				}
				s.pieceWriteHook = nil
				if _, err := s.editTodo(context.Background(), id, db.TodoEdit{After: &concurrent}); err != nil {
					t.Errorf("concurrent prerequisite write: %v", err)
				}
			}
			raw := reviewRaw(t, todo.ID, map[string]any{"verdict": reviewAccepted, "checks": checks, "follow_up_todo_id": follow.ID})
			if result, err := s.runTool(t.Context(), "server", "conv1", "task_review", raw); err != nil {
				t.Fatalf("accept: %s, %v", result, err)
			}
			if got := todoNow(s, follow.ID).After; !slices.Equal(got, want) {
				t.Fatalf("follow-up after = %v, want %v", got, want)
			}
		})
	}
}

func TestAcceptedReviewRetryOnlyRepairsTheRecordedFollowUp(t *testing.T) {
	s, todo, checks := testContractReviewTask(t, "work_mode", "research", "The hypothesis was evaluated.", false)
	follow := createRequestAndPiece(t, s, "conv1", "Analyze the remaining sample", "", "", nil)
	other := createRequestAndPiece(t, s, "conv1", "Update the release notes", "", "", nil)
	s.pieceWriteHook = func(id string) {
		if id != follow.ID {
			return
		}
		s.pieceWriteHook = nil
		done := true
		if _, err := s.editTodo(context.Background(), id, db.TodoEdit{Done: &done}); err != nil {
			t.Errorf("close the follow-up: %v", err)
		}
	}
	review := func(followUp string) (string, error) {
		return s.runTool(t.Context(), "server", "conv1", "task_review",
			reviewRaw(t, todo.ID, map[string]any{"verdict": reviewAccepted, "checks": checks, "follow_up_todo_id": followUp}))
	}
	recorded := func() (reviews, lines int) {
		cur := todoNow(s, todo.ID)
		items, _, _ := s.feed(context.Background(), cmp.Or(cur.Origin, cur.Supervision.Supervisor), time.Time{})
		for _, it := range items {
			if it.Kind == feedReview && it.Ref == todo.ID {
				lines++
			}
		}
		return len(cur.Supervision.Reviews), lines
	}
	if _, err := review(follow.ID); err == nil || !strings.Contains(err.Error(), "acceptance review was recorded") {
		t.Fatalf("first link failure was not reported: %v", err)
	}
	reviews, lines := recorded()
	if reviews != 1 || lines != 1 {
		t.Fatalf("a recorded review must still have its effects: reviews=%d feed lines=%d", reviews, lines)
	}
	open := false
	if _, err := s.editTodo(t.Context(), follow.ID, db.TodoEdit{Done: &open}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if result, err := review(follow.ID); err != nil || !strings.Contains(result, "already accepted") {
			t.Fatalf("retry: %q, %v", result, err)
		}
		if got := todoNow(s, follow.ID).After; !slices.Equal(got, []string{todo.ID}) {
			t.Fatalf("follow-up after = %v", got)
		}
		if r, l := recorded(); r != reviews || l != lines {
			t.Fatalf("retry recorded again: reviews=%d feed lines=%d", r, l)
		}
	}
	if result, err := review(other.ID); err == nil || !strings.Contains(err.Error(), "nothing was written") {
		t.Fatalf("another follow-up was replayed onto an accepted task: %q, %v", result, err)
	}
	if got := todoNow(s, other.ID).After; len(got) != 0 {
		t.Fatalf("refused replay still wrote after = %v", got)
	}
	if r, l := recorded(); r != reviews || l != lines {
		t.Fatalf("refused replay recorded: reviews=%d feed lines=%d", r, l)
	}
}
