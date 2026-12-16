//go:build !assistant_shard || assistant_cards_views

package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/screen"
	"github.com/nwverse/persona/server/internal/transcript"
)

// Source 1 (agent_permission): non-six-class tool permissions from an unsupervised agent go to the main
// conversation instead of pushing to the owner, while six-class permissions (secret/form, outward/delete
// approval) still push to the owner. The main conversation's own ordinary permission goes to an independent
// background reviewer when configured (TestSupervisingConversationsRouteTheirOwnInternalCards).
func TestAgentPermissionNonOwnerRoutedAndSixClassesStillPush(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	setSettings(t, e.s, func(v *Settings) { v.BackgroundSupervisor, v.BackgroundSupervisorMachineID = "bg1", "server" })
	e.f.mu.Lock()
	e.f.known["bg1"] = true
	e.f.mu.Unlock()
	convs := []proto.Session{
		{SessionID: "conv1", MachineID: "server", Cwd: assistantHome, Assistant: true, Status: proto.StatusIdle},
		{SessionID: "lead1", MachineID: "server", Cwd: assistantHome, Assistant: true, Status: proto.StatusIdle},
		{SessionID: "bg1", MachineID: "server", Cwd: assistantHome, Assistant: true, Status: proto.StatusIdle},
	}
	e.sessions("server", convs...)
	e.f.setSessions("server", convs...)
	now := time.Now().UTC()

	// Unsupervised agent permission -> main conversation (conv1), no owner push.
	unsupervised := proto.Interaction{
		ID: "ix_perm_unsupervised", MachineID: "mac", SessionID: "standalone-agent",
		Kind: proto.IxPermission, ToolName: "Bash", Summary: "git status",
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	uDone := e.raise(unsupervised)
	e.noticeWith("conv1", "interaction_id="+unsupervised.ID)
	if !e.lastShown(unsupervised.ID).Delegating {
		t.Fatal("unsupervised permission was not marked delegating")
	}

	// Main conversation's own internal tool permission actively wakes the independent reviewer.
	mainOwn := proto.Interaction{
		ID: "ix_perm_main_own", MachineID: "server", SessionID: "conv1",
		Kind: proto.IxPermission, ToolName: "Read", Summary: "/tmp/report.md",
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	mDone := e.raise(mainOwn)
	waitFor(t, "main permission routed to independent reviewer", func() bool { return hasRelayFrom(e.s, "bg1", cardAgentPermission, "interaction_id="+mainOwn.ID) })

	// Six-class permission (delete/outward action) -> still pushed to the owner.
	outward := proto.Interaction{
		ID: "ix_perm_outward", MachineID: "mac", SessionID: "standalone-agent",
		Kind: proto.IxPermission, ToolName: "Bash", Summary: "delete user records permanently",
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	oDone := e.raise(outward)
	waitFor(t, "six-class permission pushed to owner", func() bool { return e.pushesOf(outward.ID) == 1 })

	// Six-class secret/form permission -> still pushed to the owner.
	secretIx := proto.Interaction{
		ID: "ix_perm_secret", MachineID: "mac", SessionID: "standalone-agent",
		Kind: proto.IxPermission, ToolName: "Bash", Summary: "enter password", Secret: true,
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	sDone := e.raise(secretIx)
	waitFor(t, "secret permission pushed to owner", func() bool { return e.pushesOf(secretIx.ID) == 1 })

	e.settle()
	if n := e.pushesOf(unsupervised.ID); n != 0 {
		t.Fatalf("unsupervised non-owner permission pushed %d times", n)
	}
	if !hasRelayFrom(e.s, "bg1", cardAgentPermission, "interaction_id="+mainOwn.ID) {
		t.Fatal("main own permission was not handed to the background supervisor")
	}
	if !e.lastShown(mainOwn.ID).Delegating {
		t.Fatal("main own permission is not shown as held by a supervisor")
	}
	// The six-class outward permission and the main conversation's own one count under agent_permission; the
	// unsupervised agent's does not (handed to main), and the secret is agent_secret_form.
	waitFor(t, "agent_permission ledger recorded", func() bool {
		return cardsToday(t, e.s)[cardAgentPermission].N == 1
	})

	allow := true
	for _, pair := range []struct {
		id string
		ch <-chan proto.Resolution
	}{
		{unsupervised.ID, uDone}, {mainOwn.ID, mDone}, {outward.ID, oDone}, {secretIx.ID, sDone},
	} {
		if err := e.s.resolve(pair.id, proto.Resolution{Allow: &allow}); err != nil {
			t.Fatal(err)
		}
		answerOf(t, pair.ch)
	}
}

// busyMain lists the main conversation as working, then waits until the session lists handed in so far have been taken
// in. Each list's SessionsChanged runs later on the fleet's queue with the list it came with, so newRouteEnv's idle
// one could otherwise drain conv1's queue after a card was put in it, delivering the card the test means to hold.
func busyMain(t *testing.T, e *routeEnv) {
	t.Helper()
	e.supervisorState(proto.StatusWorking, proto.StatusIdle)
	waitFleetOrder(t, e.s)
}

func TestStandalonePermissionWaitsForBusyMain(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	busyMain(t, e)
	ix := askPermission("ix_standalone_busy", "standalone-agent")
	ix.ToolInput = json.RawMessage(`{"command":"git status"}`)
	worker := proto.Session{SessionID: ix.SessionID, MachineID: ix.MachineID, Cwd: "/code/work", Status: proto.StatusBlocked}
	e.sessions(ix.MachineID, worker)
	e.f.setSessions(ix.MachineID, worker)

	done := e.raise(ix)
	waitFor(t, "permission queued for the busy main conversation", func() bool {
		return len(queuedRelays(e.s, "conv1")) == 1
	})
	if q := queuedRelays(e.s, "conv1"); !q[0].Internal {
		t.Fatal("the routed permission relay is not marked internal")
	}
	if n := len(e.f.noticesTo("conv1")); n != 0 {
		t.Fatalf("busy conversation received %d messages", n)
	}
	e.supervisorState(proto.StatusIdle, proto.StatusIdle)
	e.noticeWith("conv1", "interaction_id="+ix.ID)
	args := map[string]any{"machine": ix.MachineID, "session_id": ix.SessionID, "interaction_id": ix.ID,
		"allow": false, "reason": "The agent can proceed without this tool"}
	if _, err := runJSON(t, e.s, "lead1", "interaction_answer", args); err == nil {
		t.Fatal("an unrelated leader could answer the permission")
	}
	if _, err := runJSON(t, e.s, "conv1", "interaction_answer", args); err != nil {
		t.Fatalf("main conversation could not answer its permission: %v", err)
	}
	if got := answerOf(t, done); got.Allow == nil || *got.Allow || got.AnsweredBy != proto.AnsweredByAssistant {
		t.Fatalf("agent received %+v, want denial by the assistant", got)
	}
	waitFor(t, "permission relay removed after delivery", func() bool { return len(queuedRelays(e.s, "conv1")) == 0 })
	e.s.askTick(ix.ExpiresAt)
	e.s.drainHeldRelays(context.Background(), ix.ExpiresAt)
	if n := len(e.f.noticesTo("conv1")); n != 1 {
		t.Fatalf("main conversation received %d messages, want one", n)
	}
	if n := e.pushesOf(ix.ID); n != 0 {
		t.Fatalf("answered permission pushed %d times", n)
	}
}

func TestStandalonePermissionReturnsToAppWhenMainIsUnavailable(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	e.sessions("server")
	e.f.setSessions("server")
	ix := askPermission("ix_standalone_unavailable", "standalone-agent")
	ix.ToolInput = json.RawMessage(`{"command":"git status"}`)
	done := e.raise(ix)
	waitFor(t, "permission queued for the unavailable main conversation", func() bool {
		return len(queuedRelays(e.s, "conv1")) == 1
	})
	at := ix.CreatedAt.Add(45 * time.Minute)
	e.s.askTick(at)
	if e.lastShown(ix.ID).Delegating {
		t.Fatal("unhandled permission is still held by the unavailable conversation")
	}
	if _, ok := e.s.routedTo(ix.ID, "conv1", true); ok {
		t.Fatal("main conversation can still answer after the app took over")
	}
	e.s.drainHeldRelays(context.Background(), at)
	if q := queuedRelays(e.s, "conv1"); len(q) != 0 {
		t.Fatalf("unavailable conversation still has %d queued messages", len(q))
	}
	e.supervisorState(proto.StatusIdle, proto.StatusIdle)
	allow := false
	if err := e.s.resolveApproved(context.Background(), ix.ID, proto.Resolution{Allow: &allow}, nil); err != nil {
		t.Fatalf("the app could not answer the card: %v", err)
	}
	if got := answerOf(t, done); got.Allow == nil || *got.Allow {
		t.Fatalf("agent received %+v, want denial from the app", got)
	}
	if n := len(e.f.noticesTo("conv1")); n != 0 {
		t.Fatalf("recovered conversation received %d stale messages", n)
	}
	if n := e.pushesOf(ix.ID); n != 0 {
		t.Fatalf("permission fallback pushed %d times", n)
	}
}

func TestStandalonePermissionGoesStraightToApp(t *testing.T) {
	for _, private := range []bool{false, true} {
		name := "short-lived"
		if private {
			name = "private"
		}
		t.Run(name, func(t *testing.T) {
			e := newRouteEnv(t, nil, true)
			ix := askPermission("ix_standalone_app", "standalone-agent")
			ix.ToolInput = json.RawMessage(`{"command":"git status"}`)
			ix.Private = private
			if !private {
				ix.ExpiresAt = ix.CreatedAt.Add(superviseTick)
			}
			done := e.raise(ix)
			waitFor(t, "permission shown in its agent's chat", func() bool {
				_, shown := e.shown(ix.ID)
				return shown
			})
			if got := e.lastShown(ix.ID); got.Delegating || got.Private != private {
				t.Fatalf("app received Delegating=%t Private=%t", got.Delegating, got.Private)
			}
			if _, ok := e.s.routedTo(ix.ID, "conv1", true); ok {
				t.Fatal("main conversation can answer a card sent directly to the app")
			}
			if n := e.pushesOf(ix.ID); n != 0 {
				t.Fatalf("card pushed %d times", n)
			}
			if err := e.s.resolve(ix.ID, proto.Resolution{Dismiss: true}); err != nil {
				t.Fatal(err)
			}
			answerOf(t, done)
		})
	}
}

// A connector-gate outward-write permission card pushes to the owner with approval behavior unchanged
// and is recorded in the card ledger as category 3 (outbound_write) rather than category 0 (agent_permission).
// Non-permission cards ignore any spoofed OutwardWrite flag.
func TestConnectorGateOutwardWritePushesToOwnerAndCountsAsCategory3(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	now := time.Now().UTC()

	raiseNode := func(ix proto.Interaction) <-chan proto.Resolution {
		out := make(chan proto.Resolution, 1)
		go func() {
			res, _ := e.s.nodeInteraction(context.Background(), ix)
			out <- res
		}()
		e.waitPendingID(ix.ID)
		return out
	}

	mainOutward := proto.Interaction{
		ID: "ix_gate_main", MachineID: "server", SessionID: "conv1", SessionTitle: "Main",
		Kind: proto.IxPermission, ToolName: "Feishu", Summary: "Send chat message",
		OutwardWrite: true, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		GatedCommand: &proto.GatedCommandSummary{Risk: proto.GatedCommandWrite, LineCount: 1},
	}
	mainDone := raiseNode(mainOutward)
	waitFor(t, "main connector gate outward write pushed", func() bool { return e.pushesOf(mainOutward.ID) == 1 })

	agentOutward := proto.Interaction{
		ID: "ix_gate_agent", MachineID: "mac", SessionID: "standalone-agent", SessionTitle: "Task Chat",
		Kind: proto.IxPermission, ToolName: "Feishu", Summary: "Update group settings",
		OutwardWrite: true, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	agentDone := raiseNode(agentOutward)
	waitFor(t, "agent connector gate outward write pushed", func() bool { return e.pushesOf(agentOutward.ID) == 1 })

	spoofedQuestion := askQuestion("ix_spoofed_q", "standalone-q")
	spoofedQuestion.OutwardWrite = true
	spoofedQuestion.GatedCommand = mainOutward.GatedCommand
	qDone := raiseNode(spoofedQuestion)
	waitFor(t, "non-permission card still routed to main", func() bool {
		return hasRelayFrom(e.s, "conv1", cardAgentQuestion, "interaction_id="+spoofedQuestion.ID)
	})

	e.settle()
	if n := e.pushesOf(spoofedQuestion.ID); n != 0 {
		t.Fatalf("spoofed question pushed %d times", n)
	}
	if got := e.lastShown(spoofedQuestion.ID); got.OutwardWrite || got.GatedCommand != nil {
		t.Fatalf("nodeInteraction did not strip permission metadata on question card: %+v", got)
	}
	if got := e.lastShown(mainOutward.ID).GatedCommand; got == nil || got.Risk != proto.GatedCommandWrite || got.LineCount != 1 {
		t.Fatalf("nodeInteraction did not preserve gated command facts on permission card: %+v", got)
	}
	if hasRelayFrom(e.s, "conv1", cardOutboundWrite, "interaction_id="+agentOutward.ID) {
		t.Fatal("connector gate outward write was diverted from owner")
	}

	waitFor(t, "outbound_write ledger recorded", func() bool {
		return cardsToday(t, e.s)[cardOutboundWrite].N == 2
	})
	today := cardsToday(t, e.s)
	if c := today[cardOutboundWrite]; c.Category != cardCatOutward || c.N != 2 {
		t.Fatalf("outbound_write ledger = %+v, want category %d count 2", c, cardCatOutward)
	}
	if c := today[cardAgentPermission]; c.N != 0 {
		t.Fatalf("agent_permission ledger = %+v, want 0", c)
	}
	report := cardLedgerReport(time.Now().In(e.s.location(context.Background())).Format(time.DateOnly),
		e.s.cardsOn(context.Background(), time.Now().In(e.s.location(context.Background())).Format(time.DateOnly)))
	if !strings.Contains(report, "3 outward as the owner: 2 — outbound_write×2\n") || !strings.Contains(report, "None of the six (each one a bug): 0.") {
		t.Fatalf("unexpected ledger report:\n%s", report)
	}

	allow := true
	if err := e.s.resolve(mainOutward.ID, proto.Resolution{Allow: &allow}); err != nil {
		t.Fatal(err)
	}
	answerOf(t, mainDone)
	if err := e.s.resolve(agentOutward.ID, proto.Resolution{Allow: &allow}); err != nil {
		t.Fatal(err)
	}
	answerOf(t, agentDone)
	if err := e.s.resolve(spoofedQuestion.ID, proto.Resolution{Answers: map[string]string{spoofedQuestion.Questions[0].Question: "main"}}); err != nil {
		t.Fatal(err)
	}
	answerOf(t, qDone)
}

// Antigravity's ACP permission title and Skill instruction arguments are local data, not evidence
// of an outward action. Their sanitized production shapes take the non-owner route without a push
// or an agent_permission ledger entry; form/secret/owner-proposal precedence is pinned in TestUserApproval.
func TestLocalNonActionPermissionsUseNonOwnerRoute(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name string
		ix   proto.Interaction
	}{
		{"antigravity draft mentioning deletion", proto.Interaction{
			ID: "ix_local_agy_delete", MachineID: "mac", SessionID: "agy-local-draft", Kind: proto.IxPermission,
			ToolName: "File /work/draft.md", ToolInput: []byte(`{"TargetFile":"/work/draft.md","CodeContent":"删除该字段"}`), // i18n-ignore: synthetic Antigravity file payload
			CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		}},
		{"antigravity draft mentioning a comment", proto.Interaction{
			ID: "ix_local_agy_comment", MachineID: "mac", SessionID: "agy-local-review", Kind: proto.IxPermission,
			ToolName: "File /work/review.md", ToolInput: []byte(`{"Path":"/work/review.md","Content":"Replay the comment"}`),
			CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		}},
		{"Skill instructions with a negated send", proto.Interaction{
			ID: "ix_local_skill", MachineID: "mac", SessionID: "standalone-skill", Kind: proto.IxPermission,
			ToolName: "Skill", ToolInput: []byte(`{"skill":"agent-browser","args":"只读检查、不发送邮件、不改设置"}`), // i18n-ignore: synthetic skill arguments
			CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRouteEnv(t, nil, true)
			if got := userApproval(tc.ix); got != "" {
				t.Fatalf("local non-action is owner-only: %s", got)
			}
			answered := e.raise(tc.ix)
			e.noticeWith("conv1", "interaction_id="+tc.ix.ID)
			e.settle()
			if n := e.pushesOf(tc.ix.ID); n != 0 {
				t.Fatalf("local non-action pushed to the owner %d times", n)
			}
			if c := cardsToday(t, e.s)[cardAgentPermission]; c.N != 0 {
				t.Fatalf("agent_permission ledger = %+v, want 0", c)
			}
			allow := true
			if err := e.s.resolve(tc.ix.ID, proto.Resolution{Allow: &allow}); err != nil {
				t.Fatal(err)
			}
			answerOf(t, answered)
		})
	}
}

// Ordinary supervisor permissions wake an independent reviewer, including main's
// own permission; the reviewer answers as the assistant and never as the user.
func TestSupervisingConversationsRouteTheirOwnInternalCards(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	setSettings(t, e.s, func(v *Settings) { v.BackgroundSupervisor, v.BackgroundSupervisorMachineID = "bg1", "server" })
	e.f.mu.Lock()
	e.f.known["bg1"] = true
	e.f.mu.Unlock()
	convs := []proto.Session{
		{SessionID: "conv1", MachineID: "server", Cwd: assistantHome, Assistant: true, Status: proto.StatusIdle},
		{SessionID: "lead1", MachineID: "server", Cwd: assistantHome, Assistant: true, Status: proto.StatusIdle},
		{SessionID: "bg1", MachineID: "server", Cwd: assistantHome, Assistant: true, Status: proto.StatusIdle},
	}
	e.sessions("server", convs...)
	e.f.setSessions("server", convs...)
	for _, source := range []string{"lead1", "conv1", "bg1"} {
		ix := askPermission("ix_own_"+source, source)
		ix.MachineID = "server"
		ix.ToolInput = json.RawMessage(`{"command":"ls /tmp | head"}`)
		done := e.raise(ix)
		to := "conv1"
		if source == "conv1" {
			to = "bg1"
		}
		waitFor(t, "independent reviewer", func() bool {
			return hasRelayFrom(e.s, to, cardAgentPermission, "interaction_id="+ix.ID)
		})
		no := false
		if _, err := runJSON(t, e.s, to, "interaction_answer", map[string]any{"machine": "server", "session_id": source,
			"interaction_id": ix.ID, "allow": no, "reason": "Reviewed the read-only command"}); err != nil {
			t.Fatal(err)
		}
		got := answerOf(t, done)
		if got.Allow == nil || *got.Allow || got.AnsweredBy != proto.AnsweredByAssistant {
			t.Fatalf("answer = %+v", got)
		}
		if e.pushesOf(ix.ID) != 0 {
			t.Fatal("internal supervisor permission pushed to owner")
		}
	}
}

// Source 2 (agent_question): non-six-class questions and parsed non-user terminal dialogs from an
// unsupervised agent go to the main conversation without pushing to the owner, while six-class cards
// (elicitation/form, folder trust, delete risk) still push to the owner.
func TestAgentQuestionNonOwnerRoutedAndSixClassesStillPush(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	now := time.Now().UTC()
	list := append(append([]proto.Session{}, e.agents...), proto.Session{SessionID: "standalone-scr", MachineID: "mac", Status: proto.StatusBlocked},
		proto.Session{SessionID: "standalone-trust", MachineID: "mac", Status: proto.StatusBlocked})
	e.sessions("mac", list...)
	e.f.setSessions("mac", list...) // the dialogs' agents wait on them: listed unblocked, their cards are dropped (#28186)
	// Unsupervised ordinary IxQuestion -> main conversation, no push. A delivery can leave the queues before a look.
	q := askQuestion("ix_q_unsupervised", "standalone-q")
	qDone := e.raise(q)
	waitFor(t, "unsupervised question routed to main", func() bool {
		return hasRelayFrom(e.s, "conv1", cardAgentQuestion, "interaction_id="+q.ID) || relayRouteDelivered(e.s, q.ID, "conv1")
	})
	for _, msg := range laterFor(e.s, "conv1") {
		if msg.From == cardAgentQuestion && !msg.Internal {
			t.Fatal("the routed question relay is not marked internal")
		}
	}

	// Unsupervised ordinary parsed IxScreen (e.g. default permission mode prompt) -> main conversation, no push.
	scr := proto.Interaction{
		ID: "scr_auto_mode", MachineID: "mac", SessionID: "standalone-scr",
		Kind: proto.IxScreen, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		Dialog: &screen.Dialog{
			Question: "Make auto mode your default permission mode?",
			Rev:      "r1",
			Options: []screen.Option{
				{Key: "1", Label: "Yes, set auto mode", Keys: []string{"enter"}},
				{Key: "2", Label: "No, keep manual mode", Keys: []string{"down", "enter"}},
			},
		},
	}
	scrDone := e.raise(scr)
	waitFor(t, "unsupervised screen routed to main", func() bool {
		return hasRelayFrom(e.s, "conv1", cardAgentQuestion, "interaction_id="+scr.ID) || relayRouteDelivered(e.s, scr.ID, "conv1")
	})

	// Six-class IxScreen (folder trust) -> still pushed to the owner.
	trust := proto.Interaction{
		ID: "scr_trust_folder", MachineID: "mac", SessionID: "standalone-trust",
		Kind: proto.IxScreen, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		Dialog: &screen.Dialog{
			Question: "Quick safety check: Is this a project you trust?",
			Rev:      "r2",
			Options: []screen.Option{
				{Key: "1", Label: "Yes, I trust this folder", Keys: []string{"enter"}},
				{Key: "2", Label: "No, exit", Keys: []string{"down", "enter"}},
			},
		},
	}
	trustDone := e.raise(trust)
	waitFor(t, "folder trust screen pushed to owner", func() bool { return e.pushesOf(trust.ID) == 1 })

	// Six-class IxElicitation -> still pushed to the owner when elicitation clients are reachable.
	e.s.fleet.mu.Lock()
	e.s.fleet.clients.Elicitation = true
	e.s.fleet.mu.Unlock()
	elicit := proto.Interaction{
		ID: "ix_elicit", MachineID: "mac", SessionID: "standalone-elicit",
		Kind: proto.IxElicitation, Summary: "Sign in form",
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	elicitDone := e.raise(elicit)
	waitFor(t, "elicitation pushed to owner", func() bool { return e.pushesOf(elicit.ID) == 1 })

	e.settle()
	if n := e.pushesOf(q.ID, scr.ID); n != 0 {
		t.Fatalf("unsupervised non-owner question and screen pushed %d times", n)
	}

	for _, pair := range []struct {
		id  string
		res proto.Resolution
		ch  <-chan proto.Resolution
	}{
		{q.ID, proto.Resolution{Answers: map[string]string{"用哪个分支？": "main"}}, qDone},
		{scr.ID, proto.Resolution{Option: "2"}, scrDone},
		{trust.ID, proto.Resolution{Option: "2"}, trustDone},
		{elicit.ID, proto.Resolution{Action: "decline"}, elicitDone},
	} {
		if err := e.s.resolve(pair.id, pair.res); err != nil {
			t.Fatal(err)
		}
		answerOf(t, pair.ch)
	}
}

func TestInternalAgentQuestionFailsClosedWithoutReviewer(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	setSettings(t, e.s, func(v *Settings) {
		v.Main, v.BackgroundSupervisor, v.Leaders = "", "", []string{"lead1"}
	})
	ix := askQuestion("ix_no_reviewer_question", "standalone-q")
	ix.ToolName = "AskUserQuestion"
	done := e.raise(ix)
	waitFor(t, "no-reviewer question held in the app", func() bool {
		_, shown := e.shown(ix.ID)
		return shown && len(workEventsOf(e.s, "ask_internal_unavailable")) == 1
	})
	if e.pushesOf(ix.ID) != 0 {
		t.Fatal("no-reviewer question pushed to the owner")
	}
	if got := e.lastShown(ix.ID); got.Delegating {
		t.Fatal("no-reviewer question still looks held by a supervisor")
	}
	if _, pending := e.s.pendingIx(ix.ID); !pending {
		t.Fatal("no-reviewer question disappeared from the app")
	}
	events := workEventsOf(e.s, "ask_internal_unavailable")
	if len(events) != 1 || events[0]["reason"] != "reviewer_unavailable" {
		t.Fatalf("no-reviewer audit = %+v", events)
	}
	if err := e.s.resolve(ix.ID, proto.Resolution{Dismiss: true}); err != nil {
		t.Fatal(err)
	}
	answerOf(t, done)
}

func TestManualAgentQuestionWithoutAssistantKeepsOwnerPush(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	setSettings(t, e.s, func(v *Settings) {
		v.Main, v.BackgroundSupervisor, v.Leaders = "", "", nil
	})
	ix := askQuestion("ix_manual_no_assistant", "standalone-q")
	ix.ToolName = "AskUserQuestion"
	done := e.raise(ix)
	waitFor(t, "manual question owner push", func() bool { return e.pushesOf(ix.ID) == 1 })
	if got := e.lastShown(ix.ID); got.Delegating {
		t.Fatal("a manual question should not look held by a supervisor")
	}
	if events := workEventsOf(e.s, "ask_internal_unavailable"); len(events) != 0 {
		t.Fatalf("a manual question should not be marked internally unavailable: %+v", events)
	}
	if err := e.s.resolve(ix.ID, proto.Resolution{Dismiss: true}); err != nil {
		t.Fatal(err)
	}
	answerOf(t, done)
}

func TestCloseUnavailableInternalReviewerFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, to, home, reason string
	}{
		{name: "empty target", to: "", home: "server", reason: "reviewer_unavailable"},
		{name: "empty home", to: "reviewer1", home: "", reason: "reviewer_unavailable"},
		{name: "self loop", to: "standalone-q", home: "server", reason: "reviewer_self"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRouteEnv(t, nil, true)
			ix := askQuestion("ix_unavailable_reviewer", "standalone-q")
			ix.ToolName = "AskUserQuestion"
			e.s.record(ix)
			e.hold(ix)
			e.s.fleet.mu.Lock()
			done := e.s.fleet.interactions[ix.ID].done
			e.s.fleet.mu.Unlock()
			if !e.s.closeUnavailableInternalReviewer(ix, cardAgentQuestion, tc.to, tc.home) {
				t.Fatal("unavailable reviewer was not recognized")
			}
			select {
			case r := <-done:
				t.Fatalf("unavailable reviewer completed the question instead of holding it: %+v", r)
			default:
			}
			if e.pushesOf(ix.ID) != 0 {
				t.Fatal("unavailable-reviewer question pushed to the owner")
			}
			if got := e.lastShown(ix.ID); got.Delegating {
				t.Fatal("unavailable-reviewer question still looks held by a supervisor")
			}
			events := workEventsOf(e.s, "ask_internal_unavailable")
			if len(events) != 1 || events[0]["reason"] != tc.reason {
				t.Fatalf("unavailable reviewer audit = %+v", events)
			}
			if err := e.s.resolve(ix.ID, proto.Resolution{Dismiss: true}); err != nil {
				t.Fatal(err)
			}
			<-done
		})
	}
}

// Source 3 (agent_reply): reply reminders go to the task's supervisor (when supervised) or to the
// main conversation (when unsupervised), and never push to the owner.
func TestAgentReplyGoesToSupervisorOrMainNotOwner(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	ended := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)

	supervised := proto.Session{
		SessionID: "worker-1", Title: "受督办任务", Cwd: "/code/app",
		Status: proto.StatusDone, State: proto.StateIdle, UpdatedAt: ended,
		Asks: "要继续跑全量吗？", AwaitsReply: true,
	}
	unsupervised := proto.Session{
		SessionID: "standalone-reply", Title: "独立对话", Cwd: "/code/other",
		Status: proto.StatusDone, State: proto.StateIdle, UpdatedAt: ended,
		Asks: "选方案 A 还是 B？", AwaitsReply: true,
	}
	if err := e.s.remindReply("mac", supervised); err != nil {
		t.Fatal(err)
	}
	if err := e.s.remindReply("mac", unsupervised); err != nil {
		t.Fatal(err)
	}

	if !hasRelayFrom(e.s, "lead1", cardAgentReply, "session_id=worker-1") {
		t.Fatalf("supervised reply reminder did not go to supervisor lead1: %+v", laterFor(e.s, "lead1"))
	}
	if !hasRelayFrom(e.s, "conv1", cardAgentReply, "session_id=standalone-reply") {
		t.Fatalf("unsupervised reply reminder did not go to main conv1: %+v", laterFor(e.s, "conv1"))
	}
	for _, n := range e.f.pushed() {
		if n.Kind == assistantwire.NotifyReply {
			t.Fatalf("agent_reply was still pushed to the owner: %+v", n)
		}
	}
	if c := cardsToday(t, e.s)[cardAgentReply]; c.N != 0 {
		t.Fatalf("agent_reply ledger = %+v, want 0", c)
	}
}

// Source 4 (extension_approval): non-six-class extension approvals (such as internal maintenance tools)
// go to the main conversation without pushing to the owner, while six-class extension approvals
// (outbound writes such as mail_send, or secret/form cards) still push to the owner.
func TestExtensionApprovalNonOwnerRoutedAndSixClassesStillPush(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	now := time.Now().UTC()

	// Non-six-class extension approval (like enkeep_rerun) -> main conversation, no owner push.
	extIx := proto.Interaction{
		ID: "ix_ext_rerun", MachineID: "mac", SessionID: "",
		Kind: proto.IxPermission, ToolName: "enkeep_rerun", SessionTitle: "Persona",
		Summary: "Rerun extraction for 2026-10-27", ToolInput: json.RawMessage(`{"from":"2026-10-27"}`),
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	extDone := make(chan proto.Resolution, 1)
	go func() {
		r, _ := e.s.askHub(context.Background(), extIx)
		extDone <- r
	}()
	waitFor(t, "non-owner extension approval routed to main", func() bool {
		return hasRelayFrom(e.s, "conv1", cardExtensionApproval, "interaction_id="+extIx.ID)
	})

	// Six-class outbound extension approval (mail_send, kind 3) -> still pushed to the owner.
	mailIx := proto.Interaction{
		ID: "ix_ext_mail", MachineID: "mac", SessionID: "",
		Kind: proto.IxPermission, ToolName: "mail_send", SessionTitle: "Persona",
		Summary: "Send email to external recipient", ToolInput: json.RawMessage(`{"to":["a@example.com"]}`),
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	mailDone := make(chan proto.Resolution, 1)
	go func() {
		r, _ := e.s.askHub(context.Background(), mailIx)
		mailDone <- r
	}()
	waitFor(t, "outbound mail_send pushed to owner", func() bool { return e.pushesOf(mailIx.ID) == 1 })

	e.settle()
	if n := e.pushesOf(extIx.ID); n != 0 {
		t.Fatalf("non-owner extension approval pushed %d times", n)
	}
	waitFor(t, "outbound_write ledger recorded", func() bool {
		return cardsToday(t, e.s)[cardOutboundWrite].N == 1
	})
	if c := cardsToday(t, e.s)[cardExtensionApproval]; c.N != 0 {
		t.Fatalf("extension_approval ledger = %+v, want 0", c)
	}

	allow := true
	if err := e.s.resolve(extIx.ID, proto.Resolution{Allow: &allow}); err != nil {
		t.Fatal(err)
	}
	answerOf(t, extDone)
	if err := e.s.resolve(mailIx.ID, proto.Resolution{Allow: &allow}); err != nil {
		t.Fatal(err)
	}
	answerOf(t, mailDone)
}

// Source 5 (schedule_failed): failed non-briefing scheduled runs go to their originating supervisor
// or the main conversation instead of pushing to the owner, while a briefing fallback (a six-class
// owner-subscribed briefing) still pushes to the owner.
func TestScheduleFailedGoesToSupervisorOrMainAndBriefFallbackStillPushes(t *testing.T) {
	s, f := newQuietService(t)
	setSettings(t, s, func(v *Settings) { v.Leaders = []string{"lead1"} })
	ctx := context.Background()

	// Unowned one-off follow-up fails -> main conversation (conv1), no owner push.
	s.schedule().OneOffFailed(ctx,
		schedule.Task{ID: "fu_main", Title: "Check batch", Repeat: schedule.RepeatOnce},
		schedule.ScheduleRun{ID: "run_1", Error: "machine offline"},
	)
	if !hasRelayFrom(s, "conv1", cardScheduleFailed, "fu_main") {
		t.Fatalf("unowned schedule_failed did not go to main conv1: %+v", laterFor(s, "conv1"))
	}

	// Leader-owned one-off follow-up fails -> leader (lead1), no owner push.
	s.schedule().OneOffFailed(ctx,
		schedule.Task{ID: "fu_lead", Title: "Leader patrol", Repeat: schedule.RepeatOnce, SessionID: "lead1"},
		schedule.ScheduleRun{ID: "run_2", Error: "upstream 503"},
	)
	if !hasRelayFrom(s, "lead1", cardScheduleFailed, "fu_lead") {
		t.Fatalf("leader schedule_failed did not go to lead1: %+v", laterFor(s, "lead1"))
	}

	// Verify no owner push and card_ledger has 0 schedule_failed.
	if p := f.pushed(); len(p) != 0 {
		t.Fatalf("schedule_failed still pushed to the owner: %+v", p)
	}
	if c := cardsToday(t, s)[cardScheduleFailed]; c.N != 0 {
		t.Fatalf("schedule_failed ledger = %+v, want 0", c)
	}

	// Six-class briefing fallback (owner-subscribed briefing failed to start) still pushes.
	briefTask := schedule.Task{ID: "brief_1", Title: "Morning briefing", Repeat: schedule.RepeatDaily, Facts: true}
	now := time.Now()
	s.runFacts(ctx, briefTask, now)
	s.briefNotStarted(ctx, briefTask,
		schedule.ScheduleRun{ID: "run_3", RefID: briefTask.ID, Due: now, Error: "machine offline"},
		false,
	)
	if !s.briefingOn() {
		if c := cardsToday(t, s)[cardBriefFallback]; c.N != 0 || len(f.pushed()) != 0 || s.briefTaskRunCount() != 0 {
			t.Fatalf("briefing hooks without their module produced a fallback: ledger=%+v pushes=%d runs=%d", c, len(f.pushed()), s.briefTaskRunCount())
		}
		return
	}
	waitFor(t, "brief_fallback pushed to owner", func() bool {
		return cardsToday(t, s)[cardBriefFallback].N == 1
	})
}

func ownerQuestionScreenCard(id, session, question string) proto.Interaction {
	now := time.Now().UTC()
	return proto.Interaction{
		ID: id, MachineID: "mac", SessionID: session, Kind: proto.IxScreen,
		// A question that only talks about sending must not be counted as an outward send.
		DecisionClass: proto.DecisionOutward,
		CreatedAt:     now, ExpiresAt: now.Add(time.Hour),
		Dialog: &screen.Dialog{
			Question: question, Rev: "r-owner",
			Options: []screen.Option{
				{Key: "1", Label: "Keep it", Keys: []string{"1"}},
				{Key: "2", Label: "Change it", Keys: []string{"2"}},
			},
		},
	}
}

// tellUser announces the card to channels after deciding whether to push it.
func (e *routeEnv) announcedQuestion(ix proto.Interaction) bool {
	c := &e.s.chans
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.announcedOccurrence[ix.ID].Equal(ix.CreatedAt)
}

// An Agent question in a turn the owner started, with no task supervising the session, stays with the owner.
// It is counted as owner_turn_question (kind 2), not as kind 0, and the same ask rings once. The main conversation
// does not answer it. A second, different tool call still rings.
func TestOwnerTurnQuestionStaysClassifiedAndPushesOnce(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	withTurn(t, e, ownerInput())
	const session = "direct-1"
	const ask = "Which branch should we use?"
	list := append([]proto.Session{}, e.agents...)
	list = append(list, proto.Session{SessionID: session, MachineID: "mac", Title: "Direct", Cwd: "/code/direct", Status: proto.StatusBlocked, UpdatedAt: time.Now().UTC()})
	e.sessions("mac", list...)
	e.f.setSessions("mac", list...)

	// The terminal dialog is pushed first. Its text mentions sending a message and carries DecisionOutward; the
	// ledger still uses the emission source, kind 2, not an outward send and not kind 0.
	screenCard := ownerQuestionScreenCard("scr_mac_"+session+"_r", session, ask+" — 停了再发消息，要不要自动继续？")
	e.raise(screenCard)
	waitFor(t, "owner screen pushed and classified", func() bool {
		c := cardsToday(t, e.s)[cardOwnerTurnQuestion]
		return e.pushesOf(screenCard.ID) == 1 && c.N == 1 && c.Category == cardCatOwnerKnows
	})
	if e.lastShown(screenCard.ID).Delegating {
		t.Fatal("the owner's question is held by a reviewer")
	}
	for _, to := range []string{"conv1", "lead1"} {
		if hasRelayFrom(e.s, to, cardAgentQuestion, "interaction_id="+screenCard.ID) || hasRelayFrom(e.s, to, cardOwnerTurnQuestion, "interaction_id="+screenCard.ID) {
			t.Fatalf("the owner's question was relayed to %s", to)
		}
	}
	if c := cardsToday(t, e.s)[cardAgentQuestion]; c.N != 0 {
		t.Fatalf("agent_question ledger = %+v, want 0", c)
	}
	if c := cardsToday(t, e.s)[cardOutboundWrite]; c.N != 0 {
		t.Fatalf("outbound_write ledger = %+v, want 0", c)
	}

	// The hook card for the same ask replaces the terminal dialog and must not ring again. Wait until that hook
	// owns the ring before raising the duplicate: raise returns once the card is pending, which is before announce.
	q := ownerTurnAsk("ix_owner_q", session, "toolu_1", ask)
	done := e.raise(q)
	waitFor(t, "the hook took the open ask", func() bool {
		return e.announcedQuestion(q) && e.pushesOf(screenCard.ID, q.ID) == 1
	})
	again := ownerTurnAsk("ix_owner_q_again", session, "toolu_1", "A different wording of the same call")
	e.raise(again)
	waitFor(t, "the duplicate hook did not ring", func() bool {
		return e.announcedQuestion(again) && e.pushesOf(screenCard.ID, q.ID, again.ID) == 1
	})
	if c := cardsToday(t, e.s)[cardOwnerTurnQuestion]; c.N != 1 || c.Category != cardCatOwnerKnows {
		t.Fatalf("owner_turn_question ledger = %+v, want kind 2 once", c)
	}
	if c := cardsToday(t, e.s)[cardOutboundWrite]; c.N != 0 {
		t.Fatalf("outbound_write ledger = %+v, want 0", c)
	}
	if _, err := runJSON(t, e.s, "conv1", "interaction_answer", map[string]any{
		"machine": "mac", "session_id": session, "interaction_id": q.ID,
		"answers": map[string]string{ask: "Yes"}, "reason": "main would answer",
	}); err == nil || !strings.Contains(err.Error(), "only they answer") {
		t.Fatalf("main conversation answer: %v", err)
	}

	// A different tool call is a different question and rings once on its own.
	other := ownerTurnAsk("ix_owner_q_other", session, "toolu_2", "What should we do after lunch?")
	otherDone := e.raise(other)
	waitFor(t, "the other question pushed", func() bool {
		return e.pushesOf(other.ID) == 1 && cardsToday(t, e.s)[cardOwnerTurnQuestion].N == 2
	})

	if err := e.s.resolve(q.ID, proto.Resolution{Answers: map[string]string{ask: "Yes"}}); err != nil {
		t.Fatal(err)
	}
	answerOf(t, done)
	_ = e.s.resolve(again.ID, proto.Resolution{Answers: map[string]string{"A different wording of the same call": "No"}})
	if err := e.s.resolve(other.ID, proto.Resolution{Answers: map[string]string{"What should we do after lunch?": "Yes"}}); err != nil {
		t.Fatal(err)
	}
	answerOf(t, otherDone)
}

// A question from an Agent an open task supervises still goes to that supervisor and is not pushed,
// even when the latest turn reads as the owner's.
func TestSupervisedAgentQuestionStillGoesToSupervisor(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	withTurn(t, e, ownerInput())
	q := ownerTurnAsk("ix_worker_q", "worker-1", "toolu_worker", "Which branch should we use?")
	done := e.raise(q)
	notice := e.noticeWith("lead1", "interaction_id="+q.ID)
	if !strings.Contains(notice, "signal=ask") {
		t.Fatalf("supervised question was not handed to its supervisor:\n%s", notice)
	}
	if !e.lastShown(q.ID).Delegating {
		t.Fatal("supervised question is not held for its supervisor")
	}
	if n := e.pushesOf(q.ID); n != 0 {
		t.Fatalf("supervised question pushed %d times", n)
	}
	if c := cardsToday(t, e.s)[cardOwnerTurnQuestion]; c.N != 0 {
		t.Fatalf("supervised question counted as owner_turn_question: %+v", c)
	}
	if c := cardsToday(t, e.s)[cardAgentQuestion]; c.N != 0 {
		t.Fatalf("supervised question counted on the owner: %+v", c)
	}
	if _, err := runJSON(t, e.s, "lead1", "interaction_answer", map[string]any{
		"machine": "mac", "session_id": "worker-1", "interaction_id": q.ID,
		"answers": map[string]string{q.Questions[0].Question: "Yes"}, "reason": "supervisor answers",
	}); err != nil {
		t.Fatalf("supervisor could not answer: %v", err)
	}
	if got := answerOf(t, done); got.AnsweredBy != proto.AnsweredByAssistant {
		t.Fatalf("resolution = %+v, want the supervisor's answer", got)
	}
}

// A turn the hub started is not the owner's. The question is relayed and not pushed.
func TestHubTurnQuestionStillRoutesToMain(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	withTurn(t, e, supervisionInput())
	q := ownerTurnAsk("ix_hub_q", "standalone-q", "toolu_hub", "Which branch should we use?")
	done := e.raise(q)
	waitFor(t, "hub-started question routed to main", func() bool {
		return hasRelayFrom(e.s, "conv1", cardAgentQuestion, "interaction_id="+q.ID)
	})
	if n := e.pushesOf(q.ID); n != 0 {
		t.Fatalf("hub-started question pushed %d times", n)
	}
	if c := cardsToday(t, e.s)[cardOwnerTurnQuestion]; c.N != 0 {
		t.Fatalf("hub-started question counted as owner_turn_question: %+v", c)
	}
	if err := e.s.resolve(q.ID, proto.Resolution{Answers: map[string]string{q.Questions[0].Question: "Yes"}}); err != nil {
		t.Fatal(err)
	}
	answerOf(t, done)
}

// handNonOwnerCard routes an internal card as a held supervision triage turn so the reviewer can
// answer it and close silently with supervision_finish(visibility="silent"), allowing all clients
// and transcript.CompletedSilentSupervisionRound to fold the round into Background activity.
func TestHandNonOwnerCardHoldsSupervisionAndAllowsSilentFinish(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	ix := askPermission("ix_nonowner_silent", "standalone-agent")
	ix.ToolInput = json.RawMessage(`{"command":"git status"}`)
	worker := proto.Session{SessionID: ix.SessionID, MachineID: ix.MachineID, Cwd: "/code/work", Status: proto.StatusBlocked}
	e.sessions(ix.MachineID, worker)
	e.f.setSessions(ix.MachineID, worker)

	done := e.raise(ix)
	sentText := e.noticeWith("conv1", "interaction_id="+ix.ID)
	if !strings.Contains(sentText, `supervision_finish`) {
		t.Fatalf("routed card wake missing silent-finish instruction:\n%s", sentText)
	}
	send := e.f.lastSend(t)
	if send[holdPushesParam] != true {
		t.Fatalf("routed card send hold_pushes = %v, want true", send[holdPushesParam])
	}
	src, _ := send["message_source"].(map[string]any)
	if src["kind"] != proto.SourceSupervision {
		t.Fatalf("routed card message_source = %+v, want kind=%q", src, proto.SourceSupervision)
	}
	if !e.s.supervising("conv1") {
		t.Fatal("handNonOwnerCard did not install an active supervisionHold on conv1")
	}

	if _, err := runJSON(t, e.s, "conv1", "interaction_answer", map[string]any{
		"machine": ix.MachineID, "session_id": ix.SessionID, "interaction_id": ix.ID,
		"allow": true, "reason": "read-only git status",
	}); err != nil {
		t.Fatalf("interaction_answer failed: %v", err)
	}
	if got := answerOf(t, done); got.Allow == nil || !*got.Allow || got.AnsweredBy != proto.AnsweredByAssistant {
		t.Fatalf("resolution = %+v, want allow by assistant", got)
	}

	raw, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent",
		"summary":    "Approved read-only git status check.",
	})
	if err != nil {
		t.Fatalf("supervision_finish(silent) rejected on routed card turn: %v", err)
	}
	var receipt map[string]string
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		t.Fatalf("decode supervision_finish receipt: %v", err)
	}
	if receipt["visibility"] != "silent" || receipt["level"] != "triage" {
		t.Fatalf("supervision_finish receipt = %+v, want visibility=silent level=triage", receipt)
	}

	// Verify server-side folding and Injected classification agree on the exact transcript turn.
	round := []proto.Item{
		{ID: "u1", Seq: 1, Role: "user", Kind: proto.KindText, Text: sentText},
		{ID: "tu1", Seq: 2, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "call-1", ToolName: "mcp__persona__supervision_finish"},
		{ID: "tr1", Seq: 3, Role: "user", Kind: proto.KindToolResult, ToolUseID: "call-1", Text: raw},
		{ID: "td1", Seq: 4, Role: "system", Kind: "turn_duration", TurnDuration: &proto.TurnDuration{UserItemID: "u1"}},
	}
	if !transcript.CompletedSilentSupervisionRound(round) {
		t.Fatalf("CompletedSilentSupervisionRound = false for routed card silent turn, text=%q", sentText)
	}
	if in := prompts.ParseInjected(sentText); in == nil || in.State != "supervise" || in.Level != "triage" {
		t.Fatalf("ParseInjected(sentText) = %+v, want state=supervise level=triage", in)
	}
	if n := e.pushesOf(ix.ID); n != 0 {
		t.Fatalf("silently approved card pushed %d times", n)
	}
}

