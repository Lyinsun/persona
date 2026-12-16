package sessioncache

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func item(id string, seq int, role, kind, text string) proto.Item {
	return proto.Item{ID: id, Seq: seq, Role: role, Kind: kind, Text: text, TS: time.Unix(int64(seq), 0).UTC()}
}

func ptr(v int) *int { return &v }

func userItem(seq int, text string) proto.Item {
	return item(fmt.Sprintf("u%d#0", seq), seq, "user", proto.KindText, text)
}

func assistantItem(seq int, text string) proto.Item {
	return item(fmt.Sprintf("a%d#0", seq), seq, "assistant", proto.KindText, text)
}

func latestPage(history string, hasMore bool, items ...proto.Item) Page {
	to := 0
	if len(items) > 0 {
		to = items[len(items)-1].Seq
	}
	return Page{items: items, hasMore: hasMore, span: Span{history: history, toSeq: &to}}
}

func keyOf(mid, sid string) Key { return Key{machineID: mid, sessionID: sid} }

func TestLatestPageHotHitAndFences(t *testing.T) {
	var c Cache
	k := keyOf("m", "s")
	session := Session{listed: true, rev: 7}
	items := []proto.Item{userItem(1, "q1"), assistantItem(2, "a1"), userItem(3, "q2"), assistantItem(4, "a2")}
	var stored []proto.Item
	stored = append(stored, items...)
	c.Store(k, session, Query{turns: 2}, latestPage("h1", false, stored...))
	// The cache owns copies and must not be affected by later caller mutation.
	stored[0].Text = "mutated"

	got, ok := c.Lookup(k, session, Query{turns: 2})
	if !ok || len(got.Items()) != 4 || got.History() != "h1" || got.Items()[0].Text != "q1" || got.Items()[3].Text != "a2" {
		t.Fatalf("latest lookup = %+v, %v", got, ok)
	}
	if got.HasMore() {
		t.Fatal("page with no more should keep has_more false")
	}

	// A different rev is fenced out.
	if _, ok := c.Lookup(k, Session{listed: true, rev: 8}, Query{turns: 2}); ok {
		t.Fatal("rev mismatch must not hit")
	}
	// Assistant conversations belong to durable history.
	if _, ok := c.Lookup(k, Session{listed: true, rev: 7, assistant: true}, Query{}); ok {
		t.Fatal("assistant conversation must bypass")
	}
	if c.Len() != 1 {
		t.Fatalf("len = %d", c.Len())
	}
	c.Invalidate(k.machineID, k.sessionID)
	if c.Len() != 0 {
		t.Fatal("invalidate did not drop entry")
	}
}

func TestStrictAndNonCacheableQueriesBypass(t *testing.T) {
	var c Cache
	k := keyOf("m", "s")
	s := Session{listed: true, rev: 1}
	c.Store(k, s, Query{}, latestPage("h", false, userItem(1, "q"), assistantItem(2, "a")))
	for _, q := range []Query{
		{strict: true},
		{userInputs: true},
		{includeBeforeClear: true},
		{foldRange: true},
	} {
		if _, ok := c.Lookup(k, s, q); ok {
			t.Fatalf("query %+v must bypass cache", q)
		}
		if _, ok := c.Stale(k, s, q); ok {
			t.Fatalf("stale query %+v must bypass cache", q)
		}
	}
	// Strict responses are never stored.
	c.Store(k, Session{rev: 2}, Query{strict: true}, latestPage("h2", false, userItem(1, "q")))
	if c.Len() != 1 {
		t.Fatalf("strict store changed cache len=%d", c.Len())
	}
}

func TestAfterSeqReadsAndPagination(t *testing.T) {
	var c Cache
	k := keyOf("m", "s")
	s := Session{listed: true, rev: 3}
	items := []proto.Item{userItem(1, "q1"), assistantItem(2, "a1"), userItem(3, "q2"), assistantItem(4, "a2")}
	c.Store(k, s, Query{turns: 2}, Page{items: items, hasMore: true, span: Span{history: "h", toSeq: ptr(4)}})
	got, ok := c.Lookup(k, s, Query{after: true, afterSeq: 2})
	if !ok || len(got.Items()) != 2 || got.Items()[0].Seq != 3 || got.Items()[1].Seq != 4 || got.MoreAfter() || got.ToSeq() == nil || *got.ToSeq() != 4 || got.FromSeq() == nil || *got.FromSeq() != 2 {
		t.Fatalf("after_seq = %+v, %v", got, ok)
	}
	got, ok = c.Lookup(k, s, Query{after: true, afterSeq: 4})
	if !ok || len(got.Items()) != 0 || got.HasMore() || *got.ToSeq() != 4 {
		t.Fatalf("empty after_seq = %+v, %v", got, ok)
	}
	if _, ok := c.Lookup(k, s, Query{after: true, afterSeq: 5}); ok {
		t.Fatal("after_seq past covered end must bypass")
	}
	// The latest page with before_seq can be served from the cached window when it has enough turns.
	got, ok = c.Lookup(k, s, Query{turns: 1, beforeSeq: 3})
	if !ok || len(got.Items()) != 2 || got.Items()[0].Seq != 1 || got.Items()[1].Seq != 2 || !got.HasMore() {
		t.Fatalf("before page = %+v, %v", got, ok)
	}
	if got.ToSeq() == nil || *got.ToSeq() != 2 {
		t.Fatalf("before page to_seq = %v", got.ToSeq())
	}
	// Asking for a page before the cached window cannot be answered exactly.
	if _, ok := c.Lookup(k, s, Query{turns: 2, beforeSeq: 3}); ok {
		t.Fatal("page reaching before the cached window must bypass")
	}
}

