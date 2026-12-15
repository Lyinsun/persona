package convpins

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/agentprompt"
	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/wireids"
)

// DirectionHandoffsKey persists pending direction handoffs keyed by replacement conversation ID until
// the replacement conversation receives its first message.
const DirectionHandoffsKey = "assistant.direction_handoffs"

var (
	ErrHandoffInvalid  = errors.New("invalid direction handoff request")
	ErrHandoffBusy     = errors.New("direction conversation is currently working or compacting")
	ErrHandoffNotFound = errors.New("no active conversation-backed direction with this id")
	ErrHandoffConflict = errors.New("target conversation cannot take over this direction")
)

type handoffTurn struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

type handoffRecord struct {
	From          string        `json:"from"`
	MachineID     string        `json:"machine_id"`
	DirectionName string        `json:"direction_name,omitempty"`
	Until         time.Time     `json:"until"`
	Summary       string        `json:"summary,omitempty"`
	Recent        []handoffTurn `json:"recent,omitempty"`
}

func (c handoffRecord) hasContent() bool {
	return c.Summary != "" || len(c.Recent) > 0
}

// HandoffHost supplies the assistant-service capabilities needed for atomic direction handoff.
type HandoffHost interface {
	Store() platform.Store
	Logf(format string, args ...any)
	Lang(ctx context.Context) i18n.Lang
	Location(ctx context.Context) *time.Location
	ConversationAvailable(ctx context.Context, machine, id string) error
	ValidateSource(ctx context.Context, oldID string) (machine, name, project string, hasHistory bool, err error)
	ReadContext(ctx context.Context, machine, oldID string) (summary string, recent []prompts.HandoffTurn, err error)
	ValidateTarget(ctx context.Context, oldID, targetID string) (convID, machine, agent string, err error)
	StartReplacement(ctx context.Context, machine, text, launcher, model, effort, runtime, channel string) (convID, outMachine, agent string, err error)
	CommitSwap(ctx context.Context, oldID, oldMachine, newID, newMachine string, now time.Time, archiveOld bool) (name, project string, archived bool, err error)
	TransferSupervision(ctx context.Context, oldID, newID, newMachine string, at time.Time) (int, error)
	FinishHandoff(ctx context.Context, oldID, newID string)
}

// DirectionHandoff coordinates first-class direction conversation handoffs and pending context delivery.
type DirectionHandoff struct {
	mu      sync.Mutex
	pending map[string]handoffRecord // fallback when no store is configured
}

