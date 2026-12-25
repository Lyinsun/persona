package orcart_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/orcart"
	"github.com/nwverse/persona/server/internal/orcart/orcarttest"
)

func TestCreateTerminal(t *testing.T) {
	fake := orcarttest.New(t)
	c := &orcart.Client{MetaPath: fake.MetaPath}

	created, err := c.CreateTerminal(context.Background(), "id:wt-1", "my-tab", "mut-1", "")
	if err != nil {
		t.Fatalf("CreateTerminal failed: %v", err)
	}
	if created.Handle == "" {
		t.Errorf("expected non-empty handle, got empty")
	}
	if created.WorktreeID != "wt-1" {
		t.Errorf("expected WorktreeID wt-1, got %s", created.WorktreeID)
	}
	if created.Title != "my-tab" {
		t.Errorf("expected Title my-tab, got %s", created.Title)
	}
	if !created.IsLocal() {
		t.Errorf("expected terminal to be local")
	}
	// The user's default shell: no shell in the request, which an Orca without shell selection would ignore anyway.
	if _, ok := fake.Params("terminal.create")[0]["shell"]; ok {
		t.Errorf("asked for a shell nobody chose: %v", fake.Params("terminal.create")[0])
	}
	if _, err := c.CreateTerminal(context.Background(), "id:wt-1", "bash-tab", "mut-2", orcart.GitBash); err != nil {
		t.Fatalf("CreateTerminal with a shell failed: %v", err)
	}
	if got := fake.Params("terminal.create")[1]["shell"]; got != "git-bash" {
		t.Errorf("shell = %v, want git-bash", got)
	}
}

func TestCreateTerminalBeyondDefaultListLimit(t *testing.T) {
	fake := orcarttest.New(t)
	existing := make([]map[string]any, 200)
	for i := range existing {
		handle := fmt.Sprintf("term_old_%d", i)
		existing[i] = orcarttest.Terminal(handle, fmt.Sprintf("tab_old_%d", i), "leaf", "wt-1", "/tmp/p", "", "shell", "")
	}
	fake.SetTerminals(existing...)
	c := &orcart.Client{MetaPath: fake.MetaPath}

	created, err := c.CreateTerminal(context.Background(), "id:wt-1", "new", "mut-201", "")
	if err != nil {
		t.Fatalf("the new terminal is the 201st entry and must still be resolved: %v", err)
	}
	if created.Handle == "" || created.IncarnationID == "" || created.TabID == "" {
		t.Fatalf("created terminal was not resolved from the list: %+v", created)
	}
	if params := fake.Params("terminal.list"); len(params) == 0 || params[0]["limit"] == nil {
		t.Fatalf("terminal.list did not ask for a larger limit: %v", params)
	}
	list, err := c.Terminals(context.Background(), false)
	if err != nil || list.TotalCount != 201 || len(list.Terminals) != 201 || list.Truncated {
		t.Fatalf("list = %+v, %v; want all 201 entries and totalCount 201", list, err)
	}
}

func createdTestTerminal() map[string]any {
	return orcarttest.Terminal("term_fake_1", "tab_1", "leaf_1", "wt-1", "/tmp/p", "", "new", "")
}

func completeTerminalList(terms ...map[string]any) map[string]any {
	rows := make([]any, len(terms))
	for i, term := range terms {
		rows[i] = term
	}
	return map[string]any{"terminals": rows, "totalCount": len(rows), "truncated": false}
}

func assertCreatedClose(t *testing.T, f *orcarttest.Fake, want int) {
	t.Helper()
	calls := f.Params("terminal.close")
	if len(calls) != want {
		t.Fatalf("terminal.close calls = %v, want %d", calls, want)
	}
	for _, call := range calls {
		if call["terminal"] != "term_fake_1" || call["expectedIncarnationId"] != "inc_1" {
			t.Fatalf("close was not fenced by the create receipt: %+v", call)
		}
	}
}

// A create that fails before any command was sent cleans up its own empty terminal for every failure shape:
// the list could not be read, the handle is absent from a complete list, or Orca made it an orphan.
func TestCreateTerminalFailureClosesItsEmptyTab(t *testing.T) {
	cases := []struct {
		name    string
		list    func() any
		wantErr string
	}{
		{"list read failed", func() any { return orcarttest.Fail{Code: "unavailable"} }, "could not resolve its identity"},
		{"absent from a complete list", func() any { return completeTerminalList() }, "absent from terminal.list"},
		{"orphaned", func() any {
			term := createdTestTerminal()
			term["incarnationId"] = "inc_1"
			term["orphaned"] = true
			term["tabId"], term["leafId"] = "", ""
			return completeTerminalList(term)
		}, "did not register its tab"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := orcarttest.New(t)
			f.Handle("terminal.list", func(map[string]any) any { return tc.list() })
			c := &orcart.Client{MetaPath: f.MetaPath}
			_, err := c.CreateTerminal(context.Background(), "id:wt-1", "new", "mut-1", "")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
			assertCreatedClose(t, f, 1)
		})
	}
}

