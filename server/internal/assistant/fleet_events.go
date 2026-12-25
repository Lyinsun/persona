package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/cardreceipt"
	"github.com/nwverse/persona/server/internal/assistant/mcpdedup"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// ---- the nodes' events and requests ----

// nodeEventCheckWait bounds the tombstone check of a node's event (#18578: never hold the node's read loop).
const nodeEventCheckWait = 3 * time.Second

// Orca's own default terminal.list page is 200, and older nodes and other tools still read only that page. Tell the
// main conversation once when a machine reaches 180 tabs, and arm it again only after the count falls to 150 or below,
// so a busy machine does not get a reminder on every new tab. The marker is a setting keyed by machine: a hub restart
// must not tell it again while it is still high. No new table or protocol field is involved; the node sends an internal
// orca.tabs event with the count it already read.
const (
	orcaTabsEvent     = "orca.tabs"
	orcaTabsRelayTool = "orca_tabs"
	orcaTabsHigh      = 180
	orcaTabsReset     = devicewire.OrcaTabsReset
	orcaTabsNoticeKey = "assistant.orca_tabs_notices"
	orcaTabsEventWait = 3 * time.Second
)

type orcaTabNoticeStore interface {
	Setting(context.Context, string, any) (bool, error)
	PutSetting(context.Context, string, any) error
}

type orcaTabNoticeState struct {
	Told    bool      `json:"told"`
	Episode int       `json:"episode,omitempty"` // increments when the count falls enough to arm a new reminder
	Count   int       `json:"count,omitempty"`
	At      time.Time `json:"at,omitzero"`
}

type orcaTabNoticeBook struct {
	mu       sync.Mutex
	loaded   bool
	machines map[string]orcaTabNoticeState
	// dirty holds transitions whose setting write failed. They stay authoritative in memory (no duplicate notice in
	// this process) and are written again before any later transition for that machine.
	dirty map[string]bool
}

func (b *orcaTabNoticeBook) loadLocked(ctx context.Context, st orcaTabNoticeStore) error {
	if b.loaded {
		return nil
	}
	saved := map[string]orcaTabNoticeState{}
	found, err := st.Setting(ctx, orcaTabsNoticeKey, &saved)
	if err != nil {
		return err // leave loaded false: a later count change tries the read again
	}
	if !found || saved == nil {
		saved = map[string]orcaTabNoticeState{}
	}
	b.machines, b.loaded, b.dirty = saved, true, map[string]bool{}
	return nil
}

func (b *orcaTabNoticeBook) saveLocked(ctx context.Context, st orcaTabNoticeStore) error {
	next := maps.Clone(b.machines)
	if err := st.PutSetting(ctx, orcaTabsNoticeKey, next); err != nil {
		return err
	}
	clear(b.dirty) // the whole map was written, including every other pending transition
	return nil
}

