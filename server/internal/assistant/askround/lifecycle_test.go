package askround_test

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/askround"
	"github.com/nwverse/persona/server/internal/db"
)

var lifecycleNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func questionRecord() askround.TodoRecord {
	return askround.TodoRecord{TodoID: "todo_ask_old", MachineID: "machine_a", SessionID: "session", AskedAt: lifecycleNow.Add(-49 * time.Hour), RootKey: "trip hotel"}
}

func TestLifecycleDefaultsPreserveEveryQuestion(t *testing.T) {
	p := askround.Policy{}
	for _, trigger := range []askround.Trigger{{}, {MachineID: "machine_a", SessionID: "session"}, {NewID: "todo_ask_new", Merge: askround.Merge{RootKey: "trip hotel", SupersedesTodoIDs: []string{"todo_ask_old"}}}} {
		if reason, into := askround.Eligible(questionRecord(), false, p, trigger, lifecycleNow, time.Minute); reason != "" || into != "" {
			t.Fatalf("disabled policy closed question: %s %s", reason, into)
		}
	}
	if n, err := askround.Sweep(context.Background(), askround.LifecycleHost{}, p, askround.Trigger{}, lifecycleNow, time.Minute); n != 0 || err != nil {
		t.Fatalf("disabled sweep performed IO: %d %v", n, err)
	}
}

func TestLifecycleTTLAndProtection(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		age                     time.Duration
		ttl                     int
		protected, rowProtected bool
		want                    string
	}{
		{"expired", 49 * time.Hour, 48, false, false, "expired_ttl"}, {"boundary", 48 * time.Hour, 48, false, false, "expired_ttl"}, {"before", 48*time.Hour - time.Nanosecond, 48, false, false, ""},
		{"protected record", 49 * time.Hour, 48, true, false, ""}, {"protected backing row", 49 * time.Hour, 48, false, true, ""}, {"disabled", 49 * time.Hour, 0, false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := questionRecord()
			a.AskedAt = lifecycleNow.Add(-tc.age)
			a.Protected = tc.protected
			reason, _ := askround.Eligible(a, tc.rowProtected, askround.Policy{TTLHours: tc.ttl}, askround.Trigger{}, lifecycleNow, time.Minute)
			if reason != tc.want {
				t.Fatalf("reason=%q want %q", reason, tc.want)
			}
		})
	}
}

func TestLifecycleProgressUsesFullSessionRef(t *testing.T) {
	for _, tc := range []struct{ machine, session, want string }{{"machine_a", "session", "session_progressed"}, {"machine_b", "session", ""}, {"machine_a", "other", ""}, {"", "session", ""}} {
		reason, _ := askround.Eligible(questionRecord(), false, askround.Policy{CloseOnProgress: true}, askround.Trigger{MachineID: tc.machine, SessionID: tc.session}, lifecycleNow, time.Minute)
		if reason != tc.want {
			t.Fatalf("%s/%s: %q", tc.machine, tc.session, reason)
		}
	}
}

