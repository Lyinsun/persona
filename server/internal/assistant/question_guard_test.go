//go:build !assistant_shard || assistant_todo

package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

type nativeDecisionMemStore struct {
	*heldRestartStore
	planMu sync.Mutex
	plans  map[string]db.TaskPlanRow
}

func newNativeDecisionMemStore() *nativeDecisionMemStore {
	return &nativeDecisionMemStore{
		heldRestartStore: newHeldRestartStore(),
		plans:            map[string]db.TaskPlanRow{},
	}
}

func (s *nativeDecisionMemStore) CreateTaskPlan(_ context.Context, row db.TaskPlanRow) error {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	s.plans[row.ID] = row
	return nil
}

func (s *nativeDecisionMemStore) TaskPlan(_ context.Context, id string) (*db.TaskPlanRow, error) {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	if row, ok := s.plans[id]; ok {
		cp := row
		return &cp, nil
	}
	return nil, nil
}

func (s *nativeDecisionMemStore) TaskPlansByID(_ context.Context, ids []string) ([]db.TaskPlanRow, error) {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	var out []db.TaskPlanRow
	for _, id := range ids {
		if row, ok := s.plans[id]; ok {
			out = append(out, row)
		}
	}
	return out, nil
}

func (s *nativeDecisionMemStore) UpdateTaskPlan(_ context.Context, id, state, _ string, tasks json.RawMessage, updatedAt time.Time) (bool, error) {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	row, ok := s.plans[id]
	if !ok {
		return false, nil
	}
	if state != "" {
		row.State = state
	}
	if len(tasks) > 0 {
		row.Tasks = tasks
	}
	row.UpdatedAt = updatedAt
	s.plans[id] = row
	return true, nil
}

func (s *nativeDecisionMemStore) AppendFeed(context.Context, db.FeedRow) error { return nil }
func (s *nativeDecisionMemStore) Feed(context.Context, string, time.Time, int) ([]db.FeedRow, error) {
	return nil, nil
}
func (s *nativeDecisionMemStore) FeedItem(context.Context, string) (*db.FeedRow, error) {
	return nil, nil
}
func (s *nativeDecisionMemStore) MarkFeedSent(context.Context, string, string, time.Time, json.RawMessage) ([]db.FeedRow, error) {
	return nil, nil
}
func (s *nativeDecisionMemStore) FeedByRef(context.Context, string, []string, int) ([]db.FeedRow, error) {
	return nil, nil
}

