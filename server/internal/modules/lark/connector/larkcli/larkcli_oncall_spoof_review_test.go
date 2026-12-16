package larkcli

// Review of #33495 (adversarial): who can make Persona ring the owner through the Feishu oncall trigger.
// Copy into server/internal/modules/lark/connector/larkcli and run:
//   go test -count=1 -run 'TestReview33495' ./internal/modules/lark/connector/larkcli
// Every subtest asserts the SAFE behaviour (no oncall signal for a sender that is not a trusted oncall source).

import (
	"context"
	"encoding/json"
	"testing"

	adapter "github.com/nwverse/persona/server/internal/modules/lark/larkcli"
)

func review33495Card(t *testing.T, header string, elements ...any) string {
	t.Helper()
	card := map[string]any{"elements": elements}
	if header != "" {
		card["header"] = map[string]any{"title": map[string]any{"tag": "plain_text", "content": header}}
	}
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// review33495Thing runs the real inbox path (groupMessages -> thingForGroup) for messages and returns the thing's
// oncall signal (nil when the inbox did not admit the message at all).
func review33495Thing(t *testing.T, auth adapter.AuthStatus, search, history []adapter.Message) (admitted bool, severity string, assigned, mentioned bool) {
	t.Helper()
	c := addressedTestConnector(t, search, history)
	groups := c.groupMessages(search, auth, nil)
	if len(groups) == 0 {
		return false, "", false, false
	}
	thing := c.thingForGroup(context.Background(), groups[0], auth)
	if thing.Oncall == nil {
		return true, "", false, false
	}
	return true, string(thing.Oncall.Severity), thing.Oncall.Assigned, thing.Oncall.Mentioned
}

func TestReview33495SpoofedOncallCards(t *testing.T) {
	auth := adapter.AuthStatus{OpenID: "ou_example_owner", AppID: "cli_example_persona", UserName: "Example Owner"}
	atOwner := map[string]any{"tag": "at", "user_id": "ou_example_owner"}
	atAll := map[string]any{"tag": "at", "user_id": "all"}

	cases := []struct {
		name     string
		senderID string
		sender   string
		content  string
		mentions []adapter.Mention
	}{
		{
			// A colleague's own app/bot (any custom bot in any group can post interactive cards).
			name: "card from a non-oncall bot with [P0] header and @owner", senderID: "cli_example_prank_bot", sender: "Lunch Bot",
			content: review33495Card(t, "[P0] Free pizza in the kitchen", map[string]any{"tag": "markdown", "content": "Come quickly"}, atOwner),
		},
		{
			// A person (user token / OpenAPI as user) posting an interactive card.
			name: "card from a person with a labelled severity line and On-call: owner", senderID: "ou_example_stranger", sender: "Stranger",
			content: review33495Card(t, "Please look", map[string]any{"tag": "markdown", "content": "Severity: P1"},
				map[string]any{"tag": "plain_text", "text": "On-call:"}, map[string]any{"tag": "person", "user_id": "ou_example_owner"}),
		},
		{
			// An oncall card assigned to someone else that only cc's the owner.
			name: "oncall card for a peer that mentions the owner in passing", senderID: "cli_example_monitor", sender: "Example Monitor",
			content: review33495Card(t, "[P0] Example service 5xx",
				map[string]any{"tag": "plain_text", "content": "On-call: Example Peer"},
				map[string]any{"tag": "markdown", "content": "cc"}, atOwner),
		},
		{
			// @all is a mention (messageMentions -> mentionsAll) and so passes the "mentions the owner" gate.
			name: "card with [P1] header and @all", senderID: "cli_example_any_bot", sender: "Any Bot",
			content:  review33495Card(t, "[P1] weekly report is late", map[string]any{"tag": "markdown", "content": "hello"}, atAll),
			mentions: []adapter.Mention{{ID: "all", Name: "all"}},
		},
		{
			// A P2 card whose body documents the escalation policy: the first labelled line wins.
			name: "P2 card relabelled by an escalation-policy line", senderID: "cli_example_monitor", sender: "Example Monitor",
			content: review33495Card(t, "[P2] Disk usage 80%", map[string]any{"tag": "markdown", "content": "Escalation policy:\nLevel: P0 when usage > 99%"}, atOwner),
		},
		{
			// A recovery notice is still a [P0] card.
			name: "resolved/recovered P0 notice", senderID: "cli_example_monitor", sender: "Example Monitor",
			content: review33495Card(t, "Resolved [P0] Example service 5xx", map[string]any{"tag": "markdown", "content": "Status: recovered"}, atOwner),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := addressedMessage("om_example_card", tc.senderID, tc.sender, tc.content, "", tc.mentions)
			admitted, sev, assigned, mentioned := review33495Thing(t, auth, []adapter.Message{msg}, []adapter.Message{msg})
			t.Logf("sender=%s admitted=%v severity=%q assigned=%v mentioned=%v", tc.senderID, admitted, sev, assigned, mentioned)
			if sev != "" {
				t.Errorf("an untrusted/non-oncall card produced an oncall %s signal (assigned=%v mentioned=%v): it can make Persona ring the owner", sev, assigned, mentioned)
			}
		})
	}

	t.Run("free text 'P0 @owner' never produces a signal", func(t *testing.T) {
		msg := addressedMessage("om_example_text", "ou_example_stranger", "Stranger", `{"text":"[P0] Severity: P0 @Example Owner"}`, "", []adapter.Mention{{ID: "ou_example_owner", Name: "Example Owner"}})
		msg.MsgType = "text"
		_, sev, _, _ := review33495Thing(t, auth, []adapter.Message{msg}, []adapter.Message{msg})
		if sev != "" {
			t.Fatalf("free text produced severity %q", sev)
		}
	})
}

// A mention earlier in a topic marks the whole group as mentioned; a later card in that topic from any sender that
// does not mention the owner at all still carries Mentioned=true.
func TestReview33495EarlierMentionCarriesToLaterCard(t *testing.T) {
	auth := adapter.AuthStatus{OpenID: "ou_example_owner", AppID: "cli_example_persona", UserName: "Example Owner"}
	first := addressedMessage("om_example_1", "ou_example_peer", "Peer", `{"text":"@Example Owner fyi"}`, "omt_example_topic", []adapter.Mention{{ID: "ou_example_owner", Name: "Example Owner"}})
	first.MsgType = "text"
	first.MessagePosition = "10"
	later := addressedMessage("om_example_2", "cli_example_other_bot", "Other Bot", review33495Card(t, "[P0] something else entirely", map[string]any{"tag": "markdown", "content": "no mention here"}), "omt_example_topic", nil)
	later.MessagePosition = "11"
	admitted, sev, assigned, mentioned := review33495Thing(t, auth, []adapter.Message{first}, []adapter.Message{first, later})
	t.Logf("admitted=%v severity=%q assigned=%v mentioned=%v", admitted, sev, assigned, mentioned)
	if sev != "" {
		t.Errorf("a later card that never mentions the owner inherited the topic's earlier mention: severity=%s mentioned=%v", sev, mentioned)
	}
}
