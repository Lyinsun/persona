package compaction

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const lifetime = 30 * 24 * time.Hour

func path(dir, id string) string {
	return filepath.Join(dir, "cache", "compaction", fmt.Sprintf("%x.json", sha256.Sum256([]byte(id))))
}

// Fixed stripes bound lock memory. Readers share the writer lock on Windows
// where a file held open for reading can prevent replacement.
var stripes [64]struct {
	once  sync.Once
	token chan struct{}
}

func acquire(ctx context.Context, name string) func() {
	s := &stripes[sha256.Sum256([]byte(name))[0]%64]
	s.once.Do(func() { s.token = make(chan struct{}, 1) })
	select {
	case s.token <- struct{}{}:
		return func() { <-s.token }
	case <-ctx.Done():
		return nil
	}
}

func regular(name string) *os.File {
	before, err := os.Lstat(name)
	if err != nil || !before.Mode().IsRegular() {
		return nil
	}
	f, err := os.Open(name)
	if err != nil {
		return nil
	}
	after, err := f.Stat()
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(before, after) {
		f.Close()
		return nil
	}
	return f
}

func cacheOK(dir string, create bool) bool {
	for _, child := range []string{"cache", "compaction"} {
		dir = filepath.Join(dir, child)
		if create {
			if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
				return false
			}
		}
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

// Skip an entire oversized attachment and resume at the next physical line.
func scan(ctx context.Context, f io.Reader, id string, p CompactionProfile) []byte {
	const maxLine = 16 << 20
	r := bufio.NewReaderSize(f, 64<<10)
	var l ledger
	var line []byte
	skip := false
	seq := 0
	for ctx.Err() == nil {
		part, err := r.ReadSlice('\n')
		if len(line)+len(part) > maxLine {
			skip = true
		}
		if !skip {
			line = append(line, part...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil && err != io.EOF {
			return nil
		}
		seq++
		if !skip && len(line) > 0 {
			l.collect(ctx, line, id, seq, p.Budget())
		}
		if err == io.EOF {
			return l.fit(p)
		}
		line = line[:0]
		skip = false
	}
	return nil
}

// Capture serializes a session's scan, atomic replacement and validation.
func Capture(parent context.Context, dir, id, transcript string, p CompactionProfile) bool {
	if dir == "" || id == "" || filepath.Base(transcript) != id+".jsonl" || parent.Err() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	dest := path(dir, id)
	unlock := acquire(ctx, dest)
	if unlock == nil {
		return false
	}
	defer unlock()
	f := regular(transcript)
	if f == nil {
		return false
	}
	data := scan(ctx, f, id, p)
	f.Close()
	if len(data) == 0 || ctx.Err() != nil || !cacheOK(dir, true) {
		return false
	}
	if st, err := os.Lstat(dest); err == nil && !st.Mode().IsRegular() || err != nil && !os.IsNotExist(err) {
		return false
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".checkpoint-*")
	if err != nil {
		return false
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err != nil || closeErr != nil || ctx.Err() != nil || os.Rename(tmp.Name(), dest) != nil {
		return false
	}
	return Restore(read(dest), p) != "" && ctx.Err() == nil
}

func read(name string) string {
	f := regular(name)
	if f == nil {
		return ""
	}
	defer f.Close()
	maxBytes := int64(Discussion().Budget())
	st, err := f.Stat()
	if err != nil || st.Size() > maxBytes || time.Since(st.ModTime()) > lifetime {
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(b)) > maxBytes {
		return ""
	}
	return string(b)
}

func Load(dir, id string) string {
	if dir == "" || id == "" || !cacheOK(dir, false) {
		return ""
	}
	name := path(dir, id)
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	unlock := acquire(ctx, name)
	if unlock == nil {
		return ""
	}
	defer unlock()
	return read(name)
}

func Prune(ctx context.Context, dir string, now time.Time) {
	if dir == "" || !cacheOK(dir, false) {
		return
	}
	root := filepath.Dir(path(dir, ""))
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if ctx.Err() != nil {
			return
		}
		base, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || len(base) != 64 {
			continue
		}
		if _, err := hex.DecodeString(base); err != nil {
			continue
		}
		name := filepath.Join(root, e.Name())
		unlock := acquire(ctx, name)
		if unlock == nil {
			return
		}
		if st, err := os.Lstat(name); err == nil && st.Mode().IsRegular() && now.Sub(st.ModTime()) > lifetime {
			_ = os.Remove(name)
		}
		unlock()
	}
}