// Escalating a routed non-owner card to the owner promotes the supervision hold so a subsequent
// supervision_finish(visibility="silent") cannot swallow the escalation turn, while visibility="user" still succeeds.
func TestHandNonOwnerCardEscalationPromotesHoldAndBlocksSilentFinish(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	ix := askPermission("ix_nonowner_escalate", "standalone-agent")
	ix.ToolInput = json.RawMessage(`{"command":"git status"}`)
	worker := proto.Session{SessionID: ix.SessionID, MachineID: ix.MachineID, Cwd: "/code/work", Status: proto.StatusBlocked}
	e.sessions(ix.MachineID, worker)
	e.f.setSessions(ix.MachineID, worker)

	done := e.raise(ix)
	e.noticeWith("conv1", "interaction_id="+ix.ID)
	if !e.s.supervising("conv1") {
		t.Fatal("handNonOwnerCard did not install supervisionHold")
	}

	if _, err := runJSON(t, e.s, "conv1", "ask_escalate", map[string]any{"prior_decision": "none in fixture", "new_context": "new fixture context",
		"interaction_id": ix.ID,
		"reason":         "Need owner confirmation before proceeding",
		"recommend":      "Deny unless intended",
		"why_owner":      "irreversible",
	}); err != nil {
		t.Fatalf("ask_escalate failed: %v", err)
	}
	waitFor(t, "escalated card pushed to owner", func() bool { return e.pushesOf(ix.ID) == 1 })
	if e.lastShown(ix.ID).Delegating {
		t.Fatal("escalated card still marked delegating")
	}

	if _, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent",
		"summary":    "Should not hide an escalated turn.",
	}); err == nil {
		t.Fatal("supervision_finish(silent) succeeded after ask_escalate promoted the turn")
	}
	raw, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "user",
		"summary":    "Escalated to owner for confirmation.",
	})
	if err != nil {
		t.Fatalf("supervision_finish(user) failed after ask_escalate: %v", err)
	}
	if !strings.Contains(raw, `"visibility":"user"`) {
		t.Fatalf("unexpected user finish receipt: %s", raw)
	}

	allow := false
	if err := e.s.resolve(ix.ID, proto.Resolution{Allow: &allow}); err != nil {
		t.Fatal(err)
	}
	answerOf(t, done)
}

