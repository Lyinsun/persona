package assistant

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/nwverse/persona/server/internal/assistant/askround"
	"github.com/nwverse/persona/server/internal/wireids"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// An ask_user nobody answers becomes a to-do (#1617, docs/assistant/todos.md "Questions nobody answered"). When a card of
// the assistant's ask_user expires unanswered (only then: not a dismiss, not "replied in the chat", not the conversation
// stopping), the assistant opens a to-do for it: the question its title, the options and when and where it was asked its
// notes, no Agent and no origin: it is no task of the asking conversation (an origin is what makes a to-do one, for the
// hub and the apps alike, #1852, #1909); that conversation is in its record. It waits for the owner's call in the to-do
// list, the live snapshot and the next briefing's "Can wait" rows (later.go). The first decision the owner records on it (the apps' decision
// form, or a reply in the topic it is bound to) goes back to the asking conversation as a new message, and the to-do
// closes; closing it (or deleting it) without one tells the conversation, once, that the question was dropped.
//
// Its id is made from the card's (askTodoID), so the same card never makes two, across a restart or two assistants on
// one store. What the message needs (who asked, when, what) and whether it was told are kept in the assistant's settings
// (askTodosKey), not on the to-do: no new column.

const (
	askTodosKey = "assistant.ask_todos"
	// askTodoKeep is how long a question's record is kept after it was asked; a to-do still open after it is an ordinary
	// to-do from then on (its decision goes to no conversation).
	askTodoKeep = 30 * 24 * time.Hour
	// askTodoMax bounds the records; past it the oldest go first.
	askTodoMax = 200
	// askAnswerTool marks a queued answer to such a question (relayMsg.Tool); relayMsg.From is then the to-do id (the
	// card's id for a question asked without waiting, ask_later.go).
	askAnswerTool = "ask_answer"
	askTitleRunes = 200
	// askSnapshotMax bounds the snapshot's line (the newest ones).
	askSnapshotMax = 8
)

// askClaimHold is how long a claimed answer holds off another before it counts as lost: longer than a send takes. A
// variable for the tests.
var askClaimHold = 5 * time.Minute

type askTodo = askround.TodoRecord

type askTodoBook struct {
	mu     sync.Mutex
	loaded bool
	list   []askTodo
	// making is held while a question's to-do is made, so two hand-overs of one expiry make one.
	making sync.Mutex
}

const askTodoPrefix = "todo_ask_"           // prefix of every to-do a question became; the lifecycle package owns the same convention
func askTodoID(ix proto.Interaction) string { return askTodoPrefix + strings.TrimPrefix(ix.ID, "ix_") }
func isAskTodo(id string) bool              { return strings.HasPrefix(id, askTodoPrefix) }

// askExpiredResolution: r, the end of ask_user ix, is its card expiring unanswered. The manager says so
// (proto.DismissedExpired, askOnPhone); a hub that keeps the cards itself sends a bare dismiss, which counts once the
// card's time is up.
func (s *Service) askExpiredResolution(ix proto.Interaction, r proto.Resolution) bool {
	return askround.ExpiredResolution(ix, r, s.fleetOn(), time.Now())
}

// ownQuestionExpired: the assistant's question ix ended unanswered because its card expired (the history says so; with
// no history, its time is up).
func (s *Service) ownQuestionExpired(ix proto.Interaction) bool {
	if ix.ToolName != "ask_user" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), historyTimeout)
	defer cancel()
	switch s.interactionOutcome(ctx, ix.ID) {
	case "expired":
		return true
	case "resolved", "dismissed", "cancelled":
		return false
	}
	// No history, or its end was not written (still "pending"): its time being up says it.
	return !time.Now().Before(ix.ExpiresAt)
}

// askExpired opens the to-do ask_user ix becomes now that its card expired (or finds the one it became already).
func (s *Service) askExpired(ctx context.Context, ix proto.Interaction) (Todo, error) {
	return s.questionTodo(ctx, ix, s.askTodoNotes(ctx, ix))
}

