package autonomy

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// maxTodoAuditTargets bounds how many to-do ids one audit entry names.
const maxTodoAuditTargets = 8

// IsTodoManageTool reports whether tool is one of the to-do management writes TodoManage may take off the phone:
// todo_delete, todo_reopen and todo_complete.
func IsTodoManageTool(tool string) bool {
	switch strings.ToLower(canonicalInnerTool(tool)) {
	case "todo_delete", "todo_reopen", "todo_complete":
		return true
	}
	return false
}

// AutoApproveTodoCompleteInput holds the verified facts needed to evaluate the opt-in
// auto_approve_todo_complete switch for a todo_complete call.
type AutoApproveTodoCompleteInput struct {
	enabled         bool
	tool            string
	isMain          bool
	isLeader        bool
	ownsTodo        bool
	hasActiveAgent  bool
	hasExternalRun  bool
	agentLookupErr  bool
	targetPrivate   bool
	callerPrivate   bool
	untrustedCaller bool
}

// NewAutoApproveTodoCompleteInput constructs an AutoApproveTodoCompleteInput value.
func NewAutoApproveTodoCompleteInput(enabled bool, tool string, isMain, isLeader, ownsTodo, hasActiveAgent, hasExternalRun, agentLookupErr, targetPrivate, callerPrivate, untrustedCaller bool) AutoApproveTodoCompleteInput {
	return AutoApproveTodoCompleteInput{
		enabled: enabled, tool: tool, isMain: isMain, isLeader: isLeader, ownsTodo: ownsTodo,
		hasActiveAgent: hasActiveAgent, hasExternalRun: hasExternalRun, agentLookupErr: agentLookupErr,
		targetPrivate: targetPrivate, callerPrivate: callerPrivate, untrustedCaller: untrustedCaller,
	}
}

// ExplicitTodoOwner reports whether session self explicitly owns or supervises the to-do.
// Unowned to-dos (both supervisor and origin empty) return false so ordinary unrelated sessions
// cannot claim ownership implicitly.
func ExplicitTodoOwner(supervisor, origin, self string) bool {
	if self == "" {
		return false
	}
	if supervisor != "" {
		return supervisor == self
	}
	return origin != "" && origin == self
}

// EvaluateAutoApproveTodoComplete reports whether opt-in auto_approve_todo_complete may skip
// the phone confirmation card for todo_complete. It NEVER applies to todo_delete or todo_reopen,
// NEVER applies to privacy-space tasks or callers, NEVER skips active external runs or agent
// lookup failures, NEVER applies to untrusted callers (guest, meeting, aside, inbox, outward reader),
// and limits the exemption to known active-Agent tasks closed by the verified main conversation,
// a validated leader, or the task's explicit owner/supervisor.
func EvaluateAutoApproveTodoComplete(in AutoApproveTodoCompleteInput) bool {
	if !in.enabled || strings.ToLower(canonicalInnerTool(in.tool)) != "todo_complete" {
		return false
	}
	if in.targetPrivate || in.callerPrivate || in.untrustedCaller || in.agentLookupErr || in.hasExternalRun || !in.hasActiveAgent {
		return false
	}
	return in.isMain || in.isLeader || in.ownsTodo
}

// ResolveTodoCompleteConfirm combines base confirmation necessity (cross-session, active external run,
// active agent, or agent lookup failure) with EvaluateAutoApproveTodoComplete.
func ResolveTodoCompleteConfirm(in AutoApproveTodoCompleteInput, crossSession bool) (needsConfirm, autoApproved bool) {
	if !crossSession && !in.hasExternalRun && !in.hasActiveAgent && !in.agentLookupErr {
		return false, false
	}
	if EvaluateAutoApproveTodoComplete(in) {
		return false, true
	}
	return true, false
}

// CheckTodoCompleteAgents verifies linked-agent state for initial pre-check (hasPrev=false) or
// write-lock commit re-check (hasPrev=true). Under commit re-check, any slot drift, lookup error,
// or offline-to-active agent wakeup forces abort=true so a plain non-active completion is never
// silently promoted to an active-agent completion.
func CheckTodoCompleteAgents(hasPrev, prevActive bool, curSlots, prevSlots [][4]string, probe func() (active, lookupErr bool)) (active, lookupErr, abort bool) {
	if !hasPrev {
		active, lookupErr = probe()
		return active, lookupErr, false
	}
	if !SameTodoAgentSlots(curSlots, prevSlots) {
		return false, false, true
	}
	if len(curSlots) == 0 {
		return prevActive, false, false
	}
	active, lookupErr = probe()
	if !prevActive && active {
		return true, lookupErr, true
	}
	return active, lookupErr, false
}

// FilterWantedSessions returns sessions whose SessionID is in want.
func FilterWantedSessions(list []proto.Session, want map[string]bool) []proto.Session {
	kept := make([]proto.Session, 0, len(want))
	for i := range list {
		if want[list[i].SessionID] {
			kept = append(kept, list[i])
		}
	}
	return kept
}

// GroupAgentSessionsByMachine groups machine/session pairs by machine ID.
func GroupAgentSessionsByMachine(slots [][4]string) map[string]map[string]bool {
	want := map[string]map[string]bool{}
	for _, s := range slots {
		if want[s[0]] == nil {
			want[s[0]] = map[string]bool{}
		}
		want[s[0]][s[1]] = true
	}
	return want
}

