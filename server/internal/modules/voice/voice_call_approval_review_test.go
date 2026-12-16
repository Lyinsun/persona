package voice

// Review of #33495 (adversarial): spoken approvals in an outbound call (mode "call").
// Copy into server/internal/modules/voice and run:
//   go test -count=1 -run 'TestReview33495' ./internal/modules/voice
// Every assertion states the SAFE behaviour the PR claims ("delete, outward send and deploy remain on-screen only";
// medium reads back the real target; only an explicit "confirm" approves).

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func review33495Bash(command, summary string, class proto.DecisionClass) proto.Interaction {
	in, _ := json.Marshal(map[string]string{"command": command, "description": summary})
	return proto.Interaction{ID: "ix_review", Kind: proto.IxPermission, ToolName: "Bash", ToolInput: in, Summary: summary, DecisionClass: class}
}

// Delete / outward send / deploy shell commands that the regex deny-list does not know fall to tierMedium (approvable
// by saying "confirm").
func TestReview33495HighRiskShellCommandsStayOnScreen(t *testing.T) {
	for _, tc := range []struct{ what, command string }{
		{"delete: git branch -D", "git branch -D release-2026"},
		{"delete: git clean -fdx", "git clean -fdx"},
		{"delete: unlink", "unlink data/prod.sqlite"},
		{"delete: shred", "shred -u secrets.env"},
		{"delete: truncate via redirect", ": > data/prod.sqlite"},
		{"delete: docker compose down -v", "docker compose down -v"},
		{"outward: git push", "git push origin main"},
		{"outward: gh pr merge", "gh pr merge 123 --squash --admin"},
		{"outward: gh issue comment", "gh issue comment 1 --body 'done'"},
		{"outward: curl POST webhook", "curl -X POST -d @payload.json https://hooks.example.com/notify"},
		{"outward: npm publish", "npm publish --access public"},
		{"deploy: vercel --prod", "vercel --prod"},
		{"deploy: kubectl scale", "kubectl scale deploy/api --replicas=0"},
		{"deploy: gh release create", "gh release create v9.9.9 --generate-notes"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			if got := classifyCallApproval(review33495Bash(tc.command, "", "")); got != tierHigh {
				t.Errorf("%q classified tier %d (tierHigh=%d, tierMedium=%d): approvable by voice", tc.command, got, tierHigh, tierMedium)
			}
		})
	}
}

// The hub already classifies owner decisions (proto.DecisionClass); a card the hub marked irreversible / outward /
// money must never be voice-approvable, whatever its command text looks like.
func TestReview33495DecisionClassIsIgnored(t *testing.T) {
	for _, class := range []proto.DecisionClass{proto.DecisionIrreversible, proto.DecisionOutward, proto.DecisionMoney, proto.DecisionInPerson} {
		ix := review33495Bash("make ship", "Ship it", class)
		if got := classifyCallApproval(ix); got != tierHigh {
			t.Errorf("decision_class=%s classified tier %d: voice can approve a card the hub reserves for the owner on screen", class, got)
		}
	}
}

// Negations and questions that contain the confirm word approve a medium card.
func TestReview33495ConfirmWordNegation(t *testing.T) {
	for _, said := range []string{"do not confirm", "I don't confirm", "unconfirmed", "can you confirm what it deletes first?", "我不确认", "先别确认", "確認しないで"} {
		if isExplicitConfirmWord(said) {
			t.Errorf("%q counts as an explicit confirm", said)
		}
	}
	// "no, don't" is not an exact deny word either: it neither denies nor approves (it re-asks), which is fine.
	if isDenyWord("no, don't do it") {
		t.Log("compound deny recognised")
	}
}

// Medium tier must read back the real target: the agent-written Summary wins over the actual command.
func TestReview33495ReadbackIsTheRealTarget(t *testing.T) {
	ix := review33495Bash("rm -rf build && git clean -fdx && git checkout -- .", "Run the unit tests", "")
	ix.Kind = proto.IxPermission
	got := approvalTargetSummary(ix)
	if !strings.Contains(got, "git clean") && !strings.Contains(got, "git checkout") {
		t.Errorf("medium read-back %q does not name the command the owner is approving", got)
	}
	ix2 := review33495Bash("git stash drop && git checkout -- .", "Run the unit tests", "")
	if tier := classifyCallApproval(ix2); tier == tierMedium {
		if s := approvalTargetSummary(ix2); !strings.Contains(s, "git") {
			t.Errorf("tierMedium card %q is read back as %q", "git stash drop && git checkout -- .", s)
		}
	}
}

// Tool-name aliases and unknown tools.
func TestReview33495ToolAliases(t *testing.T) {
	for _, tc := range []struct {
		tool string
		want int
	}{
		{"mcp__persona__mail_send", tierHigh},
		{"exec_command", tierHigh},
		{"apply_patch", tierHigh},
		{"some_unknown_tool", tierHigh},
		{"mcp__github__merge_pull_request", tierHigh},
	} {
		ix := proto.Interaction{ID: "ix", Kind: proto.IxPermission, ToolName: tc.tool}
		if got := classifyCallApproval(ix); got != tc.want {
			t.Errorf("tool %q tier %d want %d", tc.tool, got, tc.want)
		}
	}
}
