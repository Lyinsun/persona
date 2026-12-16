package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/hub/clientop"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/proto"
)

var clientOpUUID = lazyre.New(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Body is encoded as bytes so JSONB cannot change whitespace or the original response bytes.
type clientOpResult struct {
	Status         int    `json:"status"`
	Body           []byte `json:"body"`
	ContentType    string `json:"content_type,omitempty"`
	ReconcileStart bool   `json:"reconcile_start,omitempty"` // only a lost reply from a deduplicating manager
	// Settle: a to-do write the manager answered as recorded but not yet with its Agent (delivered "pending", #25289),
	// kept unknown until the manager settles it (todo_receipts.go). Never replayed to the apps.
	Settle *todoSettle `json:"settle,omitempty"`
}

func (h *Hub) withClientOp(kind string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		// Only clients that send X-Persona-Op-Id use receipts. Messages without it (today's iOS) are deduplicated by
		// client_msg_id in sendMessage (sent_messages), so a non-UUID client_msg_id must still go through.
		id := r.Header.Get("X-Persona-Op-Id")
		if id == "" {
			next(w, r)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
		_ = r.Body.Close()
		if err != nil {
			writeBodyErr(w, err, err)
			return
		}
		if !clientOpUUID.MatchString(id) {
			writeErr(w, http.StatusBadRequest, errors.New("operation id must be a UUID"))
			return
		}
		id = strings.ToLower(id)
		raw, params := clientop.Prepare(kind, id, raw)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		r.ContentLength = int64(len(raw))
		if h.store == nil {
			writeErr(w, http.StatusServiceUnavailable, errors.New("no database"))
			return
		}
		query := r.URL.Query()
		managerBound := clientop.IsGroup(kind) || kind == "assistant_start"
		if managerBound {
			// Query credentials do not reach the manager (relayQuery); do not persist them in its receipt target.
			query.Del("token")
			query.Del(urlSignParam)
		}
		if taskWriteWithReceipt(r.Pattern) || managerBound {
			// Header, query and default selection all bind to the same effective manager.
			query.Set(ManagerQuery, managerOfContext(r))
		}
		target := devicewire.ClientOpTarget(r.URL.Path, query.Encode())
		if occurrence := r.Header.Get(assistantwire.InteractionCreatedAtHeader); occurrence != "" {
			// A mirror retry must keep the occurrence normalized on its first try,
			// even if the origin has since been replaced under the same ID.
			target = devicewire.ClientOpTargetWithOccurrence(r.URL.Path, query.Encode(), occurrence)
		}
		valid := len(bytes.TrimSpace(raw)) == 0 || json.Valid(raw)
		digest := devicewire.ClientOpDigest(kind, target, valid, params)
		var timing *sendTiming
		if kind == "message" {
			timing = &sendTiming{hub: h, id: proto.SendTraceID(id), start: started}
			timing.mark("admission_started", true)
		}
		caller := principalOf(r.Context()).ID
		op, claimed, err := h.store.BeginClientOp(r.Context(), db.ClientOp{
			ID: id, DeviceID: caller, Kind: kind, Target: target, Digest: digest,
		})
		timing.mark("admission_done", err == nil && op != nil)
		if err != nil || op == nil {
			writeErr(w, http.StatusServiceUnavailable, errors.New("operation receipt unavailable"))
			return
		}
		if op.Digest != digest || (kind == "assistant_start" || caller != "") && op.DeviceID != caller {
			writeErrorBody(w, http.StatusConflict, map[string]any{"code": "op_id_reused"})
			return
		}
		var original *clientOpResult
		if !claimed && !h.rerunClientOp(op) && !h.reopenMessageOp(op) {
			original = h.reopenAssistantStart(r, op)
			if original == nil {
				h.waitClientOp(w, r, op)
				return
			}
		}
		h.executeClientOp(w, r, kind, id, next, original)
	}
}

// conversationGroupWrite resolves ownership before entering withClientOp. This preserves the route's existing manager
// admission and role checks, and lets the receipt digest bind to the effective manager rather than an untrusted header.
func (h *Hub) conversationGroupWrite(kind string, by ownerOf) http.HandlerFunc {
	receipt := h.withClientOp(kind, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Persona-Op-Id") != "" {
			// The app disconnecting does not cancel the write. Losing the manager's reply after dispatch is a
			// different failure: keep the unknown outcome, since the manager may already have committed.
			r = r.WithContext(context.WithoutCancel(r.Context()))
			h.forwardSend(w, r, managerOfContext(r))
			return
		}
		h.forwardHTTP(w, r, managerOfContext(r))
	})
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := h.owner(w, r, by)
		if !ok {
			return
		}
		receipt(w, withManager(r, id))
	}
}

