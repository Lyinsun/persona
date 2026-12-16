package settings

import "github.com/nwverse/persona/server/internal/i18n"

// SubmitConfirmKey is the persona_settings key for the interactive-TUI
// submission confirmation switch.
const SubmitConfirmKey = "assistant.tui_submit_confirm"

// SubmitConfirmOn is the effective tui_submit_confirm value: the dual-evidence
// confirmation is on unless the owner explicitly set the switch to false.
func SubmitConfirmOn(v *bool) bool { return v == nil || *v }

// SubmitConfirmChangeText is the before→after approval-card line for the switch.
func SubmitConfirmChangeText(lang i18n.Lang, before, after string) string {
	return i18n.T(lang, "assistant-settings_tool.change_tui_submit_confirm", i18n.Args{"before": before, "after": after})
}

// PutInteractivePolicies attaches the interactive-TUI process policies the
// manager attests on every send/warm: whether Claude runs in interactive mode
// and whether the bridge confirms each paste's submission. A caller-set value
// for claude_interactive wins (the manager never overwrites it); the confirm
// flag is always the manager's effective value.
func PutInteractivePolicies(claudeInteractive, submitConfirm bool, p map[string]any) {
	if _, set := p["claude_interactive"]; !set && claudeInteractive {
		p["claude_interactive"] = true
	}
	p["tui_submit_confirm"] = submitConfirm
}

// PutSessionProcessPolicies additionally attaches the follows-setting marker
// used for direction leads and the background supervisor's recovery.
func PutSessionProcessPolicies(claudeInteractive, submitConfirm, supervisor bool, p map[string]any) {
	PutInteractivePolicies(claudeInteractive, submitConfirm, p)
	p["follows_setting"] = supervisor
}
