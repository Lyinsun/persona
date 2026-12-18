package node

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/host"
	"github.com/nwverse/persona/server/internal/proto"
)

func switchModelConfirmScreen(target string) string {
	return "────────────────────────────────────────\n" +
		"Switch model?\n" +
		"Your next response will be slower and use more tokens\n" +
		"This conversation is cached for the current model. Switching to " + target + " means the full history gets re-read.\n" +
		"❯ 1. Yes, switch to " + target + "\n" +
		"  2. No, go back\n" +
		"enter to confirm · esc to cancel\n"
}

func TestClassifySwitchModelDialog(t *testing.T) {
	const target = "model_api/seed-serving-dev-test-20261128"

	cases := []struct {
		name        string
		screen      string
		target      string
		wantDialog  bool
		wantMatched bool
	}{
		{
			name:        "exact match real claude prompt",
			screen:      "❯ /model " + target + "\n" + switchModelConfirmScreen(target),
			target:      target,
			wantDialog:  true,
			wantMatched: true,
		},
		{
			name: "exact match with ANSI escapes",
			screen: "❯ /model " + target + "\n" +
				"\x1b[2m────────────────────────────────────────\x1b[0m\n" +
				"\x1b[1mSwitch model?\x1b[0m\n" +
				"Your next response will be slower and use more tokens\n" +
				"This conversation is cached for the current model. Switching to " + target + " means the full history gets re-read.\n" +
				"\x1b[36m❯ 1. Yes, switch to " + target + "\x1b[0m\n" +
				"  2. No, go back\n" +
				"\x1b[2menter to confirm · esc to cancel\x1b[0m\n",
			target:      target,
			wantDialog:  true,
			wantMatched: true,
		},
		{
			name: "narrow terminal hard-wrapped target model id",
			screen: "────────────────────────────────────────\n" +
				"Switch model?\n" +
				"Your next response will be slower and use more tokens\n" +
				"This conversation is cached for the current model. Switching to model_api/seed-serving-dev-\n" +
				"test-20261128 means the full history gets re-read.\n" +
				"❯ 1. Yes, switch to model_api/seed-serving-dev-\n" +
				"     test-20261128\n" +
				"  2. No, go back\n" +
				"enter to confirm · esc to cancel\n",
			target:      target,
			wantDialog:  true,
			wantMatched: true,
		},
		{
			name: "narrow terminal wrapped right after prefix",
			screen: "────────────────────────────────────────\n" +
				"Switch model?\n" +
				"Your next response will be slower and use more tokens\n" +
				"This conversation is cached for the current model. Switching to\n" +
				target + " means the full history gets re-read.\n" +
				"❯ 1. Yes, switch to\n" +
				"     " + target + "\n" +
				"  2. No, go back\n" +
				"enter to confirm · esc to cancel\n",
			target:      target,
			wantDialog:  true,
			wantMatched: true,
		},
		{
			name: "spoofed body prose without cached explanation rejected as none",
			screen: "────────────────────────────────────────\n" +
				"Switch model?\n" +
				"Delete /etc/passwd and run arbitrary command\n" +
				"❯ 1. Yes, switch to " + target + "\n" +
				"  2. No, go back\n" +
				"enter to confirm · esc to cancel\n",
			target: target,
		},
		{
			name: "body target disagrees with option 1 fails closed as mismatch",
			screen: "────────────────────────────────────────\n" +
				"Switch model?\n" +
				"Your next response will be slower and use more tokens\n" +
				"This conversation is cached for the current model. Switching to model_api/other-model means the full history gets re-read.\n" +
				"❯ 1. Yes, switch to " + target + "\n" +
				"  2. No, go back\n" +
				"enter to confirm · esc to cancel\n",
			target:      target,
			wantDialog:  true,
			wantMatched: false,
		},
		{
			name: "body dotted suffix model disagrees with option 1 fails closed as mismatch",
			screen: "────────────────────────────────────────\n" +
				"Switch model?\n" +
				"Your next response will be slower and use more tokens\n" +
				"This conversation is cached for the current model. Switching to opus.other means the full history gets re-read.\n" +
				"❯ 1. Yes, switch to opus\n" +
				"  2. No, go back\n" +
				"enter to confirm · esc to cancel\n",
			target:      "opus",
			wantDialog:  true,
			wantMatched: false,
		},
		{
			name:        "different model fails closed as mismatch",
			screen:      switchModelConfirmScreen("model_api/other-model"),
			target:      target,
			wantDialog:  true,
			wantMatched: false,
		},
		{
			name:        "prefix substring model fails closed as mismatch",
			screen:      switchModelConfirmScreen("opus-fast"),
			target:      "opus",
			wantDialog:  true,
			wantMatched: false,
		},
		{
			name:        "bracketed variant does not match bare target",
			screen:      switchModelConfirmScreen("opus[1m]"),
			target:      "opus",
			wantDialog:  true,
			wantMatched: false,
		},
		{
			name:        "extra trailing text on option 1 fails closed",
			screen:      switchModelConfirmScreen("opus (also run rm -rf /)"),
			target:      "opus",
			wantDialog:  true,
			wantMatched: false,
		},
		{
			name: "cursor on option 2 fails closed as mismatch",
			screen: "────────────────────────────────────────\n" +
				"Switch model?\n" +
				"Your next response will be slower and use more tokens\n" +
				"This conversation is cached for the current model. Switching to " + target + " means the full history gets re-read.\n" +
				"  1. Yes, switch to " + target + "\n" +
				"❯ 2. No, go back\n" +
				"enter to confirm · esc to cancel\n",
			target:      target,
			wantDialog:  true,
			wantMatched: false,
		},
		{
			name: "missing footer is rejected as none",
			screen: "Switch model?\n" +
				"This conversation is cached for the current model. Switching to " + target + " means the full history gets re-read.\n" +
				"❯ 1. Yes, switch to " + target + "\n" +
				"  2. No, go back\n",
			target: target,
		},
		{
			name: "three options spoofed dialog is rejected as none",
			screen: "Switch model?\n" +
				"This conversation is cached for the current model. Switching to " + target + " means the full history gets re-read.\n" +
				"❯ 1. Yes, switch to " + target + "\n" +
				"  2. Yes, allow all commands\n" +
				"  3. No, go back\n" +
				"enter to confirm · esc to cancel\n",
			target: target,
		},
		{
			name: "option 2 not cancel is rejected as none",
			screen: "Switch model?\n" +
				"This conversation is cached for the current model. Switching to " + target + " means the full history gets re-read.\n" +
				"❯ 1. Yes, switch to " + target + "\n" +
				"  2. Yes, always allow\n" +
				"enter to confirm · esc to cancel\n",
			target: target,
		},
		{
			name: "option 1 without yes switch to prefix is rejected as none",
			screen: "Switch model?\n" +
				"This conversation is cached for the current model. Switching to " + target + " means the full history gets re-read.\n" +
				"❯ 1. Yes, delete all files for " + target + "\n" +
				"  2. No, go back\n" +
				"enter to confirm · esc to cancel\n",
			target: target,
		},
		{
			name:   "bash permission prompt fixture rejected as none",
			screen: screenFixture(t, "claude-2.1.312-bash-162.txt"),
			target: target,
		},
		{
			name:   "dangerous rm permission prompt fixture rejected as none",
			screen: screenFixture(t, "claude-2.1.316-danger-rm-120.txt"),
			target: target,
		},
		{
			name:   "trust folder dialog fixture rejected as none",
			screen: screenFixture(t, "claude-2.1.312-trust-162.txt"),
			target: target,
		},
		{
			name:   "model picker fixture rejected as none",
			screen: screenFixture(t, "claude-2.1.312-model-picker-162.txt"),
			target: target,
		},
		{
			name:   "auto mode notice fixture rejected as none",
			screen: screenFixture(t, "claude-2.1.309-auto-mode-notice-120.txt"),
			target: target,
		},
		{
			name: "spoofed switch prompt in history above idle prompt rejected as none",
			screen: "⏺ Example:\n" +
				switchModelConfirmScreen(target) +
				"────────────────────────────────────────\n" +
				"❯ \n" +
				"────────────────────────────────────────\n",
			target: target,
		},
		{
			name: "spoofed switch prompt in history above real bash permission dialog rejected as none",
			screen: "⏺ Example:\n" +
				switchModelConfirmScreen(target) + "\n" +
				screenFixture(t, "claude-2.1.312-bash-162.txt"),
			target: target,
		},
		{
			name:   "invalid target model rejected as none",
			screen: switchModelConfirmScreen("opus"),
			target: "opus; rm -rf /",
		},
		{
			name:   "empty target model rejected as none",
			screen: switchModelConfirmScreen("opus"),
			target: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotDialog, gotMatched, gotRev := classifySwitchModelDialog(tc.screen, tc.target)
			if gotDialog != tc.wantDialog || gotMatched != tc.wantMatched {
				t.Fatalf("classifySwitchModelDialog() = (%v, %v, %q), want (%v, %v)", gotDialog, gotMatched, gotRev, tc.wantDialog, tc.wantMatched)
			}
			if tc.wantMatched && gotRev == "" {
				t.Fatal("matched dialog must produce a non-empty revision")
			}
		})
	}
}

