//go:build unix

package node

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestAuditMemoryDirSkipsFIFOIndexWithoutBlocking(t *testing.T) {
	n := newOneMemoryNode(t)
	if err := os.MkdirAll(n.shared, 0o700); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(n.shared, "MEMORY.md")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		res, err := n.auditMemoryDir(n.cwd)
		if err != nil {
			done <- err
			return
		}
		if res["has_index"] != false {
			t.Errorf("expected FIFO MEMORY.md to be skipped (has_index=false), got %+v", res)
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("auditMemoryDir on FIFO failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("auditMemoryDir blocked on FIFO MEMORY.md")
	}

	// Also exercise openRootReadOnlyNoBlock directly on a FIFO to prove no Lstat->Open TOCTOU hang.
	dirRoot, err := os.OpenRoot(n.shared)
	if err != nil {
		t.Fatal(err)
	}
	defer dirRoot.Close()
	openDone := make(chan struct{}, 1)
	go func() {
		f, err := openRootReadOnlyNoBlock(dirRoot, "MEMORY.md")
		if err == nil {
			info, statErr := f.Stat()
			if statErr == nil && info.Mode().IsRegular() {
				t.Errorf("FIFO reported as regular file")
			}
			_ = f.Close()
		}
		openDone <- struct{}{}
	}()
	select {
	case <-openDone:
	case <-time.After(2 * time.Second):
		t.Fatal("openRootReadOnlyNoBlock blocked on FIFO")
	}
}
