package askround_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/askround"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestOralOutsideRequiresOptInMainOwnerWordsAndExactOption(t *testing.T) {
	options := []assistantwire.TodoDecisionOption{{ID: "approve", Label: "Approve"}, {ID: "hold", Label: "Hold"}}
	askedAt := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	afterAsk := askedAt.Add(time.Minute)
	beforeAsk := askedAt.Add(-time.Minute)
	goodProof := func(quoteText string) askround.OralProof {
		return askround.OralProof{
			VerifiedOwner: true,
			DirectOwner:   true,
			AskedAt:       askedAt,
			QuoteAt:       afterAsk,
			QuoteText:     quoteText,
			Recommend:     "Approve",
		}
	}
	for _, tc := range []struct {
		name, option, said      string
		enabled, main, accepted bool
		proof                   askround.OralProof
		storeErr                error
		want                    bool
	}{
		{name: "default rejection", option: "Approve", said: "Please approve", main: true, proof: goodProof("Please approve")},
		{name: "non main rejection", option: "Approve", said: "Please approve", enabled: true, proof: goodProof("Please approve")},
		{name: "unverified quote rejection", option: "Approve", said: "Please approve", enabled: true, main: true, proof: askround.OralProof{VerifiedOwner: false, DirectOwner: true, AskedAt: askedAt, QuoteAt: afterAsk, QuoteText: "Please approve"}},
		{name: "relayed quote rejection", option: "Approve", said: "Please approve", enabled: true, main: true, proof: askround.OralProof{VerifiedOwner: true, DirectOwner: false, AskedAt: askedAt, QuoteAt: afterAsk, QuoteText: "Please approve"}},
		{name: "stale pre-ask quote rejection", option: "Approve", said: "Please approve", enabled: true, main: true, proof: askround.OralProof{VerifiedOwner: true, DirectOwner: true, AskedAt: askedAt, QuoteAt: beforeAsk, QuoteText: "Please approve"}},
		{name: "missing owner words", option: "Approve", said: "  ", enabled: true, main: true, proof: goodProof("Please approve")},
		{name: "mismatched option", option: "Publish", said: "Please publish", enabled: true, main: true, proof: goodProof("Please publish")},
		{name: "question rejected", option: "Approve", said: "Should we Approve?", enabled: true, main: true, proof: goodProof("Should we Approve?")},
		{name: "negation rejected", option: "Approve", said: "Don't approve this", enabled: true, main: true, proof: goodProof("Don't approve this")},
		{name: "cherry-picked substring from negative quote rejected", option: "Approve", said: "Approve", enabled: true, main: true, proof: goodProof("不要选 Approve，再等等")},
		{name: "deferral mention rejected", option: "Approve", said: "I will review Approve after lunch", enabled: true, main: true, proof: goodProof("I will review Approve after lunch")},
		{name: "unrelated affirmative rejected", option: "Approve", said: "Yes, the build finished", enabled: true, main: true, proof: goodProof("Yes, the build finished")},
		{name: "unrelated quote rejected", option: "Approve", said: "今天天气不错", enabled: true, main: true, proof: goodProof("今天天气不错")},
		{name: "different option quoted rejected", option: "Approve", said: "Hold", enabled: true, main: true, proof: goodProof("Hold this release")},
		{name: "comparative multi-option statement rejected", option: "Approve", said: "Choose Hold over Approve", enabled: true, main: true, proof: goodProof("Choose Hold over Approve")},
		{name: "negation in second sentence rejected", option: "Approve", said: "Approve", enabled: true, main: true, proof: goodProof("Approve! Wait, do not approve this yet.")},
		{name: "question in second sentence rejected", option: "Approve", said: "Approve", enabled: true, main: true, proof: goodProof("Approve! Wait, is it safe?")},
		{name: "negated hold option rejected", option: "Hold", said: "Do not hold this", enabled: true, main: true, proof: goodProof("Do not hold this")},
		{name: "curly apostrophe negated hold rejected", option: "Hold", said: "Hold", enabled: true, main: true, proof: goodProof("Hold! Wait, don\u2019t hold this.")},
		{name: "general nt contraction neednt rejected", option: "Hold", said: "Hold", enabled: true, main: true, proof: goodProof("Hold! We needn\u2019t hold this after all.")},
		{name: "label", option: "Approve", said: "Please approve", enabled: true, main: true, proof: goodProof("Please approve"), accepted: true, want: true},
		{name: "stable id", option: "approve", said: "Please approve", enabled: true, main: true, proof: goodProof("Please approve"), accepted: true, want: true},
		{name: "recommend affirmative", option: "Approve", said: "按推荐走，没问题", enabled: true, main: true, proof: goodProof("按推荐走，没问题"), accepted: true, want: true},
		{name: "already answered", option: "Approve", said: "Please approve", enabled: true, main: true, proof: goodProof("Please approve")},
		{name: "persistence failure", option: "Approve", said: "Please approve", enabled: true, main: true, proof: goodProof("Please approve"), storeErr: errors.New("store unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			result, err := askround.OralOutside(context.Background(), "todo_od_trip", "main", tc.option, tc.said, options, tc.enabled, tc.main, tc.proof, func(ctx context.Context, a assistantwire.OutsideDecisionAnswer) (bool, error) {
				calls++
				if !askround.IsOral(ctx) || a.AnsweredBy != assistantwire.OutsideAnswerOralOwnerMain || a.Option != "Approve" || a.OptionID != "approve" || a.Text != "" || a.Response != "" || a.OralQuote != tc.said {
					t.Fatalf("lost oral provenance or exact option: %+v", a)
				}
				return tc.accepted, tc.storeErr
			})
			if (err == nil) != tc.want || tc.want && result == "" || !tc.want && result != "" {
				t.Fatalf("result=%q err=%v", result, err)
			}
			if !tc.want && tc.name != "already answered" && tc.name != "persistence failure" && calls != 0 {
				t.Fatal("refused input reached persistence")
			}
			if askround.IsOral(context.Background()) {
				t.Fatal("oral provenance leaked")
			}
		})
	}

	// Multi-word competing option label with extra internal whitespace (and zero deferral words) must be caught specifically by competing-option scan.
	t.Run("multi_word_competing_option_with_extra_whitespace_rejected", func(t *testing.T) {
		multiOpts := []assistantwire.TodoDecisionOption{
			{Label: "Approve"},
			{Label: "Ship Canary"},
		}
		_, err := askround.OralOutside(context.Background(), "todo_od_mw", "main", "Approve", "Choose  Ship   Canary  over Approve", multiOpts, true, true, goodProof("Choose  Ship   Canary  over Approve"), func(context.Context, assistantwire.OutsideDecisionAnswer) (bool, error) {
			t.Fatal("ambiguous multi-word competing option reached persistence")
			return false, nil
		})
		if err == nil || !strings.Contains(err.Error(), "another option ambiguously") {
			t.Fatalf("expected multi-word competing option ambiguity error, got %v", err)
		}
	})
}