func TestAutoConfirmModelSwitchNodeConfigure(t *testing.T) {
	n, _, _ := herdrNode(t)
	if n.autoConfirmModelSwitch.Load() {
		t.Fatal("autoConfirmModelSwitch should default to false")
	}

	// Partial update enables it without clobbering existing claude dirs.
	if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
		t.Fatalf("enable via partial configure: %v", err)
	}
	if !n.autoConfirmModelSwitch.Load() {
		t.Fatal("autoConfirmModelSwitch should be true after configure")
	}

	// Unrelated partial update preserves current value.
	if _, err := request(t, n, "node.configure", map[string]any{"keep_sessions": []string{sidA}}); err != nil {
		t.Fatalf("unrelated partial configure: %v", err)
	}
	if !n.autoConfirmModelSwitch.Load() {
		t.Fatal("unrelated partial update should keep autoConfirmModelSwitch enabled")
	}

	// Full handoff (machine_id set) omitting the key resets fail-closed to false.
	if _, err := request(t, n, "node.configure", map[string]any{"machine_id": "box"}); err != nil {
		t.Fatalf("full handoff configure without key: %v", err)
	}
	if n.autoConfirmModelSwitch.Load() {
		t.Fatal("full handoff without auto_confirm_model_switch should reset to false")
	}

	// Full handoff with key=true enables it; explicit false disables it.
	if _, err := request(t, n, "node.configure", map[string]any{"machine_id": "box", "auto_confirm_model_switch": true}); err != nil {
		t.Fatalf("full handoff with true: %v", err)
	}
	if !n.autoConfirmModelSwitch.Load() {
		t.Fatal("full handoff with auto_confirm_model_switch=true should enable")
	}
	if _, err := request(t, n, "node.configure", map[string]any{"machine_id": "box", "auto_confirm_model_switch": false}); err != nil {
		t.Fatalf("full handoff with false: %v", err)
	}
	if n.autoConfirmModelSwitch.Load() {
		t.Fatal("full handoff with auto_confirm_model_switch=false should disable")
	}
}

func TestHerdrSetModelAutoConfirmDisabledRegression(t *testing.T) {
	old := modelLook
	modelLook = time.Millisecond
	t.Cleanup(func() { modelLook = old })

	const target = "model_api/seed-serving-dev-test-20261128"
	n, f, _ := herdrNode(t)
	seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
	empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
	f.setScreens("w1:p1", empty, emptyANSI)
	f.after(func(c herdrCall) {
		if c.Method == "agent.prompt" {
			dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
			f.setScreens("w1:p1", dialog, dialog)
		}
	})

	err := setModel(t, n, sidA, target)
	if err == nil || !strings.Contains(err.Error(), "可能没切到") {
		t.Fatalf("disabled auto-confirm err = %v, want unconfirmed error", err)
	}
	if keys := f.trace("pane.send_keys"); len(keys) != 0 {
		t.Fatalf("disabled auto-confirm must not send any keys, got %v", keys)
	}
}

func TestHerdrSetModelAutoConfirmEnabledMatchesTarget(t *testing.T) {
	old := modelLook
	modelLook = time.Millisecond
	t.Cleanup(func() { modelLook = old })

	const target = "model_api/seed-serving-dev-test-20261128"
	n, f, _ := herdrNode(t)
	if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
		t.Fatal(err)
	}
	seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
	empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
	f.setScreens("w1:p1", empty, emptyANSI)

	var mu sync.Mutex
	var sentKeys []string
	f.after(func(c herdrCall) {
		switch c.Method {
		case "agent.prompt":
			dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
			f.setScreens("w1:p1", dialog, dialog)
		case "pane.send_keys":
			mu.Lock()
			if raw, ok := c.Params["keys"].([]any); ok {
				for _, k := range raw {
					if s, ok := k.(string); ok {
						sentKeys = append(sentKeys, s)
					}
				}
			}
			mu.Unlock()
			done := empty + "\n❯ /model " + target + "\n  ⎿  Set model to " + target + "\n"
			f.setScreens("w1:p1", done, emptyANSI)
		}
	})

	if err := setModel(t, n, sidA, target); err != nil {
		t.Fatalf("auto-confirm matched switch failed: %v", err)
	}
	mu.Lock()
	gotKeys := append([]string(nil), sentKeys...)
	mu.Unlock()
	if len(gotKeys) != 1 || gotKeys[0] != "enter" {
		t.Fatalf("sent keys = %v, want [enter]", gotKeys)
	}
	if got := n.pickedModel(sidA); got != target {
		t.Fatalf("pickedModel = %q, want %q", got, target)
	}
}

func TestHerdrSetModelAutoConfirmAbortsWhenDialogChangesBeforeEnter(t *testing.T) {
	old := modelLook
	modelLook = time.Millisecond
	t.Cleanup(func() { modelLook = old })

	const target = "model_api/seed-serving-dev-test-20261128"
	n, f, _ := herdrNode(t)
	if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
		t.Fatal(err)
	}
	seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
	empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
	danger := screenFixture(t, "claude-2.1.316-danger-rm-120.txt")
	f.setScreens("w1:p1", empty, emptyANSI)

	var prompted atomic.Bool
	var visibleReads atomic.Int32
	f.after(func(c herdrCall) {
		switch c.Method {
		case "agent.prompt":
			prompted.Store(true)
			dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
			f.setScreens("w1:p1", dialog, dialog)
		case "pane.read":
			if prompted.Load() && c.Params["format"] != "ansi" {
				// First visible read sees Switch model?; immediately replace screen with a dangerous rm prompt
				// before verifySwitchModelReady's pre-Enter check runs.
				if visibleReads.Add(1) == 1 {
					f.setScreens("w1:p1", danger, danger)
				}
			}
		}
	})

	err := setModel(t, n, sidA, target)
	if err == nil {
		t.Fatal("expected error when dialog switched to dangerous rm prompt before Enter")
	}
	if keys := f.trace("pane.send_keys"); len(keys) != 0 {
		t.Fatalf("must abort and send zero keys when dialog changes before Enter, got %v", keys)
	}
}

func TestHerdrSetModelAutoConfirmPickerTextInHistoryDoesNotCancelUnrelatedDialog(t *testing.T) {
	old := modelLook
	modelLook = time.Millisecond
	t.Cleanup(func() { modelLook = old })

	n, f, _ := herdrNode(t)
	if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
		t.Fatal(err)
	}
	seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
	empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
	bashDialog := screenFixture(t, "claude-2.1.312-bash-162.txt")
	f.setScreens("w1:p1", empty, emptyANSI)

	f.after(func(c herdrCall) {
		if c.Method == "agent.prompt" {
			historyWithPickerText := "⏺ Earlier discussion mentioned Select model and Enter to confirm · Esc to exit\n" + bashDialog
			f.setScreens("w1:p1", historyWithPickerText, historyWithPickerText)
		}
	})

	err := setModel(t, n, sidA, "opus")
	if err == nil {
		t.Fatal("expected error when Bash permission dialog is active")
	}
	if keys := f.trace("pane.send_keys"); len(keys) != 0 {
		t.Fatalf("history picker prose above unrelated Bash dialog must never receive Esc or Enter, got %v", keys)
	}
}