// A truncated list does not prove absence. An older Orca that ignores handles keeps answering incompletely, so the
// error says absence is unconfirmed (not "does not exist") and the empty terminal is still cleaned up.
func TestCreateTerminalTruncatedListDoesNotClaimAbsent(t *testing.T) {
	f := orcarttest.New(t)
	f.Handle("terminal.list", func(map[string]any) any {
		return map[string]any{"terminals": []any{}, "totalCount": 201, "truncated": true}
	})
	c := &orcart.Client{MetaPath: f.MetaPath}
	_, err := c.CreateTerminal(context.Background(), "id:wt-1", "new", "mut-1", "")
	if err == nil || !strings.Contains(err.Error(), "list is incomplete") || strings.Contains(err.Error(), "absent from terminal.list") {
		t.Fatalf("error = %v, want an unconfirmed-absence error", err)
	}
	assertCreatedClose(t, f, 1)
}

// A listed terminal whose identity contradicts the receipt may already belong to someone else: leave it open.
func TestCreateTerminalIdentityChangedIsNotClosed(t *testing.T) {
	f := orcarttest.New(t)
	term := createdTestTerminal()
	term["incarnationId"] = "inc_other"
	f.Handle("terminal.list", func(map[string]any) any { return completeTerminalList(term) })
	c := &orcart.Client{MetaPath: f.MetaPath}
	_, err := c.CreateTerminal(context.Background(), "id:wt-1", "new", "mut-1", "")
	if err == nil || !strings.Contains(err.Error(), "identity changed") {
		t.Fatalf("error = %v, want identity changed", err)
	}
	assertCreatedClose(t, f, 0)
}

// WithCommand put a command into the new shell as part of create, so it is not an empty tab and stays open.
func TestCreateTerminalWithCommandIsNotClosed(t *testing.T) {
	f := orcarttest.New(t)
	f.Handle("terminal.list", func(map[string]any) any { return completeTerminalList() })
	c := &orcart.Client{MetaPath: f.MetaPath}
	_, err := c.CreateTerminal(context.Background(), "id:wt-1", "new", "mut-1", "", orcart.WithCommand("cd /tmp"))
	if err == nil {
		t.Fatal("expected the unresolved create to fail")
	}
	assertCreatedClose(t, f, 0)
}

// Without a handle in the create receipt there is nothing proven to be ours to close.
func TestCreateTerminalWithoutReceiptHandleClosesNothing(t *testing.T) {
	f := orcarttest.New(t)
	f.Handle("terminal.create", func(map[string]any) any {
		return map[string]any{"terminal": map[string]any{}}
	})
	c := &orcart.Client{MetaPath: f.MetaPath}
	if _, err := c.CreateTerminal(context.Background(), "id:wt-1", "new", "mut-1", ""); err == nil {
		t.Fatal("expected a create without a handle to fail")
	}
	assertCreatedClose(t, f, 0)
}

// A failed cleanup does not replace the original failure; it says the tab remains.
func TestCreateTerminalCleanupFailureIsReported(t *testing.T) {
	f := orcarttest.New(t)
	f.Handle("terminal.list", func(map[string]any) any { return completeTerminalList() })
	f.Handle("terminal.close", func(map[string]any) any { return orcarttest.Fail{Code: "unavailable"} })
	c := &orcart.Client{MetaPath: f.MetaPath}
	_, err := c.CreateTerminal(context.Background(), "id:wt-1", "new", "mut-1", "")
	if err == nil || !strings.Contains(err.Error(), "absent from terminal.list") || !strings.Contains(err.Error(), "still there") {
		t.Fatalf("error = %v, want the original failure plus the open-tab note", err)
	}
	assertCreatedClose(t, f, 1)
}