func (s *Service) questionTodo(ctx context.Context, ix proto.Interaction, notes string) (Todo, error) {
	b := &s.askTodos
	b.making.Lock()
	defer b.making.Unlock()
	if err := s.ensureTodosLoaded(ctx); err != nil {
		return Todo{}, err
	}
	id := askTodoID(ix)
	var questions []string
	for _, q := range ix.Questions {
		questions = append(questions, strings.TrimSpace(q.Question))
	}
	rec := askTodo{TodoID: wireids.TodoID(id), Interaction: ix.ID, MachineID: wireids.MachineID(ix.MachineID), SessionID: wireids.SessionID(ix.SessionID),
		Questions: questions, QuestionDetails: ix.Questions, AskedAt: ix.CreatedAt, CardSource: questionOwnerSource(ix)}
	if d, ok := askround.DeadlineOf(ix); ok {
		rec.Deadline, rec.Reversible, rec.Recommends = d.At, d.Reversible, d.Recommends
	}
	rec.Protected = ix.OutwardWrite || ix.DecisionClass == proto.DecisionIrreversible || ix.DecisionClass == proto.DecisionOutward || rec.CardSource == cardDecisionIrreversible || rec.CardSource == cardDecisionOutward || !rec.Deadline.IsZero() && !rec.Reversible
	merge := askround.MergeInput(ix.ToolInput)
	rec.RootKey = merge.Key()
	if err := s.keepAskTodo(ctx, rec); err != nil {
		return Todo{}, fmt.Errorf("keep its record: %w", err) // a to-do whose answer could go nowhere after a restart is not made
	}
	if t, ok := s.todoNow(id); ok {
		return t, nil
	}
	title := clip(oneLine(questions[0]), askTitleRunes)
	t, err := s.insertTodo(ctx, db.TodoRow{ID: id, Title: title, Notes: notes, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(), LifecycleProtected: rec.Protected}) // no origin: it is no task
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" { // another assistant on the store made it a moment ago
		return Todo{ID: id, Title: title}, nil
	}
	if err != nil {
		return Todo{}, err
	}
	if _, queued, _ := s.laterQueue(ctx, id, ix.MachineID, ix.SessionID, prompts.QuestionLine(ix), time.Now()); !queued {
		s.logf("ask_user %s: to-do %s is not in the briefing's queue (it is full or can't be written)", ix.ID, id)
	}
	s.sweepAskLifecycle(ctx, time.Now(), askround.Trigger{MachineID: wireids.MachineID(ix.MachineID), SessionID: wireids.SessionID(ix.SessionID), NewID: wireids.TodoID(id), Merge: merge})
	s.logf("ask_user %s: now to-do %s", ix.ID, id)
	return t, nil
}

// askTodoNotes are the notes of the to-do ix becomes, in the owner's language: where and when it was asked, each question
// with its options as written (so a "(Recommended)" stays), and how to answer.
func (s *Service) askTodoNotes(ctx context.Context, ix proto.Interaction) string {
	return prompts.AskTodoNotes(s.lang(ctx), s.location(ctx), ix)
}

// ---- the records ----

// loadAskTodosLocked reads the records once; s.askTodos.mu is held. A failed read leaves them unloaded.
func (s *Service) loadAskTodosLocked(ctx context.Context) bool {
	b := &s.askTodos
	if b.loaded {
		return true
	}
	var list []askTodo
	if st := s.store(); st != nil {
		if _, err := st.Setting(ctx, askTodosKey, &list); err != nil {
			s.logf("ask_user to-dos: load: %v", err)
			return false
		}
		rec, _ := st.(askround.Recorder)
		for i := range list {
			if askround.RecordProtected(list[i]) {
				list[i].Protected = true
				continue
			}
			if rec != nil && list[i].Interaction != "" && list[i].AnsweredAt.IsZero() && list[i].DroppedAt.IsZero() {
				ir, err := rec.InteractionRecord(ctx, list[i].Interaction)
				if err != nil {
					s.logf("ask_user to-dos: verify legacy protection for %s: %v", list[i].TodoID, err)
					return false
				}
				if ir != nil {
					ix := ir.Interaction
					if ix.OutwardWrite || ix.DecisionClass == proto.DecisionIrreversible || ix.DecisionClass == proto.DecisionOutward || (ix.Deadline != nil && ix.Reversible != nil && !*ix.Reversible) {
						list[i].Protected = true
					}
				}
			}
		}
	}
	b.list, b.loaded = list, true
	return true
}