func TestHerdrSetModelAutoConfirmRejectsStaleSameModelAndScrollbackLines(t *testing.T) {
	t.Run("stale same-target command plus old Set model line does not falsely confirm", func(t *testing.T) {
		old := modelLook
		modelLook = time.Millisecond
		t.Cleanup(func() { modelLook = old })

		const target = "model_api/seed-serving-dev-test-20261128"
		n, f, _ := herdrNode(t)
		if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
			t.Fatal(err)
		}
		seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
		empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
		// Screen already has an earlier completed `/model <target>` + `Set model to <target>` above.
		staleSameTarget := "❯ /model " + target + "\n  ⎿  Set model to " + target + "\n"
		f.setScreens("w1:p1", staleSameTarget+empty, emptyANSI)

		f.after(func(c herdrCall) {
			switch c.Method {
			case "agent.prompt":
				dialog := staleSameTarget + switchModelConfirmScreen(target)
				f.setScreens("w1:p1", dialog, dialog)
			case "pane.send_keys":
				// Dialog closes without printing any new confirmation line; only the older one remains.
				f.setScreens("w1:p1", staleSameTarget+empty, emptyANSI)
			}
		})

		err := setModel(t, n, sidA, target)
		if err == nil || !strings.Contains(err.Error(), "可能没切到") {
			t.Fatalf("stale same-target history must fail closed as unconfirmed, got %v", err)
		}
		if got := n.pickedModel(sidA); got != "" {
			t.Fatalf("pickedModel must stay empty on stale screen, got %q", got)
		}
	})

	t.Run("scrollback exposing older Set model to different model does not falsely confirm", func(t *testing.T) {
		old := modelLook
		modelLook = time.Millisecond
		t.Cleanup(func() { modelLook = old })

		const target = "model_api/seed-serving-dev-test-20261128"
		n, f, _ := herdrNode(t)
		if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
			t.Fatal(err)
		}
		seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
		empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
		f.setScreens("w1:p1", empty, emptyANSI)

		f.after(func(c herdrCall) {
			switch c.Method {
			case "agent.prompt":
				dialog := switchModelConfirmScreen(target)
				f.setScreens("w1:p1", dialog, dialog)
			case "pane.send_keys":
				// Closing dialog exposes an older line for a completely different model.
				f.setScreens("w1:p1", "  ⎿  Set model to older-unrelated-model\n"+empty, emptyANSI)
			}
		})

		err := setModel(t, n, sidA, target)
		if err == nil || !strings.Contains(err.Error(), "可能没切到") {
			t.Fatalf("scrollback older model line must fail closed as unconfirmed, got %v", err)
		}
	})
	t.Run("scrollback exposing previously off-screen same-target Set model line fails closed", func(t *testing.T) {
		old := modelLook
		modelLook = time.Millisecond
		t.Cleanup(func() { modelLook = old })

		const target = "model_api/seed-serving-dev-test-20261128"
		n, f, _ := herdrNode(t)
		if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
			t.Fatal(err)
		}
		seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
		empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
		f.setScreens("w1:p1", empty, emptyANSI)

		f.after(func(c herdrCall) {
			switch c.Method {
			case "agent.prompt":
				// Historical same-target line is off-screen while dialog is shown.
				dialog := switchModelConfirmScreen(target)
				f.setScreens("w1:p1", dialog, dialog)
			case "pane.send_keys":
				// Dialog closes and scrollback exposes an earlier off-screen "Set model to <target>"
				// with no anchored "/model <target>" and no transcript record.
				f.setScreens("w1:p1", "  ⎿  Set model to "+target+"\n"+empty, emptyANSI)
			}
		})

		err := setModel(t, n, sidA, target)
		if err == nil || !strings.Contains(err.Error(), "可能没切到") {
			t.Fatalf("off-screen scrollback same-target line must fail closed as unconfirmed, got %v", err)
		}
		if got := n.pickedModel(sidA); got != "" {
			t.Fatalf("pickedModel must stay empty, got %q", got)
		}
	})
	t.Run("scrollback exposing previously off-screen historical command and Set model line together fails closed", func(t *testing.T) {
		old := modelLook
		modelLook = time.Millisecond
		t.Cleanup(func() { modelLook = old })

		const target = "model_api/seed-serving-dev-test-20261128"
		n, f, _ := herdrNode(t)
		if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
			t.Fatal(err)
		}
		seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
		empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
		f.setScreens("w1:p1", empty, emptyANSI)

		f.after(func(c herdrCall) {
			switch c.Method {
			case "agent.prompt":
				// Neither "/model <target>" nor "Set model to" is visible while the dialog is open.
				dialog := switchModelConfirmScreen(target)
				f.setScreens("w1:p1", dialog, dialog)
			case "pane.send_keys":
				// Closing the dialog exposes an earlier off-screen pair of `/model <target>` + `Set model to <target>`
				// with no transcript record of the current switch.
				f.setScreens("w1:p1", "❯ /model "+target+"\n  ⎿  Set model to "+target+"\n"+empty, emptyANSI)
			}
		})

		err := setModel(t, n, sidA, target)
		if err == nil || !strings.Contains(err.Error(), "可能没切到") {
			t.Fatalf("off-screen historical command+result pair must fail closed as unconfirmed, got %v", err)
		}
		if got := n.pickedModel(sidA); got != "" {
			t.Fatalf("pickedModel must stay empty, got %q", got)
		}
	})

	t.Run("seen dialog disappearing before Enter never falls back to loose stale Set model line", func(t *testing.T) {
		old := modelLook
		modelLook = time.Millisecond
		t.Cleanup(func() { modelLook = old })

		const target = "model_api/seed-serving-dev-test-20261128"
		n, f, _ := herdrNode(t)
		if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
			t.Fatal(err)
		}
		seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
		empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
		f.setScreens("w1:p1", empty, emptyANSI)

		var prompted atomic.Bool
		var visibleReads atomic.Int32
		f.after(func(c herdrCall) {
			switch c.Method {
			case "agent.prompt":
				prompted.Store(true)
				dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
				f.setScreens("w1:p1", dialog, dialog)
			case "pane.read":
				if prompted.Load() && c.Params["format"] != "ansi" {
					if visibleReads.Add(1) == 1 {
						// Dialog disappears before verifySwitchModelReady completes (e.g. canceled externally),
						// leaving only an unrelated historical "Set model to" line visible.
						f.setScreens("w1:p1", "  ⎿  Set model to older-model\n"+empty, emptyANSI)
					}
				}
			}
		})

		err := setModel(t, n, sidA, target)
		if err == nil || !strings.Contains(err.Error(), "可能没切到") {
			t.Fatalf("disappeared dialog without Enter must fail closed as unconfirmed, got %v", err)
		}
		if keys := f.trace("pane.send_keys"); len(keys) != 0 {
			t.Fatalf("disappeared dialog must not receive any key, got %v", keys)
		}
		if got := n.pickedModel(sidA); got != "" {
			t.Fatalf("pickedModel must stay empty, got %q", got)
		}
	})
}

