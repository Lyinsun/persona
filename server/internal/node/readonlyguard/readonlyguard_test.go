package readonlyguard

import (
	"encoding/json"
	"testing"
)

func TestShouldDenyMatrix(t *testing.T) {
	check := func(tool, command string, want bool) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"command": command})
		if got := ShouldDeny(tool, raw, "/work/repo"); got != want {
			t.Fatalf("ShouldDeny(%q, %q) = %v, want %v", tool, command, got, want)
		}
	}
	check("Bash", "echo x > /work/repo/out.txt", true)
	check("Bash", "cat input.txt >> /work/repo/out.txt", true)
	check("Bash", "git status", false)
	for _, cmd := range []string{"python --help", "git --version", "git --help", "git version", "rg --help", "grep --version", "find . -type f -print", "git status --short", "git status 2>&1", "ls >/dev/null", `personad tool report_to_supervisor '{"kind":"done","text":"Audit complete"}'`, `personad tool a2a_report '{"text":"summary"}'`} {
		check("Bash", cmd, false)
	}
	for _, cmd := range []string{
		"ls > out", "cat < input", "ls 2>out", "touch out", "sed -i s/a/b/ input", "ls | tee out",
		`python -c 'open("out","w").write("x")'`, "git checkout main", "git --version && touch out", "git --help checkout",
		"git diff --output=out", "python help run", "find . -delete", "find . -exec touch out ';'", "find . -fprint out",
		"find . -ok touch out ';'", "find . -fls out", "find -L .", "rg --pre tool pattern .", "grep x $(touch out)",
		`personad tool task_plan '{"tasks":[]}'`, `personad tool --cli telegram send hi`,
	} {
		check("Bash", cmd, true)
	}
	check("Write", "", true)
	check("Edit", "", true)
	check("MultiEdit", "", true)
	check("NotebookEdit", "", true)
	check("PowerShell", "Get-ChildItem", true)
	check("ExitPlanMode", "", true)
	check("Read", "", false)
}

func TestCapabilityPlanThenIsANodePermissionMode(t *testing.T) {
	allowed := []string{"default", "acceptEdits", "plan", "auto", "bypassPermissions"}
	for _, mode := range []string{"default", "acceptEdits", "auto"} {
		if got := PlanThenOf("plan", mode, allowed); got != mode {
			t.Fatalf("PlanThenOf(plan,%q) = %q", mode, got)
		}
	}
	if got := PlanThenOf("plan", "workspace", allowed); got != "" {
		t.Fatalf("workspace ladder word must not become a node mode: %q", got)
	}
	if got := PlanThenFlags("plan", "bypassPermissions", allowed); got != " --allow-dangerously-skip-permissions" {
		t.Fatalf("PlanThenFlags(plan, bypassPermissions) = %q", got)
	}
}

func TestWorkspaceWriteMode(t *testing.T) {
	cwd := t.TempDir()
	for mode, want := range map[string]bool{"": false, "plan": false, "readonly": false, "acceptEdits": true, "default": true} {
		if WorkspaceWrite(mode, "Edit", json.RawMessage(`{"file_path":"note"}`), cwd) != want {
			t.Errorf("unexpected edit decision for %q", mode)
		}
	}
}

func TestLoopPaths(t *testing.T) {
	cwd := t.TempDir()
	if !LoopPaths("Bash", json.RawMessage(`{"command":"for f in a b; do cat $f; done"}`), cwd) || LoopPaths("Bash", json.RawMessage(`{"command":"for f in a; do cat $f > out; done"}`), cwd) {
		t.Fatal("unexpected loop path proof")
	}
}

func TestLoopWithLeadingCommentAndTab(t *testing.T) {
	if !LoopPaths("Bash", json.RawMessage(`{"command":"# inspect\nfor\tf in a b; do head -n 2 $f; done"}`), t.TempDir()) {
		t.Fatal("fixed loop not recognized")
	}
}
