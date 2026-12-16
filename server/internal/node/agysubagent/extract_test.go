package agysubagent

import (
	"encoding/json"
	"testing"
	"time"
)

func TestExtractLifecycleAndAuthorization(t *testing.T) {
	parent := "11111111-1111-4111-8111-111111111111"
	sub1 := "22222222-2222-4222-8222-222222222222"
	sub2 := "33333333-3333-4333-8333-333333333333"
	subOld := "44444444-4444-4444-8444-444444444444"
	now := time.Date(2026, 12, 15, 19, 0, 0, 0, time.UTC)
	idx := func(n int) *int { return &n }

	steps := []Step{
		// Old finished subagent > 24h ago: still in Children (authorized for deep link) but omitted from live Subagents list.
		{
			seq: 1, index: idx(0), typ: "PLANNER_RESPONSE", createdAt: now.Add(-30 * time.Hour).Format(time.RFC3339), key: "1",
			toolCalls: []*ToolCall{NewToolCall("invoke_subagent", json.RawMessage(`{"Role":"Old Worker","TypeName":"research"}`))},
		},
		{
			seq: 2, index: idx(1), typ: "GENERIC", status: "DONE", createdAt: now.Add(-30 * time.Hour).Format(time.RFC3339),
			content: `{"conversationId":"` + subOld + `"}`,
		},
		// Recent parallel subagents: sub1 finishes via idle notice, sub2 stays running.
		{
			seq: 3, index: idx(2), typ: "PLANNER_RESPONSE", createdAt: now.Add(-5 * time.Minute).Format(time.RFC3339), key: "3",
			toolCalls: []*ToolCall{
				NewToolCall("invoke_subagent", json.RawMessage(`{"Role":"Codebase Researcher","TypeName":"research"}`)),
				NewToolCall("default_api:invoke_subagent", json.RawMessage(`{"Role":"Test Runner","TypeName":"self"}`)),
			},
		},
		{
			seq: 4, index: idx(3), typ: "GENERIC", status: "DONE", createdAt: now.Add(-5 * time.Minute).Format(time.RFC3339),
			content: "Created At: 2026-12-15T18:55:00Z\nOutput:\nconversationId=" + sub1 + " parent=" + parent,
		},
		{
			seq: 5, index: idx(4), typ: "GENERIC", status: "DONE", createdAt: now.Add(-4 * time.Minute).Format(time.RFC3339),
			content: "conversationId=" + sub2,
		},
		{
			seq: 6, index: idx(5), typ: "SYSTEM_MESSAGE", createdAt: now.Add(-2 * time.Minute).Format(time.RFC3339),
			content: "<SYSTEM_MESSAGE>\nSubagent " + sub1 + " has gone idle. This was the subagent's most recent response:\nFound 3 root causes.\n</SYSTEM_MESSAGE>",
		},
	}

	res := Extract(parent, steps, nil, now)
	if !res.HasInvoke() {
		t.Fatal("HasInvoke = false, want true")
	}
	children := res.Children()
	if !children[sub1] || !children[sub2] || !children[subOld] || children[parent] {
		t.Fatalf("unexpected Children set: %+v", children)
	}
	subs := res.Subagents()
	if len(subs) != 2 {
		t.Fatalf("Subagents len = %d, want 2 (subOld pruned): %+v", len(subs), subs)
	}
	// Running sub2 sorts first, then finished sub1 with idle preview.
	if subs[0].ID != sub2 || !subs[0].Running || subs[0].Description != "Test Runner" || subs[0].ToolUseID != "call_3_1" {
		t.Fatalf("Subagents[0] = %+v, want running sub2", subs[0])
	}
	if subs[1].ID != sub1 || subs[1].Running || subs[1].Description != "Codebase Researcher" || subs[1].LastText != "Found 3 root causes." {
		t.Fatalf("Subagents[1] = %+v, want idle sub1 with preview", subs[1])
	}

	applied := Apply("agy-w1-p2", false, subs, now)
	if len(applied) != 2 || applied[0].SessionID != "agy-w1-p2@"+sub2 || !applied[0].Running {
		t.Fatalf("Apply(working) = %+v", applied)
	}
	stopped := Apply("agy-w1-p2", true, subs, now)
	if len(stopped) != 2 || stopped[0].Running || stopped[1].Running {
		t.Fatalf("Apply(offline) left running subagent: %+v", stopped)
	}
	// Cached entry ages out dynamically past 20m (running->false) and 24h (pruned).
	aged := Apply("agy-w1-p2", false, subs, now.Add(30*time.Minute))
	if len(aged) != 2 || aged[0].Running || aged[1].Running {
		t.Fatalf("Apply(+30m) left stale running subagent: %+v", aged)
	}
	if expired := Apply("agy-w1-p2", false, subs, now.Add(25*time.Hour)); len(expired) != 0 {
		t.Fatalf("Apply(+25h) = %+v, want empty", expired)
	}
}