// Run executes an atomic direction handoff from oldID to either req.TargetConversationID or a freshly started
// conversation. The old direction stays active until the replacement exists, then assistant.leaders,
// assistant.directions, and optional archive are committed in one profile write, followed by supervision transfer.
func (d *DirectionHandoff) Run(ctx context.Context, host HandoffHost, oldID string, req assistantwire.DirectionHandoffRequest) (assistantwire.DirectionHandoffResponse, error) {
	oldID = strings.TrimSpace(oldID)
	targetID := strings.TrimSpace(string(req.TargetConversationID))
	if !req.Carry.Valid() {
		return assistantwire.DirectionHandoffResponse{}, fmt.Errorf("%w: carry must be summary or none", ErrHandoffInvalid)
	}
	if !req.OldConversation.Valid() {
		return assistantwire.DirectionHandoffResponse{}, fmt.Errorf("%w: old_conversation must be archive or keep", ErrHandoffInvalid)
	}
	if targetID != "" && strings.TrimSpace(req.Prompt) != "" {
		return assistantwire.DirectionHandoffResponse{}, fmt.Errorf("%w: prompt cannot be combined with target_conversation_id", ErrHandoffInvalid)
	}
	srcMachine, srcName, _, hasHistory, err := host.ValidateSource(ctx, oldID)
	if err != nil {
		return assistantwire.DirectionHandoffResponse{}, err
	}
	now := time.Now().UTC()
	carry := req.Carry != assistantwire.DirectionHandoffCarryNone
	handoff := handoffRecord{
		From:          oldID,
		MachineID:     srcMachine,
		DirectionName: srcName,
		Until:         now,
	}
	if carry && hasHistory {
		summary, recent, readErr := host.ReadContext(ctx, srcMachine, oldID)
		if readErr != nil {
			host.Logf("assistant: direction handoff %s context read failed: %v", oldID, readErr)
		} else {
			handoff.Summary = summary
			for _, t := range recent {
				handoff.Recent = append(handoff.Recent, handoffTurn{Role: t.Role, Text: t.Text})
			}
		}
	}
	var newID, newMachine string
	deliverLater := false
	if targetID != "" {
		newID, newMachine, _, err = host.ValidateTarget(ctx, oldID, targetID)
		if err != nil {
			return assistantwire.DirectionHandoffResponse{}, err
		}
		deliverLater = carry
	} else {
		startText := req.Prompt
		if strings.TrimSpace(startText) != "" && carry {
			startText = renderHandoffRecord(host.Lang(ctx), host.Location(ctx), handoff, startText, "")
		} else if carry {
			deliverLater = true
		}
		newID, newMachine, _, err = host.StartReplacement(ctx,
			cmp.Or(strings.TrimSpace(string(req.MachineID)), srcMachine),
			startText,
			strings.TrimSpace(req.Launcher),
			strings.TrimSpace(req.Model),
			strings.TrimSpace(req.Effort),
			strings.TrimSpace(req.Runtime),
			strings.TrimSpace(req.Channel),
		)
		if err != nil {
			return assistantwire.DirectionHandoffResponse{}, err
		}
	}
	if deliverLater {
		if err := d.savePending(ctx, host, newID, handoff); err != nil {
			host.Logf("assistant: direction handoff %s -> %s: save pending context: %v", oldID, newID, err)
		}
	}
	archiveOld := req.OldConversation != assistantwire.DirectionHandoffOldKeep
	dirName, project, archived, err := host.CommitSwap(ctx, oldID, srcMachine, newID, newMachine, now, archiveOld)
	if err != nil {
		if deliverLater {
			_ = d.deletePending(context.WithoutCancel(ctx), host, newID)
		}
		return assistantwire.DirectionHandoffResponse{}, err
	}
	transferCtx := context.WithoutCancel(ctx)
	transferred, err := host.TransferSupervision(transferCtx, oldID, newID, newMachine, now)
	if err != nil {
		host.Logf("assistant: direction handoff %s -> %s: transfer supervision: %v", oldID, newID, err)
	}
	host.FinishHandoff(transferCtx, oldID, newID)
	return assistantwire.DirectionHandoffResponse{
		OK:                true,
		OldConversationID: wireids.ConversationID(oldID),
		NewConversationID: wireids.ConversationID(newID),
		MachineID:         wireids.MachineID(newMachine),
		Carried:           carry && handoff.hasContent(),
		Archived:          archived,
		TransferredTodos:  transferred,
		DirectionName:     dirName,
		Project:           project,
	}, nil
}

func (d *DirectionHandoff) savePending(ctx context.Context, host HandoffHost, targetID string, h handoffRecord) error {
	if targetID == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	all, err := d.readAllLocked(ctx, host)
	if err != nil {
		return err
	}
	next := maps.Clone(all)
	if next == nil {
		next = map[string]handoffRecord{}
	}
	next[targetID] = h
	return d.saveAllLocked(ctx, host, next)
}

func (d *DirectionHandoff) deletePending(ctx context.Context, host HandoffHost, targetID string) error {
	if targetID == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	all, err := d.readAllLocked(ctx, host)
	if err != nil {
		return err
	}
	if _, ok := all[targetID]; !ok {
		return nil
	}
	next := maps.Clone(all)
	delete(next, targetID)
	return d.saveAllLocked(ctx, host, next)
}

