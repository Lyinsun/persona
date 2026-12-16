package askround

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/nwverse/persona/server/internal/proto"
)

// BranchAskUserTool is the relay tool identifier for non-blocking branch ask_user summaries.
const BranchAskUserTool = "branch_ask_user"

// IsBranchAskSession reports whether sessionID is a non-main conversation.
func IsBranchAskSession(mainID, sessionID string) bool {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return false
	}
	main := strings.TrimSpace(mainID)
	return main == "" || sid != main
}

// BranchAskNoMainMessage returns the explicit failure guidance when no main conversation is configured.
func BranchAskNoMainMessage(customGuidance string) string {
	msg := "Failed to route this non-main session's ask_user request: no main conversation is configured (nothing was delivered, no phone card was pushed, and nothing was authorized; do not proceed with unauthorized or irreversible actions)."
	if customGuidance != "" {
		return msg + "\n" + customGuidance
	}
	return msg
}

// BranchAskQueueFailMessage returns the explicit failure guidance when enqueueing to main fails.
func BranchAskQueueFailMessage(mainShort, customGuidance string) string {
	failMsg := fmt.Sprintf("Failed to queue this non-main session's ask_user summary to the main conversation (%s): nothing was delivered, no phone card was pushed, and nothing was authorized; do not proceed with unauthorized or irreversible actions.", mainShort)
	if customGuidance != "" {
		return failMsg + "\n" + customGuidance
	}
	return failMsg
}

// BranchAskRoutedMessage returns the non-authorizing guidance after routing a branch ask_user summary.
func BranchAskRoutedMessage(mainShort, customGuidance string, durable bool) string {
	if customGuidance != "" {
		return customGuidance
	}
	if !durable {
		return fmt.Sprintf("This non-main session's ask_user request was queued in memory (no durable store configured) to the main conversation (%s) instead of pushing a direct phone card. Do not proceed with unauthorized or irreversible actions; continue safe local work or wait for direction from the main conversation.", mainShort)
	}
	return fmt.Sprintf("This non-main session's ask_user request was routed as a non-blocking summary to the main conversation (%s) instead of pushing a direct phone card. Do not proceed with unauthorized or irreversible actions; continue safe local work or wait for direction from the main conversation.", mainShort)
}

// FormatBranchAskUserSummary renders the concise non-blocking summary delivered to the main conversation.
func FormatBranchAskUserSummary(ix proto.Interaction, whyOwner, ownerAction string, shortFn func(string) string, clipLine func(string, int) string) string {
	var b strings.Builder
	title := cmp.Or(strings.TrimSpace(ix.SessionTitle), shortFn(ix.SessionID))
	fmt.Fprintf(&b, "[Branch ask_user summary] Session: %s (%s)\n", clipLine(title, 80), shortFn(ix.SessionID))
	if why := strings.TrimSpace(whyOwner); why != "" {
		fmt.Fprintf(&b, "Why owner: %s\n", clipLine(why, 120))
	}
	if action := strings.TrimSpace(ownerAction); action != "" {
		fmt.Fprintf(&b, "Requested action: %s\n", clipLine(action, 160))
	}
	for i, q := range ix.Questions {
		fmt.Fprintf(&b, "%d. %s", i+1, clipLine(q.Question, 200))
		if len(q.Options) > 0 {
			labels := make([]string, 0, len(q.Options))
			for _, o := range q.Options {
				if lbl := strings.TrimSpace(o.Label); lbl != "" {
					labels = append(labels, clipLine(lbl, 60))
				}
			}
			if len(labels) > 0 {
				fmt.Fprintf(&b, " [options: %s]", strings.Join(labels, " / "))
			}
		}
		if rec := strings.TrimSpace(q.Recommend); rec != "" {
			fmt.Fprintf(&b, " (recommend: %s)", clipLine(rec, 60))
		}
		b.WriteByte('\n')
	}
	b.WriteString("No direct phone card or todo_ask was created; converge in main chat and only escalate to the owner if truly needed.")
	return b.String()
}
