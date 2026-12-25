package node

import "testing"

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
