package bgjob

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nwverse/persona/server/internal/assistant/bgjob/model/modeladapt"
	w "github.com/nwverse/persona/server/internal/bgjobwire"
	"github.com/nwverse/persona/server/internal/prompts"
)

// DigestEntry rechecks a durable wake against the current episode. A read
// failure leaves the wake queued. Recovery or an acknowledgement retires it.
func DigestEntry(ctx context.Context, h Host, wake w.Wake, kind, to, web string) (prompts.SuperviseEntry, bool, bool) {
	var empty prompts.SuperviseEntry
	st := h.JobStore()
	if st == nil {
		return empty, false, true
	}
	j, err := st.SupervisedJob(ctx, wake.JobID)
	if err != nil {
		return empty, false, !errors.Is(err, pgx.ErrNoRows)
	}
	if !j.Enabled || j.Shadow || j.SupervisorID != wake.Supervisor || j.IncidentSeq != wake.IncidentSeq || j.AlertState != wake.AlertState {
		return empty, false, false
	}
	if muted(ctx, st) {
		return empty, false, true
	}
	j.UpdatedAt = time.Now()
	main, parent, private, _ := h.JobRoute(ctx, string(j.SupervisorID))
	plan := modeladapt.Plan(j, main, parent, private)
	if kind == Completed {
		if j.ObservedState != w.StateCompleted {
			return empty, false, false
		}
	} else if plan.Handled {
		return empty, false, false
	}
	if kind == Escalated {
		if to == "" || plan.Target != to {
			return empty, false, false
		}
		if plan.Hidden {
			return prompts.SuperviseEntry{Kind: kind, Title: "Private background job", Detail: fmt.Sprintf("job_id=%s. Contact the supervisor privately.", j.ID)}, true, false
		}
	} else if to != string(j.SupervisorID) {
		return empty, false, false
	}
	detail := fmt.Sprintf("job_id=%s incident_seq=%d supervisor=%s state=%s reason=%s %s %s", j.ID, j.IncidentSeq, j.SupervisorID, j.AlertState, j.ReasonCode, j.Summary, j.ActionHint)
	if kind == Escalated {
		detail += fmt.Sprintf(" Open for %d minutes. Supervisor notifications queued: %d.", int(time.Since(*j.IncidentOpenedAt).Minutes()), j.NotifyCount)
	}
	return prompts.SuperviseEntry{Kind: kind, Title: j.Title, Detail: detail, Link: h.JobLink(ctx, web, string(j.SupervisorID))}, true, false
}