func TestExtractManageSubagentsAndStaleCutoff(t *testing.T) {
	parent := "11111111-1111-4111-8111-111111111111"
	sub1 := "22222222-2222-4222-8222-222222222222"
	now := time.Date(2026, 12, 15, 19, 0, 0, 0, time.UTC)
	idx := func(n int) *int { return &n }

	// Explicit kill marks sub1 not running.
	killed := Extract(parent, []Step{
		{seq: 1, index: idx(0), typ: "PLANNER_RESPONSE", createdAt: now.Add(-2 * time.Minute).Format(time.RFC3339),
			toolCalls: []*ToolCall{NewToolCall("invoke_subagent", json.RawMessage(`{"Role":"Worker"}`))}},
		{seq: 2, index: idx(1), typ: "GENERIC", status: "DONE", createdAt: now.Add(-2 * time.Minute).Format(time.RFC3339), content: sub1},
		{seq: 3, index: idx(2), typ: "PLANNER_RESPONSE", createdAt: now.Add(-1 * time.Minute).Format(time.RFC3339),
			toolCalls: []*ToolCall{NewToolCall("manage_subagents", json.RawMessage(`{"Action":"kill","ConversationIds":["`+sub1+`"]}`))}},
		{seq: 4, index: idx(3), typ: "GENERIC", status: "DONE", createdAt: now.Add(-1 * time.Minute).Format(time.RFC3339), content: "Killed"},
	}, nil, now)
	if len(killed.Subagents()) != 1 || killed.Subagents()[0].Running {
		t.Fatalf("killed subagent still running: %+v", killed.Subagents())
	}

	// Running subagent silent for >20m is marked not running.
	stale := Extract(parent, []Step{
		{seq: 1, index: idx(0), typ: "PLANNER_RESPONSE", createdAt: now.Add(-25 * time.Minute).Format(time.RFC3339),
			toolCalls: []*ToolCall{NewToolCall("invoke_subagent", json.RawMessage(`{"Role":"Stale"}`))}},
		{seq: 2, index: idx(1), typ: "GENERIC", status: "DONE", createdAt: now.Add(-25 * time.Minute).Format(time.RFC3339), content: sub1},
	}, nil, now)
	if len(stale.Subagents()) != 1 || stale.Subagents()[0].Running {
		t.Fatalf("stale subagent still running: %+v", stale.Subagents())
	}
}

func TestSplitID(t *testing.T) {
	p, sub, ok := SplitID("agy-w1-p2@22222222-2222-4222-8222-222222222222")
	if !ok || p != "agy-w1-p2" || sub != "22222222-2222-4222-8222-222222222222" {
		t.Fatalf("SplitID valid = (%q, %q, %v)", p, sub, ok)
	}
	if _, _, ok := SplitID("11111111-1111-4111-8111-111111111111@agent-abc"); ok {
		t.Fatal("non-UUID Claude subagent ID must not match AGY SplitID")
	}
	if _, _, ok := SplitID("@22222222-2222-4222-8222-222222222222"); ok {
		t.Fatal("empty parent must fail SplitID")
	}
}

