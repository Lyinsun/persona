package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant/approvaldurable"
	"github.com/nwverse/persona/server/internal/assistant/outboundtext"
	"github.com/nwverse/persona/server/internal/assistant/outboundvoice"
	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// The root's side of the durable prepared approvals (internal/assistant/approvaldurable, #21461): the component on
// first use and its Host, which answers its narrow questions from the rest of the root; the parts of a restored card
// that are the fleet's (its pending card, the journal's entry); and the families whose code is the root's: the
// executors of a repository's binding and of one of the assistant's own settings, and a message send's whole family
// (its descriptor, which outbound_messages.go builds, and its executor).

// approvalDurableRef is the Service field that holds the component (Service.durables), made on first use.
type approvalDurableRef = atomic.Pointer[approvaldurable.Component]

// approvalDurable is the Service's durable prepared approvals. A Service gets them at their first use, a Service a
// test builds as a literal too.
func (s *Service) approvalDurable() *approvaldurable.Component {
	if c := s.durables.Load(); c != nil {
		return c
	}
	s.durables.CompareAndSwap(nil, approvaldurable.New(approvaldurableHost{s, s}))
	return s.durables.Load()
}

// updatePreparedApprovalExpiry moves the deadline of pending card p's durable prepared approval, in its stored row
// (the component's SaveExpiry) and then in the card. It does nothing for a card without one.
func (s *Service) updatePreparedApprovalExpiry(ctx context.Context, p *pending, deadline time.Time) error {
	s.fleet.mu.Lock()
	if p == nil || p.prepared == nil || p.prepared.durable == nil {
		s.fleet.mu.Unlock()
		return nil
	}
	d := *p.prepared.durable
	ix := p.ix
	s.fleet.mu.Unlock()

	updated, err := s.approvalDurable().SaveExpiry(ctx, ix, d, deadline)
	if updated == nil || err != nil {
		return err
	}
	s.fleet.mu.Lock()
	if p.prepared != nil && p.prepared.durable != nil {
		p.prepared.durable = updated
	}
	s.fleet.mu.Unlock()
	return nil
}

func (s *Service) ownsDurableWaiting(entry approvalJournalEntry) bool {
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	p := s.fleet.interactions[entry.ID]
	return p != nil && p.prepared != nil && p.prepared.durable != nil && p.prepared.waiting && entry.matchesStored(p.ix)
}

// retainDurableWaiting says whether the journal's waiting durable card entry is still to be kept after a restart
// (the component's RetainWaiting).
func (s *Service) retainDurableWaiting(ctx context.Context, entry approvalJournalEntry) (bool, error) {
	return s.approvalDurable().RetainWaiting(ctx, entry.ID, entry.CreatedAt, func() bool { return s.ownsDurableWaiting(entry) })
}

// prepareRestoredDurableLocked rehydrates a pending durable prepared card under s.fleet.mu (the component's
// RestoreLocked decides): the card p gets the operation that executes the owner's answer and its deadline, and waits
// for the answer again. It returns (keep, promotePreDetachDeadline, needsCleanup).
func (s *Service) prepareRestoredDurableLocked(p *pending, stored proto.Interaction, snap approvaldurable.RestoreSnapshot) (bool, time.Time, string) {
	return s.approvalDurable().RestoreLocked(stored, snap, func(op approvalops.Operation, deadline time.Time) {
		runCtx := s.runCtx()
		p.ix.CanClarify = true
		p.ix.ExpiresAt = deadline
		p.ix.Private = p.ix.Private || op.Durable.Private()
		a := &preparedApproval{
			op:               op,
			durable:          op.Durable,
			caller:           runCtx,
			release:          make(chan struct{}),
			deliveries:       map[string]clarifyDelivery{},
			clarified:        true,
			waiting:          true,
			decisionDeadline: deadline,
		}
		close(a.release)
		p.prepared = a
		a.decisionTimer = time.AfterFunc(max(0, time.Until(deadline)), func() {
			if runCtx.Err() == nil {
				s.expirePreparedGen(p, 0)
			}
		})
		s.armPreparedStaleTimerLocked(p)
	})
}