// A definitive send refusal while delivering a routed non-owner card releases its supervision hold.
func TestHandNonOwnerCardSendFailureReleasesHold(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	e.f.answerNode(DeviceAssistantSend, func(string, json.RawMessage) (any, error) {
		return nil, &rpc.Error{Code: "session_not_found", Message: "gone"}
	})
	ix := askPermission("ix_nonowner_fail", "standalone-agent")
	ix.ToolInput = json.RawMessage(`{"command":"git status"}`)
	done := e.raise(ix)
	waitFor(t, "send attempted and failed", func() bool { return e.f.callCount() > 0 })
	waitFor(t, "failed routed card relay retired", func() bool { return len(queuedRelays(e.s, "conv1")) == 0 })
	if e.s.supervising("conv1") {
		t.Fatal("supervisionHold leaked after definitive send failure")
	}
	allow := false
	if err := e.s.resolve(ix.ID, proto.Resolution{Allow: &allow}); err != nil {
		t.Fatal(err)
	}
	answerOf(t, done)
}

// An in-doubt timeout during routed card delivery defers the hold to pendingHolds and lets
// supervision_finish(visibility="silent") recover it once the transcript confirms the exact relay.
func TestHandNonOwnerCardInDoubtDefersHoldAndRecoversOnSilentFinish(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	ix := askPermission("ix_nonowner_doubt", "standalone-agent")
	ix.ToolInput = json.RawMessage(`{"command":"git status"}`)
	now := time.Now().UTC()
	e.s.fleet.mu.Lock()
	e.s.fleet.interactions[ix.ID] = &pending{
		ix: ix,
		route: &askRoute{
			machine:         "server",
			ladder:          []string{"conv1"},
			routedAt:        now,
			since:           now,
			held:            now,
			standaloneUntil: now.Add(time.Hour),
		},
	}
	e.s.fleet.mu.Unlock()
	msg := routedCardRelay(ix, cardAgentPermission, now, prompts.RoutedCard{Language: "zh-Hans"})
	onceID := relayMsgID("conv1", msg)
	landedText := prompts.RelayMessageText(msg.Text, &proto.MessageSource{Kind: proto.SourceSupervision}, onceID)

	e.f.answerNode(DeviceAssistantSend, func(string, json.RawMessage) (any, error) {
		return nil, context.DeadlineExceeded
	})
	e.f.omitSentItems = true
	if err := e.s.tryDirectRelay(context.Background(), "server", "conv1", &msg); err == nil {
		t.Fatal("expected in-doubt send error")
	}
	if e.s.supervising("conv1") {
		t.Fatal("in-doubt routed card send kept active hold instead of deferring to pendingHolds")
	}

	// Simulate the message actually landing in the transcript; supervision_finish must verify and recover it.
	e.f.setItems(proto.Item{ID: "u_doubt", Seq: 1, Role: "user", Kind: proto.KindText, Text: landedText})
	raw, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent",
		"summary":    "Recovered deferred hold after in-doubt routed card delivery.",
	})
	if err != nil {
		t.Fatalf("supervision_finish(silent) failed to recover deferred hold: %v", err)
	}
	if !strings.Contains(raw, `"visibility":"silent"`) {
		t.Fatalf("unexpected receipt: %s", raw)
	}
}