func TestClassifyCardReplyMatrix(t *testing.T) {
	options := []DecisionOption{
		{ID: "opt_canary", Label: "先灰度 10%"},
		{ID: "opt_full", Label: "直接全量"},
		{ID: "opt_q_label", Label: "是否跳过预发？"},
		{ID: "opt_cue_label", Label: "解释一下方案A"},
	}

	cases := []struct {
		name       string
		text       string
		wantQ      bool
		wantOption string
		wantReason string
	}{
		// Empty
		{"empty", "   ", false, "", cardReplyReasonEmpty},

		// Exact / normalized options must never be blocked
		{"exact_chinese_option", "先灰度 10%", false, "先灰度 10%", cardReplyReasonExactOption},
		{"quoted_option", "「直接全量」", false, "直接全量", cardReplyReasonExactOption},
		{"option_with_period", "直接全量。", false, "直接全量", cardReplyReasonExactOption},
		{"single_letter_A", "A", false, "先灰度 10%", cardReplyReasonExactOption},
		{"single_letter_lower_b", "b", false, "直接全量", cardReplyReasonExactOption},
		{"option_id_exact", "opt_canary", false, "先灰度 10%", cardReplyReasonExactOption},
		{"option_label_with_question_mark_verbatim", "是否跳过预发？", false, "是否跳过预发？", cardReplyReasonExactOption},
		{"option_label_with_explain_cue_verbatim", "解释一下方案A", false, "解释一下方案A", cardReplyReasonExactOption},

		// Adding `?`/`？` to an option that has none is a question, NOT confirmation
		{"option_plus_question_mark", "直接全量？", true, "", cardReplyReasonQuestionMark},
		{"option_plus_ascii_question_mark", "直接全量?", true, "", cardReplyReasonQuestionMark},

		// Chinese questions with and without `?`/`？`
		{"zh_what_is_this_qmark", "这个是啥？", true, "", cardReplyReasonQuestionMark},
		{"zh_what_is_this_no_qmark", "这个是啥", true, "", cardReplyReasonInterrogativeCue},
		{"zh_shenme", "这是什么意思", true, "", cardReplyReasonInterrogativeCue},
		{"zh_weishenme", "为什么要删掉这个", true, "", cardReplyReasonInterrogativeCue},
		{"zh_weisha", "为啥不走老路径", true, "", cardReplyReasonInterrogativeCue},
		{"zh_nali", "哪里报错了", true, "", cardReplyReasonInterrogativeCue},
		{"zh_zaina", "配置在哪改的", true, "", cardReplyReasonInterrogativeCue},
		{"zh_nayige", "应该选哪一个", true, "", cardReplyReasonInterrogativeCue},
		{"zh_nage", "哪个环境受影响", true, "", cardReplyReasonInterrogativeCue},
		{"zh_youmeiyou", "有没有跑过压测", true, "", cardReplyReasonInterrogativeCue},
		{"zh_shibushi", "是不是只改了测试环境", true, "", cardReplyReasonInterrogativeCue},
		{"zh_nengbuneng", "能不能先回滚", true, "", cardReplyReasonInterrogativeCue},
		{"zh_guolema", "CI过了吗", true, "", cardReplyReasonInterrogativeCue},
		{"zh_ceguoma", "回归测过吗", true, "", cardReplyReasonInterrogativeCue},
		{"zh_meikandong", "这段我没看懂", true, "", cardReplyReasonInterrogativeCue},
		{"zh_kanbudong", "完全看不懂", true, "", cardReplyReasonInterrogativeCue},
		{"zh_trailing_ma", "可以回滚吗", true, "", cardReplyReasonInterrogativeCue},
		{"zh_explain", "解释一下影响面", true, "", cardReplyReasonExplainRequest},
		{"zh_clarify", "请把风险说明清楚", true, "", cardReplyReasonExplainRequest},
		{"zh_doc_ne", "设计文档呢", true, "", cardReplyReasonExplainRequest},

		// English questions with and without `?`
		{"en_qmark", "What is this?", true, "", cardReplyReasonQuestionMark},
		{"en_what_no_qmark", "what is the blast radius", true, "", cardReplyReasonEnglishQuestion},
		{"en_why_no_qmark", "Why not roll back first", true, "", cardReplyReasonEnglishQuestion},
		{"en_can_you", "can you explain the diff", true, "", cardReplyReasonEnglishQuestion},
		{"en_did_you", "did you run race tests", true, "", cardReplyReasonEnglishQuestion},
		{"en_should_we", "Should we roll back", true, "", cardReplyReasonEnglishQuestion},
		{"en_can_i", "Can I deploy", true, "", cardReplyReasonEnglishQuestion},
		{"en_explain", "Explain the rollout risk", true, "", cardReplyReasonEnglishQuestion},
		{"zh_please_explain", "请解释回滚风险", true, "", cardReplyReasonExplainRequest},

		// URL query string `?` must not cause false positive, while trailing `?`/`？` outside URL IS caught
		{"url_with_query_not_question", "按这个链接执行 https://example.com/deploy?env=staging", false, "", cardReplyReasonNotQuestion},
		{"markdown_url_with_query_not_question", "按 [发布单](https://example.com/deploy?env=staging) 执行", false, "", cardReplyReasonNotQuestion},
		{"bare_url_with_trailing_ascii_qmark", "Use https://example.org?", true, "", cardReplyReasonQuestionMark},
		{"angle_url_with_trailing_question_mark", "<https://example.org>？", true, "", cardReplyReasonQuestionMark},

		// Non-question free-text instructions
		{"zh_non_question", "明天早上十点再发", false, "", cardReplyReasonNotQuestion},
		{"en_non_question", "Ship after QA signoff", false, "", cardReplyReasonNotQuestion},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyCardReply(tc.text, options, "先灰度 10%")
			if got.IsQuestion != tc.wantQ || got.MatchedOption != tc.wantOption || got.Reason != tc.wantReason {
				t.Fatalf("ClassifyCardReply(%q) = %+v, want {IsQuestion:%v MatchedOption:%q Reason:%q}",
					tc.text, got, tc.wantQ, tc.wantOption, tc.wantReason)
			}
			if IsCardQuestionReply(tc.text, options, "先灰度 10%") != tc.wantQ {
				t.Fatalf("IsCardQuestionReply(%q) mismatch", tc.text)
			}
		})
	}

	// Exact displayed label must always win over an earlier option's ID.
	t.Run("exact_label_precedes_earlier_option_id", func(t *testing.T) {
		opts := []DecisionOption{
			{ID: "Yes", Label: "Approve release"},
			{ID: "opt_yes", Label: "Yes"},
		}
		got := ClassifyCardReply("Yes", opts, "Approve release")
		if got.IsQuestion || got.MatchedOption != "Yes" || got.Reason != cardReplyReasonExactOption {
			t.Fatalf("exact label shadowed by earlier option ID: %+v", got)
		}
	})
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
	if _, err := s.updateSettingsSaveChecked(context.Background(), func(v *Settings) error {
		mutate(v)
		return nil
	}, nil, nil); err != nil {
		t.Fatalf("saveTestSettings: %v", err)
	}
}