func TestExtractOutOfOrderTruncatedAndReferences(t *testing.T) {
	const (
		parentID    = "11111111-2222-4333-8444-555555555555"
		refInvoke   = "eeeeeeee-1111-4222-8333-444444444441"
		refOutOrder = "eeeeeeee-1111-4222-8333-444444444442"
		refTrunc    = "eeeeeeee-1111-4222-8333-444444444443"
		refSendMsg  = "eeeeeeee-1111-4222-8333-444444444444"
		refManage   = "eeeeeeee-1111-4222-8333-444444444445"
		mentioned   = "ffffffff-1111-4222-8333-444444444441"
		viewedFile  = "ffffffff-1111-4222-8333-444444444442"
	)
	idx := func(n int) *int { return &n }
	now := time.Date(2026, 12, 15, 19, 0, 0, 0, time.UTC)
	steps := []Step{
		{seq: 1, index: idx(0), typ: "USER_INPUT", content: "Investigate " + mentioned},
		{seq: 2, index: idx(1), typ: "PLANNER_RESPONSE", toolCalls: []*ToolCall{
			NewToolCall("view_file", json.RawMessage(`{"AbsolutePath":"notes.txt"}`)),
			NewToolCall("invoke_subagent", json.RawMessage(`{"Prompt":"check"}`)),
		}},
		{seq: 3, index: idx(2), typ: "GENERIC", content: "contains " + viewedFile},
		{seq: 4, index: idx(3), typ: "GENERIC", content: "Subagent started: conversationId=" + refInvoke},
		{seq: 5, index: idx(4), typ: "PLANNER_RESPONSE", toolCalls: []*ToolCall{
			NewToolCall("run_command", json.RawMessage(`{"CommandLine":"sleep 5"}`)),
			NewToolCall("invoke_subagent", json.RawMessage(`{"Prompt":"parallel"}`)),
		}},
		{seq: 6, index: idx(6), typ: "GENERIC", content: "conversationId: " + refOutOrder},
		{seq: 7, index: idx(7), typ: "PLANNER_RESPONSE", toolCalls: []*ToolCall{
			NewToolCall("invoke_subagent", json.RawMessage(`{"Prompt":"truncated"}`)),
		}},
		{seq: 8, index: idx(8), typ: "GENERIC", content: "truncated preview", truncatedContent: true},
		{seq: 9, index: idx(9), typ: "PLANNER_RESPONSE", toolCalls: []*ToolCall{
			NewToolCall("send_message", json.RawMessage(`{"Recipient":"`+refSendMsg+`","Message":"hi"}`)),
			NewToolCall("manage_subagents", json.RawMessage(`{"Action":"kill","ConversationIds":["`+refManage+`"]}`)),
		}},
	}
	res := Extract(parentID, steps, func(step int) string {
		if step == 8 {
			return "Created At: 2026-11-01\nOutput:\nconversationId: " + refTrunc + "\n"
		}
		return ""
	}, now)
	if !res.HasInvoke() {
		t.Fatal("expected HasInvoke=true")
	}
	for _, want := range []string{refInvoke, refOutOrder, refTrunc, refSendMsg, refManage} {
		if !res.Children()[want] {
			t.Errorf("missing child %s in %v", want, res.Children())
		}
	}
	for _, reject := range []string{mentioned, viewedFile} {
		if res.Children()[reject] {
			t.Errorf("unexpected non-subagent UUID %s in %v", reject, res.Children())
		}
	}
}