// saveAskTodosLocked writes the records, the ones past askTodoKeep (and past askTodoMax) dropped first.
func (s *Service) saveAskTodosLocked(ctx context.Context) error {
	b := &s.askTodos
	now := time.Now()
	b.list = askround.Prune(b.list, now, askTodoKeep, askTodoMax)
	st := s.store()
	if st == nil {
		return nil
	}
	list := b.list
	if list == nil {
		list = []askTodo{}
	}
	return st.PutSetting(ctx, askTodosKey, list)
}

// keepAskTodo records rec unless its to-do has a record already.
func (s *Service) keepAskTodo(ctx context.Context, rec askTodo) error {
	b := &s.askTodos
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.loadAskTodosLocked(ctx) {
		return errors.New("the records can't be read")
	}
	if slices.ContainsFunc(b.list, func(a askTodo) bool { return a.TodoID == rec.TodoID }) {
		return nil
	}
	b.list = append(b.list, rec)
	if err := s.saveAskTodosLocked(ctx); err != nil {
		b.list = slices.DeleteFunc(b.list, func(a askTodo) bool { return a.TodoID == rec.TodoID })
		return err
	}
	return nil
}

// askTodoOf is the record of to-do id when it came from a question.
func (s *Service) askTodoOf(ctx context.Context, id string) (askTodo, bool) {
	if !isAskTodo(id) {
		return askTodo{}, false
	}
	b := &s.askTodos
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.loadAskTodosLocked(ctx) {
		return askTodo{}, false
	}
	i := slices.IndexFunc(b.list, func(a askTodo) bool { return string(a.TodoID) == id })
	if i < 0 {
		return askTodo{}, false
	}
	return b.list[i], true
}

// claimAskTodo claims the telling of to-do id's question (answered: the owner's call, else that it was dropped), written
// before it is told; false when it is no such to-do, it was answered (or an answer is being sent), or, for a drop, that
// was told already.
func (s *Service) claimAskTodo(ctx context.Context, id string, answered bool) (askTodo, bool) {
	a, claimed, _ := s.claimAskTodoChecked(ctx, id, answered, false)
	return a, claimed
}

// An inline answer must distinguish an unwritten claim (retry) from a question already answered or dropped.
// The manual decision and topic paths allow an answer after the owner explicitly reopens a dropped to-do.
func (s *Service) claimAskTodoChecked(ctx context.Context, id string, answered, inline bool) (askTodo, bool, error) {
	if !isAskTodo(id) {
		return askTodo{}, false, nil
	}
	var run *db.TodoRun
	if answered {
		var err error
		if run, err = s.readTodoRun(ctx, id); err != nil {
			// The todo row can be removed by an interleaving terminal action (the drop that wins the
			// inline-answer race is issued as DELETE /todos/{id} in the review test). The claim book is
			// still authoritative for the terminal outcome: continue with no run identity and let the
			// locked guards below (DroppedAt/AnsweredAt/held, or the missing book entry) report "not
			// claimed" so the route answers 409 already-handled instead of wrapping this as a store
			// outage (503) for a request that can never succeed (#24072).
			if !errors.Is(err, db.ErrTodoNotFound) {
				return askTodo{}, false, err
			}
			run = nil
		}
	}
	b := &s.askTodos
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.loadAskTodosLocked(ctx) {
		return askTodo{}, false, errAcceptStore
	}
	i := slices.IndexFunc(b.list, func(a askTodo) bool { return string(a.TodoID) == id })
	now := time.Now()
	if i < 0 || !b.list[i].AnsweredAt.IsZero() || b.list[i].Held(now, askClaimHold) ||
		answered && b.list[i].ByDefault || (!answered || inline) && !b.list[i].DroppedAt.IsZero() {
		return askTodo{}, false, nil
	}
	prev := b.list[i]
	if answered {
		b.list[i].ClaimedAt = now.UTC()
		b.list[i].ClaimedRun = askround.TodoRunFromDB(run)
	} else {
		b.list[i].DroppedAt = now.UTC()
	}
	claimed := b.list[i]
	if err := s.saveAskTodosLocked(ctx); err != nil {
		s.logf("ask_user to-do %s: save: %v", id, err)
		if j := slices.IndexFunc(b.list, func(a askTodo) bool { return string(a.TodoID) == id }); j >= 0 {
			b.list[j] = prev
		}
		return askTodo{}, false, err
	}
	s.snapshotStale() // the turn the answer starts must not read "still waiting for the user's call"
	s.directionTreeSoon()
	if answered {
		return claimed, true, nil
	}
	return prev, true, nil
}

