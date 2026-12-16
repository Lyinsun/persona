package kbtools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/kb"
)

func retireHostWithMemory(t *testing.T) *fakeHost {
	t.Helper()
	h := newHost(t)
	if err := h.e.Store.PutProject(&kb.Project{Slug: "proj", Name: "Proj", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	if err := h.e.AppendProjectMemory("proj", kb.ProjectMemoryRecord{
		ID: "pit-1", Type: kb.ProjectMemoryPitfall, Conclusion: "Stale pitfall text",
	}); err != nil {
		t.Fatal(err)
	}
	return h
}

// A retire_memory call writes the tombstone and reports it in the receipt; the host scope sees the canonical slug.
func TestKBUpdateRetireMemoryReceipt(t *testing.T) {
	h := retireHostWithMemory(t)
	out, err := New(h).Tool(context.Background(), "kb_update", json.RawMessage(
		`{"kind":"projects","id":"proj","retire_memory":[{"id":"pit-1","reason":"no longer true"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `Retired 1 project memory record(s) in project "proj"`) ||
		!strings.Contains(out, "pit-1 -> tombstone memory-retired-") ||
		!strings.Contains(out, "they no longer reach snapshots or dispatches") {
		t.Fatalf("receipt missing retire details:\n%s", out)
	}
	if h.retireSlug != "proj" || h.retireUsed != kb.ProjectMemoryOwner {
		t.Fatalf("scope = %q by %q, want proj/owner", h.retireSlug, h.retireUsed)
	}
	mem, ok := h.e.ProjectMemoryForDispatch("proj", 5, 5, 5)
	if !ok || len(mem.Pitfalls) != 0 {
		t.Fatalf("pitfall still dispatched: %+v ok=%v", mem.Pitfalls, ok)
	}
}

// Unknown ids are listed per item under "Not retired" without failing the whole batch; the existing id is retired.
func TestKBUpdateRetireMemoryListsMissing(t *testing.T) {
	h := retireHostWithMemory(t)
	out, err := New(h).Tool(context.Background(), "kb_update", json.RawMessage(
		`{"kind":"projects","id":"proj","retire_memory":[{"id":"pit-1"},{"id":"ghost"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Retired 1") || !strings.Contains(out, "Not retired:") ||
		!strings.Contains(out, "ghost: project memory record not found") {
		t.Fatalf("partial receipt wrong:\n%s", out)
	}
}

// A denied scope fails the call before any tombstone is written.
func TestKBUpdateRetireMemoryScopeDenied(t *testing.T) {
	h := retireHostWithMemory(t)
	h.retireErr = errors.New("only the main conversation or the bound lead may retire")
	if _, err := New(h).Tool(context.Background(), "kb_update", json.RawMessage(
		`{"kind":"projects","id":"proj","retire_memory":[{"id":"pit-1"}]}`)); err == nil ||
		!strings.Contains(err.Error(), "bound lead") {
		t.Fatalf("denied scope error = %v", err)
	}
	mem, _ := h.e.ProjectMemoryForDispatch("proj", 5, 5, 5)
	if len(mem.Pitfalls) != 1 {
		t.Fatalf("denied call wrote a tombstone: %+v", mem.Pitfalls)
	}
}

// retire_memory is projects-only and capped at ten items.
func TestKBUpdateRetireMemoryValidation(t *testing.T) {
	h := newHost(t)
	if _, err := New(h).Tool(context.Background(), "kb_update", json.RawMessage(
		`{"kind":"chats","id":"c1","retire_memory":[{"id":"x"}]}`)); err == nil ||
		!strings.Contains(err.Error(), "only to kind=projects") {
		t.Fatalf("non-project error = %v", err)
	}
	items := make([]string, 11)
	for i := range items {
		items[i] = `{"id":"x"}`
	}
	args := `{"kind":"projects","id":"proj","retire_memory":[` + strings.Join(items, ",") + `]}`
	if _, err := New(h).Tool(context.Background(), "kb_update", json.RawMessage(args)); err == nil ||
		!strings.Contains(err.Error(), "at most 10") {
		t.Fatalf("cap error = %v", err)
	}
}

// A mixed payload retires and still applies the ordinary entity fields, with both receipts.
func TestKBUpdateRetireMemoryMixedWithFields(t *testing.T) {
	h := retireHostWithMemory(t)
	out, err := New(h).Tool(context.Background(), "kb_update", json.RawMessage(
		`{"kind":"projects","id":"proj","goal":"Ship it","retire_memory":[{"id":"pit-1"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Retired 1") || !strings.Contains(out, "Saved projects/proj.") {
		t.Fatalf("mixed receipt missing parts:\n%s", out)
	}
	p, ok := h.e.Store.Project("proj")
	if !ok || p.Goal != "Ship it" {
		t.Fatalf("ordinary field not applied: %+v ok=%v", p, ok)
	}
}