// When the node or logical segment accepts a routed card send with queued=true while a prior
// turn is still running, the hold is deferred to pendingHolds (preserving any active prior hold),
// survives the prior turn's endSupervisionTurn, and recovers cleanly once the queued card lands.
func TestHandNonOwnerCardQueuedDefersHoldAndRecoversAfterPriorTurnEnds(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	ctx := context.Background()

	// Prior turn A is already running and promoted Visible=true.
	priorLease, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: "relay-prior-a"})
	if err != nil {
		t.Fatalf("install prior hold: %v", err)
	}
	if err := e.s.promoteSupervision("conv1"); err != nil {
		t.Fatalf("promote prior hold: %v", err)
	}

	ix := askPermission("ix_nonowner_queued", "standalone-agent")
	ix.ToolInput = json.RawMessage(`{"command":"git status"}`)
	now := time.Now().UTC()
	putPending(e.s, &pending{
		ix: ix,
		route: &askRoute{
			machine:         "server",
			ladder:          []string{"conv1"},
			routedAt:        now,
			since:           now,
			held:            now,
			standaloneUntil: now.Add(time.Hour),
		},
	})
	msg := routedCardRelay(ix, cardAgentPermission, now, prompts.RoutedCard{Language: "zh-Hans"})
	onceID := relayMsgID("conv1", msg)
	landedText := prompts.RelayMessageText(msg.Text, &proto.MessageSource{Kind: proto.SourceSupervision}, onceID)

	if _, err := e.s.queueRelayDurable("conv1", msg); err != nil {
		t.Fatalf("queueRelayDurable: %v", err)
	}
	e.f.omitSentItems = true
	e.f.answerNode(DeviceAssistantSend, func(string, json.RawMessage) (any, error) {
		return map[string]any{"session_id": "conv1", "queued": true}, nil
	})

	head := queuedRelays(e.s, "conv1")[0]
	updated, wait, err := e.s.tryQueuedRelayText(ctx, "server", "conv1", &head, head)
	if err != nil || wait <= 0 || !updated.DeliveryQueued {
		t.Fatalf("tryQueuedRelayText(queued=true) = (queued=%v, wait=%v, err=%v), want DeliveryQueued=true wait>0 err=nil", updated.DeliveryQueued, wait, err)
	}

	// Prior turn A's promoted hold must remain intact and active while turn A finishes.
	e.s.supervise.mu.Lock()
	activeHold := e.s.supervise.holds["conv1"]
	pendingQueued, hasPending := e.s.supervise.pendingHolds["conv1"][onceID]
	e.s.supervise.mu.Unlock()
	if activeHold.At != priorLease.at || !activeHold.Visible {
		t.Fatalf("prior active hold corrupted after queued card send: got %+v, want At=%v Visible=true", activeHold, priorLease.at)
	}
	if !hasPending || !pendingQueued.queued || pendingQueued.hold.Visible {
		t.Fatalf("queued card pending hold = (%+v, ok=%v), want queued=true Visible=false", pendingQueued, hasPending)
	}

	// Prior turn A ends: endSupervisionTurn clears turn A's hold but must preserve turn B's queued pending hold.
	e.s.endSupervisionTurn(ctx, "conv1", time.Now().UTC().Add(time.Second), false)
	if e.s.supervising("conv1") {
		t.Fatal("prior turn hold still active after endSupervisionTurn")
	}
	// While transcript still shows a non-matching user turn, supervision_finish(silent) must be rejected.
	e.f.setItems(proto.Item{ID: "u_other", Seq: 1, Role: "user", Kind: proto.KindText, Text: "normal user turn"})
	if _, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent", "summary": "Should not match unrelated turn.",
	}); err == nil {
		t.Fatal("supervision_finish(silent) accepted on unrelated turn before queued card landed")
	}

	// Now queued card B lands in the transcript; supervision_finish(silent) verifies its exact relayID and succeeds.
	e.f.setItems(proto.Item{ID: "u_queued", Seq: 2, Role: "user", Kind: proto.KindText, Text: landedText})
	raw, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent", "summary": "Queued card review finished silently.",
	})
	if err != nil {
		t.Fatalf("supervision_finish(silent) failed after queued card landed: %v", err)
	}
	if !strings.Contains(raw, `"visibility":"silent"`) {
		t.Fatalf("unexpected receipt: %s", raw)
	}
}

