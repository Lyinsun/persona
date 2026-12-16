package askround

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nwverse/persona/server/internal/assistant/todo/statestore"
	"github.com/nwverse/persona/server/internal/db"
)

// Merge names only caller-declared equivalence. Similar wording is never evidence.
type Merge struct {
	RootKey           string   `json:"root_key,omitempty"`
	DedupKey          string   `json:"dedup_key,omitempty"`
	SupersedesTodoIDs []string `json:"supersedes_todo_ids,omitempty"`
}

// Key normalizes whitespace and case; a root key takes precedence over its alias.
func (m Merge) Key() string {
	key := m.RootKey
	if strings.TrimSpace(key) == "" {
		key = m.DedupKey
	}
	return strings.ToLower(strings.Join(strings.Fields(key), " "))
}

// MergeInput recovers additive metadata from the original durable question input.
func MergeInput(raw json.RawMessage) Merge { var m Merge; _ = json.Unmarshal(raw, &m); return m }

// Policy is an owner-configured opt-in snapshot.
type Policy struct {
	TTLHours                           int
	CloseOnProgress, SupersedeSameRoot bool
}

// Trigger is a sweep, exact session progress, or a newly durable replacement.
type Trigger struct {
	MachineID, SessionID, NewID string
	Merge                       Merge
	// OwnerVerified marks triggers authorized directly by a server-verified owner action
	// (e.g., full-role app caller or quote-verified main-chat task_decided).
	OwnerVerified bool
}

// RecordProtected reports whether a question record represents an irreversible or outward-write
// decision, recovering protection for pre-upgrade persisted records that predate the Protected field.
func RecordProtected(a TodoRecord) bool {
	return a.Protected ||
		a.CardSource == "decision_irreversible" ||
		a.CardSource == "decision_outward" ||
		(!a.Deadline.IsZero() && !a.Reversible)
}

// Eligible rechecks terminal state, claims, protection, and origin scope at the commit boundary.
func Eligible(a TodoRecord, protected bool, p Policy, t Trigger, now time.Time, hold time.Duration) (string, string) {
	if !strings.HasPrefix(a.TodoID, "todo_ask_") || a.TodoID == t.NewID || a.ByDefault || !a.AnsweredAt.IsZero() || !a.DroppedAt.IsZero() || a.Held(now, hold) {
		return "", ""
	}
	// Protected (irreversible / outward-write) questions are unconditionally exempt from automatic
	// lifecycle closure, including TTL expiry, session progress, root-key merge, and explicit supersedes.
	if RecordProtected(a) || protected {
		return "", ""
	}
	sameSession := t.MachineID != "" && t.SessionID != "" && a.MachineID == t.MachineID && a.SessionID == t.SessionID
	if p.SupersedeSameRoot && t.NewID != "" && (sameSession || t.OwnerVerified) {
		if slices.Contains(t.Merge.SupersedesTodoIDs, a.TodoID) {
			return "superseded", t.NewID
		}
		if a.RootKey != "" && (Merge{RootKey: a.RootKey}).Key() == t.Merge.Key() {
			return "superseded", t.NewID
		}
	}
	if p.CloseOnProgress && sameSession {
		return "session_progressed", ""
	}
	if p.TTLHours > 0 && p.TTLHours <= 720 && !a.AskedAt.IsZero() && !now.Before(a.AskedAt.Add(time.Duration(p.TTLHours)*time.Hour)) {
		return "expired_ttl", ""
	}
	return "", ""
}

// LifecycleHost binds the existing writer, ask and relay books in that lock order.
// IO commits happen under these locks; notification callbacks happen after unlock.
type LifecycleHost struct {
	Writer, Ask, Relay *sync.Mutex
	Load               func() bool
	Records            *[]TodoRecord
	Open               func(string) (bool, bool)
	Commit             func(context.Context, []TodoRecord, []string, time.Time) ([]db.TodoRow, error)
	Applied            func([]db.TodoRow)
	Changed            func()
}

// Sweep performs one atomic terminal claim. A failed read or commit publishes nothing.
func Sweep(ctx context.Context, h LifecycleHost, p Policy, t Trigger, now time.Time, hold time.Duration) (int, error) {
	if p.TTLHours == 0 && !p.CloseOnProgress && !p.SupersedeSameRoot {
		return 0, nil
	}
	var rows []db.TodoRow
	n, err := func() (int, error) {
		h.Writer.Lock()
		defer h.Writer.Unlock()
		h.Ask.Lock()
		defer h.Ask.Unlock()
		h.Relay.Lock()
		defer h.Relay.Unlock()
		if !h.Load() {
			return 0, errors.New("question records unavailable")
		}
		records := slices.Clone(*h.Records)
		var ids []string
		for i := range records {
			a := &records[i]
			open, protected := h.Open(a.TodoID)
			if !open {
				continue
			}
			reason, into := Eligible(*a, protected, p, t, now, hold)
			if reason == "" {
				continue
			}
			a.DroppedAt, a.DoneReason, a.MergedInto = now.UTC(), reason, into
			a.ClaimedAt, a.ClaimedRun = time.Time{}, nil
			ids = append(ids, a.TodoID)
		}
		if len(ids) == 0 {
			return 0, nil
		}
		var err error
		rows, err = h.Commit(ctx, records, ids, now)
		if err != nil {
			return 0, err
		}
		*h.Records = records
		h.Applied(rows)
		return len(ids), nil
	}()
	if err == nil && n > 0 {
		h.Changed()
	}
	return n, err
}

// LifecycleStore exposes a transaction rather than independent best-effort row/settings writes.
type LifecycleStore interface {
	TransactionContext(context.Context, func(context.Context, pgx.Tx) error) error
	PutSettingsTx(context.Context, pgx.Tx, map[string]any) error
}

// CommitLifecycle closes all selected backing rows and their records in one database transaction.
func CommitLifecycle(ctx context.Context, st LifecycleStore, key string, records []TodoRecord, ids []string, now time.Time) ([]db.TodoRow, error) {
	var rows []db.TodoRow
	err := st.TransactionContext(ctx, func(ctx context.Context, tx pgx.Tx) error {
		for _, id := range ids {
			cur, err := db.LockTodoTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if cur.DoneAt != nil {
				return errors.New("question already closed")
			}
			a := records[slices.IndexFunc(records, func(a TodoRecord) bool { return a.TodoID == id })]
			done := true
			row, err := db.EditTodoTx(ctx, tx, id, db.TodoEdit{Done: &done, DoneReason: &a.DoneReason}, now, statestore.Machine{})
			if err != nil {
				return err
			}
			if a.MergedInto != "" {
				if _, err := tx.Exec(ctx, "UPDATE todos SET merged_into = $2 WHERE id = $1", id, a.MergedInto); err != nil {
					return err
				}
				row.MergedInto = a.MergedInto
			}
			rows = append(rows, *row)
		}
		return st.PutSettingsTx(ctx, tx, map[string]any{key: records})
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}
