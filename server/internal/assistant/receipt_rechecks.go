package assistant

import (
	"context"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistant/scheduledrun"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/proto"
)

func (s *Service) scheduleReconnectEndRecheck(ctx context.Context, machine string, row proto.Session, connAt, at time.Time) {
	w := s.newReceiptRecheck(ctx, machine, row.SessionID, at)
	w.Receipt.ReconnectConfirm = true
	w.Receipt.ConnAt = connAt
	w.Receipt.RowStatus, w.Receipt.RowRev, w.Receipt.RowUpdatedAt = row.Status, row.Rev, row.UpdatedAt
	persisted := false
	if w.Receipt.TodoID != "" && s.store() != nil {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		selected, arm, err := s.schedule().PersistReceiptRecheck(pctx, w)
		cancel()
		if err != nil {
			s.logf("persist reconnect end recheck %s/%s: %v", machine, row.SessionID, err)
		} else {
			if !arm {
				return
			}
			w, persisted = selected, true
		}
	}
	s.armReceiptRecheck(w, persisted)
}

func (s *Service) runReconnectEndRecheck(ctx context.Context, machine, sid string, connAt time.Time, rowRev int64, rowUpdatedAt time.Time) (retry bool) {
	if !s.machineFresh(machine) {
		return true
	}
	if s.devs != nil && !connAt.IsZero() && !s.devs.ConnectedAt(machine).Equal(connAt) {
		return false
	}
	row, ok := s.session(ctx, machine, sid)
	if !ok || row.Status == proto.StatusWorking || taskapp.SessionSettleVeto(row, time.Now()) || taskapp.SessionPendingWorkVeto(row) {
		return false
	}
	if rowRev != 0 && row.Rev != rowRev || rowRev == 0 && !rowUpdatedAt.IsZero() && !row.UpdatedAt.Equal(rowUpdatedAt) {
		return false
	}
	gen, curConn := s.machineProofEpoch(machine)
	items, read := s.lastTurnItems(ctx, machine, sid)
	if !read {
		return true
	}
	if s.devs != nil && !connAt.IsZero() && !s.devs.ConnectedAt(machine).Equal(connAt) {
		return false
	}
	_, closed := turnEndForSession(row, items)
	if !closed || taskapp.TurnEndInterrupted(items) || taskTurnAwaitingAnswer(items) {
		return false
	}
	if taskapp.ProvenStoppedRow(row) || row.Status == proto.StatusUnknown {
		s.noteClosedRowAt(row, curConn, gen)
	}
	if p, ok := s.fleetPrevious(machine)[sid]; ok && p.Status == proto.StatusWorking {
		return false
	}
	s.turnEndSeen(machine, row, time.Now())
	return false
}

func (s *Service) newReceiptRecheck(ctx context.Context, machine, sid string, at time.Time) schedule.DelayedWait {
	r := schedule.ReceiptRecheckFor(machine, sid)
	if t, ok := s.taskOf(ctx, machine, sid); ok {
		for _, a := range t.Agents {
			if a.MachineID == machine && a.SessionID == sid && a.ReleasedAt == nil && a.DismissedAt == nil {
				r.TodoID, r.LinkedAt = t.ID, a.LinkedAt
				if t.ReopenedAt != nil {
					reopened := *t.ReopenedAt
					r.ReopenedAt = &reopened
				}
				break
			}
		}
	}
	return schedule.DelayedWait{ID: scheduledrun.ReceiptWaitID(machine, sid, at), Kind: schedule.DelayedReceiptRecheck, At: at, Receipt: r}
}