// CAS rollback and concurrent overlap tests verify that:
// 1. A failed overlapping send restores the prior active hold (including Visible=true) instead of deleting it.
// 2. A late rollback from an older send never clears a newer send's hold.
// 3. An Interject or overlapping holdPushesForLease preserves Visible=true and unrelated pendingHolds.
func TestSupervisionHoldCASRollbackAndConcurrentOverlap(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	ctx := context.Background()

	// Seed an unrelated queued pending hold for another relay.
	leaseQueued, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: "relay-queued-other"})
	if err != nil {
		t.Fatal(err)
	}
	e.s.deferSupervisionHoldLease("conv1", leaseQueued, true)

	// Turn A starts and is promoted (e.g. ask_escalate / notify_user).
	leaseA, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: "relay-turn-a"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.promoteSupervision("conv1"); err != nil {
		t.Fatal(err)
	}

	// Concurrent/interject send B installs leaseB while A is active: Visible=true and unrelated pendingHold must survive.
	leaseB, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: "relay-turn-b"})
	if err != nil {
		t.Fatal(err)
	}
	e.s.supervise.mu.Lock()
	holdDuringB := e.s.supervise.holds["conv1"]
	_, otherPendingAlive := e.s.supervise.pendingHolds["conv1"]["relay-queued-other"]
	e.s.supervise.mu.Unlock()
	if !holdDuringB.Visible {
		t.Fatal("overlapping holdPushesForLease erased prior turn's Visible=true")
	}
	if !otherPendingAlive {
		t.Fatal("overlapping holdPushesForLease erased unrelated pendingHold")
	}

	// Send B fails (e.g. CodeConversationBusy) -> CAS rollback restores A with Visible=true intact.
	if err := e.s.rollbackSupervisionHold(ctx, "conv1", leaseB); err != nil {
		t.Fatal(err)
	}
	e.s.supervise.mu.Lock()
	afterRollbackB := e.s.supervise.holds["conv1"]
	e.s.supervise.mu.Unlock()
	if afterRollbackB.At != leaseA.at || !afterRollbackB.Visible {
		t.Fatalf("rollback of B did not restore A: got %+v, want At=%v Visible=true", afterRollbackB, leaseA.at)
	}

	// Turn C supersedes A; a stale late rollback of A must NOT delete C's hold.
	leaseC, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: "relay-turn-c"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.rollbackSupervisionHold(ctx, "conv1", leaseA); err != nil {
		t.Fatal(err)
	}
	e.s.supervise.mu.Lock()
	afterStaleRollbackA := e.s.supervise.holds["conv1"]
	e.s.supervise.mu.Unlock()
	if afterStaleRollbackA.At != leaseC.at {
		t.Fatalf("stale rollback of A clobbered newer hold C: got %+v, want At=%v", afterStaleRollbackA, leaseC.at)
	}
}

// A custody-chain IxPlan card (cardAgentPlan) delivered via relayChainCard must be treated as a
// held supervision turn (SourceSupervision + hold_pushes=true + p.route.delivered=true across
// both initial rung and climbed rungs) and allow supervision_finish(visibility="silent").
func TestRelayChainCardAgentPlanHoldsSupervisionAndAllowsSilentFinish(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	e.s.recordSubagentLink("mac", "by-lead", "server", "lead1", proto.SubagentOriginDispatch)
	now := time.Now().UTC()
	ix := proto.Interaction{
		ID: "ix_chain_plan", MachineID: "mac", SessionID: "by-lead",
		Kind: proto.IxPlan, ToolName: "ExitPlanMode", Summary: "Proceed with refactor plan",
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	p := pendingCard(e.s, ix)
	if !e.s.routeOnChain(ix) {
		t.Fatal("dispatched agent IxPlan card did not route on custody chain")
	}
	e.noticeWith("lead1", "interaction_id="+ix.ID)
	waitFor(t, "chain IxPlan card delivered to lead1", func() bool {
		e.s.fleet.mu.Lock()
		defer e.s.fleet.mu.Unlock()
		return p.route != nil && p.route.delivered
	})
	if send := e.f.lastSend(t); send[holdPushesParam] != true {
		t.Fatalf("relayChainCard IxPlan hold_pushes = %v, want true", send[holdPushesParam])
	}
	if !e.s.supervising("lead1") {
		t.Fatal("relayChainCard IxPlan did not install active supervisionHold on lead1")
	}

	// Climb rung 0 (lead1) -> rung 1 (conv1) where held != routedAt, and confirm delivered + hold on conv1.
	e.s.askTick(now.Add(askHoldFor + time.Minute))
	e.noticeWith("conv1", "interaction_id="+ix.ID)
	waitFor(t, "climbed chain IxPlan card delivered to conv1", func() bool {
		e.s.fleet.mu.Lock()
		defer e.s.fleet.mu.Unlock()
		return p.route != nil && p.route.at() == "conv1" && p.route.delivered
	})
	if !e.s.supervising("conv1") {
		t.Fatal("climbed relayChainCard IxPlan did not install active supervisionHold on conv1")
	}

	// Verify card_wake_retry built from this IxPlan relay parses as supervision injected metadata.
	msg := routedCardRelay(ix, cardAgentPlan, now, prompts.RoutedCard{Language: "zh-Hans"})
	if !msg.standalonePermission() || !msg.holdsSupervisionTurn() {
		t.Fatal("cardAgentPlan relayMsg not recognized by standalonePermission / holdsSupervisionTurn")
	}
	retryBody := prompts.RenderCardWakeRetry(prompts.CardWakeRetry{Language: "zh-Hans", Original: msg.Text})
	retryWire := prompts.RelayMessageText(retryBody, msg.source(), "relay-plan-retry")
	if in := prompts.ParseInjected(retryWire); in == nil || in.State != "supervise" || in.Level != "triage" || in.Title != cardAgentPlan {
		t.Fatalf("ParseInjected(card_wake_retry IxPlan) = %+v, want state=supervise title=%q", in, cardAgentPlan)
	}

	raw, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent",
		"summary":    "Reviewed dispatched agent plan silently.",
	})
	if err != nil {
		t.Fatalf("supervision_finish(silent) failed on custody-chain IxPlan card: %v", err)
	}
	if !strings.Contains(raw, `"visibility":"silent"`) {
		t.Fatalf("unexpected receipt: %s", raw)
	}
}