func TestOutsideDecisionPreserveQuestionReplies(t *testing.T) {
	t.Run("enabled_preserves_question_and_allows_later_decision", func(t *testing.T) {
		e := newTodoEnv(t, nil)
		ctx := context.Background()
		saveTestSettings(t, e.s, func(v *Settings) {
			v.Main = "conv_main"
			v.PreserveQuestionReplies = new(true)
		})

		d := raiseOutside(t, e, "nightly", outsideFixture())
		askID := string(d.AskTodoID)
		ask := askOf(e.s, askID)
		asked := ask.AskedAt.Format(timeKeyLayout)

		// Owner asks a clarifying question on the outside decision card.
		res, err := e.s.answerDecisionText(ctx, askID, asked, "这个是啥？")
		if err != nil {
			t.Fatalf("answerDecisionText question: %v", err)
		}
		if !res.taken || !res.stays {
			t.Fatalf("expected taken=true stays=true, got %+v", res)
		}
		var wireOut assistantwire.TodoAskAnswered
		if err := res.answered(&wireOut, ownAsk{todo: askID, round: asked}); err != nil || wireOut.Delivered != "stays" {
			t.Fatalf("expected wire delivered=stays, got out=%+v err=%v", wireOut, err)
		}

		// Card MUST remain open: AcceptedAt is zero, backing todo is open, polling caller sees pending + question text.
		afterQ := askOf(e.s, askID)
		if !afterQ.AcceptedAt.IsZero() {
			t.Fatalf("AcceptedAt was written on preserved question: %v", afterQ.AcceptedAt)
		}
		if afterQ.Response != respondExplainFirst || afterQ.DueAt.IsZero() {
			t.Fatalf("expected explain_first + paused deadline, got response=%q dueAt=%v", afterQ.Response, afterQ.DueAt)
		}
		backing, ok := e.s.todoNow(askID)
		if !ok || backing.DoneAt != nil {
			t.Fatalf("backing todo %s should remain open, got ok=%v done=%v", askID, ok, backing.DoneAt)
		}
		polled := pollOutside(t, e, "nightly", d.ID)
		if polled.State != assistantwire.OutsideDecisionPending || polled.Answer == nil ||
			polled.Answer.Response != respondExplainFirst || polled.Answer.Text != "这个是啥？" {
			t.Fatalf("polled outside decision after question: %+v", polled)
		}
		// Main conversation must receive the non-blocking outside_question relay notice.
		if !hasQueuedRelayTool(e.s, "conv_main", outsideQuestionTool, "这个是啥？") {
			t.Fatalf("expected outside_question relay notice in conv_main, got %+v", queuedRelays(e.s, "conv_main"))
		}

		// After clarification, the owner can STILL settle the exact same original card by choosing an option.
		chosen, err := e.s.chooseOption(ctx, askID, asked, "Publish")
		if err != nil || !chosen.taken || chosen.stays {
			t.Fatalf("chooseOption after question: res=%+v err=%v", chosen, err)
		}
		afterChoice := askOf(e.s, askID)
		if afterChoice.AcceptedAt.IsZero() {
			t.Fatal("AcceptedAt should be set after choosing an option")
		}
		polledDone := pollOutside(t, e, "nightly", d.ID)
		if polledDone.State != assistantwire.OutsideDecisionAnswered || polledDone.Answer == nil || polledDone.Answer.Option != "Publish" {
			t.Fatalf("polled outside decision after choice: %+v", polledDone)
		}
		if row, ok := e.s.todoNow(askID); !ok || row.DoneAt == nil {
			t.Fatalf("backing todo %s should close after option choice", askID)
		}
	})

	t.Run("enabled_exact_typed_option_settles_immediately", func(t *testing.T) {
		e := newTodoEnv(t, nil)
		ctx := context.Background()
		saveTestSettings(t, e.s, func(v *Settings) {
			v.PreserveQuestionReplies = new(true)
		})

		d := raiseOutside(t, e, "nightly", outsideFixture())
		askID := string(d.AskTodoID)
		asked := askOf(e.s, askID).AskedAt.Format(timeKeyLayout)

		res, err := e.s.answerDecisionText(ctx, askID, asked, "Publish")
		if err != nil || !res.taken || res.stays {
			t.Fatalf("exact option text should settle immediately: res=%+v err=%v", res, err)
		}
		if askOf(e.s, askID).AcceptedAt.IsZero() {
			t.Fatal("AcceptedAt should be set for exact option text")
		}
		if polled := pollOutside(t, e, "nightly", d.ID); polled.State != assistantwire.OutsideDecisionAnswered {
			t.Fatalf("expected answered state, got %+v", polled)
		}
	})

	t.Run("disabled_default_keeps_legacy_behavior", func(t *testing.T) {
		e := newTodoEnv(t, nil)
		ctx := context.Background()
		if e.s.preserveQuestionRepliesOn(ctx) {
			t.Fatal("preserve_question_replies must default to false")
		}
		d := raiseOutside(t, e, "nightly", outsideFixture())
		askID := string(d.AskTodoID)
		asked := askOf(e.s, askID).AskedAt.Format(timeKeyLayout)

		res, err := e.s.answerDecisionText(ctx, askID, asked, "这个是啥？")
		if err != nil || !res.taken || res.stays {
			t.Fatalf("legacy default should settle text reply: res=%+v err=%v", res, err)
		}
		if askOf(e.s, askID).AcceptedAt.IsZero() {
			t.Fatal("legacy default should write AcceptedAt")
		}
		if polled := pollOutside(t, e, "nightly", d.ID); polled.State != assistantwire.OutsideDecisionAnswered {
			t.Fatalf("legacy default should mark outside decision answered: %+v", polled)
		}
	})
}

