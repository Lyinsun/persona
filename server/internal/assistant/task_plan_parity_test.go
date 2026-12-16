//go:build !assistant_shard || assistant_task

package assistant

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/prompts"
)

type jsonSchemaNode struct {
	Type       any                       `json:"type"`
	Const      any                       `json:"const"`
	Enum       []string                  `json:"enum"`
	Required   []string                  `json:"required"`
	Properties map[string]jsonSchemaNode `json:"properties"`
	Items      *jsonSchemaNode           `json:"items"`
	OneOf      []jsonSchemaNode          `json:"oneOf"`
}

// collectJSONStructFields returns every JSON field name accepted when unmarshaling into t,
// flattening anonymous embedded structs with the same shallow-field precedence as encoding/json.
func collectJSONStructFields(t reflect.Type) map[string]bool {
	out := map[string]bool{}
	var walk func(rt reflect.Type)
	walk = func(rt reflect.Type) {
		for rt.Kind() == reflect.Pointer {
			rt = rt.Elem()
		}
		if rt.Kind() != reflect.Struct {
			return
		}
		for i := range rt.NumField() {
			f := rt.Field(i)
			tag := f.Tag.Get("json")
			if tag == "-" {
				continue
			}
			name, _, _ := strings.Cut(tag, ",")
			if f.Anonymous && name == "" {
				walk(f.Type)
				continue
			}
			if !f.IsExported() {
				continue
			}
			if name == "" {
				name = f.Name
			}
			out[name] = true
		}
	}
	walk(t)
	return out
}