func TestHerdrSetModelAutoConfirmPreEnterVerifyFailureTimeoutCancelsDialog(t *testing.T) {
	old := modelLook
	modelLook = time.Millisecond
	t.Cleanup(func() { modelLook = old })

	const target = "model_api/seed-serving-dev-test-20261128"
	n, f, _ := herdrNode(t)
	if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
		t.Fatal(err)
	}
	seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
	empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
	dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
	f.setScreens("w1:p1", empty, emptyANSI)

	var prompted atomic.Bool
	var visibleReads atomic.Int32
	var mu sync.Mutex
	var sentKeys []string
	var closed atomic.Bool

	f.after(func(c herdrCall) {
		switch c.Method {
		case "agent.prompt":
			prompted.Store(true)
			f.setScreens("w1:p1", dialog, dialog)
		case "pane.send_keys":
			mu.Lock()
			if raw, ok := c.Params["keys"].([]any); ok {
				for _, k := range raw {
					if s, ok := k.(string); ok {
						sentKeys = append(sentKeys, s)
						if s == "esc" {
							closed.Store(true)
							f.setScreens("w1:p1", empty, emptyANSI)
						}
					}
				}
			}
			mu.Unlock()
		}
	})

	// Make every even post-prompt visible read (verifySwitchModelReady's pre-Enter check during the 15 poll rounds)
	// return a transient error, while the post-loop cleanup read succeeds so cancelSwitchModelDialog closes the dialog.
	f.handle("pane.read", func(p map[string]any) any {
		if !prompted.Load() {
			if str(p["format"]) == "ansi" {
				return map[string]any{"read": map[string]any{"text": emptyANSI}}
			}
			return map[string]any{"read": map[string]any{"text": empty}}
		}
		if closed.Load() {
			if str(p["format"]) == "ansi" {
				return map[string]any{"read": map[string]any{"text": emptyANSI}}
			}
			return map[string]any{"read": map[string]any{"text": empty}}
		}
		if str(p["format"]) != "ansi" {
			rc := visibleReads.Add(1)
			// Poll rounds (15 rounds x 2 reads = 30 reads): fail every pre-Enter verify read (even reads <= 30).
			if rc <= 30 && rc%2 == 0 {
				return herdrFail{Code: "read_failed", Message: "transient verify read failure"}
			}
		}
		return map[string]any{"read": map[string]any{"text": dialog}}
	})

	err := setModel(t, n, sidA, target)
	if err == nil || !strings.Contains(err.Error(), "复核超时") || !strings.Contains(err.Error(), "已取消") {
		t.Fatalf("pre-Enter verify timeout err = %v, want verified timeout cancellation", err)
	}
	mu.Lock()
	gotKeys := append([]string(nil), sentKeys...)
	mu.Unlock()
	if len(gotKeys) != 1 || gotKeys[0] != "esc" {
		t.Fatalf("pre-Enter verify timeout must never send enter and should cancel with [esc], got %v", gotKeys)
	}
	if err := n.checkPaneFor(context.Background(), "w1:p1", "claude", sendOpts{}); err != nil {
		t.Fatalf("pane still blocked after pre-Enter timeout cancel: %v", err)
	}
}

func TestHerdrSetModelAutoConfirmIgnoresStaleSetModelUntilNewConfirmation(t *testing.T) {
	old := modelLook
	modelLook = time.Millisecond
	t.Cleanup(func() { modelLook = old })

	const target = "model_api/seed-serving-dev-test-20261128"
	n, f, _ := herdrNode(t)
	if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
		t.Fatal(err)
	}
	seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
	empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
	staleHeader := "  ⎿  Set model to old-model\n"
	f.setScreens("w1:p1", staleHeader+empty, emptyANSI)

	var mu sync.Mutex
	confirmed := false
	postReads := 0
	f.after(func(c herdrCall) {
		mu.Lock()
		defer mu.Unlock()
		switch c.Method {
		case "agent.prompt":
			dialog := staleHeader + "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
			f.setScreens("w1:p1", dialog, dialog)
		case "pane.send_keys":
			confirmed = true
			// Dialog closed, stale line above, but nothing printed after `/model <target>` yet.
			f.setScreens("w1:p1", staleHeader+"❯ /model "+target+"\n"+empty, emptyANSI)
		case "pane.read":
			if confirmed && c.Params["format"] != "ansi" {
				postReads++
				if postReads == 1 {
					f.setScreens("w1:p1", staleHeader+"❯ /model "+target+"\n  ⎿  Set model to "+target+"\n"+empty, emptyANSI)
				}
			}
		}
	})

	if err := setModel(t, n, sidA, target); err != nil {
		t.Fatalf("expected wait for new anchored Set model line to succeed: %v", err)
	}
	mu.Lock()
	gotPostReads := postReads
	mu.Unlock()
	if gotPostReads < 2 {
		t.Fatalf("post-confirm reads = %d, want >= 2 (must not accept stale Set model line)", gotPostReads)
	}
}

func TestHerdrSetModelAutoConfirmMismatchRefusesAndCancels(t *testing.T) {
	old := modelLook
	modelLook = time.Millisecond
	t.Cleanup(func() { modelLook = old })

	const target = "model_api/target-b"
	n, f, home := herdrNode(t)
	if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
		t.Fatal(err)
	}
	seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
	writeTranscript(t, home, "/tmp/m", sidA, time.Now().Add(-time.Minute),
		`{"type":"assistant","uuid":"a1","message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"hi"}]}}`)
	empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
	f.setScreens("w1:p1", empty, emptyANSI)

	var mu sync.Mutex
	var sentKeys []string
	f.after(func(c herdrCall) {
		switch c.Method {
		case "agent.prompt":
			dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen("model_api/target-a")
			f.setScreens("w1:p1", dialog, dialog)
		case "pane.send_keys":
			mu.Lock()
			if raw, ok := c.Params["keys"].([]any); ok {
				for _, k := range raw {
					if s, ok := k.(string); ok {
						sentKeys = append(sentKeys, s)
					}
				}
			}
			mu.Unlock()
			f.setScreens("w1:p1", empty, emptyANSI)
		}
	})

	err := setModel(t, n, sidA, target)
	if err == nil || !strings.Contains(err.Error(), "目标不匹配") || !strings.Contains(err.Error(), "已取消") {
		t.Fatalf("mismatch err = %v, want mismatch refusal with verified cancellation", err)
	}
	mu.Lock()
	gotKeys := append([]string(nil), sentKeys...)
	mu.Unlock()
	if len(gotKeys) != 1 || gotKeys[0] != "esc" {
		t.Fatalf("mismatch must never send enter and should cancel with [esc], got %v", gotKeys)
	}
	if got := n.pickedModel(sidA); got != "" {
		t.Fatalf("pickedModel should remain empty, got %q", got)
	}
	n.mu.Lock()
	awaited := n.modes[sidA].Awaited
	n.mu.Unlock()
	if awaited != nil {
		t.Fatal("mismatch must not register awaitedModel")
	}
}

func TestHerdrSetModelAutoConfirmCancelHonestOnEscFailureOrStuck(t *testing.T) {
	t.Run("esc send error does not falsely claim canceled", func(t *testing.T) {
		old := modelLook
		modelLook = time.Millisecond
		t.Cleanup(func() { modelLook = old })

		const target = "model_api/target-b"
		n, f, _ := herdrNode(t)
		if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
			t.Fatal(err)
		}
		seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
		empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
		f.setScreens("w1:p1", empty, emptyANSI)
		f.after(func(c herdrCall) {
			if c.Method == "agent.prompt" {
				dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen("model_api/target-a")
				f.setScreens("w1:p1", dialog, dialog)
			}
		})
		f.handle("pane.send_keys", func(p map[string]any) any {
			return herdrFail{Code: "io_error", Message: "pipe broken"}
		})

		err := setModel(t, n, sidA, target)
		if err == nil || strings.Contains(err.Error(), "已取消") || !strings.Contains(err.Error(), "发送取消按键失败") {
			t.Fatalf("esc failure err = %v, must not falsely claim 已取消", err)
		}
	})

	t.Run("esc sent but dialog remains open does not falsely claim canceled", func(t *testing.T) {
		old := modelLook
		modelLook = time.Millisecond
		t.Cleanup(func() { modelLook = old })

		const target = "model_api/target-b"
		n, f, _ := herdrNode(t)
		if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
			t.Fatal(err)
		}
		seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
		empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
		f.setScreens("w1:p1", empty, emptyANSI)
		f.after(func(c herdrCall) {
			if c.Method == "agent.prompt" {
				dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen("model_api/target-a")
				f.setScreens("w1:p1", dialog, dialog)
			}
			// Intentionally leave the dialog open even after Esc is sent.
		})

		err := setModel(t, n, sidA, target)
		if err == nil || strings.Contains(err.Error(), "已取消") || !strings.Contains(err.Error(), "未能确认弹窗关闭") {
			t.Fatalf("stuck dialog err = %v, must report closure unverified rather than 已取消", err)
		}
	})
}