func TestNativeDecisionPreserveQuestionReplies(t *testing.T) {
	t.Run("enabled_preserves_zh_and_en_questions_then_allows_option", func(t *testing.T) {
		database := newNativeDecisionMemStore()
		s, f, todo := newSupervisedServiceOn(t, database)
		ctx := context.Background()
		saveTestSettings(t, s, func(v *Settings) {
			v.PreserveQuestionReplies = new(true)
		})

		waitsForReview(t, s, f, todo.ID, "两种走法：A 先灰度，B 直接全量。")
		if _, err := reviewErr(s, todo.ID, rolloutDecision()); err != nil {
			t.Fatal(err)
		}
		ask := askOf(s, todo.ID)
		asked := ask.AskedAt.Format(timeKeyLayout)

		sentBefore, noticesBefore := len(sentToAgent(f)), len(f.notices())
		res, err := s.answerDecisionText(ctx, todo.ID, asked, "回归测过吗")
		if err != nil || !res.taken || !res.stays {
			t.Fatalf("answerDecisionText zh question: res=%+v err=%v", res, err)
		}

		waitFor(t, "owner_cannot_answer notice with question text", func() bool { return len(f.notices()) > noticesBefore })
		notice := f.notices()[noticesBefore]
		if !strings.Contains(notice, "signal=owner_cannot_answer") || !strings.Contains(notice, "回归测过吗") {
			t.Fatalf("supervisor notice missing signal or owner question:\n%s", notice)
		}

		// Card stays open: AcceptedAt is zero, reviewNeedsUser preserved, no agent relay, no decision row written.
		if !askOf(s, todo.ID).AcceptedAt.IsZero() {
			t.Fatal("AcceptedAt must remain zero when question is preserved")
		}
		if got := todoNow(s, todo.ID); got.Supervision == nil || got.Supervision.State != reviewNeedsUser {
			t.Fatalf("supervision state should remain needs_user, got %+v", got.Supervision)
		}
		if len(sentToAgent(f)) != sentBefore {
			t.Fatalf("question must not be relayed to execution agent: %v", sentToAgent(f)[sentBefore:])
		}
		if rows, err := database.ListTodoDecisions(ctx, todo.ID, false); err != nil || len(rows) != 0 {
			t.Fatalf("preserved question must not write TodoDecisionRow: rows=%+v err=%v", rows, err)
		}
		if listedAsk(t, s, todo.ID) == nil {
			t.Fatal("decision card disappeared after preserved question")
		}

		// English question without `?` also stays open on the same round.
		noticesBefore2 := len(f.notices())
		res2, err := s.answerDecisionText(ctx, todo.ID, asked, "What is the rollback plan")
		if err != nil || !res2.taken || !res2.stays {
			t.Fatalf("answerDecisionText en question: res=%+v err=%v", res2, err)
		}
		waitFor(t, "second owner_cannot_answer notice", func() bool { return len(f.notices()) > noticesBefore2 })
		if !strings.Contains(f.notices()[noticesBefore2], "What is the rollback plan") {
			t.Fatalf("second notice missing English question:\n%s", f.notices()[noticesBefore2])
		}
		if !askOf(s, todo.ID).AcceptedAt.IsZero() {
			t.Fatal("AcceptedAt must remain zero after second preserved question")
		}

		// Finally the owner settles the exact same card by choosing an option.
		if rec := answerAsk(s, todo.ID, map[string]string{"option": "直接全量"}); rec.Code != http.StatusOK {
			t.Fatalf("choose option on original card after questions: %d %s", rec.Code, rec.Body.String())
		}
		if askOf(s, todo.ID).AcceptedAt.IsZero() {
			t.Fatal("AcceptedAt must be set after final option selection")
		}
	})

	t.Run("enabled_exact_typed_option_settles_native_card_immediately", func(t *testing.T) {
		database := newNativeDecisionMemStore()
		s, f, todo := newSupervisedServiceOn(t, database)
		ctx := context.Background()
		saveTestSettings(t, s, func(v *Settings) {
			v.PreserveQuestionReplies = new(true)
		})
		waitsForReview(t, s, f, todo.ID, "两种走法：A 先灰度，B 直接全量。")
		if _, err := reviewErr(s, todo.ID, rolloutDecision()); err != nil {
			t.Fatal(err)
		}
		asked := askOf(s, todo.ID).AskedAt.Format(timeKeyLayout)

		res, err := s.answerDecisionText(ctx, todo.ID, asked, "直接全量")
		if err != nil || !res.taken || res.stays {
			t.Fatalf("exact option text should settle native card: res=%+v err=%v", res, err)
		}
		if askOf(s, todo.ID).AcceptedAt.IsZero() {
			t.Fatal("AcceptedAt must be set for exact option text")
		}
	})

	t.Run("disabled_default_keeps_legacy_free_text_settlement", func(t *testing.T) {
		database := newNativeDecisionMemStore()
		s, f, todo := newSupervisedServiceOn(t, database)
		ctx := context.Background()
		waitsForReview(t, s, f, todo.ID, "两种走法：A 先灰度，B 直接全量。")
		if _, err := reviewErr(s, todo.ID, rolloutDecision()); err != nil {
			t.Fatal(err)
		}
		asked := askOf(s, todo.ID).AskedAt.Format(timeKeyLayout)

		res, err := s.answerDecisionText(ctx, todo.ID, asked, "这个是啥？")
		if err != nil || !res.taken || res.stays {
			t.Fatalf("legacy default should settle text reply: res=%+v err=%v", res, err)
		}
		if askOf(s, todo.ID).AcceptedAt.IsZero() {
			t.Fatal("legacy default should write AcceptedAt")
		}
	})
}