// ConsumeForAgent prepends any pending direction handoff context for sid onto text once, then clears it.
// If the source conversation was deleted in the meantime, its verbatim turns are not replayed.
func (d *DirectionHandoff) ConsumeForAgent(ctx context.Context, host HandoffHost, sid, agent, text string) string {
	if sid == "" {
		return text
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	all, err := d.readAllLocked(ctx, host)
	if err != nil {
		return text
	}
	h, ok := all[sid]
	if !ok || h.From == "" {
		return text
	}
	next := maps.Clone(all)
	delete(next, sid)
	if err := d.saveAllLocked(ctx, host, next); err != nil {
		host.Logf("assistant: clear direction handoff for %s: %v", sid, err)
		return text
	}
	if host.ConversationAvailable(ctx, h.MachineID, h.From) != nil {
		return text
	}
	return renderHandoffRecord(host.Lang(ctx), host.Location(ctx), h, text, agent)
}

func (d *DirectionHandoff) readAllLocked(ctx context.Context, host HandoffHost) (map[string]handoffRecord, error) {
	if st := host.Store(); st != nil {
		m := map[string]handoffRecord{}
		if _, err := st.Setting(ctx, DirectionHandoffsKey, &m); err != nil {
			return nil, err
		}
		if m == nil {
			m = map[string]handoffRecord{}
		}
		return m, nil
	}
	if d.pending == nil {
		return map[string]handoffRecord{}, nil
	}
	return d.pending, nil
}

func (d *DirectionHandoff) saveAllLocked(ctx context.Context, host HandoffHost, m map[string]handoffRecord) error {
	if st := host.Store(); st != nil {
		return st.PutSetting(ctx, DirectionHandoffsKey, m)
	}
	d.pending = m
	return nil
}

func renderHandoffRecord(lang i18n.Lang, loc *time.Location, h handoffRecord, text, agent string) string {
	if loc == nil {
		loc = time.UTC
	}
	local := h.Until.In(loc)
	until := i18n.T(lang, "assistant-direction_notes.handoff_until", i18n.Args{
		"year":  local.Year(),
		"month": int(local.Month()),
		"day":   local.Day(),
		"time":  local.Format("15:04"),
	})
	hp := prompts.DirectionHandoff{
		Language:      string(lang),
		FromID:        h.From,
		DirectionName: h.DirectionName,
		Until:         until,
		Summary:       h.Summary,
		Text:          text,
	}
	for _, t := range h.Recent {
		hp.Recent = append(hp.Recent, prompts.HandoffTurn{Role: t.Role, Text: t.Text})
	}
	if agent == agentprompt.Antigravity {
		if ordered, ok := agentprompt.WorkflowCommand(text); ok {
			hp.Text = ""
			contextBlock := strings.TrimSpace(prompts.RenderDirectionHandoff(hp))
			return agentprompt.WithContext(agent, ordered, contextBlock)
		}
	}
	return prompts.RenderDirectionHandoff(hp)
}

// PutUpdates commits multiple profile/sidecar keys atomically when the store supports revisioned or batch writes,
// falling back to sequential PutSetting only on legacy test stores.
func PutUpdates(ctx context.Context, w settings.ProfileEdit, updates map[string]any) error {
	if settings.Conditional(w.Store()) {
		return w.Put(ctx, updates)
	}
	if _, ok := w.Store().(interface {
		PutSettings(context.Context, map[string]any) error
	}); ok {
		return w.Put(ctx, updates)
	}
	for k, v := range updates {
		if err := w.Store().PutSetting(ctx, k, v); err != nil {
			return err
		}
	}
	return nil
}

// DirectionHandoffRoute registers POST /api/v1/assistant/directions/{id}/handoff.
func DirectionHandoffRoute(handle func(string, http.HandlerFunc), valid func(string) bool, run func(context.Context, string, assistantwire.DirectionHandoffRequest) (assistantwire.DirectionHandoffResponse, error)) {
	handle(assistantwire.RouteDirectionHandoff, func(writer http.ResponseWriter, req *http.Request) {
		if !requestrole.Full(req) || req.Header.Get(assistantwire.ExtensionHeader) != "" {
			apierr.Write(writer, http.StatusForbidden, requestrole.ErrAnswerOnly)
			return
		}
		id := strings.TrimSpace(req.PathValue("id"))
		if !valid(id) {
			apierr.Write(writer, http.StatusBadRequest, i18n.Err("assistant-conversation_delete.invalid"))
			return
		}
		var in assistantwire.DirectionHandoffRequest
		if err := json.NewDecoder(http.MaxBytesReader(writer, req.Body, 1<<20)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
			apierr.Write(writer, http.StatusBadRequest, err)
			return
		}
		if target := strings.TrimSpace(string(in.TargetConversationID)); target != "" && !valid(target) {
			apierr.Write(writer, http.StatusBadRequest, i18n.Err("assistant-conversation_delete.invalid"))
			return
		}
		out, err := run(req.Context(), id, in)
		if err != nil {
			writeHandoffError(writer, err)
			return
		}
		apierr.WriteJSON(writer, out)
	})
}

func writeHandoffError(writer http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrHandoffInvalid):
		apierr.Write(writer, http.StatusBadRequest, err)
	case errors.Is(err, ErrHandoffNotFound), errors.Is(err, ErrMissing):
		apierr.Write(writer, http.StatusNotFound, err)
	case errors.Is(err, ErrHandoffBusy):
		apierr.WriteCode(writer, http.StatusConflict, assistantwire.CodeConversationBusy, err)
	case errors.Is(err, ErrHandoffConflict):
		apierr.Write(writer, http.StatusConflict, err)
	case errors.Is(err, ErrRole), errors.Is(err, ErrStale), errors.Is(err, ErrArchived), errors.Is(err, ErrDeleted), errors.Is(err, settings.ErrProfileConflict):
		writeError(writer, err)
	default:
		apierr.Call(writer, err)
	}
}
