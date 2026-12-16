package larkxdm

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

const draftMax = 3000

// ReplyCallBySession handles larkx_guest_reply from an opt-in full Persona session backed by a DM record.
func (s *Service) ReplyCallBySession(ctx context.Context, session, name string, args json.RawMessage) proto.ToolResult {
	if name != ReplyTool {
		return proto.TextResult("unknown tool "+name, true)
	}
	if session == "" || s.host == nil {
		return proto.TextResult("no waiting private-chat request", true)
	}
	b := s.larkxDMBook()
	b.mu.Lock()
	if err := b.load(ctx, s.host); err != nil {
		b.mu.Unlock()
		return proto.TextResult("reply unavailable", true)
	}
	var k string
	for rk, rec := range b.records {
		if rec != nil && rec.FullSession && rec.SessionID == session {
			k = rk
			break
		}
	}
	b.mu.Unlock()
	if k == "" {
		return proto.TextResult("no waiting private-chat request", true)
	}
	return s.ReplyCall(ctx, k, session, name, args)
}

// ReplyCall is the guest's only tool. It reviews before any transport call. Shadow records a draft, all_confirm and
// sensitive auto drafts raise an owner decision, and request/session state makes delivery idempotent.
func (s *Service) ReplyCall(ctx context.Context, k, session, name string, args json.RawMessage) proto.ToolResult {
	if name != ReplyTool {
		return proto.TextResult("unknown tool "+name, true)
	}
	var in struct {
		RequestID string `json:"request_id"`
		Text      string `json:"text"`
	}
	if json.Unmarshal(args, &in) != nil {
		return proto.TextResult("invalid reply arguments", true)
	}
	text := strings.TrimSpace(in.Text)
	if text == "" || utf8.RuneCountInString(text) > draftMax {
		return proto.TextResult("text is required and must be at most 3000 characters", true)
	}
	h := s.host
	b := s.larkxDMBook()
	b.mu.Lock()
	if err := b.load(ctx, h); err != nil {
		b.mu.Unlock()
		return proto.TextResult("reply unavailable", true)
	}
	rec := b.records[k]
	if rec == nil || !h.KnowsSession(ctx, k, rec.SessionID, session) {
		b.mu.Unlock()
		return proto.TextResult("no waiting private-chat request", true)
	}
	if rec.State == stateSent {
		b.mu.Unlock()
		return proto.TextResult("already sent; end the turn", false)
	}
	if rec.State != stateAsked {
		b.mu.Unlock()
		return proto.TextResult("this request is not accepting a reply", true)
	}
	if !rec.ExpiresAt.IsZero() && time.Now().After(rec.ExpiresAt) {
		rec.State = stateExpired
		_ = b.save(ctx, h)
		b.mu.Unlock()
		return proto.TextResult("the request expired; do not send", true)
	}
	if in.RequestID == "" || in.RequestID != rec.RequestID {
		b.mu.Unlock()
		return proto.TextResult("request_id does not match the current visitor request; do not answer an older request", true)
	}
	if rec.Answering {
		b.mu.Unlock()
		return proto.TextResult("this answer is already being delivered; end the turn", true)
	}
	rec.Answering = true
	mode, requestID, chatID, senderID := rec.Mode, rec.RequestID, rec.ChatID, rec.SenderID
	question, reviewPolicy, reviewError := rec.Question, rec.Review, rec.OnReviewError
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		if current := b.records[k]; current != nil {
			current.Answering = false
		}
		b.mu.Unlock()
	}()

	review := reviewRules(text)
	if questionreview := reviewRules(question); questionreview.Action == "confirm" && review.Action == "allow" {
		review = reviewDecision{Action: "confirm", Reason: "sensitive_question_" + questionreview.Reason}
	}
	// reviewPolicy "rules" is the configurable no-model path: regex rules remain the floor. "model_and_rules" also
	// runs the cheap review model; the phase-two small-model output filter hooks into reviewModel below.
	if mode == "auto" && review.Action == "allow" && reviewPolicy == "model_and_rules" {
		modelreview, err := s.reviewModel(ctx, question, text)
		if err != nil {
			if reviewError == "block" {
				review = reviewDecision{Action: "block", Reason: "review_unavailable"}
			} else {
				review = reviewDecision{Action: "confirm", Reason: "review_unavailable"}
			}
		} else if modelreview.Action != "allow" {
			review = modelreview
		}
	}
	turn := auditTurn(requestID, chatID, senderID)
	if mode == "shadow" {
		h.Audit(ctx, "shadow_draft", review.Reason, turn, session)
		finishRecord(ctx, h, b, k, stateSent, "shadow")
		return proto.TextResult("shadow mode: the draft was recorded for the owner and nothing was sent; end the turn", false)
	}
	if mode == "all_confirm" || review.Action == "confirm" {
		return s.holdDraft(ctx, k, text, review.Reason)
	}
	if review.Action == "block" {
		finishRecord(ctx, h, b, k, stateDeclined, review.Reason)
		return proto.TextResult("this answer may not be sent; give a brief refusal instead", true)
	}
	if err := h.SendAnswer(ctx, chatID, requestID, text); err != nil {
		return proto.TextResult("the answer could not be delivered; do not retry blindly", true)
	}
	finishRecord(ctx, h, b, k, stateSent, review.Reason)
	h.Audit(ctx, "sent", review.Reason, turn, session)
	return proto.TextResult("sent; end the turn now", false)
}