func TestBranchAskUserAntiSpamRouting(t *testing.T) {
	askArgs := func(wait bool) json.RawMessage {
		raw, _ := json.Marshal(map[string]any{
			"wait":      wait,
			"why_owner": "priority",
			"questions": []map[string]any{{
				"question": "Should this branch run nightly cleanup?",
				"options": []map[string]any{
					{"label": "Yes", "description": "Run cleanup"},
					{"label": "No", "description": "Skip cleanup"},
				},
			}},
		})
		return raw
	}

	t.Run("route_to_main_intercepts_branch_without_card_or_todo_and_keeps_main_unaffected", func(t *testing.T) {
		s, _ := newQuietService(t)
		ctx := context.Background()
		saveTestSettings(t, s, func(v *Settings) {
			v.Main = "conv_main"
			v.BranchAskUserMode = settings.BranchAskUserRouteToMain
		})

		// 1. Non-main (branch) session with wait=true must NOT block, push a card, or create todo_ask_*.
		outWait, err := s.toolAskUser(ctx, "box", "conv_branch_1", askArgs(true))
		if err != nil {
			t.Fatalf("branch toolAskUser(wait=true): %v", err)
		}
		if !strings.Contains(outWait, "main conversation") {
			t.Fatalf("unexpected branch tool response: %q", outWait)
		}

		// 2. Non-main (branch) session with wait=false is also routed, zero cards created.
		customGuidance := "请勿直接弹卡，先继续本地分析并等待主对话统一决策。"
		saveTestSettings(t, s, func(v *Settings) {
			v.BranchAskUserGuidance = &customGuidance
		})
		outNoWait, err := s.toolAskUser(ctx, "box", "conv_branch_2", askArgs(false))
		if err != nil {
			t.Fatalf("branch toolAskUser(wait=false): %v", err)
		}
		if outNoWait != customGuidance {
			t.Fatalf("expected custom guidance %q, got %q", customGuidance, outNoWait)
		}

		s.questions.mu.Lock()
		qCount := len(s.questions.m)
		s.questions.mu.Unlock()
		if qCount != 0 {
			t.Fatalf("branch ask_user must not push phone cards under route_to_main, got %d", qCount)
		}
		s.askTodos.mu.Lock()
		askTodoCount := len(s.askTodos.list)
		s.askTodos.mu.Unlock()
		if askTodoCount != 0 {
			t.Fatalf("branch ask_user must not create todo_ask_* under route_to_main, got %d", askTodoCount)
		}
		if !hasQueuedRelayTool(s, "conv_main", branchAskUserTool, "Should this branch run nightly cleanup?") {
			t.Fatalf("expected non-blocking branch_ask_user summary queued to conv_main, got %+v", queuedRelays(s, "conv_main"))
		}

		// 3. Main session (sessionID == cfg.Main) is completely unaffected and still raises its card.
		mainOut, err := s.toolAskUser(ctx, "box", "conv_main", askArgs(false))
		if err != nil {
			t.Fatalf("main toolAskUser(wait=false): %v", err)
		}
		if mainOut == customGuidance {
			t.Fatalf("main session must not be intercepted by branch_ask_user_mode")
		}
		s.questions.mu.Lock()
		mainQCount := len(s.questions.m)
		s.questions.mu.Unlock()
		if mainQCount != 1 {
			t.Fatalf("expected main session to raise 1 card, got %d", mainQCount)
		}
	})

	t.Run("route_to_main_without_configured_main_still_blocks_branch_card", func(t *testing.T) {
		s, _ := newQuietService(t)
		ctx := context.Background()
		customGuidance := "Custom guidance text."
		saveTestSettings(t, s, func(v *Settings) {
			v.Main = ""
			v.BranchAskUserMode = settings.BranchAskUserRouteToMain
			v.BranchAskUserGuidance = &customGuidance
		})
		out, err := s.toolAskUser(ctx, "box", "conv_orphan_branch", askArgs(true))
		if err != nil {
			t.Fatalf("branch toolAskUser without main: %v", err)
		}
		if !strings.Contains(out, "nothing was authorized") || !strings.Contains(out, "Failed to route") || !strings.Contains(out, customGuidance) {
			t.Fatalf("expected explicit failure + non-authorizing notice + guidance, got %q", out)
		}
		if out == customGuidance {
			t.Fatalf("failure path must not return identical bare customGuidance as success")
		}
		s.questions.mu.Lock()
		qCount := len(s.questions.m)
		s.questions.mu.Unlock()
		if qCount != 0 {
			t.Fatalf("must not push card when cfg.Main is empty under route_to_main, got %d", qCount)
		}
	})

	t.Run("default_owner_direct_preserves_legacy_branch_card", func(t *testing.T) {
		s, _ := newQuietService(t)
		ctx := context.Background()
		saveTestSettings(t, s, func(v *Settings) {
			v.Main = "conv_main"
		})
		v := s.settings(ctx)
		if got := settings.BranchAskUserMode(v.BranchAskUserMode); got != settings.BranchAskUserOwnerDirect {
			t.Fatalf("default mode = %q, want %q", got, settings.BranchAskUserOwnerDirect)
		}

		if _, err := s.toolAskUser(ctx, "box", "conv_branch_legacy", askArgs(false)); err != nil {
			t.Fatalf("legacy branch toolAskUser(wait=false): %v", err)
		}
		s.questions.mu.Lock()
		qCount := len(s.questions.m)
		s.questions.mu.Unlock()
		if qCount != 1 {
			t.Fatalf("default owner_direct should still raise 1 card for branch session, got %d", qCount)
		}
	})
}