// due enqueues at most one notice for this high episode. enqueue runs before Told is persisted, so a failed queue
// append leaves the episode unsent and a later event can retry it with the same once id. After a successful append a
// failed setting write still marks the in-memory episode told and is retried later; the once id prevents a duplicate
// queue row if the process restarts before the marker is durable.
func (b *orcaTabNoticeBook) due(ctx context.Context, st orcaTabNoticeStore, machine string, count int, now time.Time,
	enqueue func(onceID string) error) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadLocked(ctx, st); err != nil {
		return false, err
	}
	if b.dirty[machine] {
		if err := b.saveLocked(ctx, st); err != nil {
			return false, err
		}
	}
	state := b.machines[machine]
	if count <= orcaTabsReset {
		if state.Told {
			state.Told, state.Count, state.At = false, count, now
			state.Episode++
			b.machines[machine] = state
			b.dirty[machine] = true
			if err := b.saveLocked(ctx, st); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	if count < orcaTabsHigh || state.Told {
		return false, nil
	}
	onceID := "orca-tabs:" + machine + ":" + strconv.Itoa(state.Episode)
	if err := enqueue(onceID); err != nil {
		return false, err
	}
	state.Told, state.Count, state.At = true, count, now
	b.machines[machine] = state
	b.dirty[machine] = true
	if err := b.saveLocked(ctx, st); err != nil {
		return true, err
	}
	return true, nil
}

func (s *Service) noteOrcaTabsEvent(machine string, raw json.RawMessage) {
	var p struct {
		Count int `json:"count"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Count < 0 || p.Count > 1_000_000 {
		return
	}
	// This runs on the node event path: both the store read/write and any settings/hello read are bounded, and every
	// failure is logged here rather than propagated into event delivery.
	ctx, cancel := context.WithTimeout(context.Background(), orcaTabsEventWait)
	defer cancel()
	main := s.settings(ctx).Main
	if main == "" {
		return // no main conversation to tell yet; the next count change tries again
	}
	st := s.store()
	if st == nil {
		return
	}
	now := time.Now().UTC()
	queued, err := s.relays.orcaTabs.due(ctx, st, machine, p.Count, now, func(onceID string) error {
		lang := s.lang(ctx)
		text := i18n.T(lang, "assistant-orca_tabs.high_body", i18n.Args{
			"machine": s.machineName(machine), "count": p.Count, "limit": 200, "reset": orcaTabsReset,
		})
		_, ok := s.keepRelayLater(main, relayMsg{
			OnceID: onceID, From: orcaTabsRelayTool,
			FromTitle: i18n.T(lang, "assistant-orca_tabs.high_title"),
			Tool:      orcaTabsRelayTool, Text: text, At: now, Internal: true,
		})
		if !ok {
			return errRelayLaterUnavailable
		}
		return nil
	})
	if err != nil && s.logf != nil {
		s.logf("assistant: orca tab reminder for %s: %v", machine, err)
	}
	if queued {
		s.publish(ctx)
	}
}

// NodeEvent takes a node's event before the hub does (devices.Options.Event); false: the hub does not get it.
func (s *Service) nodeEvent(machine, event string, params json.RawMessage) bool {
	if event == orcaTabsEvent { // internal capacity notice: kept out of the apps' event stream
		s.noteOrcaTabsEvent(machine, params)
		return false
	}
	if event == "launchers.changed" {
		s.models().LaunchersChanged(machine)
		s.resumeSetupRelays(context.Background(), machine, "", false)
		return false
	}
	check, cancel := context.WithTimeout(context.Background(), nodeEventCheckWait)
	err := s.conversationParamsAvailable(check, machine, params)
	cancel()
	if err != nil {
		return false
	}
	var hook map[string]any
	if event == "hook.event" && json.Unmarshal(params, &hook) == nil {
		if sid, _ := hook["session_id"].(string); sid != "" {
			s.agentDecisionPrompt(machine, sid, hook)
		}
	}
	if event == "session.items" {
		// Raw runtime items invalidate an existing review before followedItems filters them for other consumers.
		s.topics().ItemsChanged(machine, params)
	}
	if !s.fleetOn() {
		return true
	}
	switch event {
	case "sessions.changed":
		// The devices took this very list just before passing the event on (Machine.onEvent, and BusUp's replay of
		// it): a copy of theirs, not a second decode of the whole list on every change. Its nested slices are shared
		// with theirs, as decorated's are: never written into.
		if s.devs != nil {
			if list, ok := s.devs.Sessions(machine); ok {
				s.setSessions(machine, list)
				return false
			}
		}
		var p struct {
			Sessions []proto.Session `json:"sessions"`
		}
		if json.Unmarshal(params, &p) == nil {
			s.setSessions(machine, p.Sessions)
		}
		return false // the hub gets the list as the apps do (fleet.sessions)
	case "sessions.revs":
		s.syncPlanInteractions(machine)
	case "session.items": // the channels' (fleet_follow.go); the apps get them from the hub
		s.followedItems(machine, params)
	case "session.delta":
		s.followedDelta(machine, params)
	case "interaction.dismiss":
		var p nodeInteractionEnd
		if json.Unmarshal(params, &p) == nil {
			s.endNodeInteraction(p, "dismissed", "The approval was dismissed on the computer; this card did not apply the change.", &proto.Resolution{Dismiss: true, AnsweredBy: proto.AnsweredByTerminal})
		}
		return false
	case "interaction.cancel":
		var p nodeInteractionEnd
		if json.Unmarshal(params, &p) == nil {
			s.endNodeInteraction(p, "cancelled", "The approval was cancelled on the computer; nothing changed.", nil)
		}
		return false
	case "codex.interactions": // the Codex questions and approvals open on this machine (fleet_ix_codex.go)
		s.syncCodexInteractions(machine, params)
		return false
	case "hook.event":
		if p := hook; p != nil {
			if sid, _ := p["session_id"].(string); sid != "" {
				// A report-only hook (node/globalhooks.go) is not Persona's hooks running in the session: it asks for
				// no card, so it must not hold the screen's back (hasHooks). Its Stop still counts for stopDuplicate.
				if p["report_only"] != true {
					s.fleet.mu.Lock()
					if s.fleet.hooked == nil {
						s.fleet.hooked = map[[2]string]bool{}
					}
					s.fleet.hooked[[2]string{machine, sid}] = true
					s.fleet.mu.Unlock()
				}
				s.resetIdleObservation(machine, sid)
				s.noteStop(machine, sid, p)
				s.meetingTurnPrompt(machine, sid, p) // the user's own prompt to an Agent ends its meeting turn (meeting_turns.go)
			}
		}
		// the hub shows it to the apps (hook_event)
	}
	return true
}

type nodeInteractionEnd struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	target    *pending  // exact live occurrence pinned before admission, including legacy zero timestamps
}

// endNodeInteraction applies a node's cancellation only to the occurrence that node was waiting on (occurrence-less
// events: by id only), so a delayed cancel never ends a same-ID replacement.
func (s *Service) endNodeInteraction(p nodeInteractionEnd, status, preparedText string, resolution *proto.Resolution) {
	runCtx := s.runCtx()
	retry := func(event nodeInteractionEnd) {
		// A database-only legacy row can have no creation time. Its ID
		// alone cannot identify the same card on a later attempt.
		if event.CreatedAt.IsZero() && event.target == nil {
			return
		}
		time.AfterFunc(time.Minute, func() {
			if runCtx.Err() == nil {
				s.endNodeInteraction(event, status, preparedText, resolution)
			}
		})
	}
	// Serialize the absent-card check and its durable end with installation
	// of this ID. Once installed, only the live coordinator may decide it.
	release := s.acquireInteractionAdmission(p.ID, p.target != nil || !p.CreatedAt.IsZero())
	if release == nil {
		// A legacy event has no occurrence yet. Pin the card already visible
		// in history before waiting behind a same-ID registration.
		s.fleet.mu.Lock()
		live := s.fleet.interactions[p.ID]
		if live != nil {
			p.target = live
			p.CreatedAt = live.ix.CreatedAt
		}
		s.fleet.mu.Unlock()
		if live == nil {
			if recorder, ok := s.store().(interactionRecorder); ok {
				ctx, cancel := context.WithTimeout(runCtx, historyTimeout)
				rec, err := recorder.InteractionRecord(ctx, p.ID)
				cancel()
				if err == nil && rec != nil && rec.Status == "pending" {
					p.CreatedAt = rec.Interaction.CreatedAt
				}
			}
		}
		if p.target != nil || !p.CreatedAt.IsZero() {
			go func() {
				if runCtx.Err() == nil {
					s.endNodeInteraction(p, status, preparedText, resolution)
				}
			}()
		}
		return
	}
	defer release()
	s.fleet.mu.Lock()
	live := s.fleet.interactions[p.ID]
	if p.target != nil && live != p.target {
		s.fleet.mu.Unlock()
		return
	}
	if live != nil {
		ix := live.ix
		prepared := live.prepared != nil
		released := prepared && ix.Detachable && live.prepared.waiting
		s.fleet.mu.Unlock()
		if released {
			return // never wait for a clarification send on the node's event reader
		}
		if !p.CreatedAt.IsZero() && !p.CreatedAt.Equal(ix.CreatedAt) {
			return
		}
		if prepared {
			by := ""
			if resolution != nil {
				by = resolution.AnsweredBy
			}
			// Once the hook has released its turn, transport cancellation and
			// terminal dismissal cannot take the decision away from the owner.
			s.endPreparedIfBy(live, status, preparedText, func(a *preparedApproval) bool {
				return !ix.Detachable || !a.waiting
			}, by)
			return
		}
		if p.CreatedAt.IsZero() {
			s.recordEnd(p.ID, status, resolution)
			s.finishInteraction(p.ID)
			return
		} else if err := s.recordEndOccurrenceStrict(ix, status, resolution); err != nil {
			s.logf("record node interaction occurrence outcome: %v", err)
		}
		s.finishPending(live)
		return
	}
	s.fleet.mu.Unlock()

	// Legacy nodes send only an ID. Preserve their direct terminal write for
	// unjournaled cards; no occurrence read or delayed ID-only write is needed.
	if p.CreatedAt.IsZero() {
		readCtx, cancel := context.WithTimeout(runCtx, historyTimeout)
		_, protected, err := s.findApprovalJournal(readCtx, func(a approvalJournalEntry) bool {
			// Legacy commands lack both occurrence fields and may lack a kind.
			legacyCommand := a.CreatedAt.IsZero() && (a.Kind == "" || a.Kind == proto.IxPermission)
			if a.ID != p.ID || a.Finalized || (a.Fingerprint == "" && !legacyCommand) {
				return false
			}
			return a.Status == "applying" || a.Result != "" || !a.WaitingUntil.IsZero()
		})
		cancel()
		if err == nil && !protected {
			s.recordEnd(p.ID, status, resolution)
			s.finishInteraction(p.ID)
			return
		}
	}
	// The waiter may already have returned while its durable row remains. Read
	// the full occurrence so strict finalization never inserts or ends a guessed
	// ID-only row, and never touch a different current occurrence.
	recorder, ok := s.store().(interactionRecorder)
	if ok {
		ctx, cancel := context.WithTimeout(context.Background(), historyTimeout)
		defer cancel()
		rec, err := recorder.InteractionRecord(ctx, p.ID)
		if err != nil {
			s.logf("read node interaction occurrence: %v", err)
			// Only an identified occurrence can be retried. An ID-only end
			// must never be delivered later to a replacement on another clock.
			if !p.CreatedAt.IsZero() {
				retry(p)
			}
			return
		}
		if rec != nil && !p.CreatedAt.IsZero() && !p.CreatedAt.Equal(rec.Interaction.CreatedAt) {
			return
		}
		if rec != nil && rec.Status == "pending" {
			released, err := s.detachedNodeEndAfterRelease(ctx, rec.Interaction)
			if err != nil {
				// The terminal event is one-shot. Recheck this exact stored
				// occurrence after the journal recovers, including legacy events.
				s.logf("defer node outcome for %s: %v", p.ID, err)
				retry(nodeInteractionEnd{ID: p.ID, CreatedAt: rec.Interaction.CreatedAt})
				return
			}
			if released {
				return
			}
			if !p.CreatedAt.IsZero() {
				if err := s.recordEndOccurrenceStrict(rec.Interaction, status, resolution); err != nil {
					s.logf("record node interaction occurrence outcome: %v", err)
				}
				return
			}
		}
	}
	if p.CreatedAt.IsZero() {
		s.recordEnd(p.ID, status, resolution)
		s.finishInteraction(p.ID)
	}
}

// NodeRequest answers a node's requests that are the manager's (devices.Options.Answer); no tombstone check of their ids.
func (s *Service) nodeRequest(ctx context.Context, machine, method string, params json.RawMessage) (any, bool, error) {
	switch method {
	case assistantwire.NodeTerminalReclaim:
		var q assistantwire.TerminalReclaimQuery
		if err := json.Unmarshal(params, &q); err != nil {
			return nil, true, err
		}
		if err := s.ensureTodosLoaded(ctx); err != nil {
			return nil, true, err
		}
		return assistantwire.TerminalReclaimReply{
			Allowed: s.terminalReclaimAllowed(ctx, machine, q, time.Now()), IdleChecked: q.IdleSeconds != nil,
		}, true, nil
	case assistantwire.MethodOwnerLines: // its Agents' lines, for the owner's words (#25219)
		out, err := s.ownerWords().NodeLines(ctx, machine, s.settings(ctx).MachineID, params)
		return out, true, err
	case assistantwire.NodeGoalWait:
		var q assistantwire.GoalWaitQuery
		if err := json.Unmarshal(params, &q); err != nil {
			return nil, true, err
		}
		if err := s.ensureTodosLoaded(ctx); err != nil {
			return nil, true, err
		}
		t, ok := s.openTodoOfAgent(machine, q.SessionID.String())
		waiting, _ := taskGoalWait(t)
		return assistantwire.GoalWaitReply{Waiting: ok && waiting}, true, nil
	case "direction.create":
		if !s.fleetOn() {
			return nil, false, nil
		}
		var in directionCreateInput
		if err := json.Unmarshal(params, &in); err != nil {
			return directionNodeReply(nil, directionInvalidf("arguments: %v", err)), true, nil
		}
		view, err := s.createOutsideDirection(ctx, in)
		return directionNodeReply(view, err), true, nil
	case "direction.progress":
		if !s.fleetOn() {
			return nil, false, nil
		}
		var in struct {
			ID string `json:"id"`
			directionProgressInput
		}
		if err := json.Unmarshal(params, &in); err != nil {
			return directionNodeReply(nil, directionInvalidf("arguments: %v", err)), true, nil
		}
		view, err := s.writeDirectionProgress(ctx, strings.TrimSpace(in.ID), in.directionProgressInput)
		return directionNodeReply(view, err), true, nil
	case assistantwire.MethodConversationQuietSend:
		if !s.fleetOn() {
			return nil, false, nil
		}
		var in assistantwire.QuietSendRequest
		if err := json.Unmarshal(params, &in); err != nil {
			return quietSendNodeInvalidReply("arguments: " + err.Error()), true, nil
		}
		return s.quietMessageNode(ctx, machine, in), true, nil
	case "direction.file":
		if !s.fleetOn() {
			return nil, false, nil
		}
		var in struct {
			MachineID string          `json:"machine_id"`
			SessionID string          `json:"session_id"`
			Direction json.RawMessage `json:"direction"`
		}
		if err := json.Unmarshal(params, &in); err != nil {
			return directionFileNodeReply(directionFilingResult{}, nil, directionInvalidf("arguments: %v", err)), true, nil
		}
		if len(bytes.TrimSpace(in.Direction)) == 0 {
			return directionFileNodeReply(directionFilingResult{}, nil, directionInvalidf("direction is required (string or null)")), true, nil
		}
		target, err := directionTarget(in.Direction)
		if err != nil {
			return directionFileNodeReply(directionFilingResult{}, nil, directionInvalidf("direction: %v", err)), true, nil
		}
		mid := strings.TrimSpace(in.MachineID)
		if mid == "" {
			mid = machine
		}
		out, refusal, err := s.fileDirectionSessionInput(ctx, fileDirectionSessionInput{Machine: mid, Session: in.SessionID, Target: target})
		return directionFileNodeReply(out, refusal, err), true, nil
	}
	if err := s.conversationParamsAvailable(ctx, machine, params); err != nil {
		return nil, true, err
	}
	if !s.fleetOn() {
		return nil, false, nil
	}
	decode := func(out any) error { return json.Unmarshal(params, out) }
	switch method {
	case "computer.elicit": // LCU asked the person something; the card is the same one as app approval
		if s.ext == nil {
			return map[string]any{"action": "cancel"}, true, nil
		}
		var p struct {
			CallID json.RawMessage `json:"call_id"`
		}
		_ = json.Unmarshal(params, &p)
		var callID string
		_ = json.Unmarshal(p.CallID, &callID)
		ctx = s.mcpWaitElicitContext(ctx, callID)
		out, err := s.ext.AnswerComputerElicit(ctx, machine, params)
		return out, true, err
	case "interaction.create":
		var p struct {
			Interaction proto.Interaction `json:"interaction"`
			Origin      string            `json:"origin"`
			CodexParent string            `json:"codex_parent_session_id"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, true, err
		}
		p.Interaction.MachineID = machine
		s.resetIdleObservation(machine, p.Interaction.SessionID)
		s.placeCard(&p.Interaction)
		// A write through a skill's gated command (node/larkgate.go): its plugin names what the ids are.
		if sum, ok := s.assistantSummary(ctx, p.Interaction.ToolName, p.Interaction.Summary); ok {
			p.Interaction.Summary = sum
		}
		if p.Origin != "" {
			ctx = withInteractionOrigin(ctx, p.Origin)
		}
		var native *nativeCodexCard
		if p.CodexParent != "" && p.CodexParent != p.Interaction.SessionID && p.Interaction.Agent == "codex" &&
			p.Interaction.Kind == proto.IxPermission && strings.HasPrefix(p.Interaction.ID, "codex-") {
			native = &nativeCodexCard{parent: p.CodexParent}
			ctx = context.WithValue(ctx, nativeCodexCardKey{}, native)
		}
		r, err := s.nodeInteraction(ctx, p.Interaction)
		cardreceipt.StampDenyResolution(s.lang(ctx), p.Interaction.Kind, &r, err)
		if native != nil && native.supervised.Load() {
			return struct {
				proto.Resolution
				SupervisorDecision bool `json:"supervisor_decision"`
			}{r, true}, true, err
		}
		return r, true, err
	case assistantwire.MethodCloseoutCheck: // a turn that did work ends without a closeout (agents_closeout.go)
		return models.HandleAssistantRequest(ctx, assistantwire.CloseoutCheckMethod, decode, func(ctx context.Context, p assistantwire.CloseoutCheckRequest) (assistantwire.CloseoutCheckResponse, error) {
			return s.closeoutCheck(ctx, machine, p), nil
		})
	case devicewire.MethodAuthorizeTaskTerminal:
		var p devicewire.TaskTerminalCloseRequest
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, true, err
		}
		return map[string]bool{"authorized": s.authorizeTaskTerminal(ctx, machine, p)}, true, nil
	case assistantwire.MethodCloseoutBrief: // a session starts: the closeout's form, up front (agents_closeout_brief.go)
		return models.HandleAssistantRequest(ctx, assistantwire.CloseoutBriefMethod, decode, func(ctx context.Context, p assistantwire.CloseoutBriefRequest) (assistantwire.CloseoutBriefResponse, error) {
			return s.closeoutStart(ctx, machine, p), nil
		})
	case "assistant.lark":
		out, err := s.assistantLark(ctx, machine)
		return out, true, err
	case proto.MethodLarkSent: // a write the gate proxy forwarded and the API took (node/gateproxy.go)
		if s.ext == nil {
			return nil, true, errors.New("lark.sent: no extensions, there is no ledger")
		}
		out, err := s.ext.RecordNodeSent(nodeSentCtx(s, ctx, machine, params), machine, params)
		return out, true, err
	case proto.MethodGateRelay: // a relayed command gate's call, for the extension's socket here (#12904)
		r, ok := s.ext.(interface {
			RelayGate(ctx context.Context, machine string, params json.RawMessage) (any, error)
		})
		if !ok {
			return nil, true, errors.New("gate.relay: no extensions here to relay to")
		}
		out, err := r.RelayGate(ctx, machine, params)
		return out, true, err
	case proto.MethodPluginNodeHubCall: // a program on that computer calls the hub (extmgr/extension_node_calls.go)
		r, ok := s.ext.(interface {
			NodeProgramHubCall(ctx context.Context, machine string, params json.RawMessage) (any, error)
		})
		if !ok {
			return nil, true, errors.New("plugin.node.hub_call: no extensions here")
		}
		out, err := r.NodeProgramHubCall(ctx, machine, params)
		return out, true, err
	case proto.MethodMailAttachment: // mail_save_attachment's bytes for the node that saves them (fleet_tools.go)
		var p proto.MailAttachmentRequest
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, true, err
		}
		out, err := s.mailAttachment(ctx, machine, p)
		return out, true, err
	case assistantwire.NodeMCPTools:
		ctx = withToolSet(ctx, params) // a narrower set the process asks for (supervise_round.go)
		var p assistantwire.MCPToolsQuery
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, true, err
		}
		session := p.SessionID.String()
		ctx = withNodeCallerCwd(ctx, machine, session, p.CallerCwd)
		if p.VisibilityOnly {
			decision := s.toolVisibilityDecision(ctx, machine, session, false)
			return assistantwire.MCPToolsReply{ToolVisibility: &decision}, true, nil
		}
		if p.LeaderOnly {
			decision := s.toolVisibilityDecision(ctx, machine, session, true)
			if decision.Mode == assistantwire.ToolVisibilityFailClosed {
				out := s.mcpVisibilityDiscoveryFailure(ctx, decision)
				if !p.WithVisibility {
					delete(out, "tool_visibility")
				}
				return out, true, nil
			}
			out := map[string]any{"tools": decision.Filter(s.runtimeLeaderTools(ctx, machine, session, p.Guest), compat.MCPToolIdentity), "op_id_dedup": true}
			if p.WithVisibility && (session != "" || decision.Mode != assistantwire.ToolVisibilityOpen) {
				out["tool_visibility"] = decision
			}
			return out, true, nil
		}
		out := s.sessionMCPToolsSince(ctx, machine, session, p.Assistant, p.Guest, p.Revision)
		out["op_id_dedup"] = true
		if !p.WithVisibility {
			delete(out, "tool_visibility")
		}
		// Legacy path defers only an assistant non-guest; with tool_folding on (ST1) toolfold decides per Scene (Agents too).
		if tools, ok := out["tools"].([]proto.Tool); ok && p.ToolSet != assistantwire.ToolSetDesktop {
			guest := p.Guest || s.isGuest(ctx, machine, session)
			deferring := p.Assistant && !guest
			if s.ToolFoldingOn(ctx) {
				scene := s.toolFoldingScene(ctx, machine, session, p.Assistant, guest, tools)
				marked, folded := s.withToolFolding(ctx, session, scene, tools, deferring)
				out["tools"] = marked
				if folded {
					out["folding"] = true
				}
			} else {
				out["tools"] = s.withToolLoading(ctx, session, tools, deferring)
			}
		}
		return out, true, nil
	case "mcp.call":
		p, err := mcpdedup.DecodeRequest(params)
		if err != nil {
			return nil, true, err
		}
		ctx = withNodeCallerCwd(ctx, machine, p.SessionID(), p.CallerCwd())
		ctx = devicewire.WithSourcePermission(ctx, proto.SourcePermission{})
		if sp := p.SourcePermission(); sp.Matches(p.SessionID(), p.Name(), p.Args()) {
			ctx = devicewire.WithSourcePermission(ctx, sp)
		}
		p = p.WithName(compat.MCPToolIdentity(p.Name()))
		if p.Name() == expandEventTool {
			if !p.VerifiedEventCaller() || p.VisibilityUnattributed() || p.SessionID() == "" || p.Guest() {
				return proto.TextResult("expand_event requires a verified conversation", true), true, nil
			}
			ctx = context.WithValue(ctx, verifiedEventCallerKey{}, true)
		}
		visibilityMachine, visibilitySession := machine, p.SessionID()
		if p.VisibilityUnattributed() {
			visibilitySession = ""
		} else if visibilitySession == "" && p.VisibilitySessionID() != "" {
			var err error
			visibilityMachine, visibilitySession, _, err = s.logicalCaller(ctx, machine, p.VisibilitySessionID().String())
			if err != nil {
				return nil, true, err
			}
		}
		if err := s.toolVisibilityRefusal(ctx, visibilityMachine, visibilitySession, p.Name(), p.Assistant()); err != nil {
			return proto.TextResult(i18n.Localize(err, s.lang(ctx)), true), true, nil
		}
		ctx = s.mcpWaitContext(ctx, machine, p.CallIDString(), p.WaitUpdates())
		defer s.endMCPWait(ctx)
		if res, refused := s.guestRefuses(ctx, machine, p.SessionID(), p.Name(), p.Guest()); refused {
			return res, true, nil
		}
		res, err := s.fleet.mcpOps.Do(ctx, mcpdedup.StoreOf(s.store()), machine, p, func(ctx context.Context) mcpdedup.Outcome {
			if id, handoff, err := s.handoffOf(ctx, machine, p.SessionID()); err == nil && handoff {
				return mcpdedup.ClassifyResult(s.larkModule().HandoffToolCall(ctx, id, p.Name(), p.Args()))
			}
			if key, group, err := s.groupGuestOf(ctx, machine, p.SessionID()); err == nil && group {
				lark := s.larkModule()
				session := s.guestEffectiveSession(ctx, machine, p.SessionID())
				if res, own := lark.GuestToolCall(ctx, key, session, p.Name(), p.Args()); own {
					return mcpdedup.ClassifyResult(res)
				}
				done := lark.GuestToolStep(ctx, key, p.Name())
				res := s.mcpCallWithOrigin(ctx, machine, session, p.Name(), p.Args(), false, p.Origin())
				done(res.IsError)
				return mcpdedup.ClassifyResult(res)
			}
			if rec, room, err := s.roomOf(ctx, machine, p.SessionID()); err == nil && room {
				return mcpdedup.ClassifyResult(s.roomToolCall(ctx, rec, p.Name(), p.Args()))
			}
			session := s.guestEffectiveSession(ctx, machine, p.SessionID())
			res := s.mcpCallWithOrigin(ctx, machine, session, p.Name(), p.Args(), p.Assistant(), p.Origin())
			if p.Assistant() {
				res = s.a2aAttachInTurn(ctx, session, res)
			}
			return mcpdedup.ClassifyResult(res)
		})
		return res, true, err
	}
	if reply, ok, err := s.kernel.Answer(ctx, method, params); ok { // module node methods (kb.cli_put_doc)
		return reply, true, err
	}
	return nil, false, nil // a nil any, not a nil json.RawMessage in one: the passOn-to-hub fallback takes it (notify, #24499)
}

