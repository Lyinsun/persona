package schedule

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func strPtr(s string) *string { return &s }

func TestResolveScheduleStateText(t *testing.T) {
	for name, tc := range map[string]struct {
		text  *string
		state *string
		want  string
		err   string
	}{
		"text only":          {text: strPtr("cursor"), want: "cursor"},
		"state alias only":   {state: strPtr("cursor"), want: "cursor"},
		"both equal":         {text: strPtr("cursor"), state: strPtr("cursor"), want: "cursor"},
		"both differ":        {text: strPtr("first"), state: strPtr("second"), err: "different values"},
		"neither":            {},
		"empty text clears":  {text: strPtr(""), want: ""},
		"empty state clears": {state: strPtr(""), want: ""},
		"empty text and state agree": {
			text: strPtr(""), state: strPtr(""), want: "",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := resolveScheduleStateText(tc.text, tc.state)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("expected error containing %q, got %v", tc.err, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.text == nil && tc.state == nil {
				if got != nil {
					t.Fatalf("neither parameter supplied: expected nil, got %q", *got)
				}
				return
			}
			if got == nil || *got != tc.want {
				gotValue := "<nil>"
				if got != nil {
					gotValue = *got
				}
				t.Fatalf("got %q, want %q", gotValue, tc.want)
			}
		})
	}
}

// TestScheduleStateSetStateAlias exercises the tool end to end: the model's misspelled state parameter is accepted as
// text, while conflicting aliases and a missing payload are refused.
func TestScheduleStateSetStateAlias(t *testing.T) {
	ctx := context.Background()
	node := newFakeHubL4().withMachine()
	s := newStorelessL4(t, node)
	key := s.OpenTaskStateDraft()
	node.setItems(proto.Item{Role: "user", Kind: proto.KindText, Text: hubRunPrompt(key, "")})

	call := func(raw string) (string, error) {
		return s.ToolScheduleStateSet(ctx, "server", "scheduled", json.RawMessage(raw))
	}

	// Only the documented text parameter.
	if res, err := call(`{"run_key":"` + key + `","text":"from text"}`); err != nil || !strings.Contains(res, "not yet saved") {
		t.Fatalf("text-only call failed: %q, %v", res, err)
	}
	if got := scheduledDraftText(t, s, key); got != "from text" {
		t.Fatalf("text-only staged %q", got)
	}

	// The state alias the old wording induced the model to send.
	if res, err := call(`{"run_key":"` + key + `","state":"from state"}`); err != nil || !strings.Contains(res, "not yet saved") {
		t.Fatalf("state-alias call failed: %q, %v", res, err)
	}
	if got := scheduledDraftText(t, s, key); got != "from state" {
		t.Fatalf("state alias staged %q", got)
	}

	// Both supplied with the same value is harmless.
	if _, err := call(`{"run_key":"` + key + `","text":"same","state":"same"}`); err != nil {
		t.Fatalf("equal text and state rejected: %v", err)
	}
	if got := scheduledDraftText(t, s, key); got != "same" {
		t.Fatalf("equal aliases staged %q", got)
	}

	// Both supplied with different values is ambiguous.
	if _, err := call(`{"run_key":"` + key + `","text":"one","state":"two"}`); err == nil ||
		!strings.Contains(err.Error(), "different values") {
		t.Fatalf("conflicting aliases not rejected: %v", err)
	}

	// Neither payload is the existing missing-argument refusal.
	if _, err := call(`{"run_key":"` + key + `"}`); err == nil ||
		!strings.Contains(err.Error(), "requires the current run key and text") {
		t.Fatalf("missing payload not rejected: %v", err)
	}
}

func scheduledDraftText(t *testing.T, s *Component, key string) string {
	t.Helper()
	s.SchedState().Mu.Lock()
	defer s.SchedState().Mu.Unlock()
	return s.SchedState().StateDrafts[key].Text
}

// TestTaskStateRunTailNamesTextParameter locks the wording fix: the prompt must name text as the parameter and must
// not carry the misleading "state text" phrase that made models send state.
func TestTaskStateRunTailNamesTextParameter(t *testing.T) {
	prompt := TaskStatePrompt(Task{Repeat: RepeatInterval, StateRunKey: "runkey123"})
	for _, want := range []string{
		"call schedule_state_set with run_key runkey123 and text set to the updated state",
		"the parameter is named text, not state",
		"no longer accepting state",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "updated state text") {
		t.Errorf("prompt still contains the misleading phrase %q:\n%s", "updated state text", prompt)
	}
}

// TestRunKeyInAcceptsLegacyTail keeps keys readable from prompts an older hub sent while a run is in flight (#33593).
func TestRunKeyInAcceptsLegacyTail(t *testing.T) {
	legacy := proto.Item{
		Role:   "user",
		Kind:   proto.KindText,
		Source: &proto.MessageSource{Kind: proto.SourcePatrol},
		Text:   taskStateRunHead + "legacykey" + taskStateRunTailLegacy,
	}
	if got := runKeyIn(legacy); got != "legacykey" {
		t.Fatalf("legacy tail key = %q, want legacykey", got)
	}

	current := proto.Item{
		Role:   "user",
		Kind:   proto.KindText,
		Source: &proto.MessageSource{Kind: proto.SourcePatrol},
		Text:   taskStateRunHead + "currentkey" + taskStateRunTail,
	}
	if got := runKeyIn(current); got != "currentkey" {
		t.Fatalf("current tail key = %q, want currentkey", got)
	}

	// The hand-typed legacy marker is not a hub prompt and must not hand out a key (#9043).
	typed := proto.Item{Role: "user", Kind: proto.KindText, Text: typedRunKeyLegacy("typedkey")}
	if got := runKeyIn(typed); got != "" {
		t.Fatalf("typed legacy marker handed out key %q", got)
	}
}