func TestAfterSeqStoreMergesAndTracksEnd(t *testing.T) {
	var c Cache
	k := keyOf("m", "s")
	s := Session{listed: true, rev: 1}
	ts := ptr(2)
	fs := ptr(0)
	res := Page{items: []proto.Item{userItem(1, "q"), assistantItem(2, "a")}, moreAfter: true, span: Span{history: "h", fromSeq: fs, toSeq: ts}}
	c.Store(k, s, Query{after: true, afterSeq: 0}, res)
	// more_after true means the cache does not yet know the end.
	if _, ok := c.Lookup(k, s, Query{turns: 2}); ok {
		t.Fatal("non-end entry must not serve a latest page")
	}
	if _, ok := c.Lookup(k, s, Query{after: true, afterSeq: 2}); ok {
		t.Fatal("non-end entry must not claim the end for after_seq")
	}
	// Delivering the rest marks the tail complete.
	fs2 := ptr(2)
	ts2 := ptr(4)
	c.Store(k, s, Query{after: true, afterSeq: 2}, Page{items: []proto.Item{userItem(3, "q2"), assistantItem(4, "a2")}, moreAfter: false, span: Span{history: "h", fromSeq: fs2, toSeq: ts2}})
	got, ok := c.Lookup(k, s, Query{turns: 2})
	if !ok || len(got.Items()) != 4 || got.HasMore() {
		t.Fatalf("latest after completion = %+v, %v", got, ok)
	}
}

func TestPushWriteThroughAndRewriteInvalidation(t *testing.T) {
	var c Cache
	k := keyOf("m", "s")
	s := Session{listed: true, rev: 4}
	c.Store(k, s, Query{turns: 2}, latestPage("h1", false, userItem(1, "q"), assistantItem(2, "a")))
	// Incremental live push extends the tail.
	c.ApplyPush(k, s, Span{history: "h1", fromSeq: ptr(2), toSeq: ptr(4)}, []proto.Item{userItem(3, "q2"), assistantItem(4, "a2")})
	got, ok := c.Lookup(k, s, Query{turns: 2})
	if !ok || len(got.Items()) != 4 || got.Items()[2].Text != "q2" {
		t.Fatalf("after push = %+v, %v", got, ok)
	}
	got, ok = c.Lookup(k, s, Query{after: true, afterSeq: 2})
	if !ok || len(got.Items()) != 2 || got.Items()[0].Seq != 3 {
		t.Fatalf("after push after_seq = %+v, %v", got, ok)
	}

	// A new history invalidates immediately and is not kept as a partial replay.
	c.ApplyPush(k, s, Span{history: "h2", fromSeq: ptr(0), toSeq: ptr(1)}, []proto.Item{userItem(1, "new")})
	if _, ok := c.Lookup(k, s, Query{turns: 2}); ok {
		t.Fatal("rewrite push must invalidate old cache")
	}
	if c.Len() != 0 {
		t.Fatalf("rewrite left %d entries", c.Len())
	}
	// A bare push into an empty cache seeds a usable tail.
	c.ApplyPush(k, s, Span{history: "h3", fromSeq: ptr(0), toSeq: ptr(2)}, []proto.Item{userItem(1, "q"), assistantItem(2, "a")})
	if got, ok := c.Lookup(k, s, Query{turns: 2}); !ok || len(got.Items()) != 2 || got.History() != "h3" {
		t.Fatalf("push-seeded cache = %+v, %v", got, ok)
	}

	// A clear-floor change invalidates too.
	clear := ptr(5)
	c.ApplyPush(k, s, Span{history: "h3", fromSeq: ptr(2), toSeq: ptr(3), clearFloorSeq: clear}, []proto.Item{userItem(3, "after clear")})
	if _, ok := c.Lookup(k, s, Query{turns: 2}); ok {
		t.Fatal("clear-floor change must invalidate old cache")
	}

	// A gap invalidates the old tail instead of stitching a hole.
	c.ApplyPush(k, s, Span{history: "h4", fromSeq: ptr(0), toSeq: ptr(2)}, []proto.Item{userItem(1, "q"), assistantItem(2, "a")})
	c.ApplyPush(k, s, Span{history: "h4", fromSeq: ptr(10), toSeq: ptr(11)}, []proto.Item{assistantItem(11, "later")})
	got, ok = c.Lookup(k, s, Query{after: true, afterSeq: 10})
	if !ok || len(got.Items()) != 1 || got.Items()[0].Seq != 11 {
		t.Fatalf("gap replacement = %+v, %v", got, ok)
	}
	if _, ok := c.Lookup(k, s, Query{turns: 2}); ok {
		t.Fatal("gap-tail must not serve latest turns it does not hold")
	}
}