// Interleaved queued defers (A installs, B installs, A defers first with Queued=true, then B defers
// with Queued=true) must keep both A and B in pendingHolds without resurrecting A as a ghost active hold,
// and promoting while A runs must not falsely promote future queued card B.
func TestSupervisionHoldInterleavedQueuedDeferPreservesBothPendingWithoutResurrectingActive(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	ctx := context.Background()
	now := time.Now().UTC()

	msgA := routedCardRelay(askPermission("ix_interleave_a", "agent-a"), cardAgentPermission, now, prompts.RoutedCard{Language: "zh-Hans"})
	msgB := routedCardRelay(askPermission("ix_interleave_b", "agent-b"), cardAgentPermission, now.Add(time.Second), prompts.RoutedCard{Language: "zh-Hans"})
	relayA := relayMsgID("conv1", msgA)
	relayB := relayMsgID("conv1", msgB)

	leaseA, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayA})
	if err != nil {
		t.Fatalf("install leaseA: %v", err)
	}
	leaseB, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayB})
	if err != nil {
		t.Fatalf("install leaseB: %v", err)
	}

	// A returns Queued=true FIRST while B is still active.
	e.s.deferSupervisionHoldLease("conv1", leaseA, true)
	e.s.supervise.mu.Lock()
	holdAfterDeferA := e.s.supervise.holds["conv1"]
	_, hasPendingA := e.s.supervise.pendingHolds["conv1"][relayA]
	e.s.supervise.mu.Unlock()
	if !hasPendingA {
		t.Fatal("A was dropped instead of being recorded in pendingHolds when B was newer active")
	}
	if holdAfterDeferA.At != leaseB.at {
		t.Fatalf("active hold after deferring A = %+v, want B's lease At=%v", holdAfterDeferA, leaseB.at)
	}

	// B returns Queued=true SECOND: active hold must become empty (A must NOT be resurrected) and both A & B stay pending.
	e.s.deferSupervisionHoldLease("conv1", leaseB, true)
	e.s.supervise.mu.Lock()
	activeAfterBoth, stillActive := e.s.supervise.holds["conv1"]
	pendingA, okA := e.s.supervise.pendingHolds["conv1"][relayA]
	pendingB, okB := e.s.supervise.pendingHolds["conv1"][relayB]
	e.s.supervise.mu.Unlock()
	if stillActive && activeAfterBoth.active(time.Now()) {
		t.Fatalf("deferring B resurrected ghost active hold: %+v", activeAfterBoth)
	}
	if !okA || !okB || !pendingA.queued || !pendingB.queued {
		t.Fatalf("expected both A and B queued in pendingHolds: A=(%+v,%v) B=(%+v,%v)", pendingA, okA, pendingB, okB)
	}

	// Turn A starts and calls promoteSupervision (e.g. ask_escalate): ONLY A is promoted; future queued B stays unpromoted.
	landedA := prompts.RelayMessageText(msgA.Text, &proto.MessageSource{Kind: proto.SourceSupervision}, relayA)
	landedB := prompts.RelayMessageText(msgB.Text, &proto.MessageSource{Kind: proto.SourceSupervision}, relayB)
	e.f.setItems(proto.Item{ID: "u_a", Seq: 1, Role: "user", Kind: proto.KindText, Text: landedA})
	if err := e.s.promoteSupervision("conv1"); err != nil {
		t.Fatalf("promoteSupervision on A: %v", err)
	}
	e.s.supervise.mu.Lock()
	promA := e.s.supervise.pendingHolds["conv1"][relayA]
	promB := e.s.supervise.pendingHolds["conv1"][relayB]
	e.s.supervise.mu.Unlock()
	if !promA.hold.Visible {
		t.Fatal("promoteSupervision did not promote currently running queued relay A")
	}
	if promB.hold.Visible {
		t.Fatal("promoteSupervision falsely promoted unrelated future queued relay B")
	}
	// Silent finish on promoted A must be rejected; once A ends and B lands, silent finish on B succeeds.
	if _, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent", "summary": "Should not hide promoted A.",
	}); err == nil {
		t.Fatal("supervision_finish(silent) succeeded on promoted queued relay A")
	}
	e.s.endSupervisionTurn(ctx, "conv1", time.Now().UTC().Add(time.Second), false)
	e.f.setItems(proto.Item{ID: "u_b", Seq: 2, Role: "user", Kind: proto.KindText, Text: landedB})
	raw, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent", "summary": "Queued relay B finished silently.",
	})
	if err != nil {
		t.Fatalf("supervision_finish(silent) failed on queued relay B: %v", err)
	}
	if !strings.Contains(raw, `"visibility":"silent"`) {
		t.Fatalf("unexpected receipt for B: %s", raw)
	}
}

// If a live turn promotes the hold (e.g. ask_escalate / notify_user) while a send RPC is in flight,
// rolling back that RPC on a non-busy error must NEVER delete the Visible=true promotion.
func TestSupervisionHoldRollbackPreservesInFlightPromotion(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	ctx := context.Background()

	lease, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: "relay-prom-err"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.promoteSupervision("conv1"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.rollbackSupervisionHold(ctx, "conv1", lease); err != nil {
		t.Fatal(err)
	}
	e.s.supervise.mu.Lock()
	cur := e.s.supervise.holds["conv1"]
	e.s.supervise.mu.Unlock()
	if !cur.active(time.Now()) || !cur.Visible {
		t.Fatalf("rollback erased in-flight promoted hold: %+v", cur)
	}
	if _, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent", "summary": "Must stay blocked after promotion.",
	}); err == nil {
		t.Fatal("supervision_finish(silent) succeeded after promoted hold rollback")
	}
}

// During toolSupervisionFinish's unlocked transcript read for pending hold recovery, a concurrent
// delivery that installs/promotes a new active hold must never be overwritten or deleted.
func TestSupervisionFinishPendingRecoveryDoesNotOverwriteConcurrentHold(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	settleOriginsBackfill(t, e.s) // its read of untitled lead1 (#25360) comes first; the hook below takes the next one
	ctx := context.Background()
	now := time.Now().UTC()

	msgOld := routedCardRelay(askPermission("ix_old_pend", "agent-old"), cardAgentPermission, now, prompts.RoutedCard{Language: "zh-Hans"})
	relayOld := relayMsgID("conv1", msgOld)
	landedOld := prompts.RelayMessageText(msgOld.Text, &proto.MessageSource{Kind: proto.SourceSupervision}, relayOld)

	leaseOld, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayOld})
	if err != nil {
		t.Fatal(err)
	}
	e.s.deferSupervisionHoldLease("conv1", leaseOld, true)

	// Intercept right after DeviceSessionItems returns landedOld (via fakeHub's unlocked
	// readHooks.after, still inside toolSupervisionFinish's unlocked window) to simulate a
	// concurrent turn taking over the conversation and installing/promoting a new active hold.
	e.f.setItems(proto.Item{ID: "u_old", Seq: 1, Role: "user", Kind: proto.KindText, Text: landedOld})
	var leaseConcurrent supervisionHoldLease
	var injectErr error
	finishRead := itemReads(e.f) + 1
	e.f.readHooks.after = func(read int) {
		if read != finishRead {
			return
		}
		e.f.setItems(proto.Item{ID: "u_concurrent", Seq: 2, Role: "user", Kind: proto.KindText, Text: prompts.MessageSourceText("concurrent supervision turn", &proto.MessageSource{Kind: proto.SourceSupervision})})
		leaseConcurrent, injectErr = e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: "relay-concurrent"})
		if injectErr != nil {
			return
		}
		injectErr = e.s.promoteSupervision("conv1")
	}

	_, finishErr := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent", "summary": "Stale silent finish racing concurrent promoted hold.",
	})
	if injectErr != nil {
		t.Fatalf("inject concurrent promoted hold: %v", injectErr)
	}
	if finishErr == nil {
		t.Fatal("supervision_finish(silent) overwrote concurrent promoted hold installed during transcript read")
	}
	e.s.supervise.mu.Lock()
	cur := e.s.supervise.holds["conv1"]
	e.s.supervise.mu.Unlock()
	if cur.At != leaseConcurrent.at || !cur.Visible {
		t.Fatalf("concurrent hold corrupted after pending recovery race: got %+v, want At=%v Visible=true", cur, leaseConcurrent.at)
	}
}

// When queued relay A is already running in the transcript while a newer dispatch B has
// installed an in-flight active lease (RPC not yet returned), promoteSupervision must
// attribute the promotion to running relay A in pendingHolds rather than in-flight B:
// A's supervision_finish(silent) must be rejected both before and after B defers with
// Queued=true, while B stays unpromoted and can still finish silently on its own turn.
func TestSupervisionPromoteActiveAndPendingCoexistTargetsRunningRelay(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	ctx := context.Background()
	now := time.Now().UTC()

	msgA := routedCardRelay(askPermission("ix_coexist_a", "agent-a"), cardAgentPermission, now, prompts.RoutedCard{Language: "zh-Hans"})
	msgB := routedCardRelay(askPermission("ix_coexist_b", "agent-b"), cardAgentPermission, now.Add(time.Second), prompts.RoutedCard{Language: "zh-Hans"})
	relayA := relayMsgID("conv1", msgA)
	relayB := relayMsgID("conv1", msgB)
	landedA := prompts.RelayMessageText(msgA.Text, &proto.MessageSource{Kind: proto.SourceSupervision}, relayA)
	landedB := prompts.RelayMessageText(msgB.Text, &proto.MessageSource{Kind: proto.SourceSupervision}, relayB)

	// 1. A returned Queued=true earlier and now resides in pendingHolds; A begins executing.
	leaseA, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayA})
	if err != nil {
		t.Fatalf("install leaseA: %v", err)
	}
	e.s.deferSupervisionHoldLease("conv1", leaseA, true)
	e.f.setItems(proto.Item{ID: "u_coexist_a", Seq: 1, Role: "user", Kind: proto.KindText, Text: landedA})

	// 2. While A is running, B installs an in-flight active lease (RPC has not returned yet).
	leaseB, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayB})
	if err != nil {
		t.Fatalf("install leaseB: %v", err)
	}

	// 3. Running A calls notify_user / ask_escalate -> promoteSupervision must promote A, NOT B.
	if err := e.s.promoteSupervision("conv1"); err != nil {
		t.Fatalf("promoteSupervision while B in flight: %v", err)
	}
	e.s.supervise.mu.Lock()
	promA := e.s.supervise.pendingHolds["conv1"][relayA]
	activeB := e.s.supervise.activeHolds["conv1"][leaseB.at]
	e.s.supervise.mu.Unlock()
	if !promA.hold.Visible {
		t.Fatal("promoteSupervision failed to promote running queued relay A while B had an active lease")
	}
	if activeB.Visible {
		t.Fatal("promoteSupervision falsely promoted unrelated in-flight lease B")
	}
	// Even while B is still in flight, A must NOT be allowed to silent-finish.
	if _, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent", "summary": "Must reject promoted A while B is still in flight.",
	}); err == nil {
		t.Fatal("supervision_finish(silent) succeeded for promoted A while B was in flight")
	}

	// 4. B's RPC returns Queued=true and defers into pendingHolds; A remains promoted and B stays unpromoted.
	e.s.deferSupervisionHoldLease("conv1", leaseB, true)
	e.s.supervise.mu.Lock()
	promAAfter := e.s.supervise.pendingHolds["conv1"][relayA]
	pendingB := e.s.supervise.pendingHolds["conv1"][relayB]
	e.s.supervise.mu.Unlock()
	if !promAAfter.hold.Visible {
		t.Fatal("A lost Visible promotion after B deferred")
	}
	if pendingB.hold.Visible {
		t.Fatal("queued future relay B inherited Visible promotion")
	}
	if _, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent", "summary": "Must reject promoted A after B deferred.",
	}); err == nil {
		t.Fatal("supervision_finish(silent) succeeded for promoted A after B deferred")
	}

	// 5. A finishes and B lands in transcript -> B can still finish silently.
	e.s.endSupervisionTurn(ctx, "conv1", time.Now().UTC().Add(time.Second), false)
	e.f.setItems(proto.Item{ID: "u_coexist_b", Seq: 2, Role: "user", Kind: proto.KindText, Text: landedB})
	raw, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent", "summary": "Future queued relay B finished silently.",
	})
	if err != nil {
		t.Fatalf("supervision_finish(silent) failed on unpromoted queued relay B: %v", err)
	}
	if !strings.Contains(raw, `"visibility":"silent"`) {
		t.Fatalf("unexpected receipt for B: %s", raw)
	}
}

