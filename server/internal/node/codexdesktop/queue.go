// Package codexdesktop checks Desktop delivery targets and handles the native queue protocol.
//
//persona:layer library
package codexdesktop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

// HasFlag recognizes a complete option in the bundled CLI help.
func HasFlag(help, flag string) bool {
	for _, field := range strings.Fields(help) {
		field = strings.Trim(field, "[],")
		if field == flag || strings.HasPrefix(field, flag+"=") {
			return true
		}
	}
	return false
}

// AppBundle returns the enclosing macOS app, if any.
func AppBundle(cli string) string {
	for dir := filepath.Dir(cli); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if name := filepath.Base(dir); name == "Codex.app" || name == "ChatGPT.app" {
			return dir
		}
	}
	return ""
}

// Args builds the CLI fallback only when the message identity and input can be preserved.
func Args(help, thread, id string, texts, images []string, legacyOwner func() bool) ([]string, error) {
	if id != "" && !HasFlag(help, "--client-user-message-id") {
		return nil, errors.New("This Codex queue CLI cannot preserve the message ID")
	}
	args := []string{"queue"}
	if HasFlag(help, "--thread") {
		args = append(args, "--thread", thread)
	} else {
		if legacyOwner == nil || !legacyOwner() {
			return nil, errors.New("Legacy Codex queue requires a verified desktop thread owner")
		}
		args = append(args, "--resume", thread)
	}
	for _, path := range images {
		if !HasFlag(help, "--image") {
			return nil, errors.New("This Codex queue CLI cannot deliver these attachments; update Codex")
		}
		args = append(args, "--image", path)
	}
	if id != "" {
		args = append(args, "--client-user-message-id", id)
	}
	text := strings.Join(texts, "\n\n")
	if HasFlag(help, "--message") {
		args = append(args, "--message="+text)
	} else {
		args = append(args, "--", text)
	}
	return args, nil
}

// Receipt checks whether the CLI acknowledged this specific submission.
func Receipt(output, thread, clientID string) bool {
	type receipt struct {
		ID       string `json:"id"`
		Thread   string `json:"threadId"`
		ClientID string `json:"clientUserMessageId"`
	}
	var ack struct {
		QueuedSubmission receipt `json:"queuedSubmission"`
		Result           struct {
			QueuedSubmission receipt `json:"queuedSubmission"`
		} `json:"result"`
	}
	if json.Unmarshal([]byte(output), &ack) == nil {
		r := ack.QueuedSubmission
		if r.ID == "" {
			r = ack.Result.QueuedSubmission
		}
		return r.ID != "" && (r.Thread == "" || r.Thread == thread) && (clientID == "" || r.ClientID == clientID)
	}
	if clientID != "" {
		return false
	}
	switch strings.ToLower(output) {
	case "queued", "message queued", "message queued.":
		return true
	}
	return strings.EqualFold(output, "Queued message for thread "+thread)
}

// Run distinguishes a definite rejection from an uncertain delivery after startup.
func Run(cmd *exec.Cmd, thread, id string) (rejected bool, err error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		return true, fmt.Errorf("Could not start codex queue: %v", err)
	}
	err = cmd.Wait()
	diagnostic := strings.TrimSpace(stderr.String() + "\n" + stdout.String())
	lower := strings.ToLower(diagnostic)
	parserFailure := strings.HasPrefix(lower, "usage:") || strings.HasPrefix(lower, "error: unexpected argument") || strings.HasPrefix(lower, "error: unrecognized subcommand")
	if parserFailure || strings.HasPrefix(lower, "error:") {
		var rejected *exec.ExitError
		if parserFailure && errors.As(err, &rejected) && rejected.ExitCode() == 2 {
			return true, errors.New("Codex queue rejected the command: " + diagnostic)
		}
		return false, fmt.Errorf("Codex queue returned an error or help without a delivery receipt: %s", diagnostic)
	}
	if err != nil {
		// Any failure after startup can follow persistence. Exit code alone is not a receipt.
		return false, fmt.Errorf("codex queue delivery failed: %w: %s", err, diagnostic)
	}
	if !Receipt(strings.TrimSpace(stdout.String()), thread, id) {
		return false, fmt.Errorf("Codex queue returned no matching message receipt: %s", diagnostic)
	}
	return false, nil
}

// CheckSettings rejects a missing row or any mismatch in an explicitly requested setting.
func CheckSettings(found bool, model, effort, savedModel, savedEffort string) error {
	if !found || (model != "" && model != savedModel) || (effort != "" && effort != savedEffort) {
		return errors.New("Codex Desktop did not save the requested model or reasoning effort")
	}
	return nil
}