func TestAssistantAndDeletedSessionsAreNeverStoredOrServed(t *testing.T) {
	var c Cache
	k := keyOf("m", "assistant")
	c.Store(k, Session{listed: true, rev: 1, assistant: true}, Query{}, latestPage("h", false, userItem(1, "q")))
	if c.Len() != 0 {
		t.Fatal("assistant conversation was cached")
	}
	k2 := keyOf("m", "s")
	c.Store(k2, Session{listed: true, rev: 1}, Query{}, latestPage("h", false, userItem(1, "q")))
	if _, ok := c.Lookup(k2, Session{listed: true, rev: 1, deleted: true}, Query{}); ok {
		t.Fatal("deleted session must not hit")
	}
	c.ApplyPush(k2, Session{listed: true, rev: 1, deleted: true}, Span{history: "h", fromSeq: ptr(1), toSeq: ptr(2)}, []proto.Item{assistantItem(2, "a")})
	if c.Len() != 1 {
		t.Fatal("deleted session push was stored")
	}
}

func TestStaleServesReadOnlyHistoryWhenOffline(t *testing.T) {
	var c Cache
	k := keyOf("m", "s")
	s := Session{listed: true, rev: 2}
	items := []proto.Item{userItem(1, "q"), assistantItem(2, "a"), userItem(3, "q2"), assistantItem(4, "a2")}
	c.Store(k, s, Query{turns: 2}, Page{items: items, hasMore: true, span: Span{history: "h", toSeq: ptr(4), clearFloorSeq: ptr(0)}})
	// Even when the list moved to a newer rev, offline reads serve the stale tail marked stale/fallback/partial.
	stale, ok := c.Stale(k, Session{listed: true, rev: 9}, Query{turns: 2})
	if !ok || !stale.Stale() || !stale.Fallback() || !stale.Partial() {
		t.Fatalf("stale = %+v, %v", stale, ok)
	}
	if len(stale.Items()) != 4 || stale.History() != "h" || !stale.HasMore() || stale.ClearFloorSeq() == nil || *stale.ClearFloorSeq() != 0 {
		t.Fatalf("stale items = %+v", stale)
	}
	// A partial page fallback still returns cached tail when the exact page cannot be computed.
	fallback, ok := c.Stale(k, Session{rev: 9}, Query{turns: 5})
	if !ok || !fallback.Stale() || len(fallback.Items()) != 4 {
		t.Fatalf("stale fallback = %+v, %v", fallback, ok)
	}
	// Fresh lookup still misses on the rev fence.
	if _, ok := c.Lookup(k, Session{rev: 9}, Query{turns: 2}); ok {
		t.Fatal("rev mismatch hit fresh lookup")
	}
	c.Invalidate(k.machineID, k.sessionID)
	if _, ok := c.Stale(k, Session{rev: 2}, Query{turns: 2}); ok {
		t.Fatal("invalidated entry served stale")
	}
}