// FleetUp: the hub connection is (again) up: it gets every pending interaction, session list and the fleet again.
func (s *Service) FleetUp(ctx context.Context) {
	s.fleetUpReset(ctx, true)
}

func (s *Service) fleetUpReset(ctx context.Context, resetSent bool) {
	if !s.fleetOn() {
		return
	}
	s.fleetStart(ctx)
	defer s.boardFleetUp() // the pending cards are read: the board may have changed while the assistant was away
	s.fleet.sentMu.Lock()
	if resetSent {
		s.fleet.sent.Reset()
	}
	s.fleet.archived = nil
	s.fleet.sentMu.Unlock()
	s.tellPendingInteractions(ctx)
	// Reconnect reads only session reviews. Other phone cards still belong to their
	// active callers, including an ask_user started while the connection came up.
	s.pubMu.Lock()
	reviewInteractions, complete := s.sessionReviewInteractions(ctx)
	s.reconcilePhoneAsks(reviewInteractions, func(id string) bool { return complete && s.sessionReviewPossible(id) })
	s.pubMu.Unlock()
	s.seedFleetSessionViews(ctx)
	for _, m := range s.fleetMachines() {
		s.publishSessions(m.ID)
	}
	s.liveChanged(true)
}

// FleetEvent takes the hub's fleet.* events.
func (s *Service) FleetEvent(ctx context.Context, name string, params json.RawMessage) bool {
	switch name {
	case assistantwire.EventFleetSessionsResync:
		var p assistantwire.FleetSessionsResync
		if json.Unmarshal(params, &p) == nil && p.MachineID != "" {
			machine := string(p.MachineID)
			s.fleet.sentMu.Lock()
			s.fleet.sent.Forget(machine)
			s.fleet.sentMu.Unlock()
			s.publishSessions(machine)
		}
	case assistantwire.EventClients:
		var c assistantwire.Clients
		if json.Unmarshal(params, &c) == nil {
			s.fleet.mu.Lock()
			before := s.fleet.clients.Viewing
			wasOnline := s.fleet.clients.AppOnline
			s.fleet.clients = c
			s.fleet.mu.Unlock()
			for _, ref := range c.Viewing {
				s.cancelSessionRetirement(ref.MachineID, ref.SessionID)
				if !slices.Contains(before, ref) {
					s.recordSessionOpened(ctx, ref.MachineID, ref.SessionID)
				}
			}
			if c.AppOnline && !wasOnline {
				go s.ownerAppeared(context.WithoutCancel(ctx), "app_online", "")
			} else if !c.AppOnline && wasOnline {
				go s.modules.OwnerWordsProgress().Presence(time.Now().UTC(), "app_offline") // ownerwords/progress
			}
		}
	case assistantwire.EventMutes:
		var p assistantwire.FleetMutes
		if json.Unmarshal(params, &p) != nil || p.Mutes == nil {
			return true // not the mutes (a hub from before they came with the event): the ones handed over last stay
		}
		s.setMutes(*p.Mutes)
		for _, m := range s.fleetMachines() {
			s.publishSessions(m.ID)
		}
		s.liveChanged(false)
	case assistantwire.EventPins:
		var p assistantwire.FleetPins
		if json.Unmarshal(params, &p) != nil || p.Pins == nil {
			return true // an older hub's or empty: the ones handed over last stay
		}
		before := s.pinsNow().Sessions
		s.setPins(*p.Pins)
		// A pinned session counts for no space (spaceorder): each list is told again with its spaces in the new order
		// (only the ones that changed go out), so a pin or unpin moves spaces at once. Pinned spaces order nothing.
		if !slices.Equal(before, s.pinsNow().Sessions) {
			for _, m := range s.fleetMachines() {
				s.publishSessions(m.ID)
			}
		}
	case assistantwire.EventDeletedSessions:
		var p assistantwire.FleetDeletedSessions
		if json.Unmarshal(params, &p) != nil || p.Deleted == nil {
			return true // an older hub's or empty: the ones handed over last stay
		}
		if s.setHubDeleted(*p.Deleted) {
			for _, m := range s.fleetMachines() {
				s.publishSessions(m.ID)
			}
		}
	case assistantwire.EventSeen:
		var p assistantwire.FleetSeen
		if json.Unmarshal(params, &p) == nil && p.MachineID != "" && p.SessionID != "" {
			if m, ok := s.fleetMachine(string(p.MachineID)); ok {
				s.markSeen(ctx, m.ID, string(p.SessionID))
			}
		}
	case assistantwire.EventInteractionSeen:
		var p assistantwire.FleetInteractionSeen
		if json.Unmarshal(params, &p) == nil && p.InteractionID != "" {
			s.markInteractionSeen(ctx, string(p.InteractionID))
		}
	case assistantwire.EventArtifactDraftSettled, assistantwire.EventArtifactStateSettled:
		if wp := s.modules.WebPublish(); wp != nil {
			wp.OnHubEvent(name, params)
		}
	default:
		return false
	}
	return true
}