func TestLifecycleSupersedesExplicitAndNormalizedKeys(t *testing.T) {
	for _, tc := range []struct {
		name          string
		merge         askround.Merge
		protected     bool
		machine       string
		session       string
		ownerVerified bool
		want          string
	}{
		{"explicit_same_session", askround.Merge{SupersedesTodoIDs: []string{"todo_ask_old"}}, false, "machine_a", "session", false, "superseded"},
		{"explicit_owner_verified", askround.Merge{SupersedesTodoIDs: []string{"todo_ask_old"}}, false, "", "", true, "superseded"},
		{"explicit_protected_exempt", askround.Merge{SupersedesTodoIDs: []string{"todo_ask_old"}}, true, "machine_a", "session", true, ""},
		{"explicit_cross_session_blocked", askround.Merge{SupersedesTodoIDs: []string{"todo_ask_old"}}, false, "machine_b", "other", false, ""},
		{"root_same_session", askround.Merge{RootKey: " TRIP   Hotel "}, false, "machine_a", "session", false, "superseded"},
		{"root_cross_session_blocked", askround.Merge{RootKey: " TRIP   Hotel "}, false, "machine_b", "other", false, ""},
		{"alias_same_session", askround.Merge{DedupKey: "Trip Hotel"}, false, "machine_a", "session", false, "superseded"},
		{"different", askround.Merge{RootKey: "trip flight"}, false, "machine_a", "session", false, ""},
		{"protected_implicit", askround.Merge{RootKey: "trip hotel"}, true, "machine_a", "session", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := questionRecord()
			a.Protected = tc.protected
			reason, into := askround.Eligible(a, false, askround.Policy{SupersedeSameRoot: true}, askround.Trigger{
				MachineID: tc.machine, SessionID: tc.session, NewID: "todo_ask_new", Merge: tc.merge, OwnerVerified: tc.ownerVerified,
			}, lifecycleNow, time.Minute)
			if reason != tc.want || reason != "" && into != "todo_ask_new" {
				t.Fatalf("%q merged_into=%q (want %q)", reason, into, tc.want)
			}
		})
	}
	a := questionRecord()
	a.TodoID = "todo_ask_new"
	if r, _ := askround.Eligible(a, false, askround.Policy{SupersedeSameRoot: true}, askround.Trigger{MachineID: "machine_a", SessionID: "session", NewID: a.TodoID, Merge: askround.Merge{RootKey: a.RootKey}}, lifecycleNow, time.Minute); r != "" {
		t.Fatal("replacement closed itself")
	}
	// Pre-upgrade legacy records without Protected set must still recover protection from CardSource
	// or irreversible deadline metadata across TTL, session progress, and supersedes.
	for _, legacy := range []struct {
		name   string
		mutate func(*askround.TodoRecord)
	}{
		{"legacy_card_source_irreversible", func(r *askround.TodoRecord) { r.Protected = false; r.CardSource = "decision_irreversible" }},
		{"legacy_card_source_outward", func(r *askround.TodoRecord) { r.Protected = false; r.CardSource = "decision_outward" }},
		{"legacy_irreversible_deadline", func(r *askround.TodoRecord) {
			r.Protected = false
			r.Deadline = lifecycleNow.Add(time.Hour)
			r.Reversible = false
		}},
	} {
		t.Run(legacy.name, func(t *testing.T) {
			r := questionRecord()
			legacy.mutate(&r)
			if !askround.RecordProtected(r) {
				t.Fatalf("expected RecordProtected=true for %+v", r)
			}
			got, _ := askround.Eligible(r, false,
				askround.Policy{TTLHours: 48, CloseOnProgress: true, SupersedeSameRoot: true},
				askround.Trigger{MachineID: "machine_a", SessionID: "session", NewID: "todo_ask_new", Merge: askround.Merge{SupersedesTodoIDs: []string{r.TodoID}, RootKey: r.RootKey}, OwnerVerified: true},
				lifecycleNow, time.Minute)
			if got != "" {
				t.Fatalf("legacy protected record closed with reason %q", got)
			}
		})
	}
	// Prune must never drop an actively claimed record even when older than retention or exceeding cap.
	claimedOld := askround.TodoRecord{TodoID: "todo_ask_claimed", AskedAt: lifecycleNow.Add(-40 * 24 * time.Hour), ClaimedAt: lifecycleNow}
	fresh := askround.TodoRecord{TodoID: "todo_ask_fresh", AskedAt: lifecycleNow}
	pruned := askround.Prune([]askround.TodoRecord{claimedOld, fresh}, lifecycleNow, 30*24*time.Hour, 1)
	if len(pruned) != 1 || pruned[0].TodoID != "todo_ask_claimed" {
		t.Fatalf("Prune dropped actively claimed record: %+v", pruned)
	}
}

func TestLifecycleTerminalAndClaimFences(t *testing.T) {
	for _, edit := range []func(*askround.TodoRecord){func(a *askround.TodoRecord) { a.AnsweredAt = lifecycleNow }, func(a *askround.TodoRecord) { a.DroppedAt = lifecycleNow }, func(a *askround.TodoRecord) { a.ClaimedAt = lifecycleNow }, func(a *askround.TodoRecord) { a.ByDefault = true }, func(a *askround.TodoRecord) { a.TodoID = "todo_od_outside" }} {
		a := questionRecord()
		edit(&a)
		if r, _ := askround.Eligible(a, false, askround.Policy{TTLHours: 48}, askround.Trigger{}, lifecycleNow, time.Minute); r != "" {
			t.Fatalf("terminal or claimed question closed: %+v", a)
		}
	}
}

type lifecycleHarness struct {
	writer, ask, relay        sync.Mutex
	records                   []askround.TodoRecord
	open                      bool
	load                      bool
	fail                      error
	commits, applied, changes int
}