type clientOpWriter struct {
	header               http.Header
	status               int
	body                 bytes.Buffer
	lang                 i18n.Lang
	managerNotDispatched bool // set by the Hub's relay, never by a manager's response body
}

func (w *clientOpWriter) Header() http.Header { return w.header }
func (w *clientOpWriter) Lang() i18n.Lang     { return w.lang }
func (w *clientOpWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *clientOpWriter) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(b)
}

// clientOpForgetter drops a receipt claimed for nothing (db.DB): the operation's retry runs it again.
type clientOpForgetter interface {
	ForgetClientOp(ctx context.Context, id string) error
}

// Forget only operations safe to run as new claims. An uncertain assistant start keeps its owner even
// when the manager deduplicates it. A message that typed nothing keeps its refusal until the next POST.
func clientOpRetry(kind string, body []byte) bool {
	var res struct {
		Code      string `json:"code"`
		Delivered string `json:"delivered"`
		Retryable bool   `json:"retryable"`
	}
	_ = json.Unmarshal(body, &res)
	offline, inDoubt := res.Code == assistantwire.CodeAssistantOffline, res.Code == assistantwire.CodeAssistantInDoubt
	gotNothing := res.Delivered == "none" && res.Retryable
	switch kind {
	case todoAnswerOp, todoCreateOp:
		return offline || res.Code == assistantwire.CodeTaskContractsUnavailable
	case "choose", "message", meetingJustMeOp, meetingFollowupOp, todoRouteOp:
		return offline
	case "modes":
		return offline || gotNothing
	case "assistant_start":
		return gotNothing && !inDoubt
	case "clarify", "inbox_handoff":
		return offline || inDoubt || gotNothing
	case "inbox_reply":
		return offline || inDoubt
	}
	return false
}

// messageTypedNothing: a message's answer says nothing reached the session: a refusal, the session's computer, Agent
// or runtime failing before anything was typed (the Agent's sign-in expired, say). It is sendMessage's own failed
// state (messageSendState): the node (sentLog.once), the hub's flight (sends.forget) and sent_messages (SettleSend "")
// all let the same client_msg_id go again then, so its receipt must not answer the user's retry of the failed message
// with that failure for 30 days. A send whose outcome is unknown, that says it was delivered, or that was kept for
// later (2xx) is answered from its receipt.
func messageTypedNothing(status int, body []byte) bool {
	if status >= 200 && status < 300 {
		return false
	}
	var reply struct {
		Delivered string `json:"delivered"`
	}
	_ = json.Unmarshal(body, &reply)
	return reply.Delivered != sendUnknown && reply.Delivered != "yes"
}

type assistantStartOpIDKey struct{}

type clientOpReopener interface {
	ReopenClientOp(ctx context.Context, id, state string) (bool, error)
}

// A legacy start cannot be reconciled even after its manager upgrades.
func (h *Hub) reopenAssistantStart(r *http.Request, op *db.ClientOp) *clientOpResult {
	capable, _ := r.Context().Value(assistantStartOpIDKey{}).(bool)
	if op.Kind != "assistant_start" || op.State != "unknown" || !capable {
		return nil
	}
	var res clientOpResult
	if json.Unmarshal(op.Result, &res) != nil || !res.ReconcileStart || !h.reopenClientOp(op) {
		return nil
	}
	return &res
}

func (h *Hub) reopenMessageOp(op *db.ClientOp) bool {
	if op.Kind != "message" || (op.State != "failed" && op.State != "unknown") || len(op.Result) == 0 {
		return false
	}
	var res clientOpResult
	return json.Unmarshal(op.Result, &res) == nil && res.Status != 0 && messageTypedNothing(res.Status, res.Body) && h.reopenClientOp(op)
}

// Only the retry that atomically took the receipt back can contact the manager.
func (h *Hub) reopenClientOp(op *db.ClientOp) bool {
	re, ok := h.store.(clientOpReopener)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	taken, err := re.ReopenClientOp(ctx, op.ID, op.State)
	return err == nil && taken
}

