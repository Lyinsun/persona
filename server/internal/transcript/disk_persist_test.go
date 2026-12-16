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