func newLifecycleHarness() *lifecycleHarness {
	return &lifecycleHarness{records: []askround.TodoRecord{questionRecord()}, open: true, load: true}
}
func (h *lifecycleHarness) host(t *testing.T) askround.LifecycleHost {
	return askround.LifecycleHost{Writer: &h.writer, Ask: &h.ask, Relay: &h.relay, Records: &h.records,
		Load: func() bool { return h.load }, Open: func(string) (bool, bool) { return h.open, false },
		Commit: func(_ context.Context, records []askround.TodoRecord, ids []string, now time.Time) ([]db.TodoRow, error) {
			h.commits++
			if h.fail != nil {
				return nil, h.fail
			}
			if len(ids) != 1 || records[0].DoneReason != "expired_ttl" {
				t.Error("commit did not receive terminal record and backing row together")
			}
			return []db.TodoRow{{ID: ids[0], DoneAt: &now}}, nil
		},
		Applied: func([]db.TodoRow) { h.applied++; h.open = false }, Changed: func() {
			for _, mu := range []*sync.Mutex{&h.writer, &h.ask, &h.relay} {
				if !mu.TryLock() {
					t.Error("notification ran while a lifecycle lock was held")
					return
				}
				mu.Unlock()
			}
			h.changes++
		}}
}
func TestLifecycleFailedLoadAndPersistencePublishNothing(t *testing.T) {
	for _, load := range []bool{false, true} {
		h := newLifecycleHarness()
		h.load = load
		h.fail = errors.New("store unavailable")
		before := append([]askround.TodoRecord(nil), h.records...)
		n, err := askround.Sweep(context.Background(), h.host(t), askround.Policy{TTLHours: 48}, askround.Trigger{}, lifecycleNow, time.Minute)
		if n != 0 || err == nil || !reflect.DeepEqual(before, h.records) || h.applied != 0 || h.changes != 0 || !h.open || !load && h.commits != 0 {
			t.Fatalf("failed closure published state: %+v n=%d err=%v", h, n, err)
		}
	}
}
func TestLifecycleConcurrentAnswerAndAutoCloseHaveOneWinner(t *testing.T) {
	for i := 0; i < 100; i++ {
		h := newLifecycleHarness()
		host := h.host(t)
		// A competing answer may hold the locks after Sweep releases them. Acquire
		// them here; the uncontended batch test checks notification lock release.
		host.Changed = func() {
			h.writer.Lock()
			defer h.writer.Unlock()
			h.ask.Lock()
			defer h.ask.Unlock()
			h.relay.Lock()
			defer h.relay.Unlock()
			h.changes++
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			h.writer.Lock()
			defer h.writer.Unlock()
			h.ask.Lock()
			defer h.ask.Unlock()
			h.relay.Lock()
			defer h.relay.Unlock()
			if h.records[0].DroppedAt.IsZero() && h.open {
				h.records[0].AnsweredAt = lifecycleNow
				h.open = false
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			if _, err := askround.Sweep(context.Background(), host, askround.Policy{TTLHours: 48}, askround.Trigger{}, lifecycleNow, time.Minute); err != nil {
				t.Error(err)
			}
		}()
		close(start)
		wg.Wait()
		a := h.records[0]
		if a.AnsweredAt.IsZero() == a.DroppedAt.IsZero() || h.open || h.commits > 1 || h.changes != h.applied {
			t.Fatalf("terminal winners: %+v", h)
		}
	}
}
func TestLifecycleAtomicBatchAndLockOrder(t *testing.T) {
	h := newLifecycleHarness()
	h.records = append(h.records, askround.TodoRecord{TodoID: "todo_ask_other", AskedAt: lifecycleNow.Add(-50 * time.Hour)})
	host := h.host(t)
	host.Load = func() bool {
		for _, mu := range []*sync.Mutex{&h.writer, &h.ask, &h.relay} {
			if mu.TryLock() {
				mu.Unlock()
				t.Error("load ran without all ordered locks")
			}
		}
		return true
	}
	host.Commit = func(_ context.Context, records []askround.TodoRecord, ids []string, now time.Time) ([]db.TodoRow, error) {
		if len(ids) != 2 || records[0].DroppedAt.IsZero() || records[1].DroppedAt.IsZero() {
			t.Fatal("closure was not batched atomically")
		}
		return []db.TodoRow{{ID: ids[0], DoneAt: &now}, {ID: ids[1], DoneAt: &now}}, nil
	}
	n, err := askround.Sweep(context.Background(), host, askround.Policy{TTLHours: 48}, askround.Trigger{}, lifecycleNow, time.Minute)
	if n != 2 || err != nil || h.changes != 1 {
		t.Fatalf("batch n=%d err=%v", n, err)
	}
}
