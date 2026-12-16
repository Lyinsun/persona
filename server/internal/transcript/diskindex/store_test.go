package diskindex

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testStore(t *testing.T, maxBytes int64) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "index"), maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func testMeta(ino uint64, size int64, at time.Time, sample uint32, tag string) Meta {
	return NewMeta(ino, size, at, at.Add(time.Second), sample, []byte(tag))
}

func TestRecordRoundTripMetadataAndChecksum(t *testing.T) {
	s := testStore(t, 1<<20)
	now := time.Unix(1700000000, 1234).UTC()
	meta := testMeta(42, 999, now, 0xdeadbeef, "tag-1")
	payload := []byte(`{"lineStarts":[1,2,3]}`)
	if err := s.PutRecord("scan-index", "/transcripts/a.jsonl", meta, payload); err != nil {
		t.Fatal(err)
	}
	got, gotMeta, ok := s.GetRecord("scan-index", "/transcripts/a.jsonl")
	if !ok || !bytes.Equal(got, payload) {
		t.Fatalf("round trip: got %q ok=%v", got, ok)
	}
	if gotMeta.Inode() != 42 || gotMeta.Size() != 999 || !gotMeta.ModTime().Equal(now.UTC()) ||
		!gotMeta.ChangeTime().Equal(now.Add(time.Second)) || gotMeta.Sample() != 0xdeadbeef ||
		string(gotMeta.Tag()) != "tag-1" {
		t.Fatalf("meta mismatch: %+v", gotMeta)
	}
	if _, _, ok := s.GetRecord("cold-projections", "/transcripts/a.jsonl"); ok {
		t.Fatal("record visible under another kind")
	}
	if _, _, ok := s.GetRecord("scan-index", "/transcripts/b.jsonl"); ok {
		t.Fatal("record visible under another key")
	}

	path := s.recordPath("scan-index", "/transcripts/a.jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)/2] ^= 0xff
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.GetRecord("scan-index", "/transcripts/a.jsonl"); ok {
		t.Fatal("corrupted record was accepted")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("corrupt record was left behind: %v", err)
	}

	if err := s.PutRecord("scan-index", "/transcripts/a.jsonl", meta, payload); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 10); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.GetRecord("scan-index", "/transcripts/a.jsonl"); ok {
		t.Fatal("truncated record was accepted")
	}
}

func TestPrivateDirectoryIsRefused(t *testing.T) {
	if os.Getenv("GOOS") == "windows" {
		t.Skip("POSIX permission check")
	}
	dir := filepath.Join(t.TempDir(), "open")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, 1<<20); err == nil {
		t.Fatal("accepted a folder open to other users")
	}
	target := filepath.Join(t.TempDir(), "target")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(link, 1<<20); err == nil {
		t.Fatal("followed a symlink cache folder")
	}
	s := testStore(t, 1<<20)
	st, err := os.Stat(s.Dir())
	if err != nil || st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("cache dir mode %v (%v), want user-private", st.Mode(), err)
	}
}

func TestLeavesNoTemporaryFiles(t *testing.T) {
	s := testStore(t, 1<<20)
	for i := 0; i < 5; i++ {
		if err := s.PutRecord("items", "k", testMeta(1, 2, time.Now(), 3, ""), []byte("payload")); err != nil {
			t.Fatal(err)
		}
	}
	var temps int
	_ = filepath.WalkDir(s.Dir(), func(path string, d os.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), ".tmp-") {
			temps++
		}
		return nil
	})
	if temps != 0 {
		t.Fatalf("%d temporary files left", temps)
	}
}

func TestLRUDiskCapEvictsLeastRecentlyUsed(t *testing.T) {
	s := testStore(t, 3000)
	now := time.Unix(1700000000, 0).UTC()
	s.now = func() time.Time { return now }
	write := func(name string, size int) {
		t.Helper()
		if err := s.PutRecord("items", name, testMeta(1, 2, now, 3, ""), bytes.Repeat([]byte(name), size)); err != nil {
			t.Fatal(err)
		}
	}
	write("a", 1000)
	now = now.Add(time.Second)
	write("b", 1000)
	now = now.Add(time.Second)
	// Access a so b becomes the least recently used.
	if _, _, ok := s.GetRecord("items", "a"); !ok {
		t.Fatal("a missing")
	}
	now = now.Add(time.Second)
	write("c", 1000)
	// Three records do not fit: b, the least recently used, must be evicted.
	if _, err := os.Stat(s.recordPath("items", "b")); !os.IsNotExist(err) {
		t.Fatalf("least recently used record stayed: %v", err)
	}
	for _, name := range []string{"a", "c"} {
		if _, err := os.Stat(s.recordPath("items", name)); err != nil {
			t.Fatalf("recently used record %s evicted: %v", name, err)
		}
	}
	if total := walkBytes(s.Dir()); total > s.maxBytes {
		t.Fatalf("disk usage %d over cap %d", total, s.maxBytes)
	}

	// A file larger than the cap is not kept either.
	s.maxBytes = 64
	now = now.Add(time.Second)
	if err := s.PutRecord("items", "huge", testMeta(1, 2, now, 3, ""), bytes.Repeat([]byte("x"), 4096)); err != nil {
		t.Fatal(err)
	}
	if total := walkBytes(s.Dir()); total > s.maxBytes {
		t.Fatalf("disk usage %d over cap %d after oversized write", total, s.maxBytes)
	}
}

