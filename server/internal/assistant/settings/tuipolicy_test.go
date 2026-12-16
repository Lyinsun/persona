package settings

import "testing"

func TestSubmitConfirmOnDefaultsOn(t *testing.T) {
	if !SubmitConfirmOn(nil) {
		t.Fatal("unset must default to the new confirmation being on")
	}
	on := true
	if !SubmitConfirmOn(&on) {
		t.Fatal("explicit true must stay on")
	}
	off := false
	if SubmitConfirmOn(&off) {
		t.Fatal("explicit false must roll the confirmation off")
	}
}

func TestPutInteractivePolicies(t *testing.T) {
	p := map[string]any{}
	PutInteractivePolicies(true, true, p)
	if p["claude_interactive"] != true || p["tui_submit_confirm"] != true {
		t.Fatalf("on values not attached: %#v", p)
	}

	p = map[string]any{}
	PutInteractivePolicies(false, false, p)
	if _, set := p["claude_interactive"]; set {
		t.Fatal("interactive off must not set claude_interactive")
	}
	if p["tui_submit_confirm"] != false {
		t.Fatalf("explicit false confirm must be attached: %#v", p)
	}

	// A caller-set claude_interactive wins.
	p = map[string]any{"claude_interactive": false}
	PutInteractivePolicies(true, true, p)
	if p["claude_interactive"] != false {
		t.Fatal("caller value must not be overwritten")
	}
}

func TestPutSessionProcessPolicies(t *testing.T) {
	p := map[string]any{}
	PutSessionProcessPolicies(true, true, true, p)
	if p["follows_setting"] != true {
		t.Fatal("supervisor marker missing")
	}
	if p["tui_submit_confirm"] != true {
		t.Fatal("confirm policy missing")
	}
}