// armReceiptRecheck retains the existing earliest-deadline map semantics. Superseded persisted timers lose their
// claim, so replacing the map value cannot make a later look run ahead of the earliest one.
func (s *Service) armReceiptRecheck(w schedule.DelayedWait, persisted bool) {
	if w.Receipt == nil {
		return
	}
	ref := SessionRef{MachineID: w.Receipt.MachineID, SessionID: w.Receipt.SessionID}
	s.tasks.mu.Lock()
	if s.tasks.limitLooks == nil {
		s.tasks.limitLooks = map[SessionRef]time.Time{}
	}
	if pending, ok := s.tasks.limitLooks[ref]; ok && !pending.After(w.At) && !w.Replace {
		s.tasks.mu.Unlock()
		return
	}
	s.tasks.limitLooks[ref] = w.At
	s.tasks.mu.Unlock()
	s.afterReceiptRecheck(time.Until(w.At), func(ctx context.Context) {
		s.tasks.mu.Lock()
		if s.tasks.limitLooks[ref].Equal(w.At) {
			delete(s.tasks.limitLooks, ref)
		}
		s.tasks.mu.Unlock()
		s.runReceiptRecheck(ctx, w, persisted)
	})
}

func (s *Service) afterReceiptRecheck(d time.Duration, fn func(context.Context)) {
	s.tasks.mu.Lock()
	if s.tasks.recheckStopped {
		s.tasks.mu.Unlock()
		return
	}
	if s.tasks.recheckTimers == nil {
		s.tasks.recheckTimers = map[*time.Timer]struct{}{}
	}
	if s.tasks.recheckCtx == nil {
		s.tasks.recheckCtx, s.tasks.recheckCancel = context.WithCancel(context.Background())
	}
	recheckCtx := s.tasks.recheckCtx
	s.tasks.recheckWG.Add(1)
	var tm *time.Timer
	tm = time.AfterFunc(max(d, 0), func() {
		defer s.tasks.recheckWG.Done()
		s.tasks.mu.Lock()
		delete(s.tasks.recheckTimers, tm)
		stopped := s.tasks.recheckStopped
		s.tasks.mu.Unlock()
		if stopped {
			return
		}
		ctx, cancel := context.WithCancel(s.runCtx())
		defer cancel()
		stop := context.AfterFunc(recheckCtx, cancel)
		defer stop()
		fn(ctx)
	})
	s.tasks.recheckTimers[tm] = struct{}{}
	s.tasks.mu.Unlock()
}

func (s *Service) stopReceiptRechecks() {
	s.tasks.mu.Lock()
	s.tasks.recheckStopped = true
	cancel := s.tasks.recheckCancel
	for tm := range s.tasks.recheckTimers {
		if tm.Stop() {
			delete(s.tasks.recheckTimers, tm)
			s.tasks.recheckWG.Done()
		}
	}
	s.tasks.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.tasks.recheckWG.Wait()
	s.stopTaskSettleTimers()
}

func (s *Service) runReceiptRecheck(ctx context.Context, w schedule.DelayedWait, persisted bool) {
	if ctx.Err() != nil || w.Receipt == nil {
		return
	}
	if !persisted {
		if w.Receipt.ReconnectConfirm {
			if s.runReconnectEndRecheck(ctx, w.Receipt.MachineID, w.Receipt.SessionID, w.Receipt.ConnAt, w.Receipt.RowRev, w.Receipt.RowUpdatedAt) {
				s.scheduleReconnectEndRecheck(ctx, w.Receipt.MachineID, proto.Session{
					SessionID: w.Receipt.SessionID, Status: w.Receipt.RowStatus, Rev: w.Receipt.RowRev, UpdatedAt: w.Receipt.RowUpdatedAt,
				}, w.Receipt.ConnAt, time.Now().Add(receiptRetryAfter))
			}
			return
		}
		s.taskTurnEnded(ctx, w.Receipt.MachineID, w.Receipt.SessionID)
		return
	}
	token := randomHex(16)
	claimed, ok, err := s.schedule().ClaimDelayedWait(ctx, w.ID, token, time.Now())
	if err != nil {
		s.rearmReceiptRecheckAfterClaimError(ctx, w, err)
		return
	}
	if !ok {
		return
	}
	current, err := s.receiptRecheckCurrent(ctx, claimed)
	if err != nil {
		s.retryClaimedReceiptRecheck(ctx, claimed, token)
		return
	}
	if !current {
		s.completeReceiptRecheck(claimed, token)
		return
	}
	if claimed.Receipt.ReconnectConfirm {
		retry := s.runReconnectEndRecheck(ctx, claimed.Receipt.MachineID, claimed.Receipt.SessionID, claimed.Receipt.ConnAt, claimed.Receipt.RowRev, claimed.Receipt.RowUpdatedAt)
		if ctx.Err() != nil {
			return
		}
		if retry {
			s.retryClaimedReceiptRecheck(ctx, claimed, token)
			return
		}
		s.completeReceiptRecheck(claimed, token)
		return
	}
	outcome, unreachable := s.taskTurnEndedOutcome(ctx, claimed.Receipt.MachineID, claimed.Receipt.SessionID)
	if ctx.Err() != nil {
		return
	}
	if outcome == settleLater && unreachable {
		s.retryClaimedReceiptRecheck(ctx, claimed, token)
		return
	}
	s.completeReceiptRecheck(claimed, token)
}