func TestExtractSystemMessageSubagentReplies(t *testing.T) {
	const (
		parentID  = "11111111-1111-4111-8111-111111111111"
		sub1      = "22222222-2222-4222-8222-222222222222"
		unrelated = "99999999-9999-4999-8999-999999999999"
	)
	now := time.Date(2026, 12, 15, 19, 10, 0, 0, time.UTC)
	idx := func(n int) *int { return &n }

	steps := []Step{
		{
			seq: 1, index: idx(0), typ: "PLANNER_RESPONSE", createdAt: "2026-12-15T19:00:00Z", key: "1@abc",
			toolCalls: []*ToolCall{NewToolCall("invoke_subagent", json.RawMessage(`{"Role":"\"Screenshot Reviewer\"","TypeName":"research"}`))},
		},
		{
			seq: 2, index: idx(1), typ: "GENERIC", status: "DONE", createdAt: "2026-12-15T19:00:01Z",
			content: `Created the following subagent: {"conversationId":"` + sub1 + `"}`,
		},
		// Background shell task completion from parent/task-1 must be ignored.
		{
			seq: 3, index: idx(2), typ: "SYSTEM_MESSAGE", createdAt: "2026-12-15T19:00:30Z",
			content: "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-15T19:00:30Z sender=" + parentID + "/task-1 priority=MESSAGE_PRIORITY_LOW content=Task done\n</SYSTEM_MESSAGE>",
		},
		// Unrelated unknown UUID sender must be ignored and never added to Children.
		{
			seq: 4, index: idx(3), typ: "SYSTEM_MESSAGE", createdAt: "2026-12-15T19:00:35Z",
			content: "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-15T19:00:35Z sender=" + unrelated + " priority=MESSAGE_PRIORITY_HIGH content=Spoofed\n</SYSTEM_MESSAGE>",
		},
		// First subagent reply settles sub1 as idle with LastText preview.
		{
			seq: 5, index: idx(4), typ: "SYSTEM_MESSAGE", createdAt: "2026-12-15T19:01:00Z",
			content: "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-15T19:01:05Z sender=" + sub1 + " priority=MESSAGE_PRIORITY_HIGH content=**FAIL** — 1 border clipped.\nMore detail\n</SYSTEM_MESSAGE>\nTrailing note",
		},
	}

	first := Extract(parentID, steps, nil, now)
	if first.Children()[unrelated] {
		t.Fatalf("unknown sender %s must not be authorized in Children", unrelated)
	}
	subs := first.Subagents()
	if len(subs) != 1 {
		t.Fatalf("Subagents len = %d, want 1: %+v", len(subs), subs)
	}
	if subs[0].Running || subs[0].Description != "Screenshot Reviewer" || subs[0].ToolUseID != "call_1@abc_0" ||
		subs[0].LastText != "**FAIL** — 1 border clipped." || !subs[0].UpdatedAt.Equal(time.Date(2026, 12, 15, 19, 1, 5, 0, time.UTC)) {
		t.Fatalf("first reply subagent = %+v", subs[0])
	}

	// Follow-up send_message wakes sub1 back up; second reply settles it again with updated LastText.
	steps = append(steps, Step{
		seq: 6, index: idx(5), typ: "PLANNER_RESPONSE", createdAt: "2026-12-15T19:02:00Z",
		toolCalls: []*ToolCall{NewToolCall("send_message", json.RawMessage(`{"Recipient":"`+sub1+`","Message":"recheck"}`))},
	})
	woken := Extract(parentID, steps, nil, now)
	if len(woken.Subagents()) != 1 || !woken.Subagents()[0].Running {
		t.Fatalf("after send_message subagent = %+v, want running", woken.Subagents())
	}

	steps = append(steps, Step{
		seq: 7, index: idx(6), typ: "SYSTEM_MESSAGE", createdAt: "2026-12-15T19:03:00Z",
		content: "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-15T19:03:02Z sender=" + sub1 + " priority=MESSAGE_PRIORITY_HIGH content=**PASS** — All checks clean.\n</SYSTEM_MESSAGE>",
	})
	second := Extract(parentID, steps, nil, now)
	if s := second.Subagents()[0]; s.Running || s.LastText != "**PASS** — All checks clean." || !s.UpdatedAt.Equal(time.Date(2026, 12, 15, 19, 3, 2, 0, time.UTC)) {
		t.Fatalf("second reply subagent = %+v", s)
	}
}