// buildAssistantSettingDurable is approvaldurable.BuildAssistantSetting under the name settings_tool.go calls it by.
func (s *Service) buildAssistantSettingDurable(call ToolCall, toolName, action, key string, value json.RawMessage, lang i18n.Lang, proposal, expectedDigest string, sensitive, applyChecksProposal bool, card proto.Interaction, replacement, denied, unanswered string) *approvalops.Durable {
	return approvaldurable.BuildAssistantSetting(call, toolName, action, key, value, lang, proposal, expectedDigest, sensitive, applyChecksProposal, card, replacement, denied, unanswered)
}

type repositoryAddDurableMeta struct {
	Binding RepositoryBinding `json:"binding"`
}

func buildRepositoryAddDurable(
	machine, session, tool string,
	in repositorySaveRequest,
	binding RepositoryBinding,
	card proto.Interaction,
	replacement, denied, unanswered string,
) *approvalops.Durable {
	rawArgs, err := json.Marshal(in)
	if err != nil {
		return nil
	}
	d, err := approvalops.NewDurable(approvalops.FamilyRepositoryAdd, tool, rawArgs)
	if err != nil {
		return nil
	}
	d, err = d.WithMeta(repositoryAddDurableMeta{Binding: binding})
	if err != nil {
		return nil
	}
	d = d.WithOrigin(machine, session).
		WithPolicy(card.DecisionClass, card.Private, false).
		WithOccurrence(card.ID, card.CreatedAt, card.ExpiresAt).
		WithOutcomeText(replacement, denied, unanswered)
	return &d
}

type messageSendInput struct {
	Channel        string                 `json:"channel"`
	Target         string                 `json:"target"`
	Text           string                 `json:"text"`
	Mentions       []outboundtext.Mention `json:"mentions,omitempty"`
	ReplyTo        string                 `json:"reply_to,omitempty"`
	ReplyInThread  bool                   `json:"reply_in_thread,omitempty"`
	SourceAccount  string                 `json:"source_account,omitempty"`
	Key            string                 `json:"idempotency_key"`
	MsgType        string                 `json:"msg_type,omitempty"`
	SingleAsk      string                 `json:"single_ask,omitempty"`
	SourceFacts    []string               `json:"source_facts,omitempty"`
	PriorThreadRef string                 `json:"prior_thread_ref,omitempty"`
	AllowLong      bool                   `json:"allow_long,omitempty"`
}

type messageSendDurableMeta struct {
	SendID                string                              `json:"send_id"`
	Identity              string                              `json:"identity"`
	Scenario              string                              `json:"scenario"`
	PlainBotGroupRequest  bool                                `json:"plain_bot_group_request,omitempty"`
	NeedsPrivacyReview    bool                                `json:"needs_privacy_review,omitempty"`
	PrepHasCapOutbound    bool                                `json:"prep_has_cap_outbound,omitempty"`
	PrepErr               bool                                `json:"prep_err,omitempty"`
	DefaultSender         proto.SenderKey                     `json:"default_sender,omitempty"`
	PrepOptions           []assistantwire.InboxOutboundOption `json:"prep_options,omitempty"`
	PrepCanonicalTargets  []string                            `json:"prep_canonical_targets,omitempty"`
	LintReport            *proto.VoiceLintReport              `json:"lint_report,omitempty"`
	TelemetryLintReport   *proto.VoiceLintReport              `json:"telemetry_lint_report,omitempty"`
	DraftSHA256           string                              `json:"draft_sha256,omitempty"`
	PayloadHashVersion    int                                 `json:"payload_hash_version,omitempty"`
	DraftRendererVersion  string                              `json:"draft_renderer_version,omitempty"`
	FrozenEditableText    string                              `json:"frozen_editable_text,omitempty"`
	FrozenDraftMentions   []connectorwire.OutboundMention     `json:"frozen_draft_mentions,omitempty"`
	DraftPayloadHash      string                              `json:"draft_payload_hash,omitempty"`
	ApprovedPayloadHash   string                              `json:"approved_payload_hash,omitempty"`
	ApprovedOptions       []outboundvoice.FrozenOptionPayload `json:"approved_options,omitempty"`
	UnresolvedEntityCount int                                 `json:"unresolved_entity_count,omitempty"`
	SourceFacts           string                              `json:"source_facts,omitempty"`
	ToneCard              proto.ToneCardRef                   `json:"tone_card,omitzero"` // the card the text was written with (tonecards.Spoken, #28985)
}

