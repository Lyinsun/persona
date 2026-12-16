package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/hub/clientop/clientoptest"
)

type clientOpsStore struct {
	sharedStore
	mu   sync.Mutex
	ops  map[string]db.ClientOp
	read chan struct{}
}

func (s *clientOpsStore) BeginClientOp(_ context.Context, op db.ClientOp) (*db.ClientOp, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.ops[op.ID]; ok {
		return &old, false, nil
	}
	op.State = "pending"
	s.ops[op.ID] = op
	return &op, true, nil
}

func (s *clientOpsStore) ClientOp(_ context.Context, id string) (*db.ClientOp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.read != nil {
		select {
		case s.read <- struct{}{}:
		default:
		}
	}
	op, ok := s.ops[id]
	if !ok {
		return nil, nil
	}
	return &op, nil
}

func (s *clientOpsStore) FinishClientOp(_ context.Context, id, state string, result json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.ops[id]
	op.State, op.Result = state, result
	s.ops[id] = op
	return nil
}

// SettleClientOps does what db.SettleClientOps does to the receipts kept here: the unknown ones of kinds whose result
// keeps manager's settle with ref take state.
func (s *clientOpsStore) SettleClientOps(_ context.Context, kinds []string, manager, ref, state string) ([]db.SettledOp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var settled []db.SettledOp
	for id, op := range s.ops {
		var result struct{ Settle *todoSettle }
		if op.State != "unknown" || !slices.Contains(kinds, op.Kind) || json.Unmarshal(op.Result, &result) != nil ||
			result.Settle == nil || result.Settle.Manager != manager || result.Settle.Ref != ref {
			continue
		}
		op.State = state
		s.ops[id] = op
		settled = append(settled, db.SettledOp{ID: id, Todo: result.Settle.Todo})
	}
	return settled, nil
}

func TestClientOps(t *testing.T) {
	store := &clientOpsStore{ops: map[string]db.ClientOp{}, read: make(chan struct{}, 1)}
	clientoptest.CheckMessage(t, func(next http.HandlerFunc) http.HandlerFunc {
		return (&Hub{store: store}).withClientOp("message", next)
	}, store.read)
}

// The cleanup loop recovers pending operations first and keeps exactly 30 UTC days.
type clientOpsCleanupStore struct {
	sharedStore
	recovered bool
	cuts      chan time.Time
}

func (s *clientOpsCleanupStore) RecoverClientOps(context.Context) error {
	s.recovered = true
	return nil
}

func (s *clientOpsCleanupStore) CleanupClientOps(_ context.Context, before time.Time) error {
	s.cuts <- before
	return nil
}