// SameTodoAgentSlots reports whether two linked-agent slot lists are unchanged (machine, session,
// and active/released/dismissed presence) for commit-time lock re-verification.
func SameTodoAgentSlots(a, b [][4]string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TodoAgentSlot builds a comparable key for one linked agent's machine, session, and release/dismiss state.
func TodoAgentSlot(machine, session string, released, dismissed bool) [4]string {
	r, d := "0", "0"
	if released {
		r = "1"
	}
	if dismissed {
		d = "1"
	}
	return [4]string{machine, session, r, d}
}

// TodoGuard tells, for one to-do id, whether its space keeps changes behind the owner (private) and whether it still
// has a live Agent or an active external run (active). A to-do the caller cannot find must answer true for both.
type TodoGuard func(id string) (private, active bool)

// EvaluateTodoManage decides whether a to-do management card (confirmTodoCard: todo_delete, todo_reopen,
// todo_complete) may run without the phone card under autonomous mode.
//
// It never takes a card off the phone for an untrusted caller (EvaluateCaller), a physical-secret or form card, a
// privacy-space boundary (the caller's conversation or any target to-do's space), a card with no to-do it can name,
// or a todo_complete / todo_delete whose to-do still has a live Agent or external run: closing those stays the
// owner's decision. privacySpaceOutbound is asked only once the checks before it pass.
func EvaluateTodoManage(caller TrustDecision, ix proto.Interaction, todoID string, privacySpaceOutbound func() bool, guard TodoGuard) GateDecision {
	if !caller.Allowed() {
		return denyGate(caller.Reason())
	}
	if ix.Kind != proto.IxPermission {
		return denyGate("not_permission_card")
	}
	tool := strings.ToLower(canonicalInnerTool(ix.ToolName))
	if !IsTodoManageTool(tool) {
		return denyGate("not_todo_manage_tool")
	}
	if isPhysicalSecretOrForm(ix) {
		return denyGate("physical_secret_or_form")
	}
	if HasAuthLink(ix) {
		return denyGate("login_or_auth_link_protected")
	}
	ids, ok := todoManageTargets(todoID, ix.ToolInput)
	if !ok {
		return denyGate("unresolved_todo_target")
	}
	if guard == nil || privacySpaceOutbound == nil {
		return denyGate("missing_todo_guard")
	}
	if privacySpaceOutbound() {
		return denyGate("privacy_space_outbound_protected")
	}
	for _, id := range ids {
		private, active := guard(id)
		if private {
			return denyGate("privacy_space_outbound_protected")
		}
		if active && tool != "todo_reopen" {
			return denyGate("todo_active_work_protected")
		}
	}
	return allowGate(assistantwire.AutonomousActionTodoManage, todoAuditTarget(ids), "autonomous_"+tool)
}

// ExecuteTodoManage runs EvaluateTodoManage and, when it allows the card off the phone, records the structured audit
// entry first: it reports true only once that entry is saved, so a to-do change never runs cardless unaudited.
func ExecuteTodoManage(ctx context.Context, engine *Engine, st SettingStore, caller TrustDecision, ix proto.Interaction, todoID string, privacySpaceOutbound func() bool, guard TodoGuard) bool {
	gate := EvaluateTodoManage(caller, ix, todoID, privacySpaceOutbound, guard)
	if !gate.Allowed() || engine == nil || st == nil {
		return false
	}
	_, err := engine.Record(ctx, st, NewTodoManageAuditInput(caller, gate, ix))
	return err == nil
}

// NewTodoManageAuditInput is the audit entry of a cardless to-do management write: the tool, the to-do ids, the
// card's own one-line summary (it names the title clipped), and whether the change can be undone by hand.
func NewTodoManageAuditInput(caller TrustDecision, gate GateDecision, ix proto.Interaction) AuditInput {
	tool := strings.ToLower(canonicalInnerTool(ix.ToolName))
	sum := strings.TrimSpace(ix.Summary)
	if sum == "" {
		sum = tool + " " + gate.Target()
	}
	after := "executed_cardless (reversible with todo_reopen)"
	switch tool {
	case "todo_delete":
		after = "executed_cardless (irreversible)"
	case "todo_reopen":
		after = "executed_cardless (reversible with todo_complete)"
	}
	return NewAuditInput(caller, gate.ActionKind(), tool, gate.Target(), clipRunes(oneLine(sum), 200)).WithBeforeAfter("pending_card", after)
}

// todoManageTargets is todoID together with the id / ids the card's input names, each once; false when there is none
// or the input cannot be read.
func todoManageTargets(todoID string, raw json.RawMessage) ([]string, bool) {
	var ids []string
	add := func(id string) {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	add(todoID)
	if len(strings.TrimSpace(string(raw))) > 0 {
		var in struct {
			ID  json.RawMessage `json:"id"`
			IDs json.RawMessage `json:"ids"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, false
		}
		if len(in.ID) > 0 && string(in.ID) != "null" {
			var id string
			if err := json.Unmarshal(in.ID, &id); err != nil {
				return nil, false
			}
			add(id)
		}
		if len(in.IDs) > 0 && string(in.IDs) != "null" {
			var list []string
			if err := json.Unmarshal(in.IDs, &list); err != nil {
				return nil, false
			}
			for _, id := range list {
				add(id)
			}
		}
	}
	return ids, len(ids) > 0
}

func todoAuditTarget(ids []string) string {
	if len(ids) <= maxTodoAuditTargets {
		return strings.Join(ids, ", ")
	}
	return strings.Join(ids[:maxTodoAuditTargets], ", ") + ", …"
}