func TestFeishuNonRecommendedOKOptionAndPreservedQuestionReceipt(t *testing.T) {
	e := newTodoEnv(t, nil)
	ctx := context.Background()
	var notes []string
	e.f.answerApp("feishu", "feishu.text", func(raw json.RawMessage) (any, error) {
		var p struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(raw, &p)
		notes = append(notes, p.Text)
		return map[string]any{"message_id": "om_note"}, nil
	})
	saveTestSettings(t, e.s, func(v *Settings) {
		v.PreserveQuestionReplies = new(true)
	})
	in := outsideFixture()
	in.Options = []assistantwire.OutsideDecisionOption{
		{ID: "opt_plan", Label: "Plan A", LeadsTo: "Run plan A"},
		{ID: "opt_ok", Label: "OK", LeadsTo: "Acknowledge without plan A"},
	}
	in.Recommend = "Plan A"
	d := raiseOutside(t, e, "nightly", in)
	e.s.accept.mu.Lock()
	e.s.accept.asks[string(d.AskTodoID)].Messages = []string{"om_card_1"}
	e.s.accept.mu.Unlock()

	// 1. Replying with a clarifying question when no Main handler is configured preserves the card
	// and uses the honest "kept (no handler)" receipt rather than claiming it was forwarded or chosen.
	if !e.s.acceptReply(ctx, "om_reply_q", "Can I deploy", false, "om_card_1") {
		t.Fatal("acceptReply did not handle question on card")
	}
	gotPending := pollOutside(t, e, "nightly", d.ID)
	if gotPending.State != assistantwire.OutsideDecisionPending || gotPending.Answer == nil || gotPending.Answer.Response != "explain_first" || gotPending.Answer.Option != "" {
		t.Fatalf("question should keep outside decision pending with explain_first response: %+v", gotPending)
	}
	if !askOf(e.s, string(d.AskTodoID)).AcceptedAt.IsZero() {
		t.Fatal("AcceptedAt must remain zero after preserved question")
	}
	if len(notes) == 0 || strings.Contains(notes[len(notes)-1], "已选") || strings.Contains(notes[len(notes)-1], "Chosen:") || strings.Contains(notes[len(notes)-1], "并转给处理方") {
		t.Fatalf("unexpected receipt when no handler existed: %v", notes)
	}

	// 2. A >4000-rune question whose only `?` is past 4000 runes must STILL stay open (classified before clipping).
	longQuestion := strings.Repeat("背景说明。", 900) + "这个能上吗？"
	if !e.s.acceptReply(ctx, "om_reply_long_q", longQuestion, false, "om_card_1") {
		t.Fatal("acceptReply did not handle long question")
	}
	if gotLong := pollOutside(t, e, "nightly", d.ID); gotLong.State != assistantwire.OutsideDecisionPending || !askOf(e.s, string(d.AskTodoID)).AcceptedAt.IsZero() {
		t.Fatalf("long >4000-rune question settled outside decision: %+v", gotLong)
	}

	// 3. Replying with the non-recommended option's ID ("opt_ok") must choose "OK", NOT recommended "Plan A".
	if !e.s.acceptReply(ctx, "om_reply_ok", "opt_ok", false, "om_card_1") {
		t.Fatal("acceptReply did not handle opt_ok")
	}
	got := pollOutside(t, e, "nightly", d.ID)
	if got.State != assistantwire.OutsideDecisionAnswered || got.Answer == nil || got.Answer.Option != "OK" {
		t.Fatalf("non-recommended option OK was misrouted to recommend: %+v", got)
	}

	// 4. Ambiguous case-colliding options ("OK" and "ok") with reply "Ok" must NOT fall through to passWords (Recommend).
	inAmb := outsideFixture()
	inAmb.Ref = "nightly-ambiguous-ok"
	inAmb.Options = []assistantwire.OutsideDecisionOption{
		{ID: "opt_plan", Label: "Plan A", LeadsTo: "Run plan A"},
		{ID: "opt_ok1", Label: "OK", LeadsTo: "Upper OK"},
		{ID: "opt_ok2", Label: "ok", LeadsTo: "Lower ok"},
	}
	inAmb.Recommend = "Plan A"
	dAmb := raiseOutside(t, e, "nightly", inAmb)
	e.s.accept.mu.Lock()
	e.s.accept.asks[string(dAmb.AskTodoID)].Messages = []string{"om_card_amb"}
	e.s.accept.mu.Unlock()
	if !e.s.acceptReply(ctx, "om_reply_amb", "Ok", false, "om_card_amb") {
		t.Fatal("acceptReply did not handle ambiguous Ok")
	}
	if gotAmb := pollOutside(t, e, "nightly", dAmb.ID); gotAmb.State != assistantwire.OutsideDecisionPending || gotAmb.Answer != nil {
		t.Fatalf("ambiguous Ok fell through to passWords/Recommend: %+v", gotAmb)
	}
}

func TestHasQuestionGuardHelper(t *testing.T) {
	// Ensure proto import stays exercised across build tags.
	_ = proto.Question{}
}