func (s *Service) receiptRecheckCurrent(ctx context.Context, w schedule.DelayedWait) (bool, error) {
	r := w.Receipt
	if r == nil || r.TodoID == "" {
		return true, nil
	}
	if err := s.ensureTodosLoaded(ctx); err != nil {
		return false, err
	}
	t, ok := s.taskOf(ctx, r.MachineID, r.SessionID)
	if !ok || t.ID != r.TodoID || !sameOptionalTime(t.ReopenedAt, r.ReopenedAt) {
		return false, nil
	}
	for _, a := range t.Agents {
		if a.MachineID == r.MachineID && a.SessionID == r.SessionID && a.ReleasedAt == nil && a.DismissedAt == nil {
			return a.LinkedAt.Equal(r.LinkedAt), nil
		}
	}
	return false, nil
}

func sameOptionalTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func (s *Service) rearmReceiptRecheckAfterClaimError(ctx context.Context, w schedule.DelayedWait, why error) {
	if ctx.Err() != nil {
		return
	}
	s.logf("claim receipt recheck %s: %v", w.ID, why)
	nextAt := schedule.DelayedWaitRetryAt()
	rescheduled, err := s.schedule().RescheduleDelayedWait(ctx, w, nextAt, false)
	if err != nil {
		s.logf("rearm receipt recheck %s: %v", w.ID, err)
		s.afterReceiptRecheck(s.schedule().RecoveryDelay(), func(ctx context.Context) { s.rearmReceiptRecheckAfterClaimError(ctx, w, why) })
		return
	}
	if rescheduled {
		// The failed callback may already have removed or replaced its map entry. Persist first, then force the new
		// timer past any older entry so this recheck cannot disappear until the next manager restart.
		w.At, w.Replace = nextAt, true
		s.armReceiptRecheck(w, true)
	}
}

func (s *Service) retryClaimedReceiptRecheck(ctx context.Context, w schedule.DelayedWait, token string) {
	if ctx.Err() != nil {
		return
	}
	nextAt := time.Now().Add(receiptRetryAfter)
	released, err := s.schedule().ReleaseReceiptRecheck(ctx, w, token, nextAt)
	if err != nil {
		s.logf("retain receipt recheck %s: %v", w.ID, err)
		// This manager still owns the claim. Retry the release instead of arming a second local callback or
		// leaving the claimed row stranded until an unrelated restart.
		s.afterReceiptRecheck(s.schedule().RecoveryDelay(), func(ctx context.Context) { s.retryClaimedReceiptRecheck(ctx, w, token) })
		return
	}
	if released {
		w.Claim, w.At = "", nextAt
		s.armReceiptRecheck(w, true)
	}
}

func (s *Service) completeReceiptRecheck(w schedule.DelayedWait, token string) {
	if err := s.schedule().CompleteDelayedWait(context.Background(), w.ID, token); err != nil {
		s.logf("finish receipt recheck %s: %v", w.ID, err)
	}
}
