package askround_test

import (
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/askround"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestClassifyCardReplyMatrix(t *testing.T) {
	options := []assistantwire.TodoDecisionOption{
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
		{"empty", "   ", false, "", askround.CardReplyReasonEmpty},
		{"exact_chinese_option", "先灰度 10%", false, "先灰度 10%", askround.CardReplyReasonExactOption},
		{"quoted_option", "「直接全量」", false, "直接全量", askround.CardReplyReasonExactOption},
		{"option_with_period", "直接全量。", false, "直接全量", askround.CardReplyReasonExactOption},
		{"single_letter_A", "A", false, "先灰度 10%", askround.CardReplyReasonExactOption},
		{"single_letter_lower_b", "b", false, "直接全量", askround.CardReplyReasonExactOption},
		{"option_id_exact", "opt_canary", false, "先灰度 10%", askround.CardReplyReasonExactOption},
		{"option_label_with_question_mark_verbatim", "是否跳过预发？", false, "是否跳过预发？", askround.CardReplyReasonExactOption},
		{"option_label_with_explain_cue_verbatim", "解释一下方案A", false, "解释一下方案A", askround.CardReplyReasonExactOption},
		{"option_plus_question_mark", "直接全量？", true, "", askround.CardReplyReasonQuestionMark},
		{"option_plus_ascii_question_mark", "直接全量?", true, "", askround.CardReplyReasonQuestionMark},
		{"zh_what_is_this_qmark", "这个是啥？", true, "", askround.CardReplyReasonQuestionMark},
		{"zh_what_is_this_no_qmark", "这个是啥", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_shenme", "这是什么意思", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_weishenme", "为什么要删掉这个", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_weisha", "为啥不走老路径", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_nali", "哪里报错了", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_zaina", "配置在哪改的", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_nayige", "应该选哪一个", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_nage", "哪个环境受影响", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_youmeiyou", "有没有跑过压测", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_shibushi", "是不是只改了测试环境", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_nengbuneng", "能不能先回滚", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_guolema", "CI过了吗", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_ceguoma", "回归测过吗", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_meikandong", "这段我没看懂", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_kanbudong", "完全看不懂", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_trailing_ma", "可以回滚吗", true, "", askround.CardReplyReasonInterrogativeCue},
		{"zh_explain", "解释一下影响面", true, "", askround.CardReplyReasonExplainRequest},
		{"zh_clarify", "请把风险说明清楚", true, "", askround.CardReplyReasonExplainRequest},
		{"zh_doc_ne", "设计文档呢", true, "", askround.CardReplyReasonExplainRequest},
		{"en_qmark", "What is this?", true, "", askround.CardReplyReasonQuestionMark},
		{"en_what_no_qmark", "what is the blast radius", true, "", askround.CardReplyReasonEnglishQuestion},
		{"en_why_no_qmark", "Why not roll back first", true, "", askround.CardReplyReasonEnglishQuestion},
		{"en_can_you", "can you explain the diff", true, "", askround.CardReplyReasonEnglishQuestion},
		{"en_did_you", "did you run race tests", true, "", askround.CardReplyReasonEnglishQuestion},
		{"en_should_we", "Should we roll back", true, "", askround.CardReplyReasonEnglishQuestion},
		{"en_can_i", "Can I deploy", true, "", askround.CardReplyReasonEnglishQuestion},
		{"en_explain", "Explain the rollout risk", true, "", askround.CardReplyReasonEnglishQuestion},
		{"zh_please_explain", "请解释回滚风险", true, "", askround.CardReplyReasonExplainRequest},
		{"url_with_query_not_question", "按这个链接执行 https://example.com/deploy?env=staging", false, "", askround.CardReplyReasonNotQuestion},
		{"markdown_url_with_query_not_question", "按 [发布单](https://example.com/deploy?env=staging) 执行", false, "", askround.CardReplyReasonNotQuestion},
		{"bare_url_with_trailing_ascii_qmark", "Use https://example.org?", true, "", askround.CardReplyReasonQuestionMark},
		{"angle_url_with_trailing_question_mark", "<https://example.org>？", true, "", askround.CardReplyReasonQuestionMark},
		{"zh_non_question", "明天早上十点再发", false, "", askround.CardReplyReasonNotQuestion},
		{"en_non_question", "Ship after QA signoff", false, "", askround.CardReplyReasonNotQuestion},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := askround.ClassifyCardReply(tc.text, options, "先灰度 10%")
			if got.IsQuestion != tc.wantQ || got.MatchedOption != tc.wantOption || got.Reason != tc.wantReason {
				t.Fatalf("ClassifyCardReply(%q) = %+v, want {IsQuestion:%v MatchedOption:%q Reason:%q}",
					tc.text, got, tc.wantQ, tc.wantOption, tc.wantReason)
			}
			if askround.IsCardQuestionReply(tc.text, options, "先灰度 10%") != tc.wantQ {
				t.Fatalf("IsCardQuestionReply(%q) mismatch", tc.text)
			}
		})
	}

	t.Run("exact_label_precedes_earlier_option_id", func(t *testing.T) {
		opts := []assistantwire.TodoDecisionOption{
			{ID: "Yes", Label: "Approve release"},
			{ID: "opt_yes", Label: "Yes"},
		}
		got := askround.ClassifyCardReply("Yes", opts, "Approve release")
		if got.IsQuestion || got.MatchedOption != "Yes" || got.Reason != askround.CardReplyReasonExactOption {
			t.Fatalf("exact label shadowed by earlier option ID: %+v", got)
		}
	})
}
