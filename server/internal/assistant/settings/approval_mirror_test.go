package settings

import (
	"slices"
	"testing"
)

func TestApprovalMirrorExcludeInternalPreset(t *testing.T) {
	all := DefaultApprovalMirrorTools()
	ext := ExternalOnlyApprovalMirrorTools()
	if len(ext) == 0 || len(ext) >= len(all) {
		t.Fatalf("expected external-only preset to be a non-empty strict subset of default: ext=%d all=%d", len(ext), len(all))
	}
	internal := []string{
		"schedule_routine", "schedule_followup", "todo_complete", "todo_create", "todo_update",
		"watch_source", "kb_update", "agent_start", "agent_send", "agent_archive",
		"mcp__persona__agent_start", "mcp__persona__todo_complete",
	}
	for _, tool := range internal {
		if !IsInternalSelfManagedTool(tool) {
			t.Errorf("IsInternalSelfManagedTool(%q) = false, want true", tool)
		}
		if slices.Contains(ext, tool) {
			t.Errorf("ExternalOnlyApprovalMirrorTools should exclude %q", tool)
		}
	}
	for _, keep := range []string{"Write", "Edit", "NotebookEdit", "mail_send"} {
		if IsInternalSelfManagedTool(keep) {
			t.Errorf("IsInternalSelfManagedTool(%q) = true, want false", keep)
		}
		if !slices.Contains(ext, keep) {
			t.Errorf("ExternalOnlyApprovalMirrorTools should keep %q", keep)
		}
	}
	got := FilterOutInternalApprovalMirrorTools([]string{"Write", "schedule_routine", "todo_complete", "mail_send"})
	want := []string{"Write", "mail_send"}
	if !slices.Equal(got, want) {
		t.Fatalf("FilterOutInternalApprovalMirrorTools = %v, want %v", got, want)
	}
	for _, mode := range []string{"", "default", "plan", "bypassPermissions"} {
		if !ValidBranchDefaultPermissionMode(mode) {
			t.Errorf("ValidBranchDefaultPermissionMode(%q) = false, want true", mode)
		}
	}
	for _, bad := range []string{"yolo", "acceptEdits", "bypass"} {
		if ValidBranchDefaultPermissionMode(bad) {
			t.Errorf("ValidBranchDefaultPermissionMode(%q) = true, want false", bad)
		}
	}
}

func TestEffectiveBool(t *testing.T) {
	tr, fl := true, false
	if EffectiveBool(nil, false) != false || EffectiveBool(nil, true) != true {
		t.Fatal("nil override must fall back")
	}
	if EffectiveBool(&tr, false) != true || EffectiveBool(&fl, true) != false {
		t.Fatal("non-nil override must take precedence")
	}
}
