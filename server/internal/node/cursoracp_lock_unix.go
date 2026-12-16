//go:build !windows

package node

import (
	"os"
	"path/filepath"
	"syscall"

	"github.com/nwverse/persona/server/internal/node/nodekit"
)

// cursorACPSessionLock holds a non-blocking advisory flock on <sessionDir>/.persona-acp.lock
// so two Persona processes never open the same Cursor ACP session concurrently.
type cursorACPSessionLock struct {
	f *os.File
}

func acquireCursorACPSessionLock(sessionDir string) (*cursorACPSessionLock, error) {
	if sessionDir == "" {
		return nil, nil
	}
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(sessionDir, cursorACPLockName)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &cursorACPSessionLock{f: f}, nil
}

func (l *cursorACPSessionLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}

// defaultCursorACPExternalOpen inspects /proc/<pid>/fd on Linux to detect an external
// cursor-agent (or other) process holding store.db / store.db-wal open.
func defaultCursorACPExternalOpen(storeDB string, ownChildPID int) (int, bool) {
	if storeDB == "" {
		return 0, false
	}
	found := nodekit.FindOpenPaths([]string{storeDB}, ownChildPID)
	pid, ok := found[filepath.Clean(storeDB)]
	return pid, ok
}

func defaultCursorACPExternalOpenBatch(storeDBs []string) map[string]int {
	return nodekit.FindOpenPaths(storeDBs, 0)
}