// settleAskClaim ends an answer's claim on to-do id: sent (it was answered), or given back (it could not go anywhere).
func (s *Service) settleAskClaim(ctx context.Context, id string, sent bool) {
	b := &s.askTodos
	b.mu.Lock()
	defer b.mu.Unlock()
	if i := slices.IndexFunc(b.list, func(a askTodo) bool { return string(a.TodoID) == id }); i >= 0 {
		if sent {
			b.list[i].AnsweredAt = time.Now().UTC()
		}
		b.list[i].ClaimedAt = time.Time{}
		b.list[i].ClaimedRun = nil
		if err := s.saveAskTodosLocked(ctx); err != nil {
			s.logf("ask_user to-do %s: save: %v", id, err)
		}
		s.directionTreeSoon()
	}
}

// ---- telling the conversation ----

// askChoice is one call of the owner's as the message gives it.
type askChoice = prompts.AskTodoChoice

// renderAskAnswer is the message to the conversation that asked a: the owner's choices (thread: said in the to-do's
// topic), or that the to-do was closed without one (dropped). When it was asked is given in loc.
func renderAskAnswer(a askTodo, loc *time.Location, choices []askChoice, thread, dropped bool) string {
	m := prompts.AskTodoAnswer{When: a.AskedAt.In(loc).Format("01-02 15:04"), TodoID: string(a.TodoID), Thread: thread, Dropped: dropped,
		Several: len(a.Questions) > 1}
	return askround.RenderAnswer(m, a.Questions, choices, contextText)
}

// renderAskDefault is the message to the conversation that asked a when nobody decided by its deadline and its
// recommended options were taken by default (#3127).
func renderAskDefault(a askTodo, loc *time.Location, choices []askChoice) string {
	m := prompts.AskTodoAnswer{When: a.AskedAt.In(loc).Format("01-02 15:04"), TodoID: string(a.TodoID), Defaulted: true,
		Deadline: a.Deadline.In(loc).Format("01-02 15:04"), Several: len(a.Questions) > 1}
	return askround.RenderAnswer(m, a.Questions, choices, contextText)
}

// askTarget is where a's message goes: the conversation that asked, else (its node says it is gone) the main
// conversation of now. A node that can't be reached is no answer: the message waits in that conversation's queue.
func (s *Service) askTarget(ctx context.Context, a askTodo) (machine, to string, err error) {
	var res struct {
		OK bool `json:"ok"`
	}
	if err := s.call(ctx, string(a.MachineID), DeviceSessionGet, map[string]any{"session_id": string(a.SessionID)}, &res); err != nil || res.OK {
		return string(a.MachineID), string(a.SessionID), nil
	}
	if here := s.settings(ctx); here.Main != "" && here.MachineID != "" {
		return here.MachineID, here.Main, nil
	}
	return "", "", fmt.Errorf("conversation %s is gone and there is no main conversation", short(string(a.SessionID)))
}

// tellAsker puts text into the conversation a came from: now, or queued behind its turn (the queue conversation_send
// uses, kept across a restart).
func (s *Service) tellAsker(ctx context.Context, a askTodo, title, text string) error {
	return s.relayToAsker(ctx, a, "待办「"+title+"」", text, false) // i18n-ignore: a label of the relay queue, as a task notice's
}

// relayToAsker is tellAsker with the queue's label for the message given (from): a question asked without waiting has
// no to-do to name (ask_later.go; a.TodoID is then its card's id). owner: text is the answer the owner just gave on
// that card, which their presence in the conversation does not hold (relayMsg.Owner).
func (s *Service) relayToAsker(ctx context.Context, a askTodo, from, text string, owner bool) error {
	return s.relayToAskerMsg(ctx, a, relayMsg{From: string(a.TodoID), FromTitle: from, Tool: askAnswerTool, Text: text, At: time.Now().UTC(), Owner: owner})
}