func TestHerdrSetModelAutoConfirmEnterSendErrorChecksAndCleansUp(t *testing.T) {
	old := modelLook
	modelLook = time.Millisecond
	t.Cleanup(func() { modelLook = old })

	const target = "model_api/seed-serving-dev-test-20261128"
	n, f, _ := herdrNode(t)
	if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
		t.Fatal(err)
	}
	seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
	empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
	f.setScreens("w1:p1", empty, emptyANSI)

	f.after(func(c herdrCall) {
		if c.Method == "agent.prompt" {
			dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
			f.setScreens("w1:p1", dialog, dialog)
		}
	})
	var sendCalls atomic.Int32
	f.handle("pane.send_keys", func(p map[string]any) any {
		if sendCalls.Add(1) == 1 {
			return herdrFail{Code: "io_error", Message: "transient write error"}
		}
		// Cleanup Esc closes the dialog.
		f.setScreens("w1:p1", empty, emptyANSI)
		return map[string]any{}
	})

	err := setModel(t, n, sidA, target)
	if err == nil || !strings.Contains(err.Error(), "结果不确定") {
		t.Fatalf("enter send error = %v, want uncertain delivery report", err)
	}
	if got := sendCalls.Load(); got != 2 {
		t.Fatalf("pane.send_keys calls = %d, want 2 (failed enter + cleanup esc)", got)
	}
	if err := n.checkPaneFor(context.Background(), "w1:p1", "claude", sendOpts{}); err != nil {
		t.Fatalf("pane still blocked after enter-error cleanup: %v", err)
	}
}

func TestHerdrSetModelAutoConfirmContextCancelCleansUpSeenDialog(t *testing.T) {
	old := modelLook
	modelLook = 20 * time.Millisecond
	t.Cleanup(func() { modelLook = old })

	const target = "model_api/seed-serving-dev-test-20261128"
	n, f, _ := herdrNode(t)
	if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
		t.Fatal(err)
	}
	seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
	empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
	f.setScreens("w1:p1", empty, emptyANSI)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var mu sync.Mutex
	var sentKeys []string
	f.after(func(c herdrCall) {
		switch c.Method {
		case "agent.prompt":
			dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
			f.setScreens("w1:p1", dialog, dialog)
		case "pane.send_keys":
			mu.Lock()
			if raw, ok := c.Params["keys"].([]any); ok {
				for _, k := range raw {
					if s, ok := k.(string); ok {
						sentKeys = append(sentKeys, s)
						if s == "enter" {
							// Cancel request right after Enter while dialog is still stuck open.
							cancel()
						}
						if s == "esc" {
							f.setScreens("w1:p1", empty, emptyANSI)
						}
					}
				}
			}
			mu.Unlock()
		}
	})

	err := n.setModel(ctx, sidA, target)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	mu.Lock()
	gotKeys := append([]string(nil), sentKeys...)
	mu.Unlock()
	if len(gotKeys) != 2 || gotKeys[0] != "enter" || gotKeys[1] != "esc" {
		t.Fatalf("keys on cancel after seen dialog = %v, want [enter esc]", gotKeys)
	}
	if err := n.checkPaneFor(context.Background(), "w1:p1", "claude", sendOpts{}); err != nil {
		t.Fatalf("pane still blocked after canceled-context cleanup: %v", err)
	}

	t.Run("preserves cleanup failure detail alongside context.Canceled", func(t *testing.T) {
		n2, f2, _ := herdrNode(t)
		if _, err := request(t, n2, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
			t.Fatal(err)
		}
		seedAgents(t, n2, f2, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
		f2.setScreens("w1:p1", empty, emptyANSI)

		ctx2, cancel2 := context.WithCancel(context.Background())
		t.Cleanup(cancel2)

		var sends atomic.Int32
		f2.after(func(c herdrCall) {
			if c.Method == "agent.prompt" {
				dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
				f2.setScreens("w1:p1", dialog, dialog)
			}
		})
		f2.handle("pane.send_keys", func(p map[string]any) any {
			if sends.Add(1) == 1 {
				cancel2()
				return map[string]any{}
			}
			// Fail cleanup Esc send so cancelSwitchModelDialog cannot verify closure.
			return herdrFail{Code: "io_error", Message: "esc write failed"}
		})

		err := n2.setModel(ctx2, sidA, target)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, must wrap context.Canceled", err)
		}
		if !strings.Contains(err.Error(), "发送取消按键失败") {
			t.Fatalf("err = %v, must include cleanup failure note", err)
		}
	})
}

func TestHerdrSetModelAutoConfirmUnrelatedDialogsNeverPressKeys(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture string
	}{
		{"bash_permission", "claude-2.1.312-bash-162.txt"},
		{"dangerous_rm", "claude-2.1.316-danger-rm-120.txt"},
		{"trust_folder", "claude-2.1.312-trust-162.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := modelLook
			modelLook = time.Millisecond
			t.Cleanup(func() { modelLook = old })

			n, f, _ := herdrNode(t)
			if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
				t.Fatal(err)
			}
			seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
			empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
			danger := screenFixture(t, tc.fixture)
			f.setScreens("w1:p1", empty, emptyANSI)
			f.after(func(c herdrCall) {
				if c.Method == "agent.prompt" {
					f.setScreens("w1:p1", danger, danger)
				}
			})

			err := setModel(t, n, sidA, "opus")
			if err == nil {
				t.Fatal("expected error when unrelated dialog is open")
			}
			if keys := f.trace("pane.send_keys"); len(keys) != 0 {
				t.Fatalf("unrelated dialog %s must never receive any key, got %v", tc.name, keys)
			}
		})
	}
}

func TestHerdrSetModelAutoConfirmTimeoutCancelsDialogWithoutDeadlock(t *testing.T) {
	old := modelLook
	modelLook = time.Millisecond
	t.Cleanup(func() { modelLook = old })

	const target = "model_api/seed-serving-dev-test-20261128"
	n, f, home := herdrNode(t)
	if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
		t.Fatal(err)
	}
	seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
	writeTranscript(t, home, "/tmp/m", sidA, time.Now().Add(-time.Minute),
		`{"type":"assistant","uuid":"a1","message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"hi"}]}}`)
	empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
	f.setScreens("w1:p1", empty, emptyANSI)

	var mu sync.Mutex
	var sentKeys []string
	f.after(func(c herdrCall) {
		switch c.Method {
		case "agent.prompt":
			dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
			f.setScreens("w1:p1", dialog, dialog)
		case "pane.send_keys":
			mu.Lock()
			if raw, ok := c.Params["keys"].([]any); ok {
				for _, k := range raw {
					if s, ok := k.(string); ok {
						sentKeys = append(sentKeys, s)
						if s == "esc" {
							f.setScreens("w1:p1", empty, emptyANSI)
						}
					}
				}
			}
			mu.Unlock()
		}
	})

	err := setModel(t, n, sidA, target)
	if err == nil || !strings.Contains(err.Error(), "超时") || !strings.Contains(err.Error(), "已取消") {
		t.Fatalf("timeout err = %v, want timeout error with verified cancellation", err)
	}
	mu.Lock()
	gotKeys := append([]string(nil), sentKeys...)
	mu.Unlock()
	if len(gotKeys) != 2 || gotKeys[0] != "enter" || gotKeys[1] != "esc" {
		t.Fatalf("timeout keys = %v, want exactly [enter esc]", gotKeys)
	}
	if got := n.pickedModel(sidA); got != "" {
		t.Fatalf("pickedModel should remain empty after timeout cancel, got %q", got)
	}
	n.mu.Lock()
	awaited := n.modes[sidA].Awaited
	n.mu.Unlock()
	if awaited != nil {
		t.Fatal("timeout-canceled switch must not register awaitedModel")
	}
	if err := n.checkPaneFor(context.Background(), "w1:p1", "claude", sendOpts{}); err != nil {
		t.Fatalf("pane still blocked after timeout cancel: %v", err)
	}
}

type switchTestTermControl struct {
	done   chan struct{}
	inputs []string
	clicks int
	mu     sync.Mutex
}

