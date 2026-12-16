package transcript

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript/diskindex"
)

func useTempDiskIndex(t *testing.T, maxBytes int64) *diskindex.Store {
	t.Helper()
	root := filepath.Join(t.TempDir(), "index")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	restore := diskindex.ConfigureRoot(root, maxBytes)
	t.Cleanup(restore)
	store, err := diskindex.DefaultStore("transcript", 0)
	if err != nil {
		t.Fatalf("disk index store unavailable: %v", err)
	}
	return store
}

func recordFiles(t *testing.T, root, kind string) []string {
	t.Helper()
	var out []string
	dir := filepath.Join(root, "records", kind)
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, path)
		}
		return nil
	})
	return out
}

func corruptFirstRecord(t *testing.T, root, kind string) {
	t.Helper()
	files := recordFiles(t, root, kind)
	if len(files) == 0 {
		t.Fatalf("no %s record under %s", kind, root)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)/2] ^= 0xff
	if err := os.WriteFile(files[0], raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func corruptBlobs(t *testing.T, root string) int {
	t.Helper()
	count := 0
	_ = filepath.WalkDir(filepath.Join(root, "blobs"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		raw[len(raw)-1] ^= 0xff
		_ = os.WriteFile(path, raw, 0o600)
		count++
		return nil
	})
	return count
}

func TestDiskScanIndexReusedAcrossMemoryResetAndRebuiltOnCorruption(t *testing.T) {
	store := useTempDiskIndex(t, 64<<20)
	resetScanCache(t)
	defer func(w int64) { windowBytes = w }(windowBytes)
	windowBytes = 64 << 10
	p := bigClaudeTranscript(t, 6)
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFile(p)
	if _, err := f.Refresh(); err != nil {
		t.Fatal(err)
	}
	if f.base == 0 {
		t.Fatal("the big file was not opened cold")
	}
	if got := recordFiles(t, store.Dir(), "scan-index"); len(got) == 0 {
		t.Fatal("scan index was not persisted")
	}

	// Simulate a restart: forget the in-memory cache and read the file cold again.
	resetScanCache(t)
	scanRead.Store(0)
	f2 := NewFile(p)
	if _, err := f2.Refresh(); err != nil {
		t.Fatal(err)
	}
	if read := scanRead.Load(); read >= st.Size()/2 {
		t.Fatalf("restart scan re-read %d of %d bytes; disk scan index was not reused", read, st.Size())
	}

	// Corrupting the record forces a transparent rebuild from the file.
	corruptFirstRecord(t, store.Dir(), "scan-index")
	resetScanCache(t)
	scanRead.Store(0)
	f3 := NewFile(p)
	if _, err := f3.Refresh(); err != nil {
		t.Fatal(err)
	}
	if read := scanRead.Load(); read < st.Size() {
		t.Fatalf("corrupt scan index was still reused (read %d of %d)", read, st.Size())
	}
	if _, _, ok := store.GetRecord("scan-index", p); !ok {
		t.Fatal("scan index was not rebuilt after corruption")
	}

	// A same-size rewrite of the first line with the old mtime restored invalidates the index.
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	oldMtime := st.ModTime()
	crlf := bytes.IndexByte(data, '\n')
	if crlf < 0 {
		t.Fatal("no newline")
	}
	copy(data[:crlf], bytes.ToUpper(data[:crlf]))
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}
	resetScanCache(t)
	scanRead.Store(0)
	f4 := NewFile(p)
	if _, err := f4.Refresh(); err != nil {
		t.Fatal(err)
	}
	if read := scanRead.Load(); read < st.Size() {
		t.Fatalf("a rewritten first line was accepted from the scan index (read %d of %d)", read, st.Size())
	}
}