func TestExtractBatchedSystemMessagesAndMixedNotices(t *testing.T) {
	const (
		parentID  = "11111111-1111-4111-8111-111111111111"
		sub1      = "22222222-2222-4222-8222-222222222222"
		sub2      = "33333333-3333-4333-8333-333333333333"
		sub3      = "44444444-4444-4444-8444-444444444444"
		unrelated = "99999999-9999-4999-8999-999999999999"
	)
	now := time.Date(2026, 12, 15, 19, 10, 0, 0, time.UTC)
	idx := func(n int) *int { return &n }

	baseSteps := []Step{
		{
			seq: 1, index: idx(0), typ: "PLANNER_RESPONSE", createdAt: "2026-12-15T19:00:00Z", key: "1",
			toolCalls: []*ToolCall{
				NewToolCall("invoke_subagent", json.RawMessage(`{"Role":"Worker 1","TypeName":"research"}`)),
				NewToolCall("invoke_subagent", json.RawMessage(`{"Role":"Worker 2","TypeName":"research"}`)),
				NewToolCall("invoke_subagent", json.RawMessage(`{"Role":"Worker 3","TypeName":"self"}`)),
			},
		},
		{seq: 2, index: idx(1), typ: "GENERIC", status: "DONE", createdAt: "2026-12-15T19:00:01Z", content: `{"conversationId":"` + sub1 + `"}`},
		{seq: 3, index: idx(2), typ: "GENERIC", status: "DONE", createdAt: "2026-12-15T19:00:02Z", content: `{"conversationId":"` + sub2 + `"}`},
		{seq: 4, index: idx(3), typ: "GENERIC", status: "DONE", createdAt: "2026-12-15T19:00:03Z", content: `{"conversationId":"` + sub3 + `"}`},
	}

	// Batched [Message] blocks with a background task and an unknown UUID sender ahead of sub1/sub2,
	// plus an empty-content sub1 message that must not bleed into sub2's [Message] header.
	msgSteps := append(append([]Step(nil), baseSteps...), Step{
		seq: 5, index: idx(4), typ: "SYSTEM_MESSAGE", createdAt: "2026-12-15T19:01:00Z",
		content: "<SYSTEM_MESSAGE>\n" +
			"[Message] timestamp=2026-12-15T19:01:00Z sender=" + parentID + "/task-1 priority=MESSAGE_PRIORITY_LOW content=Task done\n" +
			"[Message] timestamp=2026-12-15T19:01:01Z sender=" + unrelated + " priority=MESSAGE_PRIORITY_HIGH content=Spoofed\n" +
			"[Message] timestamp=2026-12-15T19:01:05Z sender=" + sub1 + " priority=MESSAGE_PRIORITY_HIGH content=\n" +
			"[Message] timestamp=2026-12-15T19:01:06Z sender=" + sub2 + " priority=MESSAGE_PRIORITY_HIGH content=Worker 2 finished.\n" +
			"Subagent " + sub3 + " has gone idle.\n" +
			"</SYSTEM_MESSAGE>",
	})
	res := Extract(parentID, msgSteps, nil, now)
	if res.Children()[unrelated] {
		t.Fatalf("unknown sender %s must not be authorized in Children", unrelated)
	}
	byID := make(map[string]struct {
		running  bool
		lastText string
		updated  time.Time
	})
	for _, s := range res.Subagents() {
		byID[s.ID] = struct {
			running  bool
			lastText string
			updated  time.Time
		}{s.Running, s.LastText, s.UpdatedAt}
	}
	if byID[sub1].running || byID[sub1].lastText != "" {
		t.Fatalf("sub1 = %+v, want idle with empty LastText (no bleed from next [Message])", byID[sub1])
	}
	if byID[sub2].running || byID[sub2].lastText != "Worker 2 finished." || !byID[sub2].updated.Equal(time.Date(2026, 12, 15, 19, 1, 6, 0, time.UTC)) {
		t.Fatalf("sub2 = %+v, want idle with own preview and timestamp", byID[sub2])
	}
	if byID[sub3].running || byID[sub3].lastText != "" {
		t.Fatalf("sub3 = %+v, want idle with empty LastText (not bare '.')", byID[sub3])
	}

	// Multiple Subagent ... has gone idle notices in a single SYSTEM_MESSAGE.
	idleSteps := append(append([]Step(nil), baseSteps...), Step{
		seq: 5, index: idx(4), typ: "SYSTEM_MESSAGE", createdAt: "2026-12-15T19:02:00Z",
		content: "<SYSTEM_MESSAGE>\n" +
			"Subagent " + sub1 + " has gone idle.\n" +
			"Subagent " + sub2 + " has gone idle. This was the subagent's most recent response:\nSecond idle summary.\n" +
			"</SYSTEM_MESSAGE>",
	})
	idleRes := Extract(parentID, idleSteps, nil, now)
	idleByID := make(map[string]struct {
		running  bool
		lastText string
	})
	for _, s := range idleRes.Subagents() {
		idleByID[s.ID] = struct {
			running  bool
			lastText string
		}{s.Running, s.LastText}
	}
	if idleByID[sub1].running || idleByID[sub1].lastText != "" {
		t.Fatalf("batched idle sub1 = %+v, want idle with empty LastText", idleByID[sub1])
	}
	if idleByID[sub2].running || idleByID[sub2].lastText != "Second idle summary." {
		t.Fatalf("batched idle sub2 = %+v, want idle with own preview", idleByID[sub2])
	}
	if !idleByID[sub3].running {
		t.Fatalf("batched idle sub3 = %+v, want still running", idleByID[sub3])
	}
}

