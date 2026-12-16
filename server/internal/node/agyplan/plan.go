// Package agyplan maps Antigravity update_steps and RequestFeedback artifact tool calls
// to Persona's TodoWrite, ExitPlanMode, Item.PlanSnapshot, and Session.Plan wire contracts.
//
//persona:layer library
package agyplan

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

type todoItem struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}

// Parsed holds a validated Antigravity update_steps call ready for TodoWrite,
// Item.PlanSnapshot, and Session.Plan projection.
type Parsed struct {
	done          int
	total         int
	current       string
	steps         []proto.PlanStep
	todos         []todoItem
	snapshotItems []proto.PlanSnapshotItem
}

// IsUpdateSteps reports whether name is Antigravity's update_steps tool.
func IsUpdateSteps(name string) bool {
	switch strings.TrimSpace(name) {
	case "update_steps", "default_api:update_steps":
		return true
	default:
		return false
	}
}

func isArtifactWriteTool(name string) bool {
	n := strings.TrimPrefix(strings.TrimSpace(name), "default_api:")
	switch n {
	case "write_file", "edit_file", "write_to_file", "replace_file_content", "multi_replace_file_content":
		return true
	default:
		return false
	}
}

// ParseRaw decodes update_steps arguments from raw transcript JSON, supporting
// both native array values and compact-export JSON-stringified steps.
func ParseRaw(raw json.RawMessage) (*Parsed, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, false
	}
	var args map[string]any
	if json.Unmarshal(raw, &args) != nil {
		return nil, false
	}
	return ParseArgs(args)
}

// ParseArgs validates a decoded update_steps arguments object.
func ParseArgs(args map[string]any) (*Parsed, bool) {
	if args == nil {
		return nil, false
	}
	rawSteps, ok := args["steps"]
	if !ok || rawSteps == nil {
		return nil, false
	}
	list, ok := decodeStepSlice(rawSteps)
	if !ok {
		return nil, false
	}
	p := &Parsed{
		total:         len(list),
		steps:         make([]proto.PlanStep, 0, len(list)),
		todos:         make([]todoItem, 0, len(list)),
		snapshotItems: make([]proto.PlanSnapshotItem, 0, min(len(list), proto.PlanSnapshotItemsMax)),
	}
	for i, elem := range list {
		item, ok := elem.(map[string]any)
		if !ok || item == nil {
			return nil, false
		}
		rawTitle, ok := item["title"].(string)
		if !ok || strings.TrimSpace(rawTitle) == "" {
			return nil, false
		}
		rawStatus, ok := item["status"].(string)
		if !ok {
			return nil, false
		}
		stepStatus, todoStatus, snapStatus, valid := mapStatus(strings.TrimSpace(rawStatus))
		if !valid {
			return nil, false
		}
		line := proto.ClipPlanLine(rawTitle)
		if stepStatus == proto.PlanStepDone {
			p.done++
		} else if stepStatus == proto.PlanStepInProgress && p.current == "" {
			p.current = line
		}
		if line != "" {
			p.steps = append(p.steps, proto.PlanStep{Text: line, Status: stepStatus})
		}
		subject := strings.TrimSpace(rawTitle)
		p.todos = append(p.todos, todoItem{Content: subject, Status: todoStatus})
		if i < proto.PlanSnapshotItemsMax {
			p.snapshotItems = append(p.snapshotItems, proto.PlanSnapshotItem{
				ID:      proto.PlanSnapshotItemID("todo:" + itoa(i)),
				Subject: proto.ClipPlanSnapshotText(subject),
				Status:  snapStatus,
			})
		}
	}
	return p, true
}

func decodeStepSlice(v any) ([]any, bool) {
	for range 3 {
		switch cur := v.(type) {
		case []any:
			return cur, true
		case string:
			trimmed := strings.TrimSpace(cur)
			if trimmed == "" {
				return nil, false
			}
			var decoded any
			if json.Unmarshal([]byte(trimmed), &decoded) != nil {
				return nil, false
			}
			v = decoded
		default:
			return nil, false
		}
	}
	return nil, false
}

