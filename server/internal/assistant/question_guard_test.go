//go:build !assistant_shard || assistant_todo

package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

type nativeDecisionMemStore struct {
	*heldRestartStore
	p planUpdateStore
}

func (s *nativeDecisionMemStore) CreateTaskPlan(ctx context.Context, r db.TaskPlanRow) error {
	return s.p.CreateTaskPlan(ctx, r)
}
func (s *nativeDecisionMemStore) TaskPlan(ctx context.Context, id string) (*db.TaskPlanRow, error) {
	return s.p.TaskPlan(ctx, id)
}
func (s *nativeDecisionMemStore) TaskPlansByID(ctx context.Context, ids []string) ([]db.TaskPlanRow, error) {
	return s.p.TaskPlansByID(ctx, ids)
}
func (s *nativeDecisionMemStore) UpdateTaskPlan(ctx context.Context, id, state, w string, t json.RawMessage, at time.Time) (bool, error) {
	return s.p.UpdateTaskPlan(ctx, id, state, w, t, at)
}
func (*nativeDecisionMemStore) AppendFeed(context.Context, db.FeedRow) error { return nil }
func (*nativeDecisionMemStore) Feed(context.Context, string, time.Time, int) ([]db.FeedRow, error) {
	return nil, nil
}
func (*nativeDecisionMemStore) FeedItem(context.Context, string) (*db.FeedRow, error) {
	return nil, nil
}
func (*nativeDecisionMemStore) MarkFeedSent(context.Context, string, string, time.Time, json.RawMessage) ([]db.FeedRow, error) {
	return nil, nil
}
func (*nativeDecisionMemStore) FeedByRef(context.Context, string, []string, int) ([]db.FeedRow, error) {
	return nil, nil
}

func hasQueuedRelayTool(s *Service, to, tool, needle string) bool {
	for _, m := range queuedRelays(s, to) {
		if m.Tool == tool && (needle == "" || strings.Contains(m.Text, needle)) {
			return true
		}
	}
	return false
}
func saveTestSettings(t *testing.T, s *Service, mutate func(*Settings)) {
	t.Helper()
	if _, err := s.updateSettingsSaveChecked(context.Background(), func(v *Settings) error { mutate(v); return nil }, nil, nil); err != nil {
		t.Fatalf("saveTestSettings: %v", err)
	}
}

func TestOutsideDecisionPreserveQuestionReplies(t *testing.T) {
	t.Run("enabled_preserves_question_and_allows_later_decision", func(t *testing.T) {
		e, ctx := newTodoEnv(t, nil), context.Background()
		saveTestSettings(t, e.s, func(v *Settings) { v.Main = "conv_main"; v.PreserveQuestionReplies = new(true) })
		d := raiseOutside(t, e, "nightly", outsideFixture())
		askID := string(d.AskTodoID)
		asked := askOf(e.s, askID).AskedAt.Format(timeKeyLayout)
		res, err := e.s.answerDecisionText(ctx, askID, asked, "这个是啥？")
		if err != nil || !res.taken || !res.stays {
			t.Fatalf("answerDecisionText question: res=%+v err=%v", res, err)
		}
		var wireOut assistantwire.TodoAskAnswered
		if err := res.answered(&wireOut, ownAsk{todo: askID, round: asked}); err != nil || wireOut.Delivered != "stays" {
			t.Fatalf("wire delivered=%q err=%v", wireOut.Delivered, err)
		}
		afterQ := askOf(e.s, askID)
		if !afterQ.AcceptedAt.IsZero() || afterQ.Response != respondExplainFirst || afterQ.DueAt.IsZero() {
			t.Fatalf("afterQ=%+v", afterQ)
		}
		if backing, ok := e.s.todoNow(askID); !ok || backing.DoneAt != nil {
			t.Fatalf("backing closed: ok=%v done=%v", ok, backing.DoneAt)
		}
		if polled := pollOutside(t, e, "nightly", d.ID); polled.State != assistantwire.OutsideDecisionPending || polled.Answer == nil || polled.Answer.Response != respondExplainFirst || polled.Answer.Text != "这个是啥？" {
			t.Fatalf("polled=%+v", polled)
		}
		if !hasQueuedRelayTool(e.s, "conv_main", outsideQuestionTool, "这个是啥？") {
			t.Fatalf("missing outside_question relay: %+v", queuedRelays(e.s, "conv_main"))
		}
		if chosen, err := e.s.chooseOption(ctx, askID, asked, "Publish"); err != nil || !chosen.taken || chosen.stays || askOf(e.s, askID).AcceptedAt.IsZero() {
			t.Fatalf("chooseOption: %+v %v", chosen, err)
		}
		if polledDone := pollOutside(t, e, "nightly", d.ID); polledDone.State != assistantwire.OutsideDecisionAnswered || polledDone.Answer == nil || polledDone.Answer.Option != "Publish" {
			t.Fatalf("polledDone=%+v", polledDone)
		}
		if row, ok := e.s.todoNow(askID); !ok || row.DoneAt == nil {
			t.Fatalf("backing not closed")
		}
	})
	t.Run("enabled_exact_typed_option_settles_immediately", func(t *testing.T) {
		e, ctx := newTodoEnv(t, nil), context.Background()
		saveTestSettings(t, e.s, func(v *Settings) { v.PreserveQuestionReplies = new(true) })
		d := raiseOutside(t, e, "nightly", outsideFixture())
		askID := string(d.AskTodoID)
		res, err := e.s.answerDecisionText(ctx, askID, askOf(e.s, askID).AskedAt.Format(timeKeyLayout), "Publish")
		if err != nil || !res.taken || res.stays || askOf(e.s, askID).AcceptedAt.IsZero() || pollOutside(t, e, "nightly", d.ID).State != assistantwire.OutsideDecisionAnswered {
			t.Fatalf("exact option: %+v %v", res, err)
		}
	})
	t.Run("disabled_default_keeps_legacy_behavior", func(t *testing.T) {
		e, ctx := newTodoEnv(t, nil), context.Background()
		if e.s.preserveQuestionRepliesOn(ctx) {
			t.Fatal("preserve_question_replies must default to false")
		}
		d := raiseOutside(t, e, "nightly", outsideFixture())
		askID := string(d.AskTodoID)
		res, err := e.s.answerDecisionText(ctx, askID, askOf(e.s, askID).AskedAt.Format(timeKeyLayout), "这个是啥？")
		if err != nil || !res.taken || res.stays || askOf(e.s, askID).AcceptedAt.IsZero() || pollOutside(t, e, "nightly", d.ID).State != assistantwire.OutsideDecisionAnswered {
			t.Fatalf("legacy default: %+v %v", res, err)
		}
	})
}