func buildMessageSendDurable(
	machine, session string,
	in messageSendInput,
	meta messageSendDurableMeta,
	ix proto.Interaction,
	replacement, denied, unanswered string,
) *approvalops.Durable {
	rawArgs, err := json.Marshal(in)
	if err != nil {
		return nil
	}
	d, err := approvalops.NewDurable(approvalops.FamilyMessageSend, "message_send", rawArgs)
	if err != nil {
		return nil
	}
	d, err = d.WithMeta(meta)
	if err != nil {
		return nil
	}
	d = d.WithOrigin(machine, session).
		WithPolicy(ix.DecisionClass, ix.Private || meta.NeedsPrivacyReview, false).
		WithOccurrence(ix.ID, ix.CreatedAt, ix.ExpiresAt).
		WithIdempotencyToken(meta.SendID+":"+ix.ID).
		WithOutcomeText(replacement, denied, unanswered)
	return &d
}

func (s *Service) executeDurableMessageSend(ctx context.Context, d approvalops.Durable, r proto.Resolution) (string, error) {
	if !r.UserAllowed() || (d.Private() && r.Remembered) {
		return "", fmt.Errorf("%w: owner confirmation is required", approvalops.ErrNotApplied)
	}
	var in messageSendInput
	if err := json.Unmarshal(d.CanonicalArgs(), &in); err != nil {
		return "", fmt.Errorf("%w: invalid durable message_send args: %v", approvalops.ErrNotApplied, err)
	}
	var meta messageSendDurableMeta
	if err := json.Unmarshal(d.Meta(), &meta); err != nil || meta.SendID == "" {
		return "", fmt.Errorf("%w: invalid durable message_send metadata", approvalops.ErrNotApplied)
	}
	prepared, err := outboundtext.Prepare(in.Text, in.Mentions)
	if err != nil {
		return "", fmt.Errorf("%w: %v", approvalops.ErrNotApplied, err)
	}
	return s.applyPreparedMessageSend(ctx, d.MachineID(), d.SessionID(), d.InteractionID(), in, meta, prepared, r, false, nil)
}

func (s *Service) discardDurableMessageSend(ctx context.Context, d approvalops.Durable, status string) {
	if status != "denied" {
		return
	}
	var in messageSendInput
	var meta messageSendDurableMeta
	if json.Unmarshal(d.CanonicalArgs(), &in) != nil || json.Unmarshal(d.Meta(), &meta) != nil {
		return
	}
	s.recordMessageSendDecline(ctx, d.MachineID(), d.SessionID(), d.InteractionID(), in, meta)
}

func (s *Service) recordMessageSendDecline(ctx context.Context, machine, session, cardID string, in messageSendInput, meta messageSendDurableMeta) {
	if !meta.PlainBotGroupRequest || meta.NeedsPrivacyReview {
		return
	}
	reset := map[string]bool{in.Target: true}
	for _, opt := range meta.PrepOptions {
		if opt.Connector == "larkcli" && validMessageChat(opt.DispatchTarget) && opt.DispatchTarget == in.Target {
			reset[opt.DispatchTarget] = true
		}
	}
	for target := range reset {
		s.ownerMessageSendDecided(ctx, machine, session, "larkcli", target, meta.Scenario, "bot", false, cardID)
	}
}