// A recommend is kept when it names one of the question's options, with or without a deadline; reversible as the
// asker said it.
func TestAskRecommendAndReversible(t *testing.T) {
	opts := []proto.QuestionOption{{Label: "A"}, {Label: "B"}}
	var a askround.DeadlineArgs
	_ = json.Unmarshal([]byte(`{"reversible":false,"questions":[{"recommend":" B "},{"recommend":"C"},{}]}`), &a)
	if got := []string{askround.Recommend(a, 0, opts), askround.Recommend(a, 1, opts), askround.Recommend(a, 2, opts), askround.Recommend(a, 3, opts)}; strings.Join(got, ",") != "B,,," {
		t.Fatalf("recommends %q", got)
	}
	var ix proto.Interaction
	askround.KeepDecision(&ix, a, askround.Deadline{})
	if ix.Deadline != nil || ix.Reversible == nil || *ix.Reversible {
		t.Fatalf("no deadline, reversible false: %+v %+v", ix.Deadline, ix.Reversible)
	}
	ix = proto.Interaction{}
	askround.KeepDecision(&ix, askround.DeadlineArgs{}, askround.Deadline{})
	if ix.Deadline != nil || ix.Reversible != nil {
		t.Fatalf("nothing said: %+v %+v", ix.Deadline, ix.Reversible)
	}
}