func TestClientOpsCleanupRetention(t *testing.T) {
	store := &clientOpsCleanupStore{cuts: make(chan time.Time, 1)}
	h := &Hub{store: store}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	before := time.Now().Add(-30 * 24 * time.Hour)
	if err := h.startClientOps(ctx); err != nil {
		t.Fatal(err)
	}
	if !store.recovered {
		t.Fatal("pending operations were not recovered")
	}
	select {
	case cut := <-store.cuts:
		after := time.Now().Add(-30 * 24 * time.Hour)
		if cut.Location() != time.UTC {
			t.Errorf("cleanup cut location = %v, want UTC", cut.Location())
		}
		if cut.Before(before) || cut.After(after) {
			t.Errorf("cleanup cut = %v, want between %v and %v", cut, before, after)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("client operations were not cleaned up at startup")
	}
}

// #13360: which answers release an operation's receipt for retry vs stay recorded.
func TestClientOpRetryNodeGotNothing(t *testing.T) {
	const (
		offline      = `{"code":"assistant_offline","error":"the assistant is offline"}`
		inDoubt      = `{"code":"assistant_in_doubt","delivered":"unknown","retryable":false}`
		gotNothing   = `{"code":"node_unreachable","delivered":"none","retryable":true,"error":"machine is offline"}`
		reconnecting = `{"code":"node_reconnecting","delivered":"none","retryable":true,"error":"reconnecting"}`
		prepDeadline = `{"code":"deadline","delivered":"none","retryable":true,"stage":"preparation_timeout"}`
		bareDeadline = `{"code":"deadline","error":"deadline"}`
		canceledNone = `{"code":"deadline","delivered":"none","retryable":false}`
		askNothing   = `{"code":"bad_request","delivered":"none","retryable":true,"error":"machine is offline"}` // a question's ErrOffline (400)
		itemDone     = `{"code":"inbox_item_done","delivered":"none","retryable":false}`
		busy         = `{"code":"conversation_busy","delivered":"none","retryable":false}`
		sourceFailed = `{"code":"inbox_send_failed","delivered":"none","retryable":true}`
		mayHave      = `{"code":"node_unreachable","delivered":"unknown","retryable":true}`
		typed        = `{"code":"send_in_doubt","delivered":"yes","retryable":true}`
		noDelivered  = `{"code":"search_changed","retryable":true}`
		noRetryable  = `{"code":"forbidden","delivered":"none"}`
		retryText    = `{"code":"node_unreachable","delivered":"none","retryable":"true"}`
		started      = `{"session":{"machine_id":"m1","session_id":"s1"}}`
		notJSON      = `node unreachable`
	)
	bodies := []string{offline, inDoubt, gotNothing, reconnecting, prepDeadline, bareDeadline, canceledNone, askNothing, itemDone, busy, sourceFailed, mayHave, typed, noDelivered,
		noRetryable, retryText, started, notJSON, ``}
	released := map[string][]string{
		"assistant_start":   {gotNothing, reconnecting, prepDeadline, askNothing, sourceFailed},
		"modes":             {offline, gotNothing, reconnecting, prepDeadline, askNothing, sourceFailed},
		"clarify":           {offline, inDoubt, gotNothing, reconnecting, prepDeadline, askNothing, sourceFailed},
		"inbox_handoff":     {offline, inDoubt, gotNothing, reconnecting, prepDeadline, askNothing, sourceFailed},
		"inbox_reply":       {offline, inDoubt}, // a source's refusal is replayed as it is (protocol.md "Lark API")
		"choose":            {offline},
		meetingJustMeOp:     {offline},
		meetingFollowupOp:   {offline},
		todoAnswerOp:        {offline},
		todoRouteOp:         {offline},
		todoCreateOp:        {offline},
		"resolve":           nil,
		"message":           {offline},
		"start":             nil,
		"worktree_create":   nil,
		"lark_send":         nil,
		"lark_thread_reply": nil,
	}
	for kind, want := range released {
		for _, body := range bodies {
			if got, want := clientOpRetry(kind, []byte(body)), slices.Contains(want, body); got != want {
				t.Errorf("%s: clientOpRetry(%s) = %v, want %v", kind, body, got, want)
			}
		}
	}
}

func newGroupReceiptHub(t *testing.T) (*Hub, *receiptStore) {
	t.Helper()
	h := newTestHub(t)
	store := &receiptStore{memStore: newMemStore(), ops: &clientOpsStore{ops: make(map[string]db.ClientOp)}}
	h.store = store
	return h, store
}

func openGroupHub(t *testing.T, handler func(context.Context, assistantwire.HTTPRequest) (any, error)) clientoptest.Memory {
	t.Helper()
	h, store := newGroupReceiptHub(t)
	store.ops.read = make(chan struct{}, 1)
	manager, _ := connectInboxManager(t, h)
	manager.mu.Lock()
	manager.http = handler
	manager.mu.Unlock()
	other := newTestHub(t)
	other.store = store
	return clientoptest.Memory{Handler: h.routes(), Cold: other.routes(), Owner: h.cfg.Token, ColdOwner: other.cfg.Token, Read: store.ops.read, States: func() map[string]string { return receiptStates(store) }}
}

func TestConversationGroupWriteReceipts(t *testing.T) {
	clientoptest.CheckGroupReceipts(t, openGroupHub)
}

func TestConversationGroupWriteLostClientResponse(t *testing.T) {
	clientoptest.CheckLostResponse(t, openGroupHub)
}

func TestConversationGroupWriteManagerScope(t *testing.T) {
	const personal, team = assistantwire.AssistantID, "m-44a001"
	h, store := newGroupReceiptHub(t)
	devices := newPairStore()
	store.memStore.sharedStore = devices
	requireNoError(t, devices.CreateDeviceToken(t.Context(), db.DeviceToken{ID: "device-watch", Role: roleAnswer}, hashToken("example-watch")))
	h.bus.idents = newMemManagerStore()
	srv := serveTestBusHub(t, h)
	mux := srv.Config.Handler
	var personalCalls, teamCalls atomic.Int32
	connect := func(id string, calls *atomic.Int32) *guardManager {
		return connectGuardManager(t, h, srv.URL, id, func(method string, _ json.RawMessage) (any, error) {
			if method != assistantwire.MethodHTTP {
				return nil, nil
			}
			calls.Add(1)
			return assistantwire.HTTPResponse{Status: http.StatusOK, Body: []byte(id)}, nil
		})
	}
	a := connect(personal, &personalCalls)
	connect(team, &teamCalls)
	requireNoError(t, a.call(t, assistantwire.MethodSnapshot, assistantwire.Snapshot{Epoch: "personal", Seq: 1,
		Sessions: []assistantwire.SessionView{{SessionID: "chat-1", MachineID: "box"}}}, nil))

	clientoptest.CheckManagerScope(t, clientoptest.Scope{
		Handler: mux, Owner: h.cfg.Token, Team: team,
		PersonalCalls: &personalCalls, TeamCalls: &teamCalls,
		ReceiptCount: func() int { return len(receiptStates(store)) },
		SwitchDefault: func() {
			requireNoError(t, h.managerStore().PutSetting(t.Context(), managerDefaultKey, team))
			h.ownersChanged()
		},
	})
}

func openGroupDelivery(t *testing.T, store *db.DB) clientoptest.DeliveryHub {
	t.Helper()
	h := newTestHub(t)
	h.store = store
	srv := serveTestBusHub(t, h)
	return clientoptest.DeliveryHub{
		Handler: srv.Config.Handler, Owner: h.cfg.Token, Devices: mirrorOf(h),
		RegisterBox: func() { registerMachine(h, newMachine(h, MachineConfig{ID: "box"})) },
		Connect: func(manager *db.DB, devices assistant.Devices) {
			dialAssistantWithStore(t, h, srv.URL, false, manager, func(o *assistant.BusOptions) { o.Devices = devices })
		},
		ManagerLink: func() (func() error, func()) {
			link := h.busConnOf(assistantwire.AssistantID)
			if link == nil {
				t.Fatal("manager link missing before rename")
			}
			return link.ws.CloseNow, func() {
				waitFor(t, "manager reconnect", func() bool { c := h.busConnOf(assistantwire.AssistantID); return c != nil && c != link })
			}
		},
	}
}

func TestConversationGroupDefiniteRefusalsOverPostgres(t *testing.T) {
	clientoptest.CheckDefiniteRefusals(t, openGroupDelivery)
}

func TestConversationGroupManagerDeliveryOverPostgres(t *testing.T) {
	clientoptest.CheckManagerDelivery(t, openGroupDelivery)
}