func (s *Service) applyPreparedMessageSend(
	applyCtx context.Context,
	machine, session, cardID string,
	in messageSendInput,
	meta messageSendDurableMeta,
	prepared outboundtext.Message,
	res proto.Resolution,
	liveCard bool,
	recordFailure func(error),
) (string, error) {
	fail := func(err error) {
		if recordFailure != nil {
			recordFailure(err)
		}
	}
	if s.outboundSendBlocked(applyCtx, machine, session) {
		err := errors.New("this conversation cannot send outward messages")
		fail(err)
		return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, err)
	}
	autonomousSend := !meta.NeedsPrivacyReview && proto.AutonomousAllowed(proto.Interaction{Kind: proto.IxPermission, ToolName: "message_send", Private: meta.NeedsPrivacyReview}, res, time.Now())
	if (!res.UserAllowed() && !autonomousSend) || (meta.NeedsPrivacyReview && res.Remembered) {
		err := errors.New("the owner did not approve: nothing was sent.")
		fail(err)
		return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, err)
	}
	legacyNoHash := !liveCard && meta.PayloadHashVersion == 0 && meta.DraftRendererVersion == "" && meta.FrozenEditableText == "" && meta.DraftPayloadHash == "" && meta.ApprovedPayloadHash == "" && len(meta.ApprovedOptions) == 0 && meta.UnresolvedEntityCount == 0
	baselineEditable := prepared.EditableText
	if legacyNoHash {
		s.logf("outbound: legacy durable message_send %s has no payload hash commitment", cardID)
	} else {
		if err := outboundvoice.VerifyMessageSendDurableSnapshot(in.Channel, in.Target, in.ReplyTo, in.ReplyInThread, string(meta.DefaultSender), in.SourceAccount, meta.DraftSHA256, prepared.EditableText, meta.DraftRendererVersion, meta.FrozenEditableText, meta.FrozenDraftMentions, meta.ApprovedPayloadHash); err != nil {
			fail(err)
			return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, err)
		}
		baselineEditable = meta.FrozenEditableText
	}
	if err := outboundvoice.ValidateVoiceGateResolution(proto.Interaction{
		Kind:         proto.IxPermission,
		ToolName:     "message_send",
		EditableText: baselineEditable,
		LintReport:   meta.LintReport,
		DraftSHA256:  meta.DraftSHA256,
	}, res, meta.SourceFacts); err != nil {
		fail(err)
		return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, err)
	}
	var chosen *assistantwire.InboxOutboundOption
	if len(meta.PrepOptions) == 0 {
		if res.SelectedSender != "" {
			fail(errInvalidSenderSelection)
			return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, errInvalidSenderSelection)
		}
	} else {
		selectedKey := res.SelectedSender
		if selectedKey == "" {
			selectedKey = meta.DefaultSender
		}
		for i := range meta.PrepOptions {
			if meta.PrepOptions[i].Key == selectedKey {
				chosen = &meta.PrepOptions[i]
				break
			}
		}
		if chosen == nil || chosen.Disabled {
			fail(errInvalidSenderSelection)
			return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, errInvalidSenderSelection)
		}
	}
	freshCfg, freshErr := s.inboxConfigFresh(applyCtx)
	if freshErr != nil {
		err := i18n.Err("assistant-outbound.prepare_failed")
		fail(err)
		return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, err)
	}
	excludedNow := outboundAnyAliasExcludedByChats(freshCfg.Visibility, in.Channel, in.Target, meta.PrepCanonicalTargets, meta.PrepOptions) ||
		outboundAnyOptionReportsDM(freshCfg.Visibility, in.Channel, meta.PrepOptions)
	if !excludedNow {
		if chosen != nil {
			excludedNow = outboundTargetExcludedByVisibility(freshCfg.Visibility, in.Channel, chosen.Connector, in.Target, chosen.DispatchTarget, chosen.ResolvedTarget, chosen.ChatScope)
		} else {
			excludedNow = outboundTargetExcludedByVisibility(freshCfg.Visibility, in.Channel, in.Channel, in.Target, in.Target, "", connectorwire.OutboundChatScopeUnknown)
		}
	}
	if excludedNow {
		err := i18n.Err("assistant-outbound.larkcli_chat_excluded")
		fail(err)
		return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, err)
	}

	finalWireText := prepared.WireText
	finalEditableText := baselineEditable
	survivingMentions := outboundtext.PreparedMentions(prepared.Bindings)
	if !legacyNoHash {
		survivingMentions = slices.Clone(meta.FrozenDraftMentions)
	}
	edited := false
	if res.EditedText != "" {
		if res.Remembered || !res.PlainAllowWithEditedText() {
			fail(errInvalidEditedAnswer)
			return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, errInvalidEditedAnswer)
		}
		if chosen != nil && chosen.Connector != "larkcli" {
			if !utf8.ValidString(res.EditedText) {
				fail(outboundtext.ErrEditedUTF8)
				return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, outboundtext.ErrEditedUTF8)
			}
			if strings.TrimSpace(res.EditedText) == "" {
				fail(outboundtext.ErrEditedEmpty)
				return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, outboundtext.ErrEditedEmpty)
			}
			if len(res.EditedText) > outboundtext.MaxMessageBytes {
				fail(outboundtext.ErrEditedLimit)
				return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, outboundtext.ErrEditedLimit)
			}
			finalEditableText = res.EditedText
			edited = finalEditableText != baselineEditable
			if edited {
				survivingMentions = outboundtext.SurvivingMentions(res.EditedText, prepared.Bindings)
			}
		} else {
			wire, changed, editErr := outboundtext.ApplyEdit(prepared, res.EditedText)
			if editErr != nil {
				fail(editErr)
				return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, editErr)
			}
			finalWireText = wire
			finalEditableText = res.EditedText
			if res.EditedText != baselineEditable {
				survivingMentions = outboundtext.SurvivingMentions(res.EditedText, prepared.Bindings)
			}
			edited = changed || finalEditableText != baselineEditable
		}
	}

	approvalKind := "card"
	if autonomousSend {
		approvalKind = "autonomous"
	}
	a := outboundApproval{
		ID:         cardID,
		Kind:       approvalKind,
		Scenario:   meta.Scenario,
		Identity:   meta.Identity,
		Machine:    machine,
		Session:    session,
		LintReport: outboundvoice.TelemetryLintReport(meta.TelemetryLintReport, meta.LintReport),
		ToneCard:   s.ownerstyle().ToneCardFor(finalEditableText, meta.ToneCard), // a tone adaptation's text names its card
	}
	if edited && res.EditReason.Valid() {
		a.EditReason = res.EditReason
	}
	var (
		already        bool
		sendErr        error
		actualChannel  = in.Channel
		actualTarget   = in.Target
		actualIdentity = meta.Identity
	)
	if len(meta.PrepOptions) == 0 {
		sendApproval := a
		sendApproval.AccountScope = in.SourceAccount
		sendApproval.DraftPayloadHash = meta.DraftPayloadHash
		sendApproval.UnresolvedEntityCount = meta.UnresolvedEntityCount
		sendApproval.LegacyNoPayloadHash = legacyNoHash
		if edited {
			sendApproval.EditedFrom = prepared.WireText
		}
		sendText := finalWireText
		if !legacyNoHash {
			resolvedText, _, rendererVer, approvedHash, editedUnresolved, hErr := outboundvoice.ResolveMessageSendApproval(in.Channel, in.Target, "", false, meta.Identity, in.SourceAccount, nil, finalEditableText, finalWireText, survivingMentions, edited, meta.ApprovedOptions)
			if hErr != nil {
				fail(hErr)
				return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, hErr)
			}
			sendText = resolvedText
			sendApproval.RendererVersion = rendererVer
			sendApproval.ApprovedPayloadHash = approvedHash
			if edited {
				sendApproval.UnresolvedEntityCount = editedUnresolved
			}
		}
		msg := connectorMessage(in.Target, sendText)
		s.standingMu.Lock()
		sendCtx := context.WithValue(applyCtx, outboundApprovalKey{}, sendApproval)
		already, sendErr = s.connectorReply(sendCtx, in.Channel, msg, meta.SendID)
		s.standingMu.Unlock()
	} else {
		if res.SelectedSender == "" {
			s.standingMu.Lock()
			curIdentity, idErr := s.outboundIdentity(applyCtx)
			s.standingMu.Unlock()
			if idErr != nil {
				if edited {
					idErr = wrapEditedExecutionError(idErr, finalEditableText)
				}
				fail(idErr)
				return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, idErr)
			}
			if curIdentity != meta.Identity {
				staleErr := i18n.Err("assistant-outbound.scope_changed")
				if edited {
					staleErr = wrapEditedExecutionError(staleErr, finalEditableText)
				}
				fail(staleErr)
				return "", fmt.Errorf("%w: %w", approvalops.ErrStale, staleErr)
			}
		}
		sendReplyTo := ""
		sendReplyInThread := false
		if in.ReplyTo != "" {
			if outboundvoice.OptionSupportsNativeReply(*chosen, in.Target, in.ReplyTo) {
				sendReplyTo = in.ReplyTo
				sendReplyInThread = in.ReplyInThread
			} else if in.ReplyInThread {
				err := i18n.Err("assistant-outbound.larkcli_cross_channel_thread_unsupported")
				fail(err)
				return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, err)
			}
		}
		sendText := finalEditableText
		auditText := finalEditableText
		editedFrom := baselineEditable
		sendMentions := survivingMentions
		if chosen.Connector == "larkcli" {
			sendText = finalWireText
			auditText = finalWireText
			editedFrom = prepared.WireText
		}
		sendApproval := a
		sendApproval.Identity = string(chosen.Identity)
		sendApproval.SelectedSender = string(chosen.Key)
		sendApproval.ReplyTo = sendReplyTo
		sendApproval.ReplyInThread = sendReplyInThread
		if edited {
			sendApproval.EditedFrom = editedFrom
		}
		dispatchTarget := chosen.DispatchTarget
		if dispatchTarget == "" {
			dispatchTarget = in.Target
		}
		sendApproval.AccountScope = in.SourceAccount
		sendApproval.DraftPayloadHash = meta.DraftPayloadHash
		sendApproval.UnresolvedEntityCount = meta.UnresolvedEntityCount
		sendApproval.LegacyNoPayloadHash = legacyNoHash
		if !legacyNoHash {
			resolvedText, resolvedMentions, rendererVer, approvedHash, editedUnresolved, hErr := outboundvoice.ResolveMessageSendApproval(in.Channel, in.Target, sendReplyTo, sendReplyInThread, meta.Identity, in.SourceAccount, chosen, finalEditableText, finalWireText, survivingMentions, edited, meta.ApprovedOptions)
			if hErr != nil {
				fail(hErr)
				return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, hErr)
			}
			sendText, auditText, sendMentions = resolvedText, resolvedText, resolvedMentions
			sendApproval.RendererVersion = rendererVer
			sendApproval.ApprovedPayloadHash = approvedHash
			if edited {
				sendApproval.UnresolvedEntityCount = editedUnresolved
			}
		}
		actualChannel = chosen.Connector
		actualTarget = dispatchTarget
		actualIdentity = string(chosen.Identity)
		already, sendErr = s.sendPreparedOutbound(applyCtx, chosen, in.Channel, dispatchTarget, sendText, auditText, meta.SendID, sendMentions, sendReplyTo, sendReplyInThread, sendApproval)
	}
	if sendErr != nil {
		if edited {
			sendErr = wrapEditedExecutionError(sendErr, finalEditableText)
		}
		fail(sendErr)
		if isOutboundScopeChanged(sendErr) {
			return "", fmt.Errorf("%w: %w", approvalops.ErrStale, sendErr)
		}
		if isOutboundPreTransportError(sendErr) {
			return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, sendErr)
		}
		return "", sendErr
	}
	if already {
		dupErr := i18n.Err("assistant-outbound.already_delivered")
		fail(dupErr)
		return "", fmt.Errorf("%w: %w", approvalops.ErrNotApplied, dupErr)
	}
	if res.UserAllowed() && meta.PlainBotGroupRequest && !meta.PrepErr && !meta.NeedsPrivacyReview && !edited && res.EditedText == "" &&
		actualChannel == "larkcli" && actualIdentity == "bot" && actualTarget == in.Target &&
		((!meta.PrepHasCapOutbound && chosen == nil) || (chosen != nil && chosen.ChatScope == connectorwire.OutboundChatScopeGroup)) {
		s.ownerMessageSendDecided(applyCtx, machine, session, actualChannel, actualTarget, meta.Scenario, actualIdentity, true, cardID)
	}
	if edited {
		out, _ := json.Marshal(struct {
			Sent   bool   `json:"sent"`
			Edited bool   `json:"edited"`
			Text   string `json:"text"`
		}{Sent: true, Edited: true, Text: res.EditedText})
		return string(out), nil
	}
	return `{"sent":true}`, nil
}