func mapStatus(status string) (proto.PlanStepStatus, string, proto.PlanSnapshotItemStatus, bool) {
	switch status {
	case "done":
		return proto.PlanStepDone, "completed", proto.PlanSnapshotItemStatusCompleted, true
	case "in_progress":
		return proto.PlanStepInProgress, "in_progress", proto.PlanSnapshotItemStatusInProgress, true
	case "pending":
		return proto.PlanStepPending, "pending", proto.PlanSnapshotItemStatusPending, true
	case "skipped":
		return proto.PlanStepSkipped, "pending", proto.PlanSnapshotItemStatusPending, true
	case "failed":
		return proto.PlanStepFailed, "pending", proto.PlanSnapshotItemStatusPending, true
	default:
		return "", "", "", false
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// Snapshot builds the wire PlanSnapshot attached to the confirmed update_steps tool_result.
func (p *Parsed) Snapshot() *proto.PlanSnapshot {
	if p == nil {
		return nil
	}
	items := make([]proto.PlanSnapshotItem, len(p.snapshotItems))
	copy(items, p.snapshotItems)
	return &proto.PlanSnapshot{
		Items:   items,
		Done:    p.done,
		Total:   p.total,
		Current: p.current,
	}
}

// ApplyPlanInfo updates prev with a confirmed update_steps checklist, clearing on an empty list
// and preserving At when the visible summary did not change.
func (p *Parsed) ApplyPlanInfo(prev *proto.PlanInfo, resultAt, callAt time.Time) *proto.PlanInfo {
	if p == nil {
		return prev
	}
	if p.total == 0 {
		return nil
	}
	items := proto.SanitizePlanSteps(p.steps)
	if prev != nil && prev.Done == p.done && prev.Total == p.total && prev.Current == p.current && equalPlanSteps(prev.Items, items) {
		return prev
	}
	at := resultAt
	if at.IsZero() {
		at = callAt
	}
	return &proto.PlanInfo{
		Done:    p.done,
		Total:   p.total,
		Current: p.current,
		At:      at.UTC(),
		Items:   items,
	}
}

func equalPlanSteps(a, b []proto.PlanStep) bool {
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

// ResultSucceeded reports whether a GENERIC step confirmed its update_steps call.
func ResultSucceeded(errStr, status, content string) bool {
	if strings.TrimSpace(errStr) != "" {
		return false
	}
	if st := strings.TrimSpace(status); st != "" && !strings.EqualFold(st, "DONE") {
		return false
	}
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(trimmed), &obj) == nil && obj != nil {
			if ok, exists := obj["success"].(bool); exists && !ok {
				return false
			}
			if rawErr, exists := obj["error"]; exists && rawErr != nil {
				if s, isStr := rawErr.(string); !isStr || strings.TrimSpace(s) != "" {
					return false
				}
			}
		}
	}
	return true
}

// MapTool rewrites Antigravity update_steps calls into TodoWrite and RequestFeedback artifact
// writes/edits into ExitPlanMode so all Persona clients render them uniformly.
func MapTool(name string, args map[string]any) (string, map[string]any, bool) {
	if IsUpdateSteps(name) {
		parsed, ok := ParseArgs(args)
		if !ok {
			return "", nil, false
		}
		return "TodoWrite", map[string]any{"todos": parsed.todos}, true
	}
	if !isArtifactWriteTool(name) || args == nil {
		return "", nil, false
	}
	meta := parseArtifactMetadata(args["ArtifactMetadata"])
	req, _ := meta["RequestFeedback"].(bool)
	if !req {
		return "", nil, false
	}
	plan := extractPlanText(args, meta)
	out := make(map[string]any, len(args)+1)
	for k, v := range args {
		out[k] = v
	}
	out["plan"] = plan
	if fp := firstString(args, "TargetFile", "Path", "file_path"); fp != "" {
		out["file_path"] = fp
	}
	return "ExitPlanMode", out, true
}

func extractPlanText(args, meta map[string]any) string {
	if s := firstString(args, "plan", "Plan", "CodeContent", "Content", "content", "ReplacementContent", "Replacement", "new_string"); s != "" {
		return s
	}
	if s := joinReplacementEntries(args["Edits"], "Replacement", "ReplacementContent", "new_string"); s != "" {
		return s
	}
	if s := joinReplacementEntries(args["ReplacementChunks"], "ReplacementContent", "Replacement", "new_string"); s != "" {
		return s
	}
	return firstString(meta, "Summary", "summary")
}

func joinReplacementEntries(v any, keys ...string) string {
	list, ok := decodeStepSlice(v)
	if !ok || len(list) == 0 {
		return ""
	}
	var parts []string
	for _, elem := range list {
		entry, ok := elem.(map[string]any)
		if !ok || entry == nil {
			continue
		}
		if s := firstString(entry, keys...); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n")
}

func parseArtifactMetadata(v any) map[string]any {
	switch m := v.(type) {
	case map[string]any:
		return m
	case string:
		trimmed := strings.TrimSpace(m)
		if !strings.HasPrefix(trimmed, "{") {
			return nil
		}
		var out map[string]any
		if json.Unmarshal([]byte(trimmed), &out) == nil {
			return out
		}
	}
	return nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

type pendingSlot struct {
	callID string
	parsed *Parsed
	callAt time.Time
	used   bool
}

// StepPairing pairs PLANNER_RESPONSE tool calls with subsequent GENERIC results
// by step offset (with FIFO fallback) and tracks confirmed Session.Plan state.
type StepPairing struct {
	slots      []pendingSlot
	plannerSeq int
	hasIndex   bool
	sawOther   bool
	plan       *proto.PlanInfo
}

// Reset clears unanswered slots when a new planner/user/error step starts.
func (p *StepPairing) Reset() {
	p.slots = p.slots[:0]
	p.plannerSeq = 0
	p.hasIndex = false
	p.sawOther = false
}

// NoteOther marks a non-GENERIC step between planner calls and results, disabling offset indexing.
func (p *StepPairing) NoteOther() {
	p.sawOther = true
}

// ObserveType updates slot tracking state for a step's type before processing it.
func (p *StepPairing) ObserveType(stepType string) {
	switch stepType {
	case "PLANNER_RESPONSE", "USER_INPUT", "ERROR_MESSAGE":
		p.Reset()
	case "GENERIC":
	default:
		p.NoteOther()
	}
}

// StartPlanner initializes pending slots for a PLANNER_RESPONSE with count tool calls.
func (p *StepPairing) StartPlanner(seq int, index *int, count int) {
	if count <= 0 {
		p.Reset()
		return
	}
	p.slots = make([]pendingSlot, count)
	p.plannerSeq = seq
	p.hasIndex = index != nil && *index >= 0
	p.sawOther = false
}

// Record registers a tool call at slot k, parsing update_steps arguments when applicable.
func (p *StepPairing) Record(k int, callID, name string, rawArgs json.RawMessage, callAt time.Time) {
	if k < 0 || k >= len(p.slots) {
		return
	}
	var parsed *Parsed
	if IsUpdateSteps(name) {
		parsed, _ = ParseRaw(rawArgs)
	}
	p.slots[k] = pendingSlot{callID: callID, parsed: parsed, callAt: callAt}
}

// Resolve pairs one GENERIC result with its call, updating tracked PlanInfo and returning
// the matched callID (or fallbackCallID) plus any confirmed PlanSnapshot.
func (p *StepPairing) Resolve(
	seq int,
	index *int,
	fallbackCallID string,
	errStr, status, content string,
	resultAt time.Time,
) (string, *proto.PlanSnapshot) {
	hasIndex := index != nil && *index >= 0
	slotIdx := -1
	if len(p.slots) > 0 {
		idx := seq - p.plannerSeq - 1
		if !p.sawOther && p.hasIndex && hasIndex && idx >= 0 && idx < len(p.slots) {
			if !p.slots[idx].used && p.slots[idx].callID != "" {
				slotIdx = idx
			}
		} else {
			for i := range p.slots {
				if !p.slots[i].used && p.slots[i].callID != "" {
					slotIdx = i
					break
				}
			}
		}
	}
	if slotIdx < 0 {
		return fallbackCallID, nil
	}
	slot := &p.slots[slotIdx]
	slot.used = true
	if slot.parsed == nil || !ResultSucceeded(errStr, status, content) {
		return slot.callID, nil
	}
	p.plan = slot.parsed.ApplyPlanInfo(p.plan, resultAt, slot.callAt)
	return slot.callID, slot.parsed.Snapshot()
}

// Plan returns a copy of the latest confirmed Session.Plan, or nil when none is active.
func (p *StepPairing) Plan() *proto.PlanInfo {
	return p.plan.Clone()
}

// Fresher returns a clone of candidate when current is nil or candidate is strictly newer.
// Otherwise it returns current unchanged.
func Fresher(current, candidate *proto.PlanInfo) *proto.PlanInfo {
	if candidate == nil {
		return current
	}
	if current == nil || candidate.At.After(current.At) {
		return candidate.Clone()
	}
	return current
}
