package settings

import (
	"strings"

	"github.com/nwverse/persona/server/internal/compat"
)

// DefaultApprovalMirrorTools limits the two new routes to operations that can change something. Read-only runtime tools
// are deliberately absent. A node command gate contributes only its explicit WriteOperation classification; extension
// writes are admitted through ToolAccess below, so installing a connector does not require editing this list. After the
// read-only exclusion, an explicit approval_mirror_tools replaces the complete write list and both fallbacks.
func DefaultApprovalMirrorTools() []string {
	return []string{
		"Write", "Edit", "MultiEdit", "NotebookEdit",
		"agent_archive", "agent_autoname", "agent_interrupt", "agent_modes", "agent_send", "agent_start", "agent_supervise",
		"cancel_followup", "conversation_new", "conversation_send", "direction_name", "kb_update", "mail_send", "notify_user",
		"persona_settings", "repository_add", "schedule_followup", "schedule_routine", "skill_import", "supervision_finish",
		"task_plan", "task_review", "task_scope", "todo_complete", "todo_create", "todo_delete", "todo_reopen", "todo_update",
	}
}

// ApprovalMirrorToolName normalizes only recognized assistant tool namespaces.
func ApprovalMirrorToolName(name string) string {
	name = compat.CanonicalMCPToolName(strings.TrimSpace(name))
	rest, ok := strings.CutPrefix(name, "mcp__")
	i := strings.LastIndex(rest, "__")
	if !ok || i <= 0 || !compat.IsMCPServer(strings.TrimPrefix(rest[:i], "plugin_")) || rest[i+2:] == "" {
		return name
	}
	return rest[i+2:]
}

// CleanApprovalMirrorTools normalizes and deduplicates the configured write list.
func CleanApprovalMirrorTools(names []string) []string {
	out := make([]string, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		name = ApprovalMirrorToolName(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// These reads stay out even if a malformed card claims write metadata or an
// explicit custom allowlist names one. The allowlist selects among writes; it
// is not a way to route read-only confirmations.
var defaultApprovalMirrorReadTools = map[string]bool{
	"Read": true, "Glob": true, "Grep": true, "WebFetch": true, "WebSearch": true,
	"inbox_suggest": true, "kb_get": true, "kb_list": true, "kb_search": true,
	"lark_chats": true, "lark_messages": true, "lark_search": true,
	"larkcli_chats": true, "larkcli_messages": true, "larkcli_search": true,
}

// ApprovalMirrorReadTool identifies built-in reads that cannot enter the write allowlist.
func ApprovalMirrorReadTool(name string) bool {
	return defaultApprovalMirrorReadTools[name]
}

// internalSelfManagedApprovalMirrorTools lists internal assistant self-management tools that
// do not send outward messages or mutate user project files directly. Excluded when
// approval_mirror_exclude_internal is enabled (and no explicit approval_mirror_tools override is set).
var internalSelfManagedApprovalMirrorTools = map[string]bool{
	"schedule_routine": true, "schedule_followup": true, "cancel_followup": true,
	"todo_complete": true, "todo_create": true, "todo_delete": true, "todo_reopen": true, "todo_update": true,
	"watch_source": true, "kb_update": true,
	"direction_name": true, "supervision_finish": true,
	"task_plan": true, "task_review": true, "task_scope": true,
	"persona_settings": true,
}

// IsInternalSelfManagedTool reports whether name is an internal self-management tool
// (schedule_*, todo_*, watch_source, kb_update, agent_*, task_*, etc.).
func IsInternalSelfManagedTool(name string) bool {
	name = ApprovalMirrorToolName(name)
	if name == "" {
		return false
	}
	if strings.HasPrefix(name, "agent_") {
		return true
	}
	return internalSelfManagedApprovalMirrorTools[name]
}

// ExternalOnlyApprovalMirrorTools returns the default write list with internal self-management
// tools filtered out, leaving file edits and external write tools intact.
func ExternalOnlyApprovalMirrorTools() []string {
	return FilterOutInternalApprovalMirrorTools(DefaultApprovalMirrorTools())
}

// FilterOutInternalApprovalMirrorTools removes internal self-management tools from names.
func FilterOutInternalApprovalMirrorTools(names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		if IsInternalSelfManagedTool(name) {
			continue
		}
		out = append(out, name)
	}
	return out
}

// ValidBranchDefaultPermissionMode reports whether mode is a valid assistant.branch_default_permission_mode.
func ValidBranchDefaultPermissionMode(mode string) bool {
	switch strings.TrimSpace(mode) {
	case "", "default", "plan", "bypassPermissions":
		return true
	default:
		return false
	}
}

// EffectiveBool resolves an optional per-manager settings override over a manager.json boolean default.
func EffectiveBool(override *bool, fallback bool) bool {
	if override != nil {
		return *override
	}
	return fallback
}