// approvaldurableHost is the durable approvals' Host: the Service it forwards to, held in a field (platform_host.go
// says why).
type approvaldurableHost struct {
	platform.Base
	s *Service
}

var _ approvaldurable.Host = approvaldurableHost{}

// hubPreparedBridge is implemented by BusHub to apply or discard hub-retained settings across manager restarts.
type hubPreparedBridge interface {
	applyPreparedHub(ctx context.Context, interactionID string, r proto.Resolution) (string, error)
	discardPreparedHub(ctx context.Context, interactionID, status string)
}

func (h approvaldurableHost) ApplyHubSetting(ctx context.Context, interactionID string, r proto.Resolution) (string, error) {
	bridge, ok := h.s.hub.(hubPreparedBridge)
	if !ok {
		return "", fmt.Errorf("%w: hub prepared approval bridge is unavailable", approvalops.ErrNotApplied)
	}
	return bridge.applyPreparedHub(ctx, interactionID, r)
}

func (h approvaldurableHost) ApplyOwnSetting(ctx context.Context, call ToolCall, action, key string, value json.RawMessage, lang, proposal, expectedDigest string) (string, error) {
	s := h.s
	if err := s.checkPersonaSettingLocation(ctx, call, personaSettingsInput{Action: action, Key: key, Value: value}); err != nil {
		return "", fmt.Errorf("%w: %v", approvalops.ErrNotApplied, err)
	}
	o, found, err := s.lookupManagedOwnSetting(ctx, key)
	if err != nil {
		return "", fmt.Errorf("%w: %v", approvalops.ErrNotApplied, err)
	}
	if !found {
		return "", approvalops.ErrStale
	}
	fresh, err := s.prepareOwnSettingAction(ctx, o, action, value)
	if err != nil {
		return "", fmt.Errorf("%w: validate the approved operation against current state: %v", approvalops.ErrNotApplied, err)
	}
	if fresh == nil || fresh.apply == nil {
		return "", approvalops.ErrStale
	}
	l := i18n.Lang(lang)
	if l == "" {
		l = s.lang(ctx)
	}
	freshProposal := fresh.card(l)
	if freshProposal != proposal || fresh.effectiveDigest(o.Key, action, freshProposal) != expectedDigest {
		return "", approvalops.ErrStale
	}
	return fresh.apply(ctx)
}