func TestNodeUnavailable(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{context.Canceled, false},
		{errors.New("offline"), true},
		{context.DeadlineExceeded, true},
		{&rpc.Error{Code: "machine_offline"}, true},
		{&rpc.Error{Code: "not_found", Message: "gone"}, false},
		{&rpc.Error{Code: "conversation_deleted", Message: "gone"}, false},
		{&rpc.Error{Code: "bad_request", Message: "bad"}, false},
	} {
		if got := NodeUnavailable(tt.err); got != tt.want {
			t.Errorf("NodeUnavailable(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

func TestCacheBoundsAndLeastRecentlyUsedEviction(t *testing.T) {
	var c Cache
	turns := Query{turns: 2}
	for i := 0; i < MaxSessions+5; i++ {
		k := Key{machineID: "m", sessionID: fmt.Sprintf("s%d", i)}
		c.Store(k, Session{rev: 1}, turns, latestPage("h", false, userItem(1, "q"), assistantItem(2, "a")))
	}
	if c.Len() > MaxSessions {
		t.Fatalf("len = %d > %d", c.Len(), MaxSessions)
	}
	// Reading the oldest remaining entry makes it recent; a new entry then evicts a different one.
	oldest := Key{machineID: "m", sessionID: "s5"}
	if _, ok := c.Lookup(oldest, Session{rev: 1}, turns); !ok {
		t.Fatal("expected an early retained entry")
	}
	// Fill by size: an enormous single turn is trimmed rather than stored unbounded.
	k := Key{machineID: "m", sessionID: "huge"}
	var big []proto.Item
	for i := 0; i < MaxItemsPerSession+10; i++ {
		big = append(big, item(fmt.Sprintf("b%d", i), i+1, "assistant", proto.KindText, ""))
	}
	c.Store(k, Session{rev: 1}, Query{limit: 500}, Page{items: big, hasMore: true, span: Span{history: "h", toSeq: ptr(len(big))}})
	got, ok := c.Lookup(k, Session{rev: 1}, Query{limit: 500})
	if !ok || len(got.Items()) > MaxItemsPerSession || len(got.Items()) == 0 {
		t.Fatalf("bounded lookup len = %d, ok=%v", len(got.Items()), ok)
	}
	// Ten oldest lines were dropped, so the coverage floor moved to seq 10.
	if _, ok := c.Lookup(k, Session{rev: 1}, Query{after: true, afterSeq: 9}); ok {
		t.Fatal("after_seq before trimmed coverage must bypass")
	}
	if _, ok := c.Lookup(k, Session{rev: 1}, Query{after: true, afterSeq: 10}); !ok {
		t.Fatal("after_seq at coverage floor must serve")
	}
}

func TestFoldWorkIsAppliedToRawTail(t *testing.T) {
	var c Cache
	k := keyOf("m", "s")
	s := Session{rev: 1}
	items := []proto.Item{
		userItem(1, "q"),
		{ID: "t1#0", Seq: 2, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "t1", ToolName: "Read", ToolInput: []byte(`{"path":"a"}`)},
		{ID: "t2#0", Seq: 3, Role: "user", Kind: proto.KindToolResult, ToolUseID: "t1", Text: "contents"},
		{ID: "t3#0", Seq: 4, Role: "assistant", Kind: proto.KindThinking, Text: "thinking..."},
		assistantItem(5, "done"),
	}
	c.Store(k, s, Query{turns: 1}, latestPage("h", false, items...))
	got, ok := c.Lookup(k, s, Query{turns: 1, foldWork: true})
	if !ok || len(got.Items()) == 0 {
		t.Fatalf("folded lookup = %+v, %v", got, ok)
	}
	foundFold := false
	for _, it := range got.Items() {
		if it.Kind == proto.KindFold {
			foundFold = true
		}
	}
	if !foundFold {
		t.Fatalf("expected a fold item, got %+v", got.Items())
	}
	// Unfolded requests still see the raw items.
	raw, ok := c.Lookup(k, s, Query{turns: 1})
	if !ok || len(raw.Items()) != len(items) {
		t.Fatalf("raw lookup = %+v, %v", raw, ok)
	}
}

func TestFoldEntryDoesNotServeUnfoldedRequests(t *testing.T) {
	var c Cache
	k := keyOf("m", "s")
	s := Session{rev: 1}
	c.Store(k, s, Query{turns: 1, foldWork: true}, latestPage("h", false, userItem(1, "q"), assistantItem(2, "a")))
	if _, ok := c.Lookup(k, s, Query{turns: 1}); ok {
		t.Fatal("folded entry served unfolded request")
	}
	if _, ok := c.Lookup(k, s, Query{turns: 1, foldWork: true}); !ok {
		t.Fatal("folded entry did not serve folded request")
	}
}

func TestQueryFrom(t *testing.T) {
	q := QueryFrom(url.Values{
		"strict": {"1"}, "user_inputs": {"1"}, "include_before_clear": {"1"}, "through_seq": {"5"},
		"after_seq": {"7"}, "before_seq": {"3"}, "turns": {"2"}, "limit": {"50"}, "fold_work": {"1"}, "lazy_images": {"1"},
	})
	if !q.strict || !q.userInputs || !q.includeBeforeClear || !q.foldRange || !q.after || q.afterSeq != 7 ||
		q.beforeSeq != 3 || q.turns != 2 || q.limit != 50 || !q.foldWork || !q.lazyImages {
		t.Fatalf("QueryFrom = %+v", q)
	}
	if q := QueryFrom(url.Values{"after_seq": {"0"}}); !q.after || q.afterSeq != 0 {
		t.Fatalf("after_seq=0 must still be an after query: %+v", q)
	}
	if q := QueryFrom(url.Values{"through_seq": {"0"}}); q.foldRange {
		t.Fatalf("through_seq=0 is not a fold range: %+v", q)
	}
}
