package node

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/devicewire"
)

func TestOrcaTabsReporterSkipsUnchangedCountAndRetriesFailure(t *testing.T) {
	r := &orcaTabsReporter{}
	calls, sent := 0, []int{}
	send := func(count int) func() bool {
		return func() bool {
			calls++
			if calls == 1 {
				return false // the hub was not reached; do not mark this count sent
			}
			sent = append(sent, count)
			return true
		}
	}

	r.observe("orca", 201, true, send(201))  // failed send
	r.observe("orca", 201, true, send(201))  // retry succeeds
	r.observe("orca", 201, true, send(201))  // unchanged: no event
	r.observe("orca", 200, true, send(200))  // a real change sends again
	r.observe("orca", 199, false, send(199)) // no complete count yet: no event

	if calls != 3 || len(sent) != 2 || sent[0] != 201 || sent[1] != 200 {
		t.Fatalf("send calls = %d, sent counts = %v; want 3 calls and [201 200]", calls, sent)
	}
}

func TestOrcaTabsReporterRepeatsUnchangedCountOnlyAtResetOrAbove(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
		want  int
	}{
		{name: "below reset", count: devicewire.OrcaTabsReset - 1, want: 1},
		{name: "at reset", count: devicewire.OrcaTabsReset, want: 2},
		{name: "high", count: 201, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &orcaTabsReporter{}
			now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
			calls := 0
			send := func() bool { calls++; return true }

			r.observeAt("orca", tc.count, true, now, send)
			r.observeAt("orca", tc.count, true, now.Add(orcaTabsRepeat-time.Second), send)
			if calls != 1 {
				t.Fatalf("count %d sent %d times before the repeat interval, want one", tc.count, calls)
			}
			r.observeAt("orca", tc.count, true, now.Add(orcaTabsRepeat), send)
			if calls != tc.want {
				t.Fatalf("count %d sent %d times after the repeat interval, want %d", tc.count, calls, tc.want)
			}
		})
	}
}
