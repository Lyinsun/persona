package convinturn

import "testing"

func TestKeyNamespace(t *testing.T) {
	k := Key("relay-abc123")
	if k != "conv:relay-abc123" {
		t.Fatalf("Key = %q", k)
	}
	if !IsKey(k) || IsKey("card:ix1") || IsKey("a2a:t1:2") {
		t.Fatal("IsKey must match only the conv namespace")
	}
	if got := OnceID(k); got != "relay-abc123" {
		t.Fatalf("OnceID = %q", got)
	}
}

func TestSelectClaim(t *testing.T) {
	queue := []string{"relay-head", "relay-mid", "relay-tail"}
	cases := []struct {
		name         string
		onceID       string
		drainingHead bool
		wantIndex    int
		wantAllow    bool
	}{
		{"middle claimable", "relay-mid", false, 1, true},
		{"tail claimable", "relay-tail", false, 2, true},
		{"head not draining claimable", "relay-head", false, 0, true},
		{"head draining yields to drain", "relay-head", true, 0, false},
		{"missing already delivered", "relay-gone", false, -1, false},
		{"missing while draining", "relay-gone", true, -1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx, allow := SelectClaim(queue, tc.onceID, tc.drainingHead)
			if idx != tc.wantIndex || allow != tc.wantAllow {
				t.Fatalf("SelectClaim(%q, draining=%v) = (%d,%v), want (%d,%v)",
					tc.onceID, tc.drainingHead, idx, allow, tc.wantIndex, tc.wantAllow)
			}
		})
	}
}

func TestSelectClaimEmptyQueue(t *testing.T) {
	if idx, allow := SelectClaim(nil, "relay-x", false); idx != -1 || allow {
		t.Fatalf("empty queue = (%d,%v)", idx, allow)
	}
}

func TestSelectPreservesReservedOrderAndDrainingHead(t *testing.T) {
	queue := []string{"one", "two", "three"}
	r := Reservation{}
	r.Add("one")
	r.Add("three")
	taken, kept := Select(queue, true, true, r.Includes)
	if len(taken) != 0 || len(kept) != 3 {
		t.Fatal("batch passed an owned head")
	}
	taken, kept = Select(queue, true, false, r.Includes)
	if len(taken) != 1 || taken[0] != "three" || len(kept) != 2 || kept[0] != "one" {
		t.Fatal(taken, kept)
	}
	taken, kept = Select(queue, false, true, r.Includes)
	if len(taken) != 2 || taken[0] != "one" || taken[1] != "three" || len(kept) != 1 || kept[0] != "two" || queue[0] != "one" || queue[1] != "two" {
		t.Fatal(queue, taken, kept)
	}
}
