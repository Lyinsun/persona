package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/assistant/urgentcall"
	"github.com/nwverse/persona/server/internal/i18n"
)

// urgent_call.rules in persona_settings: the owner's "what counts as urgent" list (docs/assistant/urgent-call.md). The
// owner says "from now on, call me about X too"; the assistant reads the rule back and adds it here, and it takes
// effect only once the owner approves the card on the phone, as every setting change. Settings › Urgent calls edits
// the same list.

const urgentRulesSettingKey = "urgent_call.rules"

// urgentRuleValue is add's, update's and remove's value.
type urgentRuleValue struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

func (s *Service) urgentRulesSetting() ownSetting {
	return ownSetting{Setting: Setting{Key: urgentRulesSettingKey, Title: "What counts as urgent (urgent calls)",
		Actions: []string{"get", "add", "update", "remove"},
		About: "the rules an urgent_call with why rule must match; the built-in ones are money_loss, harm and agent_disaster. " +
			"Add one only when the owner asked to be called about that kind of matter, in their words, after reading it back to them",
		Value: `add: {"text": "<the kind of matter, in the owner's words>"}; update: {"id", "text"}; remove: {"id"}`},
		get: s.getUrgentRules, change: s.changeUrgentRules}
}

func (s *Service) getUrgentRules(ctx context.Context) (string, error) {
	return s.urgentcall().FormatRulesSummary(ctx)
}

func (s *Service) changeUrgentRules(ctx context.Context, action string, raw json.RawMessage) (*ownChange, error) {
	var v urgentRuleValue
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, errors.New(`value must be {"id", "text"}`)
	}
	v.ID = strings.TrimSpace(v.ID)
	v.Text = strings.Join(strings.Fields(v.Text), " ")
	if s.store() == nil {
		return nil, errors.New("no database on this hub")
	}
	set, err := s.urgentcall().Settings(ctx)
	if err != nil {
		return nil, err
	}
	language := s.urgentcall().Language(ctx) // the built-in rules' words, as the owner reads them
	at := slices.IndexFunc(set.Rules, func(r urgentcall.Rule) bool { return r.ID == v.ID })
	switch action {
	case "add", "update":
		if v.Text == "" || utf8.RuneCountInString(v.Text) > urgentcall.RuleTextMax {
			return nil, fmt.Errorf("text must be 1 to %d characters", urgentcall.RuleTextMax)
		}
	}
	switch action {
	case "add":
		if len(set.Rules) >= urgentcall.RulesMax {
			return nil, fmt.Errorf("the list already has %d rules: remove one first", urgentcall.RulesMax)
		}
		if slices.ContainsFunc(set.Rules, func(r urgentcall.Rule) bool { return strings.EqualFold(urgentcall.RuleText(r, language), v.Text) }) {
			return &ownChange{summary: "That rule is already in the list."}, nil
		}
		id := "r_" + randomHex(3)
		return &ownChange{cardText: func(l i18n.Lang) string {
			return i18n.T(l, "assistant-urgent_call.rule_add", i18n.Args{"text": v.Text})
		}, apply: func(ctx context.Context) (string, error) {
			return s.urgentcall().AddRule(ctx, id, v.Text)
		}}, nil
	case "update", "remove":
		if at < 0 {
			return nil, fmt.Errorf("no rule %q: get lists them", v.ID)
		}
		old := urgentcall.RuleText(set.Rules[at], language)
		if action == "update" {
			return &ownChange{
				preview:        &settingChangePreview{before: old, after: v.Text},
				proposalDigest: settingProposalDigest(urgentRulesSettingKey, action, old, v.Text),
				cardText: func(l i18n.Lang) string {
					return i18n.T(l, "assistant-urgent_call.rule_update", i18n.Args{"old": old, "text": v.Text})
				}, apply: func(ctx context.Context) (string, error) {
					return s.urgentcall().UpdateRule(ctx, v.ID, v.Text)
				}}, nil
		}
		return &ownChange{cardText: func(l i18n.Lang) string {
			return i18n.T(l, "assistant-urgent_call.rule_remove", i18n.Args{"text": old})
		}, apply: func(ctx context.Context) (string, error) {
			return s.urgentcall().RemoveRule(ctx, v.ID)
		}}, nil
	}
	return nil, fmt.Errorf("unknown action %q", action)
}