// When activeHolds (unpromoted B) and pendingHolds (A) coexist and DeviceSessionItems
// fails/times out (currentSupervisionRelayID returns ""), promotion must fail-visible
// (promoting both A and B) and supervision_finish(silent) must fail-closed whenever any
// coexisting unexpired pending hold is already promoted.
func TestSupervisionCoexistRelayLookupFailureFailsVisibleAndClosed(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	t.Run("promote fails visible on transcript lookup error", func(t *testing.T) {
		e := newRouteEnv(t, nil, true)
		msgA := routedCardRelay(askPermission("ix_failvis_a", "agent-a"), cardAgentPermission, now, prompts.RoutedCard{Language: "zh-Hans"})
		msgB := routedCardRelay(askPermission("ix_failvis_b", "agent-b"), cardAgentPermission, now.Add(time.Second), prompts.RoutedCard{Language: "zh-Hans"})
		relayA := relayMsgID("conv1", msgA)
		relayB := relayMsgID("conv1", msgB)

		leaseA, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayA})
		if err != nil {
			t.Fatalf("install leaseA: %v", err)
		}
		e.s.deferSupervisionHoldLease("conv1", leaseA, true)

		leaseB, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayB})
		if err != nil {
			t.Fatalf("install leaseB: %v", err)
		}

		// Force DeviceSessionItems failure so currentSupervisionRelayID fails.
		e.f.mu.Lock()
		e.f.itemsFail = 1
		e.f.mu.Unlock()

		if err := e.s.promoteSupervision("conv1"); err != nil {
			t.Fatalf("promoteSupervision on lookup error: %v", err)
		}
		e.s.supervise.mu.Lock()
		promA := e.s.supervise.pendingHolds["conv1"][relayA]
		promB := e.s.supervise.activeHolds["conv1"][leaseB.at]
		agg := e.s.supervise.holds["conv1"]
		e.s.supervise.mu.Unlock()
		if !promA.hold.Visible || !promB.Visible || !agg.Visible {
			t.Fatalf("expected conservative fail-visible promotion for both A and B: pendingA=%+v activeB=%+v agg=%+v", promA, promB, agg)
		}
	})

	t.Run("silent finish fails closed when promoted pending A coexists with unpromoted active B on lookup error", func(t *testing.T) {
		e := newRouteEnv(t, nil, true)
		msgA := routedCardRelay(askPermission("ix_failcls_a", "agent-a"), cardAgentPermission, now, prompts.RoutedCard{Language: "zh-Hans"})
		msgB := routedCardRelay(askPermission("ix_failcls_b", "agent-b"), cardAgentPermission, now.Add(time.Second), prompts.RoutedCard{Language: "zh-Hans"})
		relayA := relayMsgID("conv1", msgA)
		relayB := relayMsgID("conv1", msgB)
		landedA := prompts.RelayMessageText(msgA.Text, &proto.MessageSource{Kind: proto.SourceSupervision}, relayA)

		leaseA, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayA})
		if err != nil {
			t.Fatalf("install leaseA: %v", err)
		}
		e.s.deferSupervisionHoldLease("conv1", leaseA, true)
		e.f.setItems(proto.Item{ID: "u_failcls_a", Seq: 1, Role: "user", Kind: proto.KindText, Text: landedA})

		// Promote running queued A first (Visible=true), then install unpromoted in-flight active B.
		if err := e.s.promoteSupervision("conv1"); err != nil {
			t.Fatalf("promoteSupervision A: %v", err)
		}
		leaseB, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayB})
		if err != nil {
			t.Fatalf("install leaseB: %v", err)
		}
		e.s.supervise.mu.Lock()
		if !e.s.supervise.pendingHolds["conv1"][relayA].hold.Visible || e.s.supervise.activeHolds["conv1"][leaseB.at].Visible {
			e.s.supervise.mu.Unlock()
			t.Fatal("precondition failed: want pending A Visible=true and active B Visible=false")
		}
		e.s.supervise.mu.Unlock()

		// Force DeviceSessionItems failure during toolSupervisionFinish(silent).
		e.f.mu.Lock()
		e.f.itemsFail = 1
		e.f.mu.Unlock()

		if _, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
			"visibility": "silent", "summary": "Must fail closed when transcript lookup fails.",
		}); err == nil {
			t.Fatal("supervision_finish(silent) succeeded via unpromoted B while promoted pending A coexisted and transcript lookup failed")
		}
	})
}

// When an owner queues competing input while a routed non-owner card review is running,
// conversation-wide push suppression releases immediately (#22931) while the exact running
// routed card relay can still finish silently until the owner's input enters the transcript.
func TestHandNonOwnerCardQueuedOwnerInputKeepsSilentFinishUntilOwnerTurnLands(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	ctx := context.Background()
	ix := askPermission("ix_nonowner_user_spoke", "standalone-agent")
	ix.ToolInput = json.RawMessage(`{"command":"git status"}`)
	worker := proto.Session{SessionID: ix.SessionID, MachineID: ix.MachineID, Cwd: "/code/work", Status: proto.StatusBlocked}
	e.sessions(ix.MachineID, worker)
	e.f.setSessions(ix.MachineID, worker)

	done := e.raise(ix)
	sentText := e.noticeWith("conv1", "interaction_id="+ix.ID)
	e.f.mu.Lock()
	delete(e.f.sentItems, "conv1")
	e.f.items = []proto.Item{{ID: "u_routed", Seq: 1, Role: "user", Kind: proto.KindText, Text: sentText}}
	e.f.mu.Unlock()

	e.s.UserSpoke(ctx, SessionRef{MachineID: "server", SessionID: "conv1"})
	if e.s.supervising("conv1") {
		t.Fatal("UserSpoke did not release conversation-wide push hold on routed card turn")
	}
	if _, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent", "summary": "Finished routed card silently while owner input waited.",
	}); err != nil {
		t.Fatalf("supervision_finish(silent) failed on running routed card after UserSpoke: %v", err)
	}

	// Once the owner's input lands in the transcript, silent finish must be rejected.
	e.f.setItems(
		proto.Item{ID: "u_routed", Seq: 1, Role: "user", Kind: proto.KindText, Text: sentText},
		proto.Item{ID: "u_owner", Seq: 2, Role: "user", Kind: proto.KindText, Text: "Show my latest status."},
	)
	if _, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent", "summary": "Must not hide owner turn.",
	}); err == nil {
		t.Fatal("supervision_finish(silent) allowed hiding owner turn after routed card")
	}

	allow := true
	if err := e.s.resolve(ix.ID, proto.Resolution{Allow: &allow}); err != nil {
		t.Fatal(err)
	}
	answerOf(t, done)
}

// Blocker 1 regression: rolling back a later failed supervision dispatch B (non-busy error)
// must remove ONLY B's lease and never delete an earlier still-active unpromoted lease A.
func TestSupervisionHoldRollbackPreservesEarlierActiveUnpromotedLease(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	ctx := context.Background()

	// Lease A is active and unpromoted (still executing on conv1).
	leaseA, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: "relay-active-a"})
	if err != nil {
		t.Fatalf("install leaseA: %v", err)
	}

	// Later dispatch B fails definitively with a non-busy error -> sendRelay rolls back B only.
	e.f.answerNode(DeviceAssistantSend, func(string, json.RawMessage) (any, error) {
		return nil, &rpc.Error{Code: "session_not_found", Message: "transient failure on B"}
	})
	if err := e.s.deliverRelay(ctx, "server", "conv1", relayMsg{Tool: superviseTool, Text: "Later dispatch B", At: time.Now().UTC()}); err == nil {
		t.Fatal("expected dispatch B to fail")
	}

	e.s.supervise.mu.Lock()
	leases := e.s.supervise.activeHolds["conv1"]
	_, hasA := leases[leaseA.at]
	leaseCount := len(leases)
	e.s.supervise.mu.Unlock()
	if !hasA || leaseCount != 1 {
		t.Fatalf("activeHolds after rolling back B = %+v (len=%d), want only leaseA at %v", leases, leaseCount, leaseA.at)
	}
	if !e.s.supervising("conv1") {
		t.Fatal("rolling back failed dispatch B lost push suppression for active lease A")
	}
	raw, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent",
		"summary":    "Earlier active lease A still eligible for silent finish.",
	})
	if err != nil || !strings.Contains(raw, `"visibility":"silent"`) {
		t.Fatalf("supervision_finish(silent) for active lease A = (%q, %v), want silent success", raw, err)
	}
}

// Blocker 2 regression: when active and pending holds coexist (even when BOTH are unpromoted),
// supervision_finish(silent) must fail closed on RPC error, partial transcript page, empty relay ID,
// or mismatched relay ID — never falling back to the aggregate active hold.
func TestSupervisionFinishCoexistFailClosedOnUncertainOrMismatchedTranscript(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	for _, tc := range []string{"rpc_error", "partial_page", "empty_id", "mismatched_relay_id"} {
		t.Run(tc, func(t *testing.T) {
			e := newRouteEnv(t, nil, true)
			msgA := routedCardRelay(askPermission("ix_fc_a_"+tc, "agent-a"), cardAgentPermission, now, prompts.RoutedCard{Language: "zh-Hans"})
			msgB := routedCardRelay(askPermission("ix_fc_b_"+tc, "agent-b"), cardAgentPermission, now.Add(time.Second), prompts.RoutedCard{Language: "zh-Hans"})
			relayA := relayMsgID("conv1", msgA)
			relayB := relayMsgID("conv1", msgB)
			landedA := prompts.RelayMessageText(msgA.Text, &proto.MessageSource{Kind: proto.SourceSupervision}, relayA)

			// Both pending A and active B are UNPROMOTED (Visible=false).
			leaseA, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayA})
			if err != nil {
				t.Fatalf("install leaseA: %v", err)
			}
			e.s.deferSupervisionHoldLease("conv1", leaseA, true)
			if _, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayB}); err != nil {
				t.Fatalf("install leaseB: %v", err)
			}

			switch tc {
			case "rpc_error":
				e.f.mu.Lock()
				e.f.itemsFail = 1
				e.f.mu.Unlock()
			case "partial_page":
				e.f.answerNode(DeviceSessionItems, func(string, json.RawMessage) (any, error) {
					return map[string]any{
						"items":   []proto.Item{{ID: "u_p", Seq: 1, Role: "user", Kind: proto.KindText, Text: landedA}},
						"partial": true,
					}, nil
				})
			case "empty_id":
				e.f.setItems(proto.Item{ID: "u_owner", Seq: 1, Role: "user", Kind: proto.KindText, Text: "Owner spoke in the meantime."})
			case "mismatched_relay_id":
				other := prompts.RelayMessageText(msgA.Text, &proto.MessageSource{Kind: proto.SourceSupervision}, "relay-unrelated-9999")
				e.f.setItems(proto.Item{ID: "u_other", Seq: 1, Role: "user", Kind: proto.KindText, Text: other})
			}

			if raw, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
				"visibility": "silent",
				"summary":    "Must fail closed when transcript identity cannot be verified.",
			}); err == nil {
				t.Fatalf("%s: supervision_finish(silent) succeeded via fallback aggregate hold: %s", tc, raw)
			}
		})
	}
}