func TestSplitBeyondTruncatedListResolvesExactHandle(t *testing.T) {
	f := orcarttest.New(t)
	parent := orcarttest.Terminal("term_parent", "tab_1", "leaf_1", "wt-1", "/tmp/p", "", "shell", "")
	f.SetTerminals(parent)
	split := orcarttest.Terminal("term_split_1", "tab_1", "leaf_split_1", "wt-1", "/tmp/p", "", "", "")
	f.Handle("terminal.list", func(p map[string]any) any {
		if handles, ok := p["handles"].([]any); ok && len(handles) == 1 && handles[0] == "term_split_1" {
			return completeTerminalList(split)
		}
		return map[string]any{"terminals": []any{}, "totalCount": 201, "truncated": true}
	})
	c := &orcart.Client{MetaPath: f.MetaPath}
	got, err := c.Split(context.Background(), orcart.Target{Handle: "term_parent", Incarnation: "inc-term_parent"}, orcart.SplitDown, "")
	if err != nil || got.Handle != "term_split_1" || got.LeafID != "leaf_split_1" {
		t.Fatalf("split = %+v, %v; want the exact-handle result", got, err)
	}
}

func TestRenameAndPaneTitle(t *testing.T) {
	fake := orcarttest.New(t)
	c := &orcart.Client{MetaPath: fake.MetaPath}

	created, err := c.CreateTerminal(context.Background(), "id:wt-1", "old-name", "mut-1", "")
	if err != nil {
		t.Fatalf("CreateTerminal failed: %v", err)
	}

	target := created.Target()
	if err := c.RenameTerminal(context.Background(), target, "new-tab-name"); err != nil {
		t.Fatalf("RenameTerminal failed: %v", err)
	}

	if err := c.SetPaneTitle(context.Background(), target, "pane-name"); err != nil {
		t.Fatalf("SetPaneTitle failed: %v", err)
	}
}

// CreateTerminal sends env as terminal.create's env object and a command with shell-ready delivery; an Orca whose schema
// refuses env (invalid_argument, nothing made) is asked once more without it, with the same mutation id, and opens one
// terminal.
func TestCreateTerminalEnvAndCommand(t *testing.T) {
	fake := orcarttest.New(t)
	c := &orcart.Client{MetaPath: fake.MetaPath}
	ctx := context.Background()
	if _, err := c.CreateTerminal(ctx, "id:wt-1", "t", "mut-1", "", orcart.WithEnv(map[string]string{"PERSONA_AGENT": "1"}),
		orcart.WithCommand("cd /tmp/x")); err != nil {
		t.Fatal(err)
	}
	p := fake.Params("terminal.create")[0]
	if env, _ := p["env"].(map[string]any); env["PERSONA_AGENT"] != "1" || len(env) != 1 {
		t.Errorf("env = %v", p["env"])
	}
	if p["command"] != "cd /tmp/x" || p["startupCommandDelivery"] != "shell-ready" {
		t.Errorf("command %v, delivery %v", p["command"], p["startupCommandDelivery"])
	}

	fake.Reset()
	if _, err := c.CreateTerminal(ctx, "id:wt-1", "t", "mut-2", ""); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"env", "command", "startupCommandDelivery"} {
		if _, ok := fake.Params("terminal.create")[0][k]; ok {
			t.Errorf("%s sent though not asked for: %v", k, fake.Params("terminal.create")[0])
		}
	}

	fake.Reset()
	fake.Unknown("terminal.create", "env")
	created, err := c.CreateTerminal(ctx, "id:wt-1", "t", "mut-3", "", orcart.WithEnv(map[string]string{"PERSONA_AGENT": "1"}))
	if err != nil {
		t.Fatal(err)
	}
	creates := fake.Params("terminal.create")
	if len(creates) != 2 || creates[0]["env"] == nil || creates[1]["env"] != nil || creates[1]["clientMutationId"] != "mut-3" {
		t.Fatalf("terminal.create %v", fake.Trace("terminal.create"))
	}
	l, err := c.Terminals(ctx, false)
	if err != nil || created.Handle == "" || len(l.Terminals) != 3 { // mut-1's, mut-2's and this one
		t.Errorf("created %+v; terminals %v, %v", created, l, err)
	}

	// Any other refusal is not retried without env.
	fake.Reset()
	fake.Unknown("terminal.create")
	fake.Handle("terminal.create", func(map[string]any) any { return orcarttest.Fail{Code: "runtime_error"} })
	if _, err := c.CreateTerminal(ctx, "id:wt-1", "t", "mut-4", "", orcart.WithEnv(map[string]string{"PERSONA_AGENT": "1"})); err == nil ||
		fake.Count("terminal.create") != 1 {
		t.Errorf("err %v after %d creates", err, fake.Count("terminal.create"))
	}
}