func TestNativeDecisionPreserveQuestionReplies(t *testing.T) {
	setupNative := func(t *testing.T, enable bool) (*nativeDecisionMemStore, *Service, *fakeHub, Todo, string) {
		database := &nativeDecisionMemStore{heldRestartStore: newHeldRestartStore(), p: planUpdateStore{&planMemStore{plans: map[string]db.TaskPlanRow{}}}}
		s, f, todo := newSupervisedServiceOn(t, database)
		if enable {
			saveTestSettings(t, s, func(v *Settings) { v.PreserveQuestionReplies = new(true) })
		}
		waitsForReview(t, s, f, todo.ID, "两种走法：A 先灰度，B 直接全量。")
		if _, err := reviewErr(s, todo.ID, rolloutDecision()); err != nil {
			t.Fatal(err)
		}
		return database, s, f, todo, askOf(s, todo.ID).AskedAt.Format(timeKeyLayout)
	}
	t.Run("enabled_preserves_zh_and_en_questions_then_allows_option", func(t *testing.T) {
		database, s, f, todo, asked := setupNative(t, true)
		ctx := context.Background()
		sentBefore, noticesBefore := len(sentToAgent(f)), len(f.notices())
		if res, err := s.answerDecisionText(ctx, todo.ID, asked, "回归测过吗"); err != nil || !res.taken || !res.stays {
			t.Fatalf("zh question: %+v %v", res, err)
		}
		waitFor(t, "owner_cannot_answer notice", func() bool { return len(f.notices()) > noticesBefore })
		if n := f.notices()[noticesBefore]; !strings.Contains(n, "signal=owner_cannot_answer") || !strings.Contains(n, "回归测过吗") {
			t.Fatalf("notice: %s", n)
		}
		if !askOf(s, todo.ID).AcceptedAt.IsZero() || todoNow(s, todo.ID).Supervision.State != reviewNeedsUser || len(sentToAgent(f)) != sentBefore || listedAsk(t, s, todo.ID) == nil {
			t.Fatal("card/state mutated on preserved question")
		}
		if rows, err := database.ListTodoDecisions(ctx, todo.ID, false); err != nil || len(rows) != 0 {
			t.Fatalf("unexpected decision rows: %+v %v", rows, err)
		}
		noticesBefore2 := len(f.notices())
		if res2, err := s.answerDecisionText(ctx, todo.ID, asked, "What is the rollback plan"); err != nil || !res2.taken || !res2.stays {
			t.Fatalf("en question: %+v %v", res2, err)
		}
		waitFor(t, "second owner_cannot_answer notice", func() bool { return len(f.notices()) > noticesBefore2 })
		if !strings.Contains(f.notices()[noticesBefore2], "What is the rollback plan") || !askOf(s, todo.ID).AcceptedAt.IsZero() {
			t.Fatal("second question mismatch")
		}
		if rec := answerAsk(s, todo.ID, map[string]string{"option": "直接全量"}); rec.Code != http.StatusOK || askOf(s, todo.ID).AcceptedAt.IsZero() {
			t.Fatalf("final option: %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("enabled_exact_typed_option_settles_native_card_immediately", func(t *testing.T) {
		_, s, _, todo, asked := setupNative(t, true)
		if res, err := s.answerDecisionText(context.Background(), todo.ID, asked, "直接全量"); err != nil || !res.taken || res.stays || askOf(s, todo.ID).AcceptedAt.IsZero() {
			t.Fatalf("exact option: %+v %v", res, err)
		}
	})
	t.Run("disabled_default_keeps_legacy_free_text_settlement", func(t *testing.T) {
		_, s, _, todo, asked := setupNative(t, false)
		if res, err := s.answerDecisionText(context.Background(), todo.ID, asked, "这个是啥？"); err != nil || !res.taken || res.stays || askOf(s, todo.ID).AcceptedAt.IsZero() {
			t.Fatalf("legacy default: %+v %v", res, err)
		}
	})
}

func TestBranchAskUserAntiSpamRouting(t *testing.T) {
	askArgs := func(wait bool) json.RawMessage {
		raw, _ := json.Marshal(map[string]any{"wait": wait, "why_owner": "priority", "questions": []map[string]any{{"question": "Should this branch run nightly cleanup?", "options": []map[string]any{{"label": "Yes", "description": "Run cleanup"}, {"label": "No", "description": "Skip cleanup"}}}}})
		return raw
	}
	t.Run("route_to_main_intercepts_branch_without_card_or_todo_and_keeps_main_unaffected", func(t *testing.T) {
		s, _ := newQuietService(t)
		ctx := context.Background()
		saveTestSettings(t, s, func(v *Settings) { v.Main = "conv_main"; v.BranchAskUserMode = settings.BranchAskUserRouteToMain })
		if outWait, err := s.toolAskUser(ctx, "box", "conv_branch_1", askArgs(true)); err != nil || !strings.Contains(outWait, "main conversation") {
			t.Fatalf("wait=true: %q %v", outWait, err)
		}
		customGuidance := "请勿直接弹卡，先继续本地分析并等待主对话统一决策。"
		saveTestSettings(t, s, func(v *Settings) { v.BranchAskUserGuidance = &customGuidance })
		if outNoWait, err := s.toolAskUser(ctx, "box", "conv_branch_2", askArgs(false)); err != nil || outNoWait != customGuidance {
			t.Fatalf("wait=false: %q %v", outNoWait, err)
		}
		s.questions.mu.Lock()
		qCount := len(s.questions.m)
		s.questions.mu.Unlock()
		s.askTodos.mu.Lock()
		askTodoCount := len(s.askTodos.list)
		s.askTodos.mu.Unlock()
		if qCount != 0 || askTodoCount != 0 || !hasQueuedRelayTool(s, "conv_main", branchAskUserTool, "Should this branch run nightly cleanup?") {
			t.Fatalf("branch leaked card/todo: q=%d todos=%d", qCount, askTodoCount)
		}
		if mainOut, err := s.toolAskUser(ctx, "box", "conv_main", askArgs(false)); err != nil || mainOut == customGuidance {
			t.Fatalf("main intercepted: %q %v", mainOut, err)
		}
		s.questions.mu.Lock()
		mainQCount := len(s.questions.m)
		s.questions.mu.Unlock()
		if mainQCount != 1 {
			t.Fatalf("expected main card=1, got %d", mainQCount)
		}
	})
	t.Run("route_to_main_without_configured_main_still_blocks_branch_card", func(t *testing.T) {
		s, _ := newQuietService(t)
		customGuidance := "Custom guidance text."
		saveTestSettings(t, s, func(v *Settings) {
			v.Main = ""
			v.BranchAskUserMode = settings.BranchAskUserRouteToMain
			v.BranchAskUserGuidance = &customGuidance
		})
		out, err := s.toolAskUser(context.Background(), "box", "conv_orphan_branch", askArgs(true))
		if err != nil || !strings.Contains(out, "nothing was authorized") || !strings.Contains(out, "Failed to route") || !strings.Contains(out, customGuidance) || out == customGuidance {
			t.Fatalf("unexpected orphan response: %q %v", out, err)
		}
		s.questions.mu.Lock()
		qCount := len(s.questions.m)
		s.questions.mu.Unlock()
		if qCount != 0 {
			t.Fatalf("expected 0 cards, got %d", qCount)
		}
	})
	t.Run("default_owner_direct_preserves_legacy_branch_card", func(t *testing.T) {
		s, _ := newQuietService(t)
		ctx := context.Background()
		saveTestSettings(t, s, func(v *Settings) { v.Main = "conv_main" })
		if got := settings.BranchAskUserMode(s.settings(ctx).BranchAskUserMode); got != settings.BranchAskUserOwnerDirect {
			t.Fatalf("default=%q", got)
		}
		if _, err := s.toolAskUser(ctx, "box", "conv_branch_legacy", askArgs(false)); err != nil {
			t.Fatal(err)
		}
		s.questions.mu.Lock()
		qCount := len(s.questions.m)
		s.questions.mu.Unlock()
		if qCount != 1 {
			t.Fatalf("expected 1 card, got %d", qCount)
		}
	})
}

func TestFeishuNonRecommendedOKOptionAndPreservedQuestionReceipt(t *testing.T) {
	e, ctx := newTodoEnv(t, nil), context.Background()
	var notes []string
	e.f.answerApp("feishu", "feishu.text", func(raw json.RawMessage) (any, error) {
		var p struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(raw, &p)
		notes = append(notes, p.Text)
		return map[string]any{"message_id": "om_note"}, nil
	})
	saveTestSettings(t, e.s, func(v *Settings) { v.PreserveQuestionReplies = new(true) })
	in := outsideFixture()
	in.Options = []assistantwire.OutsideDecisionOption{{ID: "opt_plan", Label: "Plan A", LeadsTo: "Run plan A"}, {ID: "opt_ok", Label: "OK", LeadsTo: "Acknowledge without plan A"}}
	in.Recommend = "Plan A"
	d := raiseOutside(t, e, "nightly", in)
	e.s.accept.mu.Lock()
	e.s.accept.asks[string(d.AskTodoID)].Messages = []string{"om_card_1"}
	e.s.accept.mu.Unlock()
	if !e.s.acceptReply(ctx, "om_reply_q", "Can I deploy", false, "om_card_1") {
		t.Fatal("acceptReply did not handle question")
	}
	if gp := pollOutside(t, e, "nightly", d.ID); gp.State != assistantwire.OutsideDecisionPending || gp.Answer == nil || gp.Answer.Response != "explain_first" || gp.Answer.Option != "" || !askOf(e.s, string(d.AskTodoID)).AcceptedAt.IsZero() {
		t.Fatalf("pending=%+v", gp)
	}
	if len(notes) == 0 || strings.Contains(notes[len(notes)-1], "已选") || strings.Contains(notes[len(notes)-1], "Chosen:") || strings.Contains(notes[len(notes)-1], "并转给处理方") {
		t.Fatalf("unexpected receipt: %v", notes)
	}
	if !e.s.acceptReply(ctx, "om_reply_long_q", strings.Repeat("背景说明。", 900)+"这个能上吗？", false, "om_card_1") {
		t.Fatal("acceptReply did not handle long question")
	}
	if gl := pollOutside(t, e, "nightly", d.ID); gl.State != assistantwire.OutsideDecisionPending || !askOf(e.s, string(d.AskTodoID)).AcceptedAt.IsZero() {
		t.Fatalf("long question settled: %+v", gl)
	}
	if !e.s.acceptReply(ctx, "om_reply_ok", "opt_ok", false, "om_card_1") {
		t.Fatal("acceptReply did not handle opt_ok")
	}
	if got := pollOutside(t, e, "nightly", d.ID); got.State != assistantwire.OutsideDecisionAnswered || got.Answer == nil || got.Answer.Option != "OK" {
		t.Fatalf("opt_ok misrouted: %+v", got)
	}
	inAmb := outsideFixture()
	inAmb.Ref, inAmb.Recommend = "nightly-ambiguous-ok", "Plan A"
	inAmb.Options = []assistantwire.OutsideDecisionOption{{ID: "opt_plan", Label: "Plan A", LeadsTo: "Run plan A"}, {ID: "opt_ok1", Label: "OK", LeadsTo: "Upper OK"}, {ID: "opt_ok2", Label: "ok", LeadsTo: "Lower ok"}}
	dAmb := raiseOutside(t, e, "nightly", inAmb)
	e.s.accept.mu.Lock()
	e.s.accept.asks[string(dAmb.AskTodoID)].Messages = []string{"om_card_amb"}
	e.s.accept.mu.Unlock()
	if !e.s.acceptReply(ctx, "om_reply_amb", "Ok", false, "om_card_amb") {
		t.Fatal("acceptReply did not handle ambiguous Ok")
	}
	if ga := pollOutside(t, e, "nightly", dAmb.ID); ga.State != assistantwire.OutsideDecisionPending || ga.Answer != nil {
		t.Fatalf("ambiguous Ok fell through: %+v", ga)
	}
}

func TestHasQuestionGuardHelper(t *testing.T) { _ = proto.Question{} }