func clientOpRetryFor(kind string, capture *clientOpWriter) bool {
	if clientop.IsGroup(kind) {
		return capture.managerNotDispatched
	}
	return kind == "assistant_start" && capture.managerNotDispatched || clientOpRetry(kind, capture.body.Bytes())
}

// clientOpStoredKey carries a *bool that executeClientOp sets once it has stored the operation's receipt (or let it
// go, for the same op id to run again): a wrapper outside withClientOp says a final state only then (todo_receipts.go).
type clientOpStoredKey struct{}

func (h *Hub) executeClientOp(w http.ResponseWriter, r *http.Request, kind, id string, next http.HandlerFunc, original *clientOpResult) {
	state := "unknown"
	var result json.RawMessage
	finished := false
	persist := func() error {
		// A disconnected caller must not prevent the operation's outcome from being recorded.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return h.store.FinishClientOp(ctx, id, state, result)
	}
	defer func() {
		if !finished {
			_ = persist() // A panic may have happened after the side effect.
		}
	}()
	capture := &clientOpWriter{header: make(http.Header), lang: i18n.OfWriter(w)}
	next(capture, r)
	capture.WriteHeader(http.StatusOK)
	state = clientop.State(kind, capture.status, capture.body.Bytes())
	saved := clientOpResult{Status: capture.status, Body: capture.body.Bytes(), ContentType: capture.header.Get("Content-Type")}
	if kind == todoAnswerOp || kind == todoRouteOp { // read as its final todo_send_state is (todo_receipts.go)
		state = todoReceiptState(capture.status, capture.body.Bytes())
		saved.Settle = todoSettleOf(r, capture.status, capture.body.Bytes())
	}
	forget := clientOpRetryFor(kind, capture)
	if original != nil && forget {
		// Non-delivery of the retry says nothing about the original start.
		forget, state, saved = false, "unknown", *original
		capture.header = nil
	} else if kind == "assistant_start" && state == "unknown" && errorCodeOf(saved.Body) == assistantwire.CodeAssistantInDoubt {
		saved.ReconcileStart, _ = r.Context().Value(assistantStartOpIDKey{}).(bool)
	}
	result, _ = json.Marshal(saved)
	var err error
	if f, ok := h.store.(clientOpForgetter); ok && forget {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = f.ForgetClientOp(ctx, id)
		cancel()
		if err != nil { // kept, then: the stored answer comes back
			err = persist()
		}
	} else {
		err = persist()
	}
	finished = true
	if stored, ok := r.Context().Value(clientOpStoredKey{}).(*bool); ok {
		*stored = err == nil
	}
	if err != nil {
		writeErrorBody(w, http.StatusServiceUnavailable, map[string]any{"state": "unknown"})
		return
	}
	for key, values := range capture.header {
		w.Header()[key] = values
	}
	writeClientOpResultForKind(w, kind, saved)
}

func writeClientOpResult(w http.ResponseWriter, result clientOpResult) {
	writeClientOpResultForKind(w, "", result)
}

func writeClientOpResultForKind(w http.ResponseWriter, kind string, result clientOpResult) {
	if result.ContentType != "" {
		w.Header().Set("Content-Type", result.ContentType)
	}
	localized := result.Body
	if !clientop.IsGroup(kind) {
		localized = i18n.InboxJSON(i18n.OfWriter(w), result.Body)
	}
	if (kind == "modes" || kind == "message") && result.Status >= 400 {
		localized = apierr.LocalizeErrorJSON(i18n.OfWriter(w), localized)
	}
	if !bytes.Equal(localized, result.Body) {
		w.Header().Del("Content-Length")
	}
	w.WriteHeader(result.Status)
	_, _ = w.Write(localized)
}