func (h approvaldurableHost) ApprovalWaitingWindow() time.Duration { return approvalWaitingWindow }

func (h approvaldurableHost) BatchSettingsHooks(call ToolCall) settings.BatchHooks {
	return h.s.batchSettingsHooks(call)
}

func (h approvaldurableHost) DiscardHubSetting(ctx context.Context, interactionID, status string) {
	if bridge, ok := h.s.hub.(hubPreparedBridge); ok {
		bridge.discardPreparedHub(ctx, interactionID, status)
	}
}

func (h approvaldurableHost) DiscardMessageSend(ctx context.Context, d approvalops.Durable, status string) {
	h.s.discardDurableMessageSend(ctx, d, status)
}

func (h approvaldurableHost) ExecuteExternalSources(ctx context.Context, d approvalops.Durable, r proto.Resolution) (string, error) {
	return h.s.externalSources().ExecuteDurable(ctx, d, r)
}

func (h approvaldurableHost) ExecuteMessageSend(ctx context.Context, d approvalops.Durable, r proto.Resolution) (string, error) {
	return h.s.executeDurableMessageSend(ctx, d, r)
}

func (h approvaldurableHost) ExecuteRepositoryAdd(ctx context.Context, d approvalops.Durable, r proto.Resolution) (string, error) {
	if !r.UserAllowed() || (d.Private() && r.Remembered) {
		return "", fmt.Errorf("%w: owner confirmation is required", approvalops.ErrNotApplied)
	}
	var meta repositoryAddDurableMeta
	if err := json.Unmarshal(d.Meta(), &meta); err != nil {
		return "", fmt.Errorf("%w: invalid repository durable metadata: %v", approvalops.ErrNotApplied, err)
	}
	saved, err := h.s.saveRepository(ctx, "", meta.Binding)
	if errors.Is(err, repositoryProblem("duplicate")) {
		return "", approvalops.ErrStale
	}
	if err != nil {
		return "", h.s.repositoryToolError(ctx, err)
	}
	out, err := json.Marshal(struct {
		repositoryBindingView
		RepoID repository.RepositoryID `json:"repo_id"`
	}{saved.view(), repository.RepositoryID(saved.ID)})
	return string(out), err
}