// TestTaskPlanSchemaStructAndDocParity holds the task_plan schema to this package's types and validators. Its doc
// (task-plan.md) and the enums other packages own are assistantskills' TestTaskPlanSchemaMatchesItsDoc.
func TestTaskPlanSchemaStructAndDocParity(t *testing.T) {
	var schema jsonSchemaNode
	if err := json.Unmarshal(prompts.Tool("task_plan").InputSchema, &schema); err != nil {
		t.Fatalf("unmarshal task_plan schema: %v", err)
	}
	if schema.Properties["tasks"].Items == nil {
		t.Fatal("task_plan schema missing tasks.items")
	}
	props := schema.Properties["tasks"].Items.Properties
	sameSet := func(a, b []string) bool {
		return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
	}

	// Every JSON field of planTaskIn (PlanTask and taskContractInput) is in exactly one bucket: the schema, hub-owned
	// (taskPlanFrom always clears or sets it; supervisor comes from the top-level task_plan.supervisor), or left out of
	// the default schema (blocked_by_pr, changed_files, force_parallel, write_prefixes: behind todos_v2; force_machine,
	// force_reason: the audited blocked-verdict override; unlock_contracts, unlock_stage: saved-plan history;
	// role_pipeline and pool: only with collaboration roles and execution pools, respectively).
	structFields := collectJSONStructFields(reflect.TypeFor[planTaskIn]())
	hubOwned := map[string]bool{}
	for _, f := range strings.Fields(`attach_from backend_start_digest brief caller_permission close_tab_on_accept
		confirm_outbound covered_by dispatch due_source error error_args error_code estimate_calibration estimate_evidence
		estimate_source handoff_id handoff_operation_id inbox_candidates inbox_handoff inbox_match inbox_match_text
		inbox_notice inbox_opt_out launch_claim_id launcher_default_model memory_topic mentioned owner_delivery owner_requested_verified owner_started parent placement
		prerequisites queue readonly_scope_change repo request_gate reserved_todo_id resolved retry_from_agent
		retry_from_allow_all retry_with reroute reuse_todo schedule schedule_basis schedule_title skipped standing_confirmed_scopes standing_hold_plan_id start start_op_id
		start_permission supervisor terminal_authorized terminal_cleanup terminal_target todo_write_seq wait_input_id workspace_error
		workspace_inferred workspace_resolved write_scope origin proposal_digest`) {
		hubOwned[f] = true
	}
	nonSchema := map[string]bool{}
	for _, f := range strings.Fields("blocked_by_pr changed_files force_machine force_parallel force_reason pool role_pipeline unlock_contracts unlock_stage write_prefixes") {
		nonSchema[f] = true
	}
	for field := range structFields {
		_, inSchema := props[field]
		if n := len(slices.DeleteFunc([]bool{inSchema, hubOwned[field], nonSchema[field]}, func(in bool) bool { return !in })); n != 1 {
			t.Errorf("planTaskIn JSON field %q is in %d classifications, want 1 (schema=%v hubOwned=%v nonSchema=%v)", field, n, inSchema, hubOwned[field], nonSchema[field])
		}
	}
	for name, set := range map[string]map[string]bool{"hubOwned": hubOwned, "nonSchema": nonSchema} {
		for field := range set {
			if !structFields[field] {
				t.Errorf("stale %s entry %q does not exist on planTaskIn", name, field)
			}
		}
	}
	for prop := range props {
		if !structFields[prop] {
			t.Errorf("task_plan schema property %q does not exist on planTaskIn", prop)
		}
	}

	// Nested struct field parity.
	assertSubStructParity := func(name string, rt reflect.Type, props map[string]jsonSchemaNode) {
		t.Helper()
		want := collectJSONStructFields(rt)
		for f := range want {
			if _, ok := props[f]; !ok {
				t.Errorf("%s Go field %q missing from task_plan.md schema", name, f)
			}
		}
		for p := range props {
			if !want[p] {
				t.Errorf("%s schema field %q missing from Go struct", name, p)
			}
		}
	}
	assertSubStructParity("placement_constraints", reflect.TypeFor[assistantwire.PlacementConstraints](), props["placement_constraints"].Properties)
	if props["distinct_from"].Items == nil {
		t.Fatal("task_plan.md distinct_from missing items")
	}
	assertSubStructParity("distinct_from", reflect.TypeFor[TaskDistinctFrom](), props["distinct_from"].Items.Properties)

	// Enums this package's constants and validators own.
	for _, e := range []struct {
		field string
		want  []string
		valid func(string) bool
	}{
		{"machine_policy", []string{machineFixed, machineFlexible}, func(v string) bool { return (&PlanTask{MachinePolicy: v}).normalizeMachinePolicy() == nil }},
		{"role", []string{"worker", "leader"}, func(v string) bool { return (&PlanTask{Role: v}).checkRole(false) == nil }},
		{"owner_step", []string{ownerStepMoney, ownerStepOutward, ownerStepIrreversible}, validOwnerStep},
		{"audience", []string{"human", "autonomous"}, func(v string) bool { _, err := todoAudience(v); return err == nil }},
	} {
		if got := props[e.field].Enum; !sameSet(got, e.want) {
			t.Errorf("task_plan.md enum %s = %v, want %v", e.field, got, e.want)
		}
		for _, v := range props[e.field].Enum {
			if !e.valid(v) {
				t.Errorf("%s schema value %q rejected by Go", e.field, v)
			}
		}
	}

	// TaskWorkspace's accepted forms: the schema's oneOf matches tasks_workspace.go, and each form unmarshals (the same
	// list is documented in task-plan.md: assistantskills' test).
	wsSchema := props["workspace"]
	if len(wsSchema.OneOf) == 0 {
		t.Fatal("task_plan.md workspace missing oneOf variants")
	}
	var stringModes []string
	objectVariants := map[string]jsonSchemaNode{}
	for _, alt := range wsSchema.OneOf {
		switch {
		case alt.Type == "string":
			stringModes = append(stringModes, alt.Enum...)
		case alt.Type == "object" && len(alt.Required) == 1:
			objectVariants[alt.Required[0]] = alt
		}
	}
	if want := []string{workspaceNew, workspaceNone, workspaceScratch}; !sameSet(stringModes, want) {
		t.Errorf("task_plan.md enum workspace string modes = %v, want %v", stringModes, want)
	}
	for _, key := range []string{workspaceNone, workspaceScratch, workspaceBackend, workspaceContainer, workspaceExisting, workspaceNew} {
		alt, ok := objectVariants[key]
		switch {
		case !ok:
			t.Errorf("workspace.oneOf missing object variant for %q", key)
		case (key == workspaceNone || key == workspaceScratch) && alt.Properties[key].Const != true:
			t.Errorf("workspace.oneOf %q shorthand must require const:true, got %+v", key, alt.Properties[key])
		case key == workspaceBackend:
			assertSubStructParity("workspace.backend", reflect.TypeFor[BackendWorkspaceSelection](), alt.Properties[key].Properties)
		case key == workspaceContainer:
			assertSubStructParity("workspace.container", reflect.TypeFor[ContainerWorkspaceSelection](), alt.Properties[key].Properties)
		}
	}
	for raw, wantMode := range map[string]string{`"new"`: workspaceNew, `"none"`: workspaceNone, `"scratch"`: workspaceScratch,
		`{"none": true}`: workspaceNone, `{"scratch": true}`: workspaceScratch, `{"new": {"branch": "task/example"}}`: workspaceNew,
		`{"existing": "/path/to/checkout", "queue": false}`: workspaceExisting, `{"backend": {"operation_id": "op-example"}}`: workspaceBackend,
		`{"container": {"selected_repo_ids": ["repo-example"]}}`: workspaceContainer} {
		var ws TaskWorkspace
		if err := json.Unmarshal([]byte(raw), &ws); err != nil || ws.Mode != wantMode {
			t.Errorf("TaskWorkspace(%s) = mode %q, err %v; want mode %q", raw, ws.Mode, err, wantMode)
		}
	}
}