func (s *Service) relayToAskerMsg(ctx context.Context, a askTodo, msg relayMsg) error {
	machine, to, err := s.askTarget(ctx, a)
	if err != nil {
		return err
	}
	c, ok := s.session(ctx, machine, to)
	if !ok || c.Status == proto.StatusWorking || c.Starting || s.relayWaits(to, msg) {
		if s.queueRelay(to, msg) == 0 {
			return errors.New("the relay queue can't be read")
		}
		s.publish(ctx) // shown waiting above the composer
		if ok {
			if c.Status != proto.StatusWorking && !c.Starting {
				s.drainRelays(machine, []proto.Session{c})
			} else {
				s.drainIfIdle(ctx, machine, to)
			}
		}
		return nil
	}
	if err := s.tryDirectRelay(ctx, machine, to, &msg); err != nil {
		if s.refusedDirect(ctx, machine, to, msg, err) {
			return nil // refused for good: it went to the main conversation (relayRefused)
		}
		if s.queueRelay(to, msg) == 0 {
			return fmt.Errorf("%v, and the relay queue can't be read", err)
		}
		s.logf("ask_user %s: %v; queued", a.TodoID, err)
		s.publish(ctx)
		s.scheduleQueuedRetry(machine, to, err)
	}
	return nil
}

// askTodoDecided: decision row was just written by hand on its to-do (the apps' form). When the to-do came from a
// question, is open and was not answered yet, the call is claimed now; it goes to the conversation that asked, and the
// to-do closes, in the background (the send may wait on the node: the request that wrote the decision does not).
func (s *Service) askTodoDecided(ctx context.Context, row db.TodoDecisionRow) {
	t, ok := s.todoNow(row.TodoID)
	if !ok || t.DoneAt != nil {
		return
	}
	run, ok := askround.ObserveRun(row.TodoID, func() (*db.TodoRun, error) { return s.readTodoRun(ctx, row.TodoID) }, s.logf)
	if !ok {
		return
	}
	a, ok := s.claimAskTodo(ctx, row.TodoID, true)
	if !ok {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		choice := askChoice{Question: row.Question, Choice: row.Choice, Reason: row.Reason}
		if err := s.returnAskTodoAnswer(ctx, a, t.Title, []askChoice{choice}, run); err != nil {
			s.logf("ask_user to-do %s: the decision goes nowhere: %v", row.TodoID, err)
			s.settleAskClaim(ctx, row.TodoID, false)
		}
	}()
}

// returnAskTodoAnswer is the manual decision form's background delivery. Inline choices instead commit their entire
// answer, completion and relay together (commitExpiredQuestionAnswer), before starting delivery.
func (s *Service) returnAskTodoAnswer(ctx context.Context, a askTodo, title string, choices []askChoice, runs ...*db.TodoRun) error {
	if err := s.tellAsker(ctx, a, title, renderAskAnswer(a, s.location(ctx), choices, false, false)); err != nil {
		return err
	}
	return askround.FinishAnswer(
		func() { s.recordLateAnswer(a, choices, "", "") },
		func() error { return s.closeAskTodo(ctx, string(a.TodoID), runs...) },
		func() { s.settleAskClaim(ctx, string(a.TodoID), true) },
	)
}

// askTodoTopicAnswer is the message a reply in the topic of to-do t hands its conversation when t came from a question
// not answered yet: the claim is made (ok) and the caller sends it, then settles the claim (settleAskClaim) and, sent,
// closes the to-do.
func (s *Service) askTodoTopicAnswer(ctx context.Context, t Todo, text string) (string, bool) {
	if t.DoneAt != nil {
		return "", false
	}
	a, ok := s.claimAskTodo(ctx, t.ID, true)
	if !ok {
		return "", false
	}
	return renderAskAnswer(a, s.location(ctx), []askChoice{{Choice: text}}, true, false), true
}

// askTodoClosed: to-do id was closed or deleted by the owner. When it came from a question not answered, the conversation
// that asked is told, once, that it was dropped.
func (s *Service) askTodoClosed(ctx context.Context, id, title string) {
	a, ok := s.claimAskTodo(ctx, id, false)
	if !ok {
		return
	}
	go func() { // the send may wait on the node: the request that closed it does not
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		if err := s.tellAsker(ctx, a, title, renderAskAnswer(a, s.location(ctx), nil, false, true)); err != nil {
			s.logf("ask_user to-do %s: closing it goes nowhere: %v", id, err)
		}
	}()
}

