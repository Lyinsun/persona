//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"slices"
	"strings"
	"testing"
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
