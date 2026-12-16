// Package projection adapts shared task facts and execution views to the flat Core Task read model.
//
//persona:layer library
package projection

import (
	"cmp"
	"slices"
	"time"

	todoview "github.com/nwverse/persona/server/internal/assistant/todo/projection"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

// Summary projects a task from its own ledger facts and execution view.
func Summary(manager assistantwire.TaskManagerID, facts *todoview.Facts, view assistantwire.TodoSummary,
	wait *assistantwire.TodoWait, gate bool,
) assistantwire.TaskSummary {
	task := assistantwire.TaskSummary{
		ID: assistantwire.TaskID(facts.ID), Manager: manager, Title: assistantwire.TaskTitle(facts.Title),
		UpdatedAt: facts.UpdatedAt.UTC(), Phase: phaseOf(facts, view),
	}
	if task.Phase == assistantwire.CoreTaskPhaseWorking && view.Line != nil &&
		view.Line.Key == string(assistantwire.TodoLineOutsideDecidedExecuting) {
		task.OutsideExecuting = true
		task.OutsideOption = view.Line.Args["option"]
	}
	switch task.Phase {
	case assistantwire.CoreTaskPhaseWaiting:
		task.Wait = waitOf(wait, gate)
	case assistantwire.CoreTaskPhaseIdle:
		task.Idle = idleOf(facts, view)
	}
	return task
}

// idleOf says why an idle task is idle, so a client does not call work an Agent already did "not started" (#24266):
// the first that holds of a failed start, a queued start, a computer that is away, Agents gone (the orphan watch),
// a finished turn nobody closed, Agents that worked and stopped, and no Agent yet. Since is from stored facts only;
// nil for a to-do put off to Someday, which says so itself.
func idleOf(f *todoview.Facts, view assistantwire.TodoSummary) *assistantwire.CoreTaskIdle {
	orphan := func(reason string) bool { return f.OrphanReason == reason }
	orphanSince := f.OrphanSince
	idle := func(reason assistantwire.CoreTaskIdleReason, at time.Time) *assistantwire.CoreTaskIdle {
		if at.IsZero() {
			return &assistantwire.CoreTaskIdle{Reason: reason}
		}
		return &assistantwire.CoreTaskIdle{Reason: reason, Since: at.UTC()}
	}
	switch {
	case view.Phase == assistantwire.TodoPhaseSomeday:
		return nil
	case f.StartError != "":
		// past its 48 hours a failed start files in To do with the Inactive mark (todos-redesign 6.3, row 1)
		failed := f.UpdatedAt
		if f.DoneAt != nil {
			failed = *f.DoneAt
		}
		return idle(assistantwire.CoreTaskIdleReasonStartFailed, failed)
	case view.Reason == assistantwire.TodoReasonQueued || orphan("queued"):
		return idle(assistantwire.CoreTaskIdleReasonQueued, cmp.Or(orphanSince, f.StartQueuedAt, view.Since))
	case orphan("offline") || view.Reason == assistantwire.TodoReasonComputerOffline:
		return idle(assistantwire.CoreTaskIdleReasonComputerOffline, orphanSince)
	case f.OrphanReason != "":
		return idle(assistantwire.CoreTaskIdleReasonStopped, orphanSince)
	case view.Phase == assistantwire.TodoPhaseReady || view.Reason == assistantwire.TodoReasonFinishedSeen:
		return idle(assistantwire.CoreTaskIdleReasonFinished, view.Since)
	case slices.ContainsFunc(f.Agents, func(a todoview.Agent) bool { return a.DismissedAt == nil }):
		var last time.Time
		for _, c := range f.Sessions {
			if c.UpdatedAt.After(last) {
				last = c.UpdatedAt
			}
		}
		return idle(assistantwire.CoreTaskIdleReasonStopped, last)
	}
	return idle(assistantwire.CoreTaskIdleReasonNotStarted, time.Time{})
}

func phaseOf(facts *todoview.Facts, view assistantwire.TodoSummary) assistantwire.CoreTaskPhase {
	if (facts.DoneAt != nil && facts.StartError == "") || view.Phase == assistantwire.TodoPhaseDone {
		if facts.CancelledAt != nil || view.Reason == assistantwire.TodoReasonCanceled {
			return assistantwire.CoreTaskPhaseCancelled
		}
		return assistantwire.CoreTaskPhaseDone
	}
	if facts.Supervision != nil {
		switch facts.Supervision.State {
		case "pending_review":
			return assistantwire.CoreTaskPhaseWorking
		case "user_check":
			return assistantwire.CoreTaskPhasePendingReview
		}
	}
	switch view.Phase {
	case assistantwire.TodoPhaseNeedsYou:
		return assistantwire.CoreTaskPhaseNeedsYou
	case assistantwire.TodoPhaseWorking:
		return assistantwire.CoreTaskPhaseWorking
	case assistantwire.TodoPhaseWaiting:
		return assistantwire.CoreTaskPhaseWaiting
	default:
		return assistantwire.CoreTaskPhaseIdle
	}
}

func waitOf(wait *assistantwire.TodoWait, gate bool) *assistantwire.CoreTaskWait {
	if wait == nil {
		return nil
	}
	kind := assistantwire.TaskWaitKind(wait.Kind)
	switch {
	case gate || wait.Kind == assistantwire.TodoWaitKindTodoHandoff:
		kind = assistantwire.TaskWaitKindDependency
	case wait.Kind == assistantwire.TodoWaitKindPersonReply:
		kind = assistantwire.TaskWaitKindUser
	case wait.Kind == assistantwire.TodoWaitKindExternalEvent || wait.Kind == assistantwire.TodoWaitKindMergeReview ||
		wait.Kind == assistantwire.TodoWaitKindPrMerge:
		kind = assistantwire.TaskWaitKindExternal
	}
	return &assistantwire.CoreTaskWait{
		Kind: kind, Reason: assistantwire.TaskWaitReason(wait.Reason), WakeAt: wait.WakeAt, Until: wait.Until,
	}
}

// Count adds one visible row to the flat Core list's filter totals.
// TaskListCounts.NeedsYou counts every row that belongs to the Core needs_you filter.
func Count(c *assistantwire.TaskListCounts, phase assistantwire.CoreTaskPhase) {
	if assistantwire.TaskListFilterClosed.Matches(phase) {
		c.Closed++
		return
	}
	c.Open++
	if assistantwire.TaskListFilterNeedsYou.Matches(phase) {
		c.NeedsYou++
	}
}

// ExternalRun adapts a stored generic binding to the Core Task contract.
func ExternalRun(run *assistantwire.TodoExternalRun) *assistantwire.TaskExternalRun {
	if run == nil {
		return nil
	}
	return &assistantwire.TaskExternalRun{
		Source: assistantwire.TaskExternalRunSource(run.Source), RunID: assistantwire.TaskExternalRunID(run.RunID),
		Status: assistantwire.TaskExternalRunStatus(run.Status), UpdatedAt: run.UpdatedAt,
		Summary: assistantwire.TaskExternalRunSummary(run.Summary), URL: assistantwire.TaskExternalRunURL(run.URL),
	}
}