func TestExtractFailedSendMessageRestoresRunningState(t *testing.T) {
	const (
		parentID = "11111111-1111-4111-8111-111111111111"
		subIdle  = "22222222-2222-4222-8222-222222222222"
		subBusy  = "33333333-3333-4333-8333-333333333333"
	)
	now := time.Date(2026, 12, 15, 19, 10, 0, 0, time.UTC)
	idx := func(n int) *int { return &n }

	steps := []Step{
		{
			seq: 1, index: idx(0), typ: "PLANNER_RESPONSE", createdAt: "2026-12-15T19:00:00Z", key: "1",
			toolCalls: []*ToolCall{
				NewToolCall("invoke_subagent", json.RawMessage(`{"Role":"Idle Worker"}`)),
				NewToolCall("invoke_subagent", json.RawMessage(`{"Role":"Busy Worker"}`)),
			},
		},
		{seq: 2, index: idx(1), typ: "GENERIC", status: "DONE", createdAt: "2026-12-15T19:00:01Z", content: `{"conversationId":"` + subIdle + `"}`},
		{seq: 3, index: idx(2), typ: "GENERIC", status: "DONE", createdAt: "2026-12-15T19:00:02Z", content: `{"conversationId":"` + subBusy + `"}`},
		{
			seq: 4, index: idx(3), typ: "SYSTEM_MESSAGE", createdAt: "2026-12-15T19:01:00Z",
			content: "<SYSTEM_MESSAGE>\nSubagent " + subIdle + " has gone idle. This was the subagent's most recent response:\nDone.\n</SYSTEM_MESSAGE>",
		},
		// Failed send_message to subIdle (must revert to idle) and failed send_message to subBusy (must remain running).
		{
			seq: 5, index: idx(4), typ: "PLANNER_RESPONSE", createdAt: "2026-12-15T19:02:00Z", key: "5",
			toolCalls: []*ToolCall{
				NewToolCall("send_message", json.RawMessage(`{"Recipient":"`+subIdle+`","Message":"ping"}`)),
				NewToolCall("send_message", json.RawMessage(`{"Recipient":"`+subBusy+`","Message":"ping"}`)),
			},
		},
		{seq: 6, index: idx(5), typ: "GENERIC", status: "ERROR", createdAt: "2026-12-15T19:02:01Z", errText: "recipient terminated"},
		{seq: 7, index: idx(6), typ: "GENERIC", status: "ERROR", createdAt: "2026-12-15T19:02:02Z", errText: "temporary delivery failure"},
	}

	res := Extract(parentID, steps, nil, now)
	running := map[string]bool{}
	for _, s := range res.Subagents() {
		running[s.ID] = s.Running
	}
	if running[subIdle] {
		t.Fatalf("failed send_message left idle subagent stuck running: %+v", res.Subagents())
	}
	if !running[subBusy] {
		t.Fatalf("failed send_message falsely stopped already-running subagent: %+v", res.Subagents())
	}

	// Two send_message calls to subIdle in one PLANNER_RESPONSE where one succeeds and one fails must keep subIdle running.
	mixed := append(append([]Step(nil), steps...),
		Step{
			seq: 8, index: idx(7), typ: "PLANNER_RESPONSE", createdAt: "2026-12-15T19:03:00Z", key: "8",
			toolCalls: []*ToolCall{
				NewToolCall("send_message", json.RawMessage(`{"Recipient":"`+subIdle+`","Message":"first"}`)),
				NewToolCall("send_message", json.RawMessage(`{"Recipient":"`+subIdle+`","Message":"second"}`)),
			},
		},
		Step{seq: 9, index: idx(8), typ: "GENERIC", status: "DONE", createdAt: "2026-12-15T19:03:01Z", content: "delivered"},
		Step{seq: 10, index: idx(9), typ: "GENERIC", status: "ERROR", createdAt: "2026-12-15T19:03:02Z", errText: "second failed"},
	)
	mixedRes := Extract(parentID, mixed, nil, now)
	mixedRunning := map[string]bool{}
	for _, s := range mixedRes.Subagents() {
		mixedRunning[s.ID] = s.Running
	}
	if !mixedRunning[subIdle] {
		t.Fatalf("sibling send_message failure clobbered succeeded send_message: %+v", mixedRes.Subagents())
	}
}