// Blocker 3 regression: when lease A has PushReleased=true (owner UserSpoke) and a concurrent
// un-released lease B is installed before owner input lands (no pending holds, so aggregate
// b.holds[key].PushReleased is false), toolSupervisionFinish must still inspect the live
// transcript and reject silent finish once the owner's input lands.
func TestSupervisionFinishMultiLeasePartialPushReleasedChecksTranscript(t *testing.T) {
	e := newRouteEnv(t, nil, true)
	ctx := context.Background()
	now := time.Now().UTC()

	msgA := routedCardRelay(askPermission("ix_pr_a", "agent-a"), cardAgentPermission, now, prompts.RoutedCard{Language: "zh-Hans"})
	msgB := routedCardRelay(askPermission("ix_pr_b", "agent-b"), cardAgentPermission, now.Add(time.Second), prompts.RoutedCard{Language: "zh-Hans"})
	relayA := relayMsgID("conv1", msgA)
	relayB := relayMsgID("conv1", msgB)
	landedA := prompts.RelayMessageText(msgA.Text, &proto.MessageSource{Kind: proto.SourceSupervision}, relayA)

	// 1. Lease A starts, then owner speaks -> A.PushReleased becomes true.
	if _, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayA}); err != nil {
		t.Fatalf("install leaseA: %v", err)
	}
	e.s.UserSpoke(ctx, SessionRef{MachineID: "server", SessionID: "conv1"})

	// 2. Before owner input lands, concurrent un-released lease B is installed (no pendingHolds).
	if _, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayB}); err != nil {
		t.Fatalf("install leaseB: %v", err)
	}
	e.s.supervise.mu.Lock()
	agg := e.s.supervise.holds["conv1"]
	e.s.supervise.mu.Unlock()
	if agg.PushReleased {
		t.Fatalf("precondition failed: expected aggregate PushReleased=false while un-released B is active, got %+v", agg)
	}

	// 3. While transcript still shows relayA, silent finish for relayA is permitted.
	e.f.setItems(proto.Item{ID: "u_a", Seq: 1, Role: "user", Kind: proto.KindText, Text: landedA})
	if raw, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent",
		"summary":    "Relay A finished before owner input landed.",
	}); err != nil || !strings.Contains(raw, `"visibility":"silent"`) {
		t.Fatalf("supervision_finish(silent) on live relayA = (%q, %v), want silent success", raw, err)
	}

	// 4. Once owner input lands in the transcript, silent finish MUST be rejected despite aggregate PushReleased=false.
	e.f.setItems(
		proto.Item{ID: "u_a", Seq: 1, Role: "user", Kind: proto.KindText, Text: landedA},
		proto.Item{ID: "u_owner", Seq: 2, Role: "user", Kind: proto.KindText, Text: "Owner follow-up message."},
	)
	if raw, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
		"visibility": "silent",
		"summary":    "Must not hide owner turn via aggregate PushReleased=false.",
	}); err == nil {
		t.Fatalf("supervision_finish(silent) hid owner turn because aggregate PushReleased was false: %s", raw)
	}
}

// Blocker 4 regression: deferSupervisionHoldLease must never resurrect a lease already cleared
// from activeHolds (e.g. by clearSupervisionHold while dispatch was in flight), and when deferring
// a live lease it must preserve concurrent Visible=true and PushReleased=true transitions.
func TestSupervisionHoldDeferNeverResurrectsClearedLeaseAndPreservesLiveState(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	t.Run("cleared before late queued defer", func(t *testing.T) {
		e := newRouteEnv(t, nil, true)
		msg := routedCardRelay(askPermission("ix_clear_defer", "agent-c"), cardAgentPermission, now, prompts.RoutedCard{Language: "zh-Hans"})
		relayID := relayMsgID("conv1", msg)
		lease, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayID})
		if err != nil {
			t.Fatalf("install lease: %v", err)
		}
		if _, err := e.s.clearSupervisionHold(ctx, "conv1", time.Now().UTC().Add(time.Second)); err != nil {
			t.Fatalf("clearSupervisionHold: %v", err)
		}
		// Late Queued=true response arrives after lease was already cleared -> must NOT resurrect pendingHolds.
		e.s.deferSupervisionHoldLease("conv1", lease, true)
		e.s.supervise.mu.Lock()
		_, resurrected := e.s.supervise.pendingHolds["conv1"][relayID]
		e.s.supervise.mu.Unlock()
		if resurrected {
			t.Fatal("late deferSupervisionHoldLease resurrected a cleared lease into pendingHolds")
		}
	})

	t.Run("live promote and release preserved across queued defer", func(t *testing.T) {
		e := newRouteEnv(t, nil, true)
		msg := routedCardRelay(askPermission("ix_live_defer", "agent-d"), cardAgentPermission, now, prompts.RoutedCard{Language: "zh-Hans"})
		relayID := relayMsgID("conv1", msg)
		landed := prompts.RelayMessageText(msg.Text, &proto.MessageSource{Kind: proto.SourceSupervision}, relayID)

		lease, err := e.s.holdPushesForLease(ctx, "conv1", supervisionHold{Machine: "server", RelayID: relayID})
		if err != nil {
			t.Fatalf("install lease: %v", err)
		}
		if err := e.s.promoteSupervision("conv1"); err != nil {
			t.Fatalf("promoteSupervision: %v", err)
		}
		if err := e.s.releasePushes(ctx, "conv1"); err != nil {
			t.Fatalf("releasePushes: %v", err)
		}
		e.s.deferSupervisionHoldLease("conv1", lease, true)

		e.s.supervise.mu.Lock()
		pending, ok := e.s.supervise.pendingHolds["conv1"][relayID]
		e.s.supervise.mu.Unlock()
		if !ok || !pending.hold.Visible || !pending.hold.PushReleased {
			t.Fatalf("deferred pending hold = (%+v, ok=%v), want Visible=true PushReleased=true", pending, ok)
		}
		e.f.setItems(proto.Item{ID: "u_live", Seq: 1, Role: "user", Kind: proto.KindText, Text: landed})
		if raw, err := runJSON(t, e.s, "conv1", "supervision_finish", map[string]any{
			"visibility": "silent",
			"summary":    "Must reject silent finish after concurrent promote before defer.",
		}); err == nil {
			t.Fatalf("supervision_finish(silent) succeeded after promoted lease was deferred: %s", raw)
		}
		if e.s.supervising("conv1") {
			t.Fatal("deferred PushReleased lease re-enabled conversation-wide push hold")
		}
	})
}

// Space-chain ask_escalate without why_owner routes through climbTaskAsks, keeping the escalation
// internal to the custody chain without promoting the supervision hold or preventing silent folding;
// escalating with why_owner hands the card to the owner, promotes the hold, and stays user-visible.
func TestSpaceChainTaskAskEscalateStaysInternalAndFoldable(t *testing.T) {
	t.Run("internal_space_chain_climb_stays_silent", func(t *testing.T) {
		s := custodyWorld(t)
		ix := chainPermission("ix_space_climb", "by-writing")
		p := pendingCard(s, ix)
		if !s.routeAsk(ix) {
			t.Fatal("task card was not routed to space supervisor")
		}
		if _, err := s.holdPushesForLease(t.Context(), "writing", supervisionHold{Machine: "server", RelayID: "relay-space-climb"}); err != nil {
			t.Fatalf("install supervision hold: %v", err)
		}

		escOut, err := runJSON(t, s, "writing", "ask_escalate", map[string]any{"prior_decision": "none in fixture", "new_context": "new fixture context", "recommend": "proceed",
			"todo_id": "todo_w",
			"reason":  "Needs space lead input before allowing.",
		})
		if err != nil {
			t.Fatalf("space-chain ask_escalate failed: %v", err)
		}
		var escDoc struct {
			Background bool   `json:"background"`
			Message    string `json:"message"`
		}
		if err := json.Unmarshal([]byte(escOut), &escDoc); err != nil || !escDoc.Background || !strings.Contains(escDoc.Message, "the owner is not asked") {
			t.Fatalf("space-chain ask_escalate output = %q, want structured background climb result", escOut)
		}
		if at, _, _, told, _ := chainState(s, p); at != "lead" || told {
			t.Fatalf("card state after space-chain climb: at=%q told=%v, want at=lead told=false", at, told)
		}

		finishOut, err := runJSON(t, s, "writing", "supervision_finish", map[string]any{
			"visibility": "silent",
			"summary":    "Climbed card up to space lead.",
		})
		if err != nil {
			t.Fatalf("supervision_finish(silent) rejected after internal space-chain climb: %v", err)
		}

		input := proto.Item{
			ID: "u1", Seq: 1, Role: "user", Kind: proto.KindText,
			Text: prompts.RelayMessageText("Supervise task todo_w", &proto.MessageSource{Kind: proto.SourceSupervision}, "relay-space-climb"),
		}
		round := []proto.Item{
			input,
			{ID: "tu_esc", Seq: 2, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "esc", ToolName: "mcp__persona__ask_escalate"},
			{ID: "tr_esc", Seq: 3, Role: "user", Kind: proto.KindToolResult, ToolUseID: "esc", Text: escOut},
			{ID: "tu_fin", Seq: 4, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "fin", ToolName: "mcp__persona__supervision_finish"},
			{ID: "tr_fin", Seq: 5, Role: "user", Kind: proto.KindToolResult, ToolUseID: "fin", Text: finishOut},
		}
		if transcript.HasUserVisibleAction(round) {
			t.Fatalf("HasUserVisibleAction = true for internal space-chain climb, want false (escOut=%q)", escOut)
		}
		if !transcript.CompletedSilentSupervisionRound(round) {
			t.Fatalf("CompletedSilentSupervisionRound = false for internal space-chain climb, want true (escOut=%q)", escOut)
		}
	})

	t.Run("owner_escalation_with_why_owner_stays_visible", func(t *testing.T) {
		s := custodyWorld(t)
		ctx := context.Background()
		ix := chainPermission("ix_space_owner", "by-writing")
		p := pendingCard(s, ix)
		if !s.routeAsk(ix) {
			t.Fatal("task card was not routed to space supervisor")
		}
		if _, err := s.holdPushesForLease(ctx, "writing", supervisionHold{Machine: "server", RelayID: "relay-space-owner"}); err != nil {
			t.Fatalf("install supervision hold: %v", err)
		}

		escOut, err := runJSON(t, s, "writing", "ask_escalate", map[string]any{"prior_decision": "none in fixture", "new_context": "new fixture context",
			"todo_id":   "todo_w",
			"why_owner": "only_owner_knows",
			"reason":    "Requires owner choice.",
			"recommend": "Approve.",
		})
		if err != nil {
			t.Fatalf("owner ask_escalate failed: %v", err)
		}
		if _, _, _, told, _ := chainState(s, p); !told {
			t.Fatal("owner ask_escalate did not hand card to owner")
		}
		if _, err := runJSON(t, s, "writing", "supervision_finish", map[string]any{
			"visibility": "silent",
			"summary":    "Should not silence owner escalation.",
		}); err == nil {
			t.Fatal("supervision_finish(silent) succeeded after owner ask_escalate")
		}
		if _, err := runJSON(t, s, "writing", "supervision_finish", map[string]any{
			"visibility": "user",
			"summary":    "Escalated to owner.",
		}); err != nil {
			t.Fatalf("supervision_finish(user) failed after owner ask_escalate: %v", err)
		}

		input := proto.Item{
			ID: "u1", Seq: 1, Role: "user", Kind: proto.KindText,
			Text: prompts.RelayMessageText("Supervise task todo_w", &proto.MessageSource{Kind: proto.SourceSupervision}, "relay-space-owner"),
		}
		round := []proto.Item{
			input,
			{ID: "tu_esc", Seq: 2, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "esc", ToolName: "mcp__persona__ask_escalate"},
			{ID: "tr_esc", Seq: 3, Role: "user", Kind: proto.KindToolResult, ToolUseID: "esc", Text: escOut},
			{ID: "tu_fin", Seq: 4, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "fin", ToolName: "mcp__persona__supervision_finish"},
			{ID: "tr_fin", Seq: 5, Role: "user", Kind: proto.KindToolResult, ToolUseID: "fin", Text: `{"visibility":"silent","summary":"ignored"}`},
		}
		if !transcript.HasUserVisibleAction(round) {
			t.Fatalf("HasUserVisibleAction = false for owner ask_escalate, want true (escOut=%q)", escOut)
		}
		if transcript.CompletedSilentSupervisionRound(round) {
			t.Fatalf("CompletedSilentSupervisionRound = true for owner ask_escalate, want false (escOut=%q)", escOut)
		}
	})
}