func TestDiskColdProjectionRestartReuseCorruptionAndMismatch(t *testing.T) {
	store := useTempDiskIndex(t, 64<<20)
	smallColdWindow(t)
	path := coldScanFixture(t, filepath.Join(t.TempDir(), "cold.jsonl"), "a", 60)

	var visits atomic.Int64
	hook := func(highlights bool, seq int) {
		if highlights == coldScanInputs {
			visits.Add(1)
		}
	}
	coldScanLineHook.Store(&hook)
	t.Cleanup(func() { coldScanLineHook.Store(nil) })

	f1 := NewFile(path)
	if _, err := f1.Refresh(); err != nil {
		t.Fatal(err)
	}
	want, err := f1.CompactUserInputs(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if visits.Load() == 0 {
		t.Fatal("first cold scan did not run")
	}
	if got := recordFiles(t, store.Dir(), "cold-projections"); len(got) == 0 {
		t.Fatal("cold projection was not persisted")
	}

	// Restart reuse: a new File loads the projection without visiting a line.
	visits.Store(0)
	f2 := NewFile(path)
	if _, err := f2.Refresh(); err != nil {
		t.Fatal(err)
	}
	got, err := f2.CompactUserInputs(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if visits.Load() != 0 {
		t.Fatalf("restart cold projection rescanned %d lines", visits.Load())
	}
	sameIndex(t, "restart cold projection", got, want)

	// Corrupt projection: transparent fallback rebuilds it.
	corruptFirstRecord(t, store.Dir(), "cold-projections")
	visits.Store(0)
	f3 := NewFile(path)
	if _, err := f3.Refresh(); err != nil {
		t.Fatal(err)
	}
	got, err = f3.CompactUserInputs(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if visits.Load() == 0 {
		t.Fatal("corrupt cold projection did not fall back to a scan")
	}
	sameIndex(t, "cold projection after corruption", got, want)

	// The rebuilt record is reusable again.
	visits.Store(0)
	f4 := NewFile(path)
	if _, err := f4.Refresh(); err != nil {
		t.Fatal(err)
	}
	if got, err = f4.CompactUserInputs(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if visits.Load() != 0 {
		t.Fatalf("rebuilt cold projection rescanned %d lines", visits.Load())
	}
	sameIndex(t, "rebuilt cold projection", got, want)

	// Identity mismatch (mtime changed at the same size) invalidates the record.
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, st.ModTime().Add(2e9), st.ModTime().Add(2e9)); err != nil {
		t.Fatal(err)
	}
	visits.Store(0)
	f5 := NewFile(path)
	if _, err := f5.Refresh(); err != nil {
		t.Fatal(err)
	}
	if _, err := f5.CompactUserInputs(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if visits.Load() == 0 {
		t.Fatal("cold projection with mismatched identity was reused")
	}
}

func TestDiskColdHighlightProjectionAndTreeRestartReuse(t *testing.T) {
	store := useTempDiskIndex(t, 64<<20)
	smallColdWindow(t)
	path := coldScanFixture(t, filepath.Join(t.TempDir(), "cold-hl.jsonl"), "hl", 60)
	var visits atomic.Int64
	hook := func(highlights bool, seq int) {
		if highlights == coldScanHighlights {
			visits.Add(1)
		}
	}
	coldScanLineHook.Store(&hook)
	t.Cleanup(func() { coldScanLineHook.Store(nil) })

	f1 := NewFile(path)
	if _, err := f1.Refresh(); err != nil {
		t.Fatal(err)
	}
	want, err := f1.CompactUserInputsWithHighlights(context.Background(), 0, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if visits.Load() == 0 {
		t.Fatal("first highlight cold scan did not run")
	}
	if len(recordFiles(t, store.Dir(), "cold-projections")) == 0 {
		t.Fatal("highlight projection was not persisted")
	}
	visits.Store(0)
	f2 := NewFile(path)
	if _, err := f2.Refresh(); err != nil {
		t.Fatal(err)
	}
	got, err := f2.CompactUserInputsWithHighlights(context.Background(), 0, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if visits.Load() != 0 {
		t.Fatalf("restart highlight projection rescanned %d lines", visits.Load())
	}
	sameIndex(t, "restart highlight projection", got, want)
	if bps := f2.BranchPoints(); len(bps) != 1 || bps[0].RootUUID != "u-gone" {
		t.Fatalf("restored branch tree: got %+v, want root u-gone", bps)
	}
	// The persisted tree is reused by the other projection without rebuilding the cold topology.
	visits.Store(0)
	input, err := f2.CompactUserInputs(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if bps := f2.BranchPoints(); len(bps) != 1 || bps[0].RootUUID != "u-gone" {
		t.Fatalf("branch tree after input projection: got %+v", bps)
	}
	if input.Total == 0 {
		t.Fatal("input projection empty after restored highlights")
	}
}

func oversizedToolTranscript(t testing.TB, dir string, text string) (path string, id string) {
	t.Helper()
	p := filepath.Join(dir, "big-tool.jsonl")
	var b strings.Builder
	fmt.Fprintf(&b, `{"type":"user","uuid":"u0","timestamp":"2026-11-10T10:00:00Z","message":{"role":"user","content":"start"}}`+"\n")
	fmt.Fprintf(&b, `{"type":"assistant","uuid":"a0","parentUuid":"u0","timestamp":"2026-11-10T10:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call1","name":"Bash","input":{"command":"cat big"}}]}}`+"\n")
	content, _ := json.Marshal(text)
	fmt.Fprintf(&b, `{"type":"user","uuid":"r1","parentUuid":"a0","timestamp":"2026-11-10T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call1","content":%s}]}}`+"\n", content)
	parent := "r1"
	for i := 0; i < 120; i++ {
		u, a := fmt.Sprintf("u%d", i+1), fmt.Sprintf("a%d", i+1)
		fmt.Fprintf(&b, `{"type":"user","uuid":%q,"parentUuid":%q,"timestamp":"2026-11-10T10:01:00Z","message":{"role":"user","content":"question %d"}}`+"\n", u, parent, i)
		fmt.Fprintf(&b, `{"type":"assistant","uuid":%q,"parentUuid":%q,"timestamp":"2026-11-10T10:01:01Z","message":{"role":"assistant","content":[{"type":"text","text":"answer %d %s"}]}}`+"\n", a, u, i, strings.Repeat("pad ", 60))
		parent = a
	}
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return p, "r1#0"
}

func loadedContains(items []proto.Item, id string) bool {
	for _, it := range items {
		if it.ID == id {
			return true
		}
	}
	return false
}

func TestDiskOversizedBlobAndFullO1AfterRestart(t *testing.T) {
	store := useTempDiskIndex(t, 64<<20)
	smallColdWindow(t)
	windowBytes = 2048
	defer func(w int64) { windowBytes = w }(windowBytes)
	huge := strings.Repeat("oversized tool output ", 10000) // ~210 KB, cut on pages and stored in the blob sidecar
	path, id := oversizedToolTranscript(t, t.TempDir(), huge)

	f1 := NewFile(path)
	if _, err := f1.Refresh(); err != nil {
		t.Fatal(err)
	}
	if f1.base < 3 {
		t.Fatalf("fixture did not open cold before the oversized item (base %d)", f1.base)
	}
	if loaded, _ := f1.LoadedItems(); loadedContains(loaded, id) {
		t.Fatal("oversized item unexpectedly inside the warm window")
	}
	first, err := f1.Full(id)
	if err != nil {
		t.Fatal(err)
	}
	if first.Text != huge || first.FullSize != 0 {
		t.Fatalf("first Full: text %d bytes, FullSize %d, want %d", len(first.Text), first.FullSize, len(huge))
	}
	if small, err := f1.Full("a0#0"); err != nil || small.Seq != 2 || small.Kind != proto.KindToolUse {
		t.Fatalf("first Full of old small item: seq %d kind %q err %v", small.Seq, small.Kind, err)
	}
	if got := recordFiles(t, store.Dir(), "items"); len(got) == 0 {
		t.Fatal("item locator index was not persisted")
	}
	blobs, _ := filepath.Glob(filepath.Join(store.Dir(), "blobs", "*", "*"))
	if len(blobs) == 0 {
		t.Fatal("oversized item was not externalized into the blob store")
	}

	// Restart: Full resolves from the disk index/blob without parsing back windows.
	f2 := NewFile(path)
	if _, err := f2.Refresh(); err != nil {
		t.Fatal(err)
	}
	before, _ := f2.LoadedItems()
	got, err := f2.Full(id)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := f2.LoadedItems()
	if got.Text != huge || got.FullSize != 0 || got.Seq != 3 {
		t.Fatalf("restart Full: text %d seq %d FullSize %d", len(got.Text), got.Seq, got.FullSize)
	}
	if len(after) != len(before) {
		t.Fatalf("restart Full parsed back: loaded items %d -> %d", len(before), len(after))
	}
	// A normal (non-externalized) old item resolves from its line locator in O(1) as well.
	small, err := f2.Full("a0#0")
	if err != nil || small.Seq != 2 || small.Kind != proto.KindToolUse {
		t.Fatalf("restart Full of old small item: seq %d kind %q err %v", small.Seq, small.Kind, err)
	}
	if after, _ := f2.LoadedItems(); len(after) != len(before) {
		t.Fatalf("restart Full of small item parsed back: %d -> %d", len(before), len(after))
	}

	// A corrupt blob falls back to the locator line in O(1), still without parsing older windows.
	if n := corruptBlobs(t, store.Dir()); n == 0 {
		t.Fatal("no blob to corrupt")
	}
	f3 := NewFile(path)
	if _, err := f3.Refresh(); err != nil {
		t.Fatal(err)
	}
	before, _ = f3.LoadedItems()
	got, err = f3.Full(id)
	if err != nil || got.Text != huge {
		t.Fatalf("Full after corrupt blob: %d bytes, %v", len(got.Text), err)
	}
	if after, _ := f3.LoadedItems(); len(after) != len(before) {
		t.Fatalf("Full after corrupt blob parsed back: %d -> %d", len(before), len(after))
	}

	// Corrupting the locator record makes Full fall back to the raw transcript scan and still return the item.
	corruptFirstRecord(t, store.Dir(), "items")
	f4 := NewFile(path)
	if _, err := f4.Refresh(); err != nil {
		t.Fatal(err)
	}
	got, err = f4.Full(id)
	if err != nil || got.Text != huge {
		t.Fatalf("Full after corrupt item index: %d bytes, %v", len(got.Text), err)
	}

	// A same-size rewrite with a restored modification time is rejected by sampled-byte validation.
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	changed := bytes.Replace(data, []byte("oversized tool output"), []byte("OVERsized tool output"), 1)
	if bytes.Equal(changed, data) {
		t.Fatal("fixture text not found")
	}
	if err := os.WriteFile(path, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	f5 := NewFile(path)
	if _, err := f5.Refresh(); err != nil {
		t.Fatal(err)
	}
	rewritten, err := f5.Full(id)
	if err != nil || !strings.HasPrefix(rewritten.Text, "OVERsized tool output") {
		t.Fatalf("stale index served rewritten item: prefix %q err %v", rewritten.Text[:min(30, len(rewritten.Text))], err)
	}
}

func TestDiskIndexConcurrentFilesAndClosedHandles(t *testing.T) {
	useTempDiskIndex(t, 64<<20)
	smallColdWindow(t)
	windowBytes = 2048
	defer func(w int64) { windowBytes = w }(windowBytes)
	huge := strings.Repeat("concurrent output ", 12000)
	path, id := oversizedToolTranscript(t, t.TempDir(), huge)
	// Warm the index once so every goroutine reads a persisted index.
	seed := NewFile(path)
	if _, err := seed.Refresh(); err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Full(id); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 4; i++ {
				f := NewFile(path)
				if _, err := f.Refresh(); err != nil {
					errs <- err
					return
				}
				it, err := f.Full(id)
				if err != nil || it.Text != huge {
					errs <- fmt.Errorf("Full: %d bytes, %w", len(it.Text), err)
					return
				}
				f.PageTurns(0, 2, 50)
			}
			if _, err := os.Stat(path); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	// No transcript or cache handle is left open: renaming the transcript and the cache root works.
	moved := path + ".moved"
	if err := os.Rename(path, moved); err != nil {
		t.Fatalf("transcript rename failed while handless: %v", err)
	}
	if err := os.Rename(path, path+".again"); err == nil {
		t.Fatal("unexpected rename of missing path succeeded")
	}
	if err := os.Rename(moved, path); err != nil {
		t.Fatal(err)
	}
	var temps int
	_ = filepath.WalkDir(filepath.Dir(path), func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), ".tmp-") {
			temps++
		}
		return nil
	})
	if temps != 0 {
		t.Fatalf("%d temp files left", temps)
	}
}

func TestDiskItemsIndexRewindAndWithdrawnIntegrity(t *testing.T) {
	t.Run("cold_scan_excludes_hidden_and_marks_withdrawn", func(t *testing.T) {
		store := useTempDiskIndex(t, 64<<20)
		smallColdWindow(t)
		path := filepath.Join(t.TempDir(), "cold-rewind-withdrawn.jsonl")
		pad := strings.Repeat("cold-pad-", 10)
		var rows strings.Builder
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-root","message":{"role":"user","content":"Root prompt"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-root","parentUuid":"u-root","message":{"role":"assistant","content":[{"type":"text","text":"Root reply."}]}}`)
		// Abandoned branch (answered, then rewound by u-keep).
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-gone","parentUuid":"a-root","message":{"role":"user","content":"Abandoned prompt"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-gone","parentUuid":"u-gone","message":{"role":"assistant","content":[{"type":"text","text":"Abandoned reply."}]}}`)
		// Active replacement branch.
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-keep","parentUuid":"a-root","message":{"role":"user","content":"Kept prompt"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-keep","parentUuid":"u-keep","message":{"role":"assistant","content":[{"type":"text","text":"Kept reply."}]}}`)
		// Unanswered user prompt withdrawn by sibling u-retry.
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-withdrawn","parentUuid":"a-keep","message":{"role":"user","content":"Withdrawn prompt"}}`)
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-retry","parentUuid":"a-keep","message":{"role":"user","content":"Retry prompt"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-retry","parentUuid":"u-retry","message":{"role":"assistant","content":[{"type":"text","text":"Retry reply."}]}}`)
		parent := "a-retry"
		for i := range 60 {
			u, a := fmt.Sprintf("u-%03d", i), fmt.Sprintf("a-%03d", i)
			fmt.Fprintf(&rows, `{"type":"user","uuid":%q,"parentUuid":%q,"message":{"role":"user","content":"Question %03d"}}`+"\n", u, parent, i)
			fmt.Fprintf(&rows, `{"type":"assistant","uuid":%q,"parentUuid":%q,"message":{"role":"assistant","content":[{"type":"text","text":"Answer %03d %s"}]}}`+"\n", a, u, i, pad)
			parent = a
		}
		if err := os.WriteFile(path, []byte(rows.String()), 0o600); err != nil {
			t.Fatal(err)
		}

		f1 := NewFile(path)
		if _, err := f1.Refresh(); err != nil {
			t.Fatal(err)
		}
		if f1.coldBase() < 15 {
			t.Fatalf("fixture did not open cold enough: base=%d", f1.coldBase())
		}
		if _, err := f1.CompactUserInputs(context.Background(), 0); err != nil {
			t.Fatal(err)
		}

		// Cold restart with both cold-projections and items on disk.
		f2 := NewFile(path)
		if _, err := f2.Refresh(); err != nil {
			t.Fatal(err)
		}
		if it, err := f2.Full("u-gone#0"); err == nil {
			t.Fatalf("cold Full resurrected abandoned u-gone#0: %+v", it)
		}
		if it, err := f2.Full("a-gone#0"); err == nil {
			t.Fatalf("cold Full resurrected abandoned a-gone#0: %+v", it)
		}
		w, err := f2.Full("u-withdrawn#0")
		if err != nil {
			t.Fatalf("cold Full(u-withdrawn#0) error: %v", err)
		}
		if !w.Withdrawn {
			t.Fatalf("cold Full(u-withdrawn#0).Withdrawn = false, want true")
		}

		// Even if cold-projections is absent/evicted, the items index itself must not resurrect
		// abandoned entries or lose Withdrawn.
		store.DeleteRecord("cold-projections", path)
		f3 := NewFile(path)
		if _, err := f3.Refresh(); err != nil {
			t.Fatal(err)
		}
		if it, err := f3.Full("u-gone#0"); err == nil {
			t.Fatalf("cold Full without cold-projections resurrected u-gone#0: %+v", it)
		}
		if it, err := f3.Full("a-gone#0"); err == nil {
			t.Fatalf("cold Full without cold-projections resurrected a-gone#0: %+v", it)
		}
		w3, err := f3.Full("u-withdrawn#0")
		if err != nil {
			t.Fatalf("cold Full(u-withdrawn#0) without cold-projections error: %v", err)
		}
		if !w3.Withdrawn {
			t.Fatalf("cold Full(u-withdrawn#0) without cold-projections Withdrawn = false, want true")
		}
	})

	t.Run("appended_rewind_prunes_persisted_items_index", func(t *testing.T) {
		useTempDiskIndex(t, 64<<20)
		smallColdWindow(t)
		path := filepath.Join(t.TempDir(), "append-rewind.jsonl")
		pad := strings.Repeat("append-pad-", 10)
		var rows strings.Builder
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-root","message":{"role":"user","content":"Root"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-root","parentUuid":"u-root","message":{"role":"assistant","content":[{"type":"text","text":"Root reply."}]}}`)
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-old","parentUuid":"a-root","message":{"role":"user","content":"Soon abandoned"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-old","parentUuid":"u-old","message":{"role":"assistant","content":[{"type":"text","text":"Soon abandoned reply."}]}}`)
		fmt.Fprintln(&rows, `{"type":"system","subtype":"turn_duration","uuid":"td-old","parentUuid":"a-old","durationMs":100}`)
		if err := os.WriteFile(path, []byte(rows.String()), 0o600); err != nil {
			t.Fatal(err)
		}

		// Index u-old and a-old before the rewind happens.
		f1 := NewFile(path)
		if _, err := f1.Refresh(); err != nil {
			t.Fatal(err)
		}
		if _, err := f1.Full("u-old#0"); err != nil {
			t.Fatalf("pre-rewind Full(u-old#0): %v", err)
		}

		// Append a rewind branching from a-root (abandons u-old/a-old) plus enough turns to push
		// u-old/a-old into the cold prefix on restart.
		var tail strings.Builder
		fmt.Fprintln(&tail, `{"type":"user","uuid":"u-new","parentUuid":"a-root","message":{"role":"user","content":"Rewound prompt"}}`)
		fmt.Fprintln(&tail, `{"type":"assistant","uuid":"a-new","parentUuid":"u-new","message":{"role":"assistant","content":[{"type":"text","text":"Rewound reply."}]}}`)
		parent := "a-new"
		for i := range 50 {
			u, a := fmt.Sprintf("u-tail-%03d", i), fmt.Sprintf("a-tail-%03d", i)
			fmt.Fprintf(&tail, `{"type":"user","uuid":%q,"parentUuid":%q,"message":{"role":"user","content":"Tail %03d"}}`+"\n", u, parent, i)
			fmt.Fprintf(&tail, `{"type":"assistant","uuid":%q,"parentUuid":%q,"message":{"role":"assistant","content":[{"type":"text","text":"Tail answer %03d %s"}]}}`+"\n", a, u, i, pad)
			parent = a
		}
		fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fh.WriteString(tail.String()); err != nil {
			fh.Close()
			t.Fatal(err)
		}
		fh.Close()

		if _, err := f1.Refresh(); err != nil {
			t.Fatal(err)
		}

		// Restart cold: u-old#0 and a-old#0 must stay hidden, not resurrected from the persisted items index.
		f2 := NewFile(path)
		if _, err := f2.Refresh(); err != nil {
			t.Fatal(err)
		}
		if f2.coldBase() < 10 {
			t.Fatalf("expected cold open after append, base=%d", f2.coldBase())
		}
		if it, err := f2.Full("u-old#0"); err == nil {
			t.Fatalf("Full resurrected rewound u-old#0 after append: %+v", it)
		}
		if it, err := f2.Full("a-old#0"); err == nil {
			t.Fatalf("Full resurrected rewound a-old#0 after append: %+v", it)
		}
	})

	t.Run("unwithdrawn_blob_item_clears_stale_withdrawn_flag", func(t *testing.T) {
		useTempDiskIndex(t, 64<<20)
		path := filepath.Join(t.TempDir(), "unwithdrawn-blob.jsonl")
		huge := strings.TrimSpace(strings.Repeat("oversized withdrawn prompt ", 5000))
		hugeJSON, _ := json.Marshal(huge)
		var rows strings.Builder
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-root","message":{"role":"user","content":"Root"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-root","parentUuid":"u-root","message":{"role":"assistant","content":[{"type":"text","text":"Root reply."}]}}`)
		fmt.Fprintf(&rows, `{"type":"user","uuid":"u-big","parentUuid":"a-root","message":{"role":"user","content":%s}}`+"\n", hugeJSON)
		// Sibling prompt initially withdraws u-big.
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-sib","parentUuid":"a-root","message":{"role":"user","content":"Sibling"}}`)
		if err := os.WriteFile(path, []byte(rows.String()), 0o600); err != nil {
			t.Fatal(err)
		}

		f := NewFile(path)
		if _, err := f.Refresh(); err != nil {
			t.Fatal(err)
		}
		got, err := f.Full("u-big#0")
		if err != nil || !got.Withdrawn || got.Text != huge {
			t.Fatalf("initial withdrawn Full: withdrawn=%v len=%d err=%v", got.Withdrawn, len(got.Text), err)
		}

		// A zero-item assistant line hanging from u-big un-withdraws it without emitting a new item.
		fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = fh.WriteString(`{"type":"assistant","uuid":"a-empty","parentUuid":"u-big","message":{"role":"assistant","content":[]}}` + "\n")
		fh.Close()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Refresh(); err != nil {
			t.Fatal(err)
		}

		// Reloaded blob must reflect un-withdrawn state (Withdrawn == false), not stale loc.withdrawn.
		got2, err := f.Full("u-big#0")
		if err != nil {
			t.Fatalf("post-reply Full(u-big#0): %v", err)
		}
		if got2.Withdrawn {
			t.Fatalf("post-reply Full(u-big#0).Withdrawn = true, want false")
		}
	})

	t.Run("cross_boundary_external_rewind_not_resurrected_on_cold_open", func(t *testing.T) {
		useTempDiskIndex(t, 64<<20)
		smallColdWindow(t)
		path := filepath.Join(t.TempDir(), "cross-boundary-rewind.jsonl")
		pad := strings.Repeat("cross-pad-", 10)
		var rows strings.Builder
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-root","message":{"role":"user","content":"Root"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-root","parentUuid":"u-root","message":{"role":"assistant","content":[{"type":"text","text":"Root reply."}]}}`)
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-target","parentUuid":"a-root","message":{"role":"user","content":"Target soon rewound"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-target","parentUuid":"u-target","message":{"role":"assistant","content":[{"type":"text","text":"Target reply."}]}}`)
		parent := "a-target"
		for i := range 60 {
			u, a := fmt.Sprintf("u-%03d", i), fmt.Sprintf("a-%03d", i)
			fmt.Fprintf(&rows, `{"type":"user","uuid":%q,"parentUuid":%q,"message":{"role":"user","content":"Question %03d"}}`+"\n", u, parent, i)
			fmt.Fprintf(&rows, `{"type":"assistant","uuid":%q,"parentUuid":%q,"message":{"role":"assistant","content":[{"type":"text","text":"Answer %03d %s"}]}}`+"\n", a, u, i, pad)
			parent = a
		}
		if err := os.WriteFile(path, []byte(rows.String()), 0o600); err != nil {
			t.Fatal(err)
		}

		// Seed items + cold-projections while u-target is still active.
		f1 := NewFile(path)
		if _, err := f1.Refresh(); err != nil {
			t.Fatal(err)
		}
		if _, err := f1.CompactUserInputs(context.Background(), 0); err != nil {
			t.Fatal(err)
		}

		// External writer appends a rewind branching back to a-root in the cold prefix.
		fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = fh.WriteString(`{"type":"user","uuid":"u-rewind","parentUuid":"a-root","message":{"role":"user","content":"Rewind back to root"}}` + "\n")
		fh.Close()
		if err != nil {
			t.Fatal(err)
		}

		// Fresh cold-opened File must NOT resurrect u-target#0 from the older items index.
		f2 := NewFile(path)
		if _, err := f2.Refresh(); err != nil {
			t.Fatal(err)
		}
		if f2.coldBase() < 15 {
			t.Fatalf("expected cold open, base=%d", f2.coldBase())
		}
		if it, err := f2.Full("u-target#0"); err == nil {
			t.Fatalf("cold Full resurrected externally rewound u-target#0: %+v", it)
		}
	})

	t.Run("external_rewind_pushed_into_cold_prefix_not_laundered", func(t *testing.T) {
		useTempDiskIndex(t, 64<<20)
		smallColdWindow(t)
		path := filepath.Join(t.TempDir(), "pushed-rewind.jsonl")
		pad := strings.Repeat("push-pad-", 10)
		var rows strings.Builder
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-root","message":{"role":"user","content":"Root"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-root","parentUuid":"u-root","message":{"role":"assistant","content":[{"type":"text","text":"Root reply."}]}}`)
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-target","parentUuid":"a-root","message":{"role":"user","content":"Soon abandoned"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-target","parentUuid":"u-target","message":{"role":"assistant","content":[{"type":"text","text":"Soon abandoned reply."}]}}`)
		parent := "a-target"
		for i := range 50 {
			u, a := fmt.Sprintf("u-%03d", i), fmt.Sprintf("a-%03d", i)
			fmt.Fprintf(&rows, `{"type":"user","uuid":%q,"parentUuid":%q,"message":{"role":"user","content":"Q %03d"}}`+"\n", u, parent, i)
			fmt.Fprintf(&rows, `{"type":"assistant","uuid":%q,"parentUuid":%q,"message":{"role":"assistant","content":[{"type":"text","text":"A %03d %s"}]}}`+"\n", a, u, i, pad)
			parent = a
		}
		if err := os.WriteFile(path, []byte(rows.String()), 0o600); err != nil {
			t.Fatal(err)
		}

		// Seed items at S1 while u-target is active.
		f1 := NewFile(path)
		if _, err := f1.Refresh(); err != nil {
			t.Fatal(err)
		}
		if _, err := f1.CompactUserInputs(context.Background(), 0); err != nil {
			t.Fatal(err)
		}

		// External writer appends a rewind plus >windowBytes linear follow-up turns so
		// the new hot window is purely linear.
		var ext strings.Builder
		fmt.Fprintln(&ext, `{"type":"user","uuid":"u-rew","parentUuid":"a-root","message":{"role":"user","content":"Rewind"}}`)
		fmt.Fprintln(&ext, `{"type":"assistant","uuid":"a-rew","parentUuid":"u-rew","message":{"role":"assistant","content":[{"type":"text","text":"Rewind reply."}]}}`)
		parent = "a-rew"
		for i := range 40 {
			u, a := fmt.Sprintf("u-after-%03d", i), fmt.Sprintf("a-after-%03d", i)
			fmt.Fprintf(&ext, `{"type":"user","uuid":%q,"parentUuid":%q,"message":{"role":"user","content":"After %03d"}}`+"\n", u, parent, i)
			fmt.Fprintf(&ext, `{"type":"assistant","uuid":%q,"parentUuid":%q,"message":{"role":"assistant","content":[{"type":"text","text":"After A %03d %s"}]}}`+"\n", a, u, i, pad)
			parent = a
		}
		fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = fh.WriteString(ext.String())
		fh.Close()
		if err != nil {
			t.Fatal(err)
		}

		// Cold restart must not launder S1 cold entries into S2 or resurrect u-target#0.
		f2 := NewFile(path)
		if _, err := f2.Refresh(); err != nil {
			t.Fatal(err)
		}
		if it, err := f2.Full("u-target#0"); err == nil {
			t.Fatalf("cold Full resurrected pushed-down rewound u-target#0: %+v", it)
		}
	})

	t.Run("cold_scan_applies_hot_window_cross_boundary_rewind_to_items", func(t *testing.T) {
		store := useTempDiskIndex(t, 64<<20)
		smallColdWindow(t)
		path := filepath.Join(t.TempDir(), "hot-rewind-cold-scan.jsonl")
		pad := strings.Repeat("hotrew-pad-", 10)
		var rows strings.Builder
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-root","message":{"role":"user","content":"Root"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-root","parentUuid":"u-root","message":{"role":"assistant","content":[{"type":"text","text":"Root reply."}]}}`)
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-target","parentUuid":"a-root","message":{"role":"user","content":"Target rewound in hot window"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-target","parentUuid":"u-target","message":{"role":"assistant","content":[{"type":"text","text":"Target reply."}]}}`)
		parent := "a-target"
		for i := range 60 {
			u, a := fmt.Sprintf("u-%03d", i), fmt.Sprintf("a-%03d", i)
			fmt.Fprintf(&rows, `{"type":"user","uuid":%q,"parentUuid":%q,"message":{"role":"user","content":"Q %03d"}}`+"\n", u, parent, i)
			fmt.Fprintf(&rows, `{"type":"assistant","uuid":%q,"parentUuid":%q,"message":{"role":"assistant","content":[{"type":"text","text":"A %03d %s"}]}}`+"\n", a, u, i, pad)
			parent = a
		}
		// Rewind sits in the hot window and targets a-root in the cold prefix.
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-hot-rew","parentUuid":"a-root","message":{"role":"user","content":"Hot rewind"}}`)
		if err := os.WriteFile(path, []byte(rows.String()), 0o600); err != nil {
			t.Fatal(err)
		}

		f1 := NewFile(path)
		if _, err := f1.Refresh(); err != nil {
			t.Fatal(err)
		}
		if _, err := f1.CompactUserInputs(context.Background(), 0); err != nil {
			t.Fatal(err)
		}

		// Even with cold-projections removed, items persisted by coldScan must exclude u-target.
		store.DeleteRecord("cold-projections", path)
		f2 := NewFile(path)
		if _, err := f2.Refresh(); err != nil {
			t.Fatal(err)
		}
		if it, err := f2.Full("u-target#0"); err == nil {
			t.Fatalf("cold Full resurrected hot-rewound u-target#0 without cold-projections: %+v", it)
		}
	})

	t.Run("ephemeral_withdraw_does_not_leak_to_shared_disk_items", func(t *testing.T) {
		store := useTempDiskIndex(t, 64<<20)
		smallColdWindow(t)
		path := filepath.Join(t.TempDir(), "ephemeral-withdraw.jsonl")
		pad := strings.Repeat("eph-pad-", 10)
		var rows strings.Builder
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-root","message":{"role":"user","content":"Root"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-root","parentUuid":"u-root","message":{"role":"assistant","content":[{"type":"text","text":"Root reply."}]}}`)
		parent := "a-root"
		for i := range 60 {
			u, a := fmt.Sprintf("u-%03d", i), fmt.Sprintf("a-%03d", i)
			fmt.Fprintf(&rows, `{"type":"user","uuid":%q,"parentUuid":%q,"message":{"role":"user","content":"Q %03d"}}`+"\n", u, parent, i)
			fmt.Fprintf(&rows, `{"type":"assistant","uuid":%q,"parentUuid":%q,"message":{"role":"assistant","content":[{"type":"text","text":"A %03d %s"}]}}`+"\n", a, u, i, pad)
			parent = a
		}
		// Unanswered tail prompt eligible for ephemeral File.Withdraw.
		fmt.Fprintf(&rows, `{"type":"user","uuid":"u-tail","parentUuid":%q,"message":{"role":"user","content":"Tail prompt"}}`+"\n", parent)
		if err := os.WriteFile(path, []byte(rows.String()), 0o600); err != nil {
			t.Fatal(err)
		}

		f1 := NewFile(path)
		if _, err := f1.Refresh(); err != nil {
			t.Fatal(err)
		}
		if _, ok := f1.Withdraw("u-tail"); !ok {
			t.Fatal("expected ephemeral Withdraw(u-tail) to succeed")
		}
		if _, err := f1.CompactUserInputs(context.Background(), 0); err != nil {
			t.Fatal(err)
		}
		store.DeleteRecord("cold-projections", path)

		// A fresh File instance must NOT inherit f1's ephemeral terminal withdrawal hint.
		f2 := NewFile(path)
		if _, err := f2.Refresh(); err != nil {
			t.Fatal(err)
		}
		got, err := f2.Full("u-tail#0")
		if err != nil {
			t.Fatalf("fresh Full(u-tail#0): %v", err)
		}
		if got.Withdrawn {
			t.Fatalf("fresh File inherited ephemeral Withdraw on u-tail#0")
		}
	})

	t.Run("loadOlder_after_external_rewind_does_not_stamp_stale_items_at_new_size", func(t *testing.T) {
		useTempDiskIndex(t, 64<<20)
		smallColdWindow(t)
		path := filepath.Join(t.TempDir(), "loadolder-external-rewind.jsonl")
		pad := strings.Repeat("lo-pad-", 10)
		var rows strings.Builder
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-root","message":{"role":"user","content":"Root"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-root","parentUuid":"u-root","message":{"role":"assistant","content":[{"type":"text","text":"Root reply."}]}}`)
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-target","parentUuid":"a-root","message":{"role":"user","content":"Target soon rewound"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-target","parentUuid":"u-target","message":{"role":"assistant","content":[{"type":"text","text":"Target reply."}]}}`)
		parent := "a-target"
		for i := range 50 {
			u, a := fmt.Sprintf("u-%03d", i), fmt.Sprintf("a-%03d", i)
			fmt.Fprintf(&rows, `{"type":"user","uuid":%q,"parentUuid":%q,"message":{"role":"user","content":"Q %03d"}}`+"\n", u, parent, i)
			fmt.Fprintf(&rows, `{"type":"assistant","uuid":%q,"parentUuid":%q,"message":{"role":"assistant","content":[{"type":"text","text":"A %03d %s"}]}}`+"\n", a, u, i, pad)
			parent = a
		}
		if err := os.WriteFile(path, []byte(rows.String()), 0o600); err != nil {
			t.Fatal(err)
		}

		f1 := NewFile(path)
		if _, err := f1.Refresh(); err != nil {
			t.Fatal(err)
		}

		// External writer appends a rewind plus >windowBytes of turns BEFORE f1 calls Full/loadOlder.
		var ext strings.Builder
		fmt.Fprintln(&ext, `{"type":"user","uuid":"u-rew","parentUuid":"a-root","message":{"role":"user","content":"Rewind"}}`)
		fmt.Fprintln(&ext, `{"type":"assistant","uuid":"a-rew","parentUuid":"u-rew","message":{"role":"assistant","content":[{"type":"text","text":"Rewind reply."}]}}`)
		parent = "a-rew"
		for i := range 40 {
			u, a := fmt.Sprintf("u-ext-%03d", i), fmt.Sprintf("a-ext-%03d", i)
			fmt.Fprintf(&ext, `{"type":"user","uuid":%q,"parentUuid":%q,"message":{"role":"user","content":"Ext %03d"}}`+"\n", u, parent, i)
			fmt.Fprintf(&ext, `{"type":"assistant","uuid":%q,"parentUuid":%q,"message":{"role":"assistant","content":[{"type":"text","text":"Ext A %03d %s"}]}}`+"\n", a, u, i, pad)
			parent = a
		}
		fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = fh.WriteString(ext.String())
		fh.Close()
		if err != nil {
			t.Fatal(err)
		}

		// f1's stale loadOlder (offset == S1 < S2) must not persist pre-rewind u-target stamped at S2.
		_, _ = f1.Full("u-target#0")

		f2 := NewFile(path)
		if _, err := f2.Refresh(); err != nil {
			t.Fatal(err)
		}
		if it, err := f2.Full("u-target#0"); err == nil {
			t.Fatalf("cold Full resurrected u-target#0 stamped by stale loadOlder: %+v", it)
		}
	})

	t.Run("same_size_v1_items_record_from_pre_fix_upgrade_is_invalidated", func(t *testing.T) {
		store := useTempDiskIndex(t, 64<<20)
		smallColdWindow(t)
		path := filepath.Join(t.TempDir(), "upgrade-v1-items.jsonl")
		pad := strings.Repeat("v1-pad-", 10)
		var rows strings.Builder
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-root","message":{"role":"user","content":"Root"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-root","parentUuid":"u-root","message":{"role":"assistant","content":[{"type":"text","text":"Root reply."}]}}`)
		deadLine := `{"type":"user","uuid":"u-dead","parentUuid":"a-root","message":{"role":"user","content":"Abandoned branch item"}}`
		deadOff := int64(rows.Len())
		fmt.Fprintln(&rows, deadLine)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-dead","parentUuid":"u-dead","message":{"role":"assistant","content":[{"type":"text","text":"Dead reply."}]}}`)
		fmt.Fprintln(&rows, `{"type":"user","uuid":"u-live","parentUuid":"a-root","message":{"role":"user","content":"Live branch"}}`)
		fmt.Fprintln(&rows, `{"type":"assistant","uuid":"a-live","parentUuid":"u-live","message":{"role":"assistant","content":[{"type":"text","text":"Live reply."}]}}`)
		parent := "a-live"
		for i := range 45 {
			u, a := fmt.Sprintf("u-%03d", i), fmt.Sprintf("a-%03d", i)
			fmt.Fprintf(&rows, `{"type":"user","uuid":%q,"parentUuid":%q,"message":{"role":"user","content":"Q %03d"}}`+"\n", u, parent, i)
			fmt.Fprintf(&rows, `{"type":"assistant","uuid":%q,"parentUuid":%q,"message":{"role":"assistant","content":[{"type":"text","text":"A %03d %s"}]}}`+"\n", a, u, i, pad)
			parent = a
		}
		if err := os.WriteFile(path, []byte(rows.String()), 0o600); err != nil {
			t.Fatal(err)
		}

		// Seed a synthetic pre-fix version-1 "items" record stamped at the exact current file
		// size/stat containing the abandoned branch item locator u-dead#0.
		fh, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		st, err := fh.Stat()
		if err != nil {
			fh.Close()
			t.Fatal(err)
		}
		sample, ok := diskindex.Sample(fh, st.Size())
		fh.Close()
		if !ok {
			t.Fatal("Sample failed")
		}
		v1Payload := encodeItemIndex(&itemIndex{
			locs: map[string]itemLocation{
				"u-dead#0": {off: deadOff, n: len(deadLine), seq: 3},
			},
			stems: map[string]itemStem{},
		})
		v1Payload[0] = 1
		v1Meta := diskindex.NewMeta(inode(st), st.Size(), st.ModTime(), diskindex.FileChangeTime(st), sample, []byte{1})
		if err := store.PutRecord("items", path, v1Meta, v1Payload); err != nil {
			t.Fatal(err)
		}

		f := NewFile(path)
		if _, err := f.Refresh(); err != nil {
			t.Fatal(err)
		}
		if it, err := f.Full("u-dead#0"); err == nil {
			t.Fatalf("cold Full resurrected abandoned u-dead#0 from same-size v1 items record: %+v", it)
		}
		// Active cold item must still be found via fallback and persist a v2 record.
		if it, err := f.Full("u-live#0"); err != nil || it.Text != "Live branch" {
			t.Fatalf("Full(u-live#0) = (%+v, %v), want Live branch", it, err)
		}
	})
}

func BenchmarkIndexedFullAfterRestart(b *testing.B) {
	b.StopTimer()
	root := filepath.Join(b.TempDir(), "index")
	if err := os.MkdirAll(root, 0o700); err != nil {
		b.Fatal(err)
	}
	storeRestore := diskindex.ConfigureRoot(root, 64<<20)
	defer storeRestore()
	oldWindow := windowBytes
	windowBytes = 2048
	defer func() { windowBytes = oldWindow }()
	huge := strings.Repeat("benchmark oversized output ", 5000)
	path, id := oversizedToolTranscript(b, b.TempDir(), huge)
	seed := NewFile(path)
	if _, err := seed.Refresh(); err != nil {
		b.Fatal(err)
	}
	if _, err := seed.Full(id); err != nil {
		b.Fatal(err)
	}
	b.StartTimer()
	for i := 0; i < b.N; i++ {
		f := NewFile(path)
		if _, err := f.Refresh(); err != nil {
			b.Fatal(err)
		}
		if it, err := f.Full(id); err != nil || it.Text != huge {
			b.Fatal(err)
		}
	}
}