func finishRecord(ctx context.Context, h Host, b *larkxDMBook, k, state, reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.load(ctx, h); err != nil {
		return
	}
	rec := b.records[k]
	if rec == nil {
		return
	}
	draft := rec.Draft
	rec.State, rec.Reason, rec.Draft, rec.Question, rec.DecisionID = state, reason, "", "", ""
	rec.DraftHash = hash(draft)
	_ = b.save(ctx, h)
}

func (s *Service) holdDraft(ctx context.Context, k, draft, reason string) proto.ToolResult {
	h := s.host
	b := s.larkxDMBook()
	b.mu.Lock()
	if err := b.load(ctx, h); err != nil {
		b.mu.Unlock()
		return proto.TextResult("the draft could not be held", true)
	}
	rec := b.records[k]
	if rec == nil {
		b.mu.Unlock()
		return proto.TextResult("no request", true)
	}
	rec.State = stateReview
	rec.Draft, rec.Reason = draft, reason
	rec.DraftHash = hash(draft)
	rec.ExpiresAt = time.Now().Add(decisionTimeout)
	if err := b.save(ctx, h); err != nil {
		b.mu.Unlock()
		return proto.TextResult("the draft could not be saved for approval", true)
	}
	requestID, session, question := rec.RequestID, rec.SessionID, rec.Question
	noLiveEvidence := rec.WorkspaceRevision != "" && rec.WorkspaceFailures > 0
	b.mu.Unlock()

	reversible := true
	allowDefault := false
	lang := h.Lang(ctx)
	background := i18n.T(lang, "assistant-feishu.larkx_dm_decision_background", i18n.Args{
		"question": clipRunes(question, 500), "draft": draft})
	if noLiveEvidence {
		background = i18n.T(lang, "assistant-feishu.larkx_dm_decision_no_live_evidence") + "\n\n" + background
	}
	decisionID, err := h.RaiseDecision(ctx, assistantwire.OutsideDecisionRequest{
		Ref: "larkx_dm:" + requestID, Title: i18n.T(lang, "assistant-feishu.larkx_dm_decision_title"),
		Background: background,
		WhyOwner:   i18n.T(lang, "assistant-feishu.larkx_dm_decision_why"),
		Options: []assistantwire.OutsideDecisionOption{
			{ID: "send", Label: i18n.T(lang, "assistant-feishu.larkx_dm_decision_send"), LeadsTo: i18n.T(lang, "assistant-feishu.larkx_dm_decision_send_leads")},
			{ID: "drop", Label: i18n.T(lang, "assistant-feishu.larkx_dm_decision_drop"), LeadsTo: i18n.T(lang, "assistant-feishu.larkx_dm_decision_drop_leads")}},
		Recommend: "drop", CostOfWaiting: i18n.T(lang, "assistant-feishu.larkx_dm_decision_wait"),
		Reversible: &reversible, AllowDefault: &allowDefault,
	})
	if err != nil {
		h.Logf("larkx dm: raise owner decision: %v", err)
		return proto.TextResult("the owner approval card could not be created; nothing was sent", true)
	}
	b.mu.Lock()
	if rec = b.records[k]; rec != nil {
		rec.DecisionID = decisionID
		_ = b.save(ctx, h)
	}
	b.mu.Unlock()
	h.Audit(ctx, "review_held", reason, assistantwire.LarkxDMGuestTurn{RequestID: assistantwire.LarkxDMRequestID(requestID)}, session)
	return proto.TextResult("held for the owner's confirmation; do not claim it was sent and end the turn", false)
}

// DecisionDecided sends only the stored draft after the exact send option. Any other answer drops it.
func (s *Service) DecisionDecided(ctx context.Context, ref, option string) {
	requestID := strings.TrimPrefix(ref, "larkx_dm:")
	if requestID == "" || requestID == ref {
		return
	}
	h := s.host
	b := s.larkxDMBook()
	b.mu.Lock()
	if err := b.load(ctx, h); err != nil {
		b.mu.Unlock()
		return
	}
	var found *record
	for _, rec := range b.records {
		if rec.RequestID == requestID {
			found = rec
			break
		}
	}
	if found == nil || found.State != stateReview || time.Now().After(found.ExpiresAt) {
		b.mu.Unlock()
		return
	}
	draft, chatID := found.Draft, found.ChatID
	if option != "send" && option != i18n.T(h.Lang(ctx), "assistant-feishu.larkx_dm_decision_send") {
		found.State, found.Draft, found.Question = stateDeclined, "", ""
		_ = b.save(ctx, h)
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	if err := h.SendAnswer(ctx, chatID, requestID, draft); err != nil {
		return
	}
	b.mu.Lock()
	found.State, found.Draft, found.Question = stateSent, "", ""
	found.DraftHash = hash(draft)
	_ = b.save(ctx, h)
	b.mu.Unlock()
}
