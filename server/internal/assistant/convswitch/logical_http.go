package convswitch

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
)

// LogicalRoutes preserves the single-switch HTTP shapes. A direct request always
// starts a handoff. Only the batch API decides whether to request an idle acceptance.
func (c *Component) LogicalRoutes(begin func(context.Context, string, string, LogicalSwitchRequest) (*Receipt, error)) {
	c.host.Handle("POST /api/v1/assistant/conversations/{id}/switch", func(w http.ResponseWriter, r *http.Request) {
		if !requestrole.Full(r) {
			apierr.Write(w, 403, i18n.Err("assistant-model_pick.err_role"))
			return
		}
		var p struct {
			LogicalSwitchRequest
			SourceMachine string `json:"source_machine_id"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			apierr.Write(w, 400, err)
			return
		}
		if p.AutoFreshSegment {
			apierr.Write(w, http.StatusBadRequest, i18n.Err("assistant-conversation_segments.internal_auto_fresh_segment",
				i18n.Args{"field": "auto_fresh_segment"}))
			return
		}
		p.AllowOfflineSource, p.FollowsDefault = false, false
		op, err := begin(r.Context(), p.SourceMachine, r.PathValue("id"), p.LogicalSwitchRequest)
		if err != nil {
			apierr.Call(w, err)
			return
		}
		apierr.WriteJSON(w, struct {
			OperationID string `json:"operation_id"`
			Phase       string `json:"phase"`
			Epoch       int64  `json:"epoch,omitempty"`
		}{op.id, op.phase, op.epoch})
	})
	c.host.Handle("GET /api/v1/assistant/conversations/{id}/switch/{operation}", func(w http.ResponseWriter, r *http.Request) {
		if !requestrole.Full(r) {
			apierr.Write(w, 403, i18n.Err("assistant-model_pick.err_role"))
			return
		}
		switches := c.host.ConversationSwitch()
		if switches == nil {
			apierr.Call(w, c.host.Refusal(r.Context(), "unavailable"))
			return
		}
		k := OperationKey{ref: assistantwire.SessionRef{MachineID: r.URL.Query().Get("machine_id"), SessionID: r.PathValue("id")}, id: r.PathValue("operation"), public: true}
		op, err := switches.Observe(r.Context(), k)
		if err != nil {
			apierr.Call(w, err)
			return
		}
		if op.phase == "" {
			http.NotFound(w, r)
			return
		}
		apierr.WriteJSON(w, struct {
			OperationID   string                `json:"operation_id"`
			Phase         string                `json:"phase"`
			ExpectedEpoch int64                 `json:"expected_epoch"`
			Error         string                `json:"error"`
			BlockedInput  *db.ConversationInput `json:"blocked_input"`
		}{op.id, op.phase, op.epoch, op.reason, op.blocked})
	})
}
