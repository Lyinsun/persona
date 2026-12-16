//go:build unix

package selfcheck

import (
	"os"
	"syscall"
)

// openRootReadOnlyNoBlock opens name inside dirRoot without blocking on FIFOs so a concurrent
// Lstat->Open swap to a named pipe cannot stall local selfcheck probes.
func openRootReadOnlyNoBlock(dirRoot *os.Root, name string) (*os.File, error) {
	return dirRoot.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