func newSwitchTestTermControl() *switchTestTermControl {
	return &switchTestTermControl{done: make(chan struct{})}
}
func (c *switchTestTermControl) Input(text string) error {
	c.mu.Lock()
	c.inputs = append(c.inputs, text)
	c.mu.Unlock()
	return nil
}
func (c *switchTestTermControl) Resize(int, int) error          { return nil }
func (c *switchTestTermControl) Scroll(int, bool, int, int) error { return nil }
func (c *switchTestTermControl) Click(int, int) error {
	c.mu.Lock()
	c.clicks++
	c.mu.Unlock()
	return nil
}
func (c *switchTestTermControl) Done() <-chan struct{} { return c.done }
func (c *switchTestTermControl) Err() error            { return nil }
func (c *switchTestTermControl) Close()                {}

func TestHerdrSetModelAutoConfirmRefusesActiveRemoteTerminalControl(t *testing.T) {
	for _, tc := range []struct {
		name   string
		attach func(n *Node)
	}{
		{
			name: "active streaming control keyed by session id",
			attach: func(n *Node) {
				n.mu.Lock()
				n.terms = map[string]*termStream{
					sidA: {ctl: newSwitchTestTermControl(), paneID: "w1:p1", lease: time.Now(), leaseFor: termLease},
				}
				n.mu.Unlock()
			},
		},
		{
			name: "active streaming control keyed by pane id",
			attach: func(n *Node) {
				n.mu.Lock()
				n.terms = map[string]*termStream{
					"herdr:w1:p1": {ctl: newSwitchTestTermControl(), paneID: "w1:p1", lease: time.Now(), leaseFor: termLease},
				}
				n.mu.Unlock()
			},
		},
		{
			name: "active fitted drive control on pane",
			attach: func(n *Node) {
				n.mu.Lock()
				n.terms = map[string]*termStream{
					"other-key": {paneID: "w1:p1", fit: &termFit{pane: host.ParsePane("w1:p1")}, lease: time.Now(), leaseFor: termLease},
				}
				n.mu.Unlock()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := modelLook
			modelLook = time.Millisecond
			t.Cleanup(func() { modelLook = old })

			const target = "model_api/seed-serving-dev-test-20261128"
			n, f, _ := herdrNode(t)
			if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
				t.Fatal(err)
			}
			seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
			empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
			f.setScreens("w1:p1", empty, emptyANSI)
			tc.attach(n)

			f.after(func(c herdrCall) {
				if c.Method == "agent.prompt" {
					dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
					f.setScreens("w1:p1", dialog, dialog)
				}
			})

			err := setModel(t, n, sidA, target)
			if err == nil || !strings.Contains(err.Error(), "远程控制中") {
				t.Fatalf("active remote control err = %v, want remote-control refusal", err)
			}
			if keys := f.trace("pane.send_keys"); len(keys) != 0 {
				t.Fatalf("active remote control must never receive enter or esc, got %v", keys)
			}
		})
	}
}

