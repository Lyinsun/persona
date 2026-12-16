package assistant

import (
	"context"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/kb"
)

// kbMemoryRetireEnv reuses notesEnv's registry-backed leader fixture (conv_lead is the registered lead bound to
// 天气-app; conv_other is a lead with no bound project) and adds a second project with memory. The Settings.Leaders
// reference stays in the registered notesEnv fixture, not in this new test file (supervision guard).
func kbMemoryRetireEnv(t *testing.T) (*Service, *kb.Engine) {
	t.Helper()
	s, _ := notesEnv(t)
	setSettings(t, s, func(v *Settings) {
		v.MachineID = "server"
		v.Main = "main-chat"
	})
	e := kbEng(t, s)
	if err := e.Store.PutProject(&kb.Project{Slug: "proj-b", Name: "Proj B", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	for _, rec := range [][3]string{
		{"天气-app", "pit-weather", "stale note in weather"},
		{"proj-b", "pit-proj-b", "stale note in proj b"},
	} {
		slug, id, text := rec[0], rec[1], rec[2]
		if err := e.AppendProjectMemory(slug, kb.ProjectMemoryRecord{
			ID: id, Type: kb.ProjectMemoryPitfall, Conclusion: text,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return s, e
}

// The main conversation may retire any project's records.
func TestKBRetireMemoryMainAllowed(t *testing.T) {
	s, e := kbMemoryRetireEnv(t)
	out, err := runTool(s, "main-chat", "kb_update", map[string]any{
		"kind": "projects", "id": "天气-app",
		"retire_memory": []map[string]string{{"id": "pit-weather", "reason": "gone"}},
	})
	if err != nil {
		t.Fatalf("main retire rejected: %v", err)
	}
	if !strings.Contains(out, "Retired 1") {
		t.Fatalf("receipt = %q", out)
	}
	if tomb := latestTombstone(t, e, "天气-app"); tomb.Verification != kb.ProjectMemoryOwner {
		t.Fatalf("tombstone by = %q, want owner", tomb.Verification)
	}
}

// A direction lead may retire only its own bound project.
func TestKBRetireMemoryLeaderBoundProjectOnly(t *testing.T) {
	s, e := kbMemoryRetireEnv(t)
	if _, err := runTool(s, "conv_lead", "kb_update", map[string]any{
		"kind": "projects", "id": "天气-app",
		"retire_memory": []map[string]string{{"id": "pit-weather"}},
	}); err != nil {
		t.Fatalf("bound lead retire rejected: %v", err)
	}
	if tomb := latestTombstone(t, e, "天气-app"); tomb.Verification != kb.ProjectMemoryLeader {
		t.Fatalf("tombstone by = %q, want leader", tomb.Verification)
	}
	// conv_lead trying an unbound project is refused and writes nothing.
	if _, err := runTool(s, "conv_lead", "kb_update", map[string]any{
		"kind": "projects", "id": "proj-b",
		"retire_memory": []map[string]string{{"id": "pit-proj-b"}},
	}); err == nil || !strings.Contains(err.Error(), "bound to this project") {
		t.Fatalf("cross-project lead error = %v", err)
	}
	if mem, _ := e.ProjectMemoryForDispatch("proj-b", 5, 5, 5); len(mem.Pitfalls) != 1 {
		t.Fatalf("cross-project refusal wrote data: %+v", mem.Pitfalls)
	}
}

// A task worker / unrelated conversation is denied even for a project it can read.
func TestKBRetireMemoryWorkerDenied(t *testing.T) {
	s, e := kbMemoryRetireEnv(t)
	if _, err := runTool(s, "worker-session", "kb_update", map[string]any{
		"kind": "projects", "id": "天气-app",
		"retire_memory": []map[string]string{{"id": "pit-weather"}},
	}); err == nil || !strings.Contains(err.Error(), "main conversation") {
		t.Fatalf("worker retire error = %v", err)
	}
	if mem, _ := e.ProjectMemoryForDispatch("天气-app", 5, 5, 5); len(mem.Pitfalls) != 1 {
		t.Fatalf("worker denial wrote a tombstone: %+v", mem.Pitfalls)
	}
}

// After a leader retires a pitfall through the tool, the leader snapshot section no longer carries its text.
func TestKBRetireMemoryRemovesLeaderSnapshotEntry(t *testing.T) {
	s, e := kbMemoryRetireEnv(t)
	if _, err := runTool(s, "conv_lead", "kb_update", map[string]any{
		"kind": "projects", "id": "天气-app",
		"retire_memory": []map[string]string{{"id": "pit-weather", "reason": "stale"}},
	}); err != nil {
		t.Fatal(err)
	}
	section := s.leaderKBMemorySection(context.Background(), "server", "conv_lead")
	if strings.Contains(section, "stale note in weather") {
		t.Fatalf("retired pitfall still in leader snapshot section:\n%s", section)
	}
	if mem, ok := e.ProjectMemoryForDispatch("天气-app", 5, 5, 5); !ok || len(mem.Pitfalls) != 0 {
		t.Fatalf("dispatch after retire = %+v ok=%v", mem.Pitfalls, ok)
	}
}

func latestTombstone(t *testing.T, e *kb.Engine, slug string) kb.ProjectMemoryRecord {
	t.Helper()
	all := e.ProjectMemory(slug, 50)
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].Type == kb.ProjectMemoryRetired {
			return all[i]
		}
	}
	t.Fatalf("no memory_retired tombstone for %s", slug)
	return kb.ProjectMemoryRecord{}
}