func (h approvaldurableHost) FinishJournal(ctx context.Context, ix proto.Interaction, status, text string, finalized bool) {
	h.s.approvalJournalFinished(ctx, ix, status, text, finalized)
}

func (h approvaldurableHost) HasApprovalJournal(ctx context.Context, ix proto.Interaction) (bool, error) {
	_, found, err := h.s.approvalJournalRecord(ctx, ix)
	return found, err
}

func (h approvaldurableHost) HistoryTimeout() time.Duration { return historyTimeout }

func (h approvaldurableHost) HubKeepsSettings() bool {
	_, ok := h.s.hub.(hubPreparedBridge)
	return ok
}

func (h approvaldurableHost) LivePreparedCreatedAt(id string) (time.Time, bool) {
	h.s.fleet.mu.Lock()
	defer h.s.fleet.mu.Unlock()
	p := h.s.fleet.interactions[id]
	if p == nil || p.prepared == nil || p.prepared.durable == nil {
		return time.Time{}, false
	}
	return p.ix.CreatedAt, true
}

func (h approvaldurableHost) RecordEnd(ix proto.Interaction, status string, r *proto.Resolution) error {
	return h.s.recordEndOccurrenceStrict(ix, status, r)
}

func (h approvaldurableHost) RecordEndBy(ix proto.Interaction, status, by string, r *proto.Resolution) error {
	return h.s.recordEndOccurrenceStrictBy(ix, status, by, r)
}

func (h approvaldurableHost) RestoresItself(ix proto.Interaction) bool {
	return outboundSettingsCard(ix) || ownerActionProposal(ix)
}

func (h approvaldurableHost) TellResolved(done assistantwire.FleetResolved) { h.s.tellResolved(done) }
