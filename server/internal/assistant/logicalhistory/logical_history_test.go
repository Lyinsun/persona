package logicalhistory

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/durablehistory"
	"github.com/nwverse/persona/server/internal/assistant/histguard"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistant/ports"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestSegmentStarredItemIDs(t *testing.T) {
	stars := []string{"legacy", "segment:two:row:1", "segment:one:reply", "segment:other:reply"}
	for _, ordinal := range []int{0, 1} {
		first := logwire.Segment{ID: "one", Ordinal: ordinal}
		if got := segmentStarredItemIDs(first, stars); !slices.Equal(got, []string{"legacy", "reply"}) {
			t.Errorf("ordinal %d got %q, want the bare and first-segment stars", ordinal, got)
		}
	}
	next := logwire.Segment{ID: "two", Ordinal: 2}
	got := segmentStarredItemIDs(next, append(stars, "segment:two:", "segment:two-more:row:1"))
	if len(got) != 1 || next.ItemID(got[0]) != "segment:two:row:1" {
		t.Fatalf("later segment got %q, want only row:1 with its full ID preserved", got)
	}
}

type inputStore struct {
	ports.LogicalConversationStore
	conv *db.LogicalConversation
}

func (s inputStore) LogicalConversation(context.Context, string, string) (*db.LogicalConversation, error) {
	return s.conv, nil
}

type frozenInputHost struct {
	fakeHost
	t *testing.T
}

func (h frozenInputHost) HistoryAnswer(ctx context.Context, _, _ string, raw json.RawMessage) (json.RawMessage, bool, error) {
	var p durablehistory.Params
	if err := json.Unmarshal(raw, &p); err != nil {
		h.t.Fatal(err)
	}
	if p.SessionID != "old" || histguard.LiveRead(ctx) || intValue(p.Before) != 3 {
		h.t.Fatalf("expected a bounded read of the frozen segment, got %s (live %v)", raw, histguard.LiveRead(ctx))
	}
	if !p.Highlights || !slices.Equal(p.StarredItemIDs, []string{"reply"}) {
		h.t.Fatalf("wrong stars sent to the physical source: %s", raw)
	}
	// An older source can ignore before_seq and return a position in its private tail.
	return json.RawMessage(`{"total":2,"inputs":[{"id":"reply","seq":2},{"id":"late","seq":3}]}`), true, nil
}

func TestStarredInputsStopAtFrozenEnd(t *testing.T) {
	conv := &db.LogicalConversation{Segments: []logwire.Segment{
		{ID: "one", Ordinal: 1, State: "retired", FrozenEnd: new(0)},
		{ID: "two", Ordinal: 2, State: "retired", SessionID: "old", FrozenEnd: new(2)},
	}}
	c := New(frozenInputHost{fakeHost{platformtest.NewBase(t)}, t})
	p := durablehistory.Params{Highlights: true, StarredItemIDs: []string{"legacy", "segment:two:reply"}}
	raw, err := c.logicalUserInputs(histguard.WithLiveRead(t.Context()), inputStore{conv: conv}, conv, p)
	if err != nil {
		t.Fatal(err)
	}
	var got proto.UserInputIndex
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	want := []proto.UserInputPosition{{ID: "segment:two:reply", Seq: 2}}
	if got.Total != 1 || !slices.EqualFunc(got.Inputs, want, proto.UserInputPosition.Equal) {
		t.Fatalf("frozen index %s, want only the position at the boundary", raw)
	}
}
