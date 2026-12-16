package convswitch

import (
	"context"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistant/ports"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestChatSwitchReceipts(t *testing.T) {
	if chatOperationID(" message ") != "fb_sw_message" {
		t.Fatal("unexpected operation id")
	}
	prefix := strings.Repeat("a", 130)
	if a, b := chatOperationID(prefix+"1"), chatOperationID(prefix+"2"); !strings.HasPrefix(a, "fb_sw_h_") || chatOperationID(strings.TrimPrefix(a, "fb_sw_")) == a || len(a) > 128 || a == b || a != chatOperationID(prefix+"1") {
		t.Fatal(a, b)
	}
	for _, outcome := range []string{Switched, Switching, Queued, Refused} {
		r := chatResult(ConversationSwitchItem{Outcome: outcome, Reason: "internal"})
		if string(r.Outcome) != outcome || r.Outcome == assistantwire.ChatRefused && (r.ReasonKey == "" || r.ReasonKey == "internal") {
			t.Fatal(r)
		}
	}
}

type chatStore struct {
	*platformtest.MemStore
	ports.LogicalSwitchStore
}

func (*chatStore) LogicalConversation(context.Context, string, string) (*db.LogicalConversation, error) {
	return nil, nil
}
func (*chatStore) ConversationSwitch(context.Context, string, string, string) (*db.ConversationSwitch, error) {
	return nil, nil
}

type chatModels struct {
	models.Host
	base   *platformtest.FakeBase
	resets int
}

func (h *chatModels) Store() platform.Store { return h.base.Store() }
func (h *chatModels) LogicalUpdatePick(_ context.Context, _ string, change func(models.ModelPick, bool) (*models.ModelPick, bool)) (bool, error) {
	p, changed := change(models.ModelPick{Launcher: "gw", Model: "m1"}, true)
	if changed && p == nil {
		h.resets++
	}
	return true, nil
}

type chatHost struct {
	fakeHost
	models *models.Component
}

func (h chatHost) Models() *models.Component { return h.models }

func TestChatSwitchResetReplaysOnce(t *testing.T) {
	ctx := t.Context()
	b := platformtest.NewBase(t)
	b.SetStore(&chatStore{MemStore: b.MemStore()})
	b.SetSessions("server", proto.Session{SessionID: "side", Assistant: true})
	mh := &chatModels{base: b}
	c := New(chatHost{fakeHost: fakeHost{FakeBase: b}, models: models.New(mh)})
	q := assistantwire.ChatModelSwitchReq{Target: assistantwire.ChatTarget{Kind: assistantwire.ChatPersona, MachineID: "server", SessionID: "side"}, MessageID: "one", Reset: true}
	for range 2 {
		got, err := c.ChatSwitch(ctx, q)
		if err != nil || got.Outcome != assistantwire.ChatSwitched {
			t.Fatal(got, err)
		}
	}
	if mh.resets != 1 {
		t.Fatalf("logical resets = %d", mh.resets)
	}
	q.MessageID = "two"
	b.SetSessions("server", proto.Session{SessionID: "side", Assistant: true, Archived: true})
	if got, err := c.ChatSwitch(ctx, q); err != nil || got.Outcome != assistantwire.ChatRefused || mh.resets != 1 {
		t.Fatal(got, err)
	}
}

// A batch re-resolves the target after the confirmation returns. An inherited
// permission change cannot ride along on approval of the same conversation ID.
type permissionHost struct {
	chatHost
	mode string
}

func (h *permissionHost) ExecutionNow(string, proto.Session, *db.LogicalConversation) models.ConversationExecution {
	return models.ConversationExecution{Machine: "server", PermissionMode: h.mode}
}

func TestSwitchRequiresConfirmationForExpandedPermission(t *testing.T) {
	b := platformtest.NewBase(t)
	b.SetStore(&chatStore{MemStore: b.MemStore()})
	h := &permissionHost{chatHost: chatHost{fakeHost: fakeHost{FakeBase: b}, models: models.New(&chatModels{base: b})}, mode: "plan"}
	c := New(h)
	a := ConversationsSwitchArgs{Machine: "server", ConversationIDs: []string{"side"}, Launcher: proto.ExternalLauncherPrefix + strings.Repeat("a", 32)}
	resolve := func(context.Context, string, string) (proto.Session, error) {
		return proto.Session{Assistant: true, SessionID: "side", MachineID: "server", Status: proto.StatusIdle}, nil
	}
	report, _, err := c.ExecuteSwitches(t.Context(), a, "", resolve, func(string) (bool, string, error) {
		h.mode = "bypassPermissions"
		return true, "", nil
	})
	if err != nil || report.BatchID != "" || len(report.Items) != 1 || report.Items[0].Outcome != Refused || !strings.Contains(report.Items[0].Reason, "confirm") {
		t.Fatalf("a wider target requires fresh confirmation: %+v %v", report, err)
	}
}