// ownerDoneTodo closes through the normal owner edit path and returns store/validation failures to confirm retries.
func (s *Service) ownerDoneTodo(ctx context.Context, id, reason string) error {
	return askround.OwnerDone(func() error { return s.ensureTodosLoaded(ctx) }, func(e db.TodoEdit) error { _, err := s.editTodo(ctx, id, e); return err }, reason, nil)
}

// closeAskTodo closes to-do id once its question's answer went to the conversation, as the owner's PATCH done would.
func (s *Service) closeAskTodo(ctx context.Context, id string, runs ...*db.TodoRun) error {
	a, _ := s.askTodoOf(ctx, id)
	run := askround.FirstRun(runs, askround.TodoRunToDB(a.ClaimedRun))
	return askround.Close(id, run, askround.RunAware(s.store()), func(run *db.TodoRun) error {
		return askround.OwnerDone(func() error { return s.ensureTodosLoaded(ctx) }, func(e db.TodoEdit) error { _, err := s.editTodo(ctx, id, e); return err }, "", run)
	}, s.logf)
}

// snapshotAsked are the open to-dos that came from questions, for the live snapshot, the oldest first.
func (s *Service) snapshotAsked(ctx context.Context) []prompts.SnapshotAsked {
	b := &s.askTodos
	b.mu.Lock()
	if !s.loadAskTodosLocked(ctx) {
		b.mu.Unlock()
		return nil
	}
	list := slices.Clone(b.list)
	b.mu.Unlock()
	loc := s.location(ctx)
	return askround.Snapshot(list, loc, askSnapshotMax, func(id string) bool { t, ok := s.todoNow(id); return ok && t.DoneAt == nil }, func(s string) string { return clip(oneLine(s), 160) })
}

// SweepAskTodos performs a single owner-configured sweep, also used by the periodic scanner.
func (s *Service) SweepAskTodos(ctx context.Context, now time.Time) (int, error) {
	return s.sweepAskLifecycle(ctx, now, askround.Trigger{})
}

func (s *Service) sweepAskLifecycle(ctx context.Context, now time.Time, t askround.Trigger) (int, error) {
	v := s.settings(ctx)
	p := askround.Policy{TTLHours: settings.TTLHours(v.AskTodoTTLHours), CloseOnProgress: settings.Enabled(v.AskTodoCloseOnProgress), SupersedeSameRoot: settings.Enabled(v.AskTodoSupersedeSameRoot)}
	if p.TTLHours == 0 && !p.CloseOnProgress && !p.SupersedeSameRoot {
		return 0, nil
	}
	if err := s.ensureTodosLoaded(ctx); err != nil {
		return 0, err
	}
	st, ok := s.store().(askround.LifecycleStore)
	if !ok {
		return 0, errAcceptStore
	}
	var doneKeys [][2]string
	var effects []func()
	return askround.Sweep(ctx, askround.NewLifecycleHost(
		&s.todos.writing, &s.askTodos.mu, &s.relays.mu, &s.askTodos.list,
		func() bool { return s.loadAskTodosLocked(ctx) },
		func(id string) (bool, bool) {
			t, ok := s.todoNow(id)
			return ok && t.DoneAt == nil, t.LifecycleProtected
		},
		func(ctx context.Context, records []askround.TodoRecord, ids []string, now time.Time) ([]db.TodoRow, error) {
			return askround.CommitLifecycle(ctx, st, askTodosKey, records, ids, now)
		},
		func(rows []db.TodoRow) {
			for _, row := range rows {
				s.todos.mu.Lock()
				_, keys, after, _ := s.setTodoRowLocked(row.ID, row, nil)
				s.todos.mu.Unlock()
				if after != nil {
					effects = append(effects, after)
				}
				doneKeys = append(doneKeys, keys...)
			}
		},
		func() {
			for _, effect := range effects {
				effect()
			}
			s.todoRowSet(ctx, doneKeys)
			s.askChanged(ctx)
		},
	), p, t, now, askClaimHold)
}
