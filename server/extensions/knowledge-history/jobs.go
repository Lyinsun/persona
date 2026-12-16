package kbhistory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/nwverse/persona/server/extensions/knowledge-history/bgjobwire"
)

// JobSnapshots reads the same plan and checkpoint facts as the status tool.
// It never refreshes a plan, opens a connector or parses display text.
func (s *Driver) JobSnapshots(ctx context.Context) []bgjobwire.JobSnapshot {
	cfg := s.host.HistorySettings(ctx)
	if !cfg.On() {
		return []bgjobwire.JobSnapshot{{State: bgjobwire.StateUnavailable}}
	}
	e, err := s.host.Assets(ctx)
	if err != nil {
		return nil
	}
	data := e.DataDir()
	status := readStatus(data)
	lease, _ := readLease(data)
	_, stopped := readStop(e)
	sel := e.Selection()
	d := historyDriver{data: data}
	out := make([]bgjobwire.JobSnapshot, 0, len(cfg.Sources))
	for _, src := range cfg.Sources {
		if ctx.Err() != nil {
			return nil
		}
		why, p := d.historyBlock(src, nil, e, sel)
		st := status[src.Name]
		// Without connector metadata historyBlock only proves that the listed
		// chats finished. A terminal observation stops the watcher permanently.
		now := time.Now()
		j := jobSnapshot(why, st, stopped, lease.Heartbeat, now)
		if j.State == bgjobwire.StateCompleted && anchorsPending(data, src.Name, p) {
			j = jobSnapshot("", st, stopped, lease.Heartbeat, now)
		}
		j.JobKey = src.Name
		if p != nil {
			j.ApprovedAt = p.ApprovedAt()
		}
		out = append(out, j)
	}
	return out
}

func anchorsPending(data, source string, p Plan) bool {
	// The loader synthesizes an unfinished cache for a missing file. Sources
	// without anchor search may never create one.
	if _, err := os.Stat(historyAnchorsPath(data, source)); errors.Is(err, os.ErrNotExist) {
		return false
	}
	cache, err := loadHistoryAnchors(data, source)
	return err != nil || !cache.Done || len(unlistedChats(p, cache.Anchors)) > 0
}

func jobSnapshot(block string, st sourceStatus, stopped bool, heartbeat, now time.Time) bgjobwire.JobSnapshot {
	if block == "done" {
		switch st.State {
		case "running", "resting", "quiet", "retry_wait", "paused", "stopped":
			block = ""
		}
		if stopped {
			block = ""
		}
	}
	cursor := fmt.Sprintf("calls=%d,read=%d,written=%d,def=%d,err=%d", st.Calls, st.Read, st.Written, st.Deferred, st.ErrorChats)
	j := bgjobwire.JobSnapshot{State: bgjobwire.StateUnknown, ReasonCode: block, Cursor: cursor, Summary: cursor}
	if st.LastCall != nil && st.LastCall.At.After(heartbeat) {
		heartbeat = st.LastCall.At
	}
	if !heartbeat.IsZero() {
		j.ProgressAt = &heartbeat
	}
	switch block {
	case "not_approved", "widened":
		j.State = bgjobwire.StateWaitingConfirmation
		j.ActionHint = "Review the current plan and its approval."
	case "no_plan", "needs_search_index":
	case "plan_unreadable", "selection_unavailable", "error":
		j.State = bgjobwire.StateFailed
	case "done":
		j.State = bgjobwire.StateCompleted
	case "deferred":
		j.State = bgjobwire.StateResting
		next := st.Until
		if next.IsZero() {
			next = now.Truncate(time.Minute).Add(time.Minute)
		}
		j.ResumeAt = &next
	case "":
		j.ReasonCode = st.State
		switch {
		case stopped || st.State == "stopped":
			j.State = bgjobwire.StatePaused
			if stopped {
				j.ReasonCode = "stop_file"
			}
		case st.State == "resting" || st.State == "quiet" || st.State == "retry_wait" || st.State == "paused" && !st.Until.IsZero():
			j.State = bgjobwire.StateResting
			if !st.Until.IsZero() {
				j.ResumeAt = &st.Until
			}
		case st.State == "running":
			j.State = bgjobwire.StateRunning
		case st.State == "error" || st.State == "unavailable":
			j.State = bgjobwire.StateFailed
		case st.State == "paused":
			j.State = bgjobwire.StatePaused
		case st.State == "" || st.State == "idle":
			// A freshly resumed source can still be idle. The manager counts
			// consecutive observations so a restart does not renew this grace.
			j.ReasonCode = "idle"
		}
	}
	return j
}