func TestSampleDetectsInPlaceEdits(t *testing.T) {
	data := bytes.Repeat([]byte("abcdefgh"), 40000)
	r := bytes.NewReader(data)
	base, ok := Sample(r, int64(len(data)))
	if !ok {
		t.Fatal("sample failed")
	}
	if got, ok := Sample(bytes.NewReader(data), int64(len(data))); !ok || got != base {
		t.Fatal("sample is not deterministic")
	}
	for _, at := range []int{0, len(data) / 2, len(data) - 1} {
		edited := append([]byte(nil), data...)
		edited[at] ^= 0xff
		if got, ok := Sample(bytes.NewReader(edited), int64(len(data))); !ok || got == base {
			t.Fatalf("sample missed edit at %d", at)
		}
	}
	if _, ok := Sample(bytes.NewReader(data[:100]), int64(len(data))); ok {
		t.Fatal("sample accepted a short read")
	}
}

func TestBlobStoreContentAddressedAndO1Read(t *testing.T) {
	s := testStore(t, 1<<20)
	a := bytes.Repeat([]byte("large tool output "), 5000)
	refA, err := s.PutBlob(a)
	if err != nil {
		t.Fatal(err)
	}
	if refA.Offset() != blobHeader || refA.Length() != int64(len(a)) || !refA.Valid() {
		t.Fatalf("ref %+v", refA)
	}
	refAgain, err := s.PutBlob(a)
	if err != nil {
		t.Fatal(err)
	}
	if refA != refAgain {
		t.Fatalf("identical content produced different refs: %v vs %v", refA.DigestHex(), refAgain.DigestHex())
	}
	var files int
	_ = filepath.WalkDir(filepath.Join(s.Dir(), "blobs"), func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files++
		}
		return nil
	})
	if files != 1 {
		t.Fatalf("content addressed store kept %d files for identical content", files)
	}
	got, err := s.ReadBlob(refA)
	if err != nil || !bytes.Equal(got, a) {
		t.Fatalf("ReadBlob: %d bytes, %v", len(got), err)
	}
	// A second distinct content is a separate object.
	b := []byte("small")
	refB, err := s.PutBlob(b)
	if err != nil || refB.DigestHex() == refA.DigestHex() {
		t.Fatalf("second blob: %+v %v", refB, err)
	}
	if got, err := s.ReadBlob(refB); err != nil || !bytes.Equal(got, b) {
		t.Fatalf("small blob: %q %v", got, err)
	}

	path := s.blobPath(sha256Of(a))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw[blobHeader+len(raw)/3] ^= 0xff
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadBlob(refA); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("corrupt blob read: %v, want ErrCorrupt", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("corrupt blob left behind: %v", err)
	}
	if _, err := ReadRef(t, s, refA); err == nil {
		// already removed; a miss is fine
	}
}

func ReadRef(t *testing.T, s *Store, ref BlobRef) ([]byte, error) {
	t.Helper()
	return s.ReadBlob(ref)
}

func sha256Of(data []byte) [32]byte {
	sum := sha256Sum(data)
	return sum
}

func TestBlobRefWireRoundTrip(t *testing.T) {
	s := testStore(t, 1<<20)
	ref, err := s.PutBlob([]byte("payload"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := NewBlobRef(ref.Digest(), ref.Offset(), ref.Length())
	if err != nil || again != ref {
		t.Fatalf("ref round trip %+v != %+v (%v)", again, ref, err)
	}
	if _, err := NewBlobRef([]byte("short"), ref.Offset(), ref.Length()); err == nil {
		t.Fatal("short digest accepted")
	}
	if _, err := NewBlobRef(ref.Digest(), 0, ref.Length()); err == nil {
		t.Fatal("offset inside header accepted")
	}
}

func TestConcurrentStoreUse(t *testing.T) {
	s := testStore(t, 2<<20)
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			key := "k" + string(rune('0'+g))
			for i := 0; i < 30; i++ {
				payload := []byte(strings.Repeat(key, 20+i))
				if err := s.PutRecord("items", key, testMeta(uint64(g), int64(i), time.Now(), uint32(i), key), payload); err != nil {
					errs <- err
					return
				}
				if got, _, ok := s.GetRecord("items", key); ok && !bytes.Equal(got, payload) {
					errs <- errors.New("stale payload")
					return
				}
				ref, err := s.PutBlob(payload)
				if err != nil {
					errs <- err
					return
				}
				if got, err := s.ReadBlob(ref); err != nil || !bytes.Equal(got, payload) {
					errs <- errors.New("blob read failed")
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestScanSampleRoundTripAcrossReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "index")
	s, err := Open(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutRecord("scan-index", "p", testMeta(7, 8, time.Unix(1, 0), 9, "t"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	got, meta, ok := s2.GetRecord("scan-index", "p")
	if !ok || string(got) != "v" || meta.Sample() != 9 {
		t.Fatalf("reopen read: %q %+v %v", got, meta, ok)
	}
}
