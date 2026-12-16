package larkxdm

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func basePhase1Turn() assistantwire.LarkxDMGuestTurn {
	return assistantwire.LarkxDMGuestTurn{
		RequestID: "om_p1", ChatID: "oc_p1", SenderID: "u_p1",
		Question: "首页数据到哪天？", Mode: "auto", Review: "rules",
		MaxAnswer: 1000, ExpiresAt: time.Now().Add(time.Hour),
	}
}

func TestStartVisitorRulesOverrideOwnerNote(t *testing.T) {
	s, h, _ := newTestService("auto")
	delete(s.book.records, "u_guest/oc_dm")
	turn := basePhase1Turn()
	turn.OwnerNote = "GLOBAL OWNER NOTE"
	turn.VisitorRules = "VISITOR SPECIFIC RULE"
	if err := s.Start(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	if len(h.starts) != 1 {
		t.Fatalf("starts = %d", len(h.starts))
	}
	prompt := h.starts[0]
	if !strings.Contains(prompt, "VISITOR SPECIFIC RULE") {
		t.Fatalf("visitor rule missing from prompt:\n%s", prompt)
	}
	if strings.Contains(prompt, "GLOBAL OWNER NOTE") {
		t.Fatalf("global note must be replaced by the visitor rule:\n%s", prompt)
	}
}

func TestStartFallsBackToGlobalOwnerNote(t *testing.T) {
	s, h, _ := newTestService("auto")
	delete(s.book.records, "u_guest/oc_dm")
	turn := basePhase1Turn()
	turn.OwnerNote = "GLOBAL OWNER NOTE"
	if err := s.Start(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.starts[0], "GLOBAL OWNER NOTE") {
		t.Fatalf("global owner note missing when no visitor rule:\n%s", h.starts[0])
	}
}

func TestStartReadOnlyTierRequestsCuratedTools(t *testing.T) {
	s, h, _ := newTestService("auto")
	delete(s.book.records, "u_guest/oc_dm")
	turn := basePhase1Turn()
	turn.ReadOnlyTools = true
	if err := s.Start(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	if len(h.researchTools) != 1 {
		t.Fatalf("research starts = %d, want 1", len(h.researchTools))
	}
	tools := h.researchTools[0]
	for _, want := range append([]string{ReplyTool}, ReadOnlyToolNames...) {
		if !contains(tools, want) {
			t.Fatalf("allowlist missing %s in %v", want, tools)
		}
	}
	for _, forbidden := range []string{"kb_update", "todo_create", "message_send", "Bash", "agent_send"} {
		if contains(tools, forbidden) {
			t.Fatalf("forbidden tool %s in allowlist %v", forbidden, tools)
		}
	}
	if !strings.Contains(h.starts[0], "Standard read-only tools and evidence discipline") {
		t.Fatalf("read-only prompt section missing:\n%s", h.starts[0])
	}
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