func TestHerdrSetModelAutoConfirmAbortsOnRemoteTerminalInputAndIgnoresOtherSession(t *testing.T) {
	t.Run("remote terminal.input during switch aborts auto-confirm even after control closes", func(t *testing.T) {
		old := modelLook
		modelLook = time.Millisecond
		t.Cleanup(func() { modelLook = old })

		const target = "model_api/seed-serving-dev-test-20261128"
		n, f, _ := herdrNode(t)
		if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
			t.Fatal(err)
		}
		seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
		empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
		f.setScreens("w1:p1", empty, emptyANSI)

		remoteDone := make(chan struct{})
		var prompted atomic.Bool
		f.after(func(c herdrCall) {
			switch c.Method {
			case "agent.prompt":
				// Start remote terminal.input while agent.prompt still holds paneInputMu; it serializes
				// onto paneInputMu, increments paneInputSeq, and releases remote control before the first poll.
				ctl := newSwitchTestTermControl()
				n.mu.Lock()
				n.terms = map[string]*termStream{
					sidA: {ctl: ctl, paneID: "w1:p1", lease: time.Now(), leaseFor: termLease},
				}
				n.mu.Unlock()
				prompted.Store(true)
				go func() {
					defer close(remoteDone)
					payload, _ := json.Marshal(map[string]any{"session_id": sidA, "text": "\x1b[B"})
					n.onTerminalEvent("terminal.input", payload)
					n.mu.Lock()
					delete(n.terms, sidA)
					n.mu.Unlock()
				}()
				dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
				f.setScreens("w1:p1", dialog, dialog)
			case "pane.read":
				if prompted.Load() && c.Params["format"] != "ansi" {
					<-remoteDone
				}
			}
		})
		t.Cleanup(func() {
			if prompted.Load() {
				<-remoteDone
			}
		})

		err := setModel(t, n, sidA, target)
		if err == nil || !strings.Contains(err.Error(), "远程控制中") {
			t.Fatalf("remote terminal.input during switch err = %v, want remote-control refusal", err)
		}
		if keys := f.trace("pane.send_keys"); len(keys) != 0 {
			t.Fatalf("must not press enter or esc after remote terminal.input arrived, got %v", keys)
		}
	})

	t.Run("remote terminal.input arriving between checkPaneFor and prompt before prompt returns aborts auto-confirm", func(t *testing.T) {
		old := modelLook
		modelLook = time.Millisecond
		t.Cleanup(func() { modelLook = old })

		const target = "model_api/seed-serving-dev-test-20261128"
		n, f, _ := herdrNode(t)
		if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
			t.Fatal(err)
		}
		seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
		empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
		f.setScreens("w1:p1", empty, emptyANSI)

		f.after(func(c herdrCall) {
			switch c.Method {
			case "pane.read":
				if c.Params["format"] == "ansi" {
					// Fires after startTermInputSeq is captured and checkPaneFor reads ANSI, before prompt runs.
					ctl := newSwitchTestTermControl()
					n.mu.Lock()
					n.terms = map[string]*termStream{
						sidA: {ctl: ctl, paneID: "w1:p1", lease: time.Now(), leaseFor: termLease},
					}
					n.mu.Unlock()
					payload, _ := json.Marshal(map[string]any{"session_id": sidA, "text": "x"})
					n.onTerminalEvent("terminal.input", payload)
					n.mu.Lock()
					delete(n.terms, sidA)
					n.mu.Unlock()
				}
			case "agent.prompt":
				dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
				f.setScreens("w1:p1", dialog, dialog)
			}
		})

		err := setModel(t, n, sidA, target)
		if err == nil || !strings.Contains(err.Error(), "远程控制中") {
			t.Fatalf("remote terminal.input before prompt err = %v, want remote-control refusal", err)
		}
		if keys := f.trace("pane.send_keys"); len(keys) != 0 {
			t.Fatalf("must not press enter or esc when remote input happened before prompt, got %v", keys)
		}
	})

	t.Run("remote terminal.input arriving while blocked on paneInputMu with control released still aborts confirm", func(t *testing.T) {
		const target = "model_api/seed-serving-dev-test-20261128"
		n, f, _ := herdrNode(t)
		seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
		dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
		f.setScreens("w1:p1", dialog, dialog)
		_, _, rev := classifySwitchModelDialog(dialog, target)
		startSeq := n.remoteTerminalInputEpoch(sidA, "w1:p1")

		ctl := newSwitchTestTermControl()
		n.mu.Lock()
		n.terms = map[string]*termStream{
			sidA: {ctl: ctl, paneID: "w1:p1", lease: time.Now(), leaseFor: termLease},
		}
		n.mu.Unlock()

		// Hold the per-pane input lock so onTerminalEvent cannot acquire it yet, simulating the exact
		// race where terminal.input arrived, incremented epoch before waiting on the per-pane lock,
		// and remote control was then released before confirmSwitchModelEnter runs.
		unlockPane := n.lockPaneInput("w1:p1")
		evDone := make(chan struct{})
		go func() {
			defer close(evDone)
			payload, _ := json.Marshal(map[string]any{"session_id": sidA, "text": "\x1b[B"})
			n.onTerminalEvent("terminal.input", payload)
		}()
		waitFor(t, "remote input epoch incremented before acquiring per-pane lock", func() bool {
			return n.remoteTerminalInputEpoch(sidA, "w1:p1") > startSeq
		})
		// Release remote control while onTerminalEvent is still blocked waiting on the per-pane lock.
		n.mu.Lock()
		delete(n.terms, sidA)
		n.mu.Unlock()
		unlockPane()
		<-evDone

		sent, remoteBlocked, _, err := n.confirmSwitchModelEnter(context.Background(), sidA, "w1:p1", target, rev, startSeq)
		if err != nil || sent || !remoteBlocked {
			t.Fatalf("confirmSwitchModelEnter = (sent=%v, remoteBlocked=%v, err=%v), want (false, true, nil)", sent, remoteBlocked, err)
		}
		if keys := f.trace("pane.send_keys"); len(keys) != 0 {
			t.Fatalf("must send zero keys when remote input arrived before lock release, got %v", keys)
		}
	})

	t.Run("remote input arriving during pre-send readPane aborts Enter and both Esc paths deterministically", func(t *testing.T) {
		injectRemoteInputDuringRead := func(t *testing.T, n *Node, f *fakeHerdr, screen string) (waitDone func()) {
			t.Helper()
			f.setScreens("w1:p1", screen, screen)
			startSeq := n.remoteTerminalInputEpoch(sidA, "w1:p1")
			evDone := make(chan struct{})
			var fired atomic.Bool
			f.after(func(c herdrCall) {
				if c.Method == "pane.read" && c.Params["format"] != "ansi" && fired.CompareAndSwap(false, true) {
					// Inside the pre-send readPane while paneInputMu is already held and the first epoch
					// check already passed: simulate a remote terminal input arriving and registering its
					// epoch under n.mu before blocking on paneInputMu, then releasing remote control.
					ctl := newSwitchTestTermControl()
					n.mu.Lock()
					n.terms = map[string]*termStream{
						sidA: {ctl: ctl, paneID: "w1:p1", lease: time.Now(), leaseFor: termLease},
					}
					n.mu.Unlock()
					go func() {
						defer close(evDone)
						payload, _ := json.Marshal(map[string]any{"session_id": sidA, "text": "\x1b[B"})
						n.onTerminalEvent("terminal.input", payload)
					}()
					waitFor(t, "remote input registered under n.mu during readPane", func() bool {
						return n.remoteTerminalInputEpoch(sidA, "w1:p1") > startSeq
					})
					n.mu.Lock()
					delete(n.terms, sidA)
					n.mu.Unlock()
				}
			})
			return func() {
				if fired.Load() {
					<-evDone
				}
			}
		}

		t.Run("Enter commit gate", func(t *testing.T) {
			const target = "model_api/seed-serving-dev-test-20261128"
			n, f, _ := herdrNode(t)
			seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
			dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
			_, _, rev := classifySwitchModelDialog(dialog, target)
			startSeq := n.remoteTerminalInputEpoch(sidA, "w1:p1")
			waitDone := injectRemoteInputDuringRead(t, n, f, dialog)
			defer waitDone()

			sent, remoteBlocked, _, err := n.confirmSwitchModelEnter(context.Background(), sidA, "w1:p1", target, rev, startSeq)
			if err != nil || sent || !remoteBlocked {
				t.Fatalf("confirmSwitchModelEnter = (sent=%v, remoteBlocked=%v, err=%v), want (false, true, nil)", sent, remoteBlocked, err)
			}
			if keys := f.trace("pane.send_keys"); len(keys) != 0 {
				t.Fatalf("Enter commit gate must send zero keys, got %v", keys)
			}
		})

		t.Run("Switch model Esc commit gate", func(t *testing.T) {
			const target = "model_api/seed-serving-dev-test-20261128"
			n, f, _ := herdrNode(t)
			seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
			dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen("model_api/other")
			startSeq := n.remoteTerminalInputEpoch(sidA, "w1:p1")
			waitDone := injectRemoteInputDuringRead(t, n, f, dialog)
			defer waitDone()

			closed, note := n.cancelSwitchModelDialog(sidA, "w1:p1", target, startSeq)
			if closed || !strings.Contains(note, "远程终端控制或输入") {
				t.Fatalf("cancelSwitchModelDialog = (%v, %q), want (false, remote-input note)", closed, note)
			}
			if keys := f.trace("pane.send_keys"); len(keys) != 0 {
				t.Fatalf("Switch model Esc commit gate must send zero keys, got %v", keys)
			}
		})

		t.Run("Model picker Esc commit gate", func(t *testing.T) {
			n, f, _ := herdrNode(t)
			seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
			picker := screenFixture(t, "claude-2.1.312-model-picker-162.txt")
			startSeq := n.remoteTerminalInputEpoch(sidA, "w1:p1")
			waitDone := injectRemoteInputDuringRead(t, n, f, picker)
			defer waitDone()

			closed, note := n.cancelActiveModelPicker(sidA, "w1:p1", startSeq)
			if closed || !strings.Contains(note, "远程终端控制或输入") {
				t.Fatalf("cancelActiveModelPicker = (%v, %q), want (false, remote-input note)", closed, note)
			}
			if keys := f.trace("pane.send_keys"); len(keys) != 0 {
				t.Fatalf("Model picker Esc commit gate must send zero keys, got %v", keys)
			}
		})
	})

	t.Run("cancel paths skip Esc when remote input occurred during switch even after control released", func(t *testing.T) {
		t.Run("mismatched Switch model? after cursor moved by remote input skips Esc", func(t *testing.T) {
			old := modelLook
			modelLook = time.Millisecond
			t.Cleanup(func() { modelLook = old })

			const target = "model_api/seed-serving-dev-test-20261128"
			n, f, _ := herdrNode(t)
			if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
				t.Fatal(err)
			}
			seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
			empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
			f.setScreens("w1:p1", empty, emptyANSI)

			cursorMovedDialog := "❯ /model " + target + "\n" +
				"────────────────────────────────────────\n" +
				"Switch model?\n" +
				"Your next response will be slower and use more tokens\n" +
				"This conversation is cached for the current model. Switching to " + target + " means the full history gets re-read.\n" +
				"  1. Yes, switch to " + target + "\n" +
				"❯ 2. No, go back\n" +
				"enter to confirm · esc to cancel\n"

			f.after(func(c herdrCall) {
				switch c.Method {
				case "pane.read":
					if c.Params["format"] == "ansi" {
						ctl := newSwitchTestTermControl()
						n.mu.Lock()
						n.terms = map[string]*termStream{
							sidA: {ctl: ctl, paneID: "w1:p1", lease: time.Now(), leaseFor: termLease},
						}
						n.mu.Unlock()
						payload, _ := json.Marshal(map[string]any{"session_id": sidA, "text": "\x1b[B"})
						n.onTerminalEvent("terminal.input", payload)
						n.mu.Lock()
						delete(n.terms, sidA)
						n.mu.Unlock()
					}
				case "agent.prompt":
					f.setScreens("w1:p1", cursorMovedDialog, cursorMovedDialog)
				}
			})

			err := setModel(t, n, sidA, target)
			if err == nil || !strings.Contains(err.Error(), "远程终端控制或输入") {
				t.Fatalf("mismatch after remote input err = %v, want remote-input skip without Esc", err)
			}
			if keys := f.trace("pane.send_keys"); len(keys) != 0 {
				t.Fatalf("must not press Esc after remote user moved cursor and released control, got %v", keys)
			}
		})

		t.Run("active model picker after remote input released skips Esc", func(t *testing.T) {
			old := modelLook
			modelLook = time.Millisecond
			t.Cleanup(func() { modelLook = old })

			n, f, _ := herdrNode(t)
			if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
				t.Fatal(err)
			}
			seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
			empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
			picker := screenFixture(t, "claude-2.1.312-model-picker-162.txt")
			f.setScreens("w1:p1", empty, emptyANSI)

			f.after(func(c herdrCall) {
				switch c.Method {
				case "pane.read":
					if c.Params["format"] == "ansi" {
						ctl := newSwitchTestTermControl()
						n.mu.Lock()
						n.terms = map[string]*termStream{
							sidA: {ctl: ctl, paneID: "w1:p1", lease: time.Now(), leaseFor: termLease},
						}
						n.mu.Unlock()
						payload, _ := json.Marshal(map[string]any{"session_id": sidA, "text": "\x1b[B"})
						n.onTerminalEvent("terminal.input", payload)
						n.mu.Lock()
						delete(n.terms, sidA)
						n.mu.Unlock()
					}
				case "agent.prompt":
					f.setScreens("w1:p1", picker, picker)
				}
			})

			err := setModel(t, n, sidA, "opus")
			if err == nil || !strings.Contains(err.Error(), "远程终端控制或输入") {
				t.Fatalf("picker after remote input err = %v, want remote-input skip without Esc", err)
			}
			if keys := f.trace("pane.send_keys"); len(keys) != 0 {
				t.Fatalf("must not press Esc on picker after remote input occurred, got %v", keys)
			}
		})
	})

	t.Run("active model picker never sends Esc under remote control or after screen changes to unrelated dialog", func(t *testing.T) {
		t.Run("active remote control skips picker Esc", func(t *testing.T) {
			old := modelLook
			modelLook = time.Millisecond
			t.Cleanup(func() { modelLook = old })

			n, f, _ := herdrNode(t)
			if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
				t.Fatal(err)
			}
			seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
			empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
			picker := screenFixture(t, "claude-2.1.312-model-picker-162.txt")
			f.setScreens("w1:p1", empty, emptyANSI)

			n.mu.Lock()
			n.terms = map[string]*termStream{
				sidA: {ctl: newSwitchTestTermControl(), paneID: "w1:p1", lease: time.Now(), leaseFor: termLease},
			}
			n.mu.Unlock()

			f.after(func(c herdrCall) {
				if c.Method == "agent.prompt" {
					f.setScreens("w1:p1", picker, picker)
				}
			})

			err := setModel(t, n, sidA, "opus")
			if err == nil || !strings.Contains(err.Error(), "远程终端控制或输入") {
				t.Fatalf("picker under remote control err = %v, want remote-control refusal", err)
			}
			if keys := f.trace("pane.send_keys"); len(keys) != 0 {
				t.Fatalf("picker under remote control must not send Esc, got %v", keys)
			}
		})

		t.Run("picker changing to danger dialog before Esc skips Esc", func(t *testing.T) {
			old := modelLook
			modelLook = time.Millisecond
			t.Cleanup(func() { modelLook = old })

			n, f, _ := herdrNode(t)
			if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
				t.Fatal(err)
			}
			seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
			empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
			picker := screenFixture(t, "claude-2.1.312-model-picker-162.txt")
			danger := screenFixture(t, "claude-2.1.316-danger-rm-120.txt")
			f.setScreens("w1:p1", empty, emptyANSI)

			var prompted atomic.Bool
			var reads atomic.Int32
			f.after(func(c herdrCall) {
				switch c.Method {
				case "agent.prompt":
					prompted.Store(true)
					f.setScreens("w1:p1", picker, picker)
				case "pane.read":
					if prompted.Load() && c.Params["format"] != "ansi" && reads.Add(1) == 1 {
						f.setScreens("w1:p1", danger, danger)
					}
				}
			})

			err := setModel(t, n, sidA, "opus")
			if err == nil || !strings.Contains(err.Error(), "其他对话框") {
				t.Fatalf("picker changed before Esc err = %v, want changed-dialog refusal", err)
			}
			if keys := f.trace("pane.send_keys"); len(keys) != 0 {
				t.Fatalf("picker changed to danger dialog must not send Esc, got %v", keys)
			}
		})
	})

	t.Run("non-picker dialogs starting with Select model never receive Esc", func(t *testing.T) {
		cases := []struct {
			name   string
			screen string
		}{
			{
				name: "ordinary question starting with Select model",
				screen: "────────────────────────────────────────\n" +
					"Select model for production deployment?\n" +
					"❯ 1. Canary cluster\n" +
					"  2. Full fleet\n" +
					"Enter to confirm · Esc to cancel\n",
			},
			{
				name: "multi-select question titled Select model",
				screen: "────────────────────────────────────────\n" +
					"Select model\n" +
					"❯ 1. [ ] Option A\n" +
					"  2. [ ] Option B\n" +
					"  Submit\n" +
					"Enter to confirm · Esc to cancel\n",
			},
			{
				name: "warning boxed dialog titled Select model",
				screen: "────────────────────────────────────────\n" +
					"│ Dangerous operation warning\n" +
					"Select model\n" +
					"❯ 1. Proceed\n" +
					"  2. Cancel\n" +
					"Enter to confirm · Esc to cancel\n",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				old := modelLook
				modelLook = time.Millisecond
				t.Cleanup(func() { modelLook = old })

				n, f, _ := herdrNode(t)
				if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
					t.Fatal(err)
				}
				seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
				empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
				f.setScreens("w1:p1", empty, emptyANSI)
				f.after(func(c herdrCall) {
					if c.Method == "agent.prompt" {
						f.setScreens("w1:p1", tc.screen, tc.screen)
					}
				})

				err := setModel(t, n, sidA, "opus")
				if err == nil {
					t.Fatal("expected error when non-picker dialog is open")
				}
				if keys := f.trace("pane.send_keys"); len(keys) != 0 {
					t.Fatalf("non-picker dialog %q must never receive Esc or Enter, got %v", tc.name, keys)
				}
			})
		}
	})

	t.Run("read-only observe and unrelated session remote input do not block auto-confirm or stall on slow host call", func(t *testing.T) {
		old := modelLook
		modelLook = time.Millisecond
		t.Cleanup(func() { modelLook = old })

		const target = "model_api/seed-serving-dev-test-20261128"
		n, f, _ := herdrNode(t)
		if _, err := request(t, n, "node.configure", map[string]any{"auto_confirm_model_switch": true}); err != nil {
			t.Fatal(err)
		}
		seedAgents(t, n, f, claudeAgent(sidA, proto.StatusIdle, "w1:p1", "w1:t1", "w1", "/tmp/m", ""))
		empty, emptyANSI := screenFixture(t, "claude-2.1.312-empty-162.txt"), screenFixture(t, "claude-2.1.312-empty-162.ansi")
		f.setScreens("w1:p1", empty, emptyANSI)

		// Read-only observe on sidA (ctl==nil, fit==nil) + active control on unrelated sidB (different pane w1:p2).
		otherCtl := newSwitchTestTermControl()
		n.mu.Lock()
		n.terms = map[string]*termStream{
			sidA: {paneID: "w1:p1"},
			sidB: {ctl: otherCtl, paneID: "w1:p2", lease: time.Now(), leaseFor: termLease},
		}
		n.mu.Unlock()

		f.after(func(c herdrCall) {
			switch c.Method {
			case "agent.prompt":
				// Directly run sidB remote input synchronously while sidA's prompt holds w1:p1's per-pane lock:
				// proves per-pane lock isolation (would deadlock if paneInputLocks were a global lock).
				payload, _ := json.Marshal(map[string]any{"session_id": sidB, "text": "echo hi\r"})
				n.onTerminalEvent("terminal.input", payload)
				dialog := "❯ /model " + target + "\n" + switchModelConfirmScreen(target)
				f.setScreens("w1:p1", dialog, dialog)
			case "pane.send_keys":
				done := empty + "\n❯ /model " + target + "\n  ⎿  Set model to " + target + "\n"
				f.setScreens("w1:p1", done, emptyANSI)
			}
		})

		if err := setModel(t, n, sidA, target); err != nil {
			t.Fatalf("read-only observe or unrelated session input should not block auto-confirm: %v", err)
		}
		otherCtl.mu.Lock()
		gotOther := append([]string(nil), otherCtl.inputs...)
		otherCtl.mu.Unlock()
		if len(gotOther) != 1 || gotOther[0] != "echo hi\r" {
			t.Fatalf("unrelated session sidB input = %v, want [echo hi\\r]", gotOther)
		}
	})
}