func (h *Hub) waitClientOp(w http.ResponseWriter, r *http.Request, op *db.ClientOp) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		switch op.State {
		case "done", "failed":
			var result clientOpResult
			if json.Unmarshal(op.Result, &result) != nil || result.Status < 200 || result.Status > 599 {
				writeErrorBody(w, http.StatusServiceUnavailable, map[string]any{"state": "unknown"})
				return
			}
			writeClientOpResultForKind(w, op.Kind, result)
			return
		case "unknown":
			if clientop.MayStillFinish(op, time.Now()) {
				break // the slot switched away from may still write its outcome: wait for it like a pending one
			}
			// Start, checkout and reply retries must not repeat side effects or replace a recorded HTTP outcome.
			// A recovered pending operation has no result and remains explicitly unknown. A meeting's Just me or
			// follow-up call, and an answer or a message to a to-do, replay what they answered, a definite failure
			// too (meeting_receipts.go, todo_receipts.go).
			if op.Kind == "start" || op.Kind == "assistant_start" || op.Kind == "worktree_create" || op.Kind == "lark_send" || op.Kind == "inbox_reply" || op.Kind == "inbox_handoff" || op.Kind == "lark_thread_reply" ||
				op.Kind == meetingJustMeOp || op.Kind == meetingFollowupOp || op.Kind == todoAnswerOp || op.Kind == todoRouteOp || op.Kind == todoCreateOp || clientop.IsGroup(op.Kind) {
				var result clientOpResult
				if json.Unmarshal(op.Result, &result) == nil && result.Status >= 200 && result.Status <= 599 {
					writeClientOpResultForKind(w, op.Kind, result)
					return
				}
			}
			writeErrorBody(w, http.StatusAccepted, map[string]any{"state": "unknown"})
			return
		}
		select {
		case <-ctx.Done():
			writeErrorBody(w, http.StatusAccepted, map[string]any{"state": "pending"})
			return
		case <-ticker.C:
			fresh, err := h.store.ClientOp(ctx, op.ID)
			if ctx.Err() != nil {
				writeErrorBody(w, http.StatusAccepted, map[string]any{"state": "pending"})
				return
			}
			if err != nil || fresh == nil {
				writeErr(w, http.StatusServiceUnavailable, errors.New("operation receipt unavailable"))
				return
			}
			if (op.Kind == "assistant_start" || fresh.Kind == "assistant_start") && (fresh.Digest != op.Digest || fresh.DeviceID != op.DeviceID) {
				writeErrorBody(w, http.StatusConflict, map[string]any{"code": "op_id_reused"})
				return
			}
			op = fresh
		}
	}
}

func (h *Hub) getClientOp(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !clientOpUUID.MatchString(id) {
		writeErr(w, http.StatusBadRequest, errors.New("operation id must be a UUID"))
		return
	}
	if h.store == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("no database"))
		return
	}
	op, err := h.store.ClientOp(r.Context(), strings.ToLower(id))
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err)
		return
	}
	if op == nil || (principalOf(r.Context()).ID != "" && op.DeviceID != principalOf(r.Context()).ID) {
		writeErr(w, http.StatusNotFound, errors.New("no such operation"))
		return
	}
	// The reconciliation marker belongs only to the stored receipt.
	var res clientOpResult
	if op.Kind == "assistant_start" && op.State == "unknown" && json.Unmarshal(op.Result, &res) == nil && res.ReconcileStart {
		res.ReconcileStart = false
		op.Result, _ = json.Marshal(res)
	}
	writeJSON(w, op)
}

// clientOpsCleanupEvery bounds the periodic client_ops cleanup (var for tests).
var clientOpsCleanupEvery = 24 * time.Hour

type clientOpsWake struct {
	mu       sync.Mutex
	wake     chan struct{}
	deferred bool
}

func (c *clientOpsWake) channel() chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.wake == nil {
		c.wake = make(chan struct{}, 1)
	}
	return c.wake
}

func (h *Hub) cleanupClientOps(ctx context.Context) {
	if h.store == nil {
		return
	}
	if !h.quiesce.beginOrDefer(func() {
		h.clientOps.mu.Lock()
		h.clientOps.deferred = true
		h.clientOps.mu.Unlock()
	}) {
		return
	}
	defer h.quiesce.end()
	cleanCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := h.store.CleanupClientOps(cleanCtx, time.Now().UTC().AddDate(0, 0, -30))
	cancel()
	if err != nil && ctx.Err() == nil {
		h.logf("clean client operations: %v", err)
	}
}

func (h *Hub) wakeClientOps() {
	h.clientOps.mu.Lock()
	deferred := h.clientOps.deferred
	h.clientOps.deferred = false
	ch := h.clientOps.wake
	h.clientOps.mu.Unlock()
	if !deferred || ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (h *Hub) startClientOps(ctx context.Context) error {
	if err := h.store.RecoverClientOps(ctx); err != nil {
		return err
	}
	wake := h.clientOps.channel()
	go func() {
		ticker := time.NewTicker(clientOpsCleanupEvery)
		defer ticker.Stop()
		for {
			h.cleanupClientOps(ctx)
			select {
			case <-ctx.Done():
				return
			case <-wake:
			case <-ticker.C:
			}
		}
	}()
	return nil
}
