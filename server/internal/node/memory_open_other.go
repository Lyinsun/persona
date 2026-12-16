//go:build !unix

package node

import "os"

func openRootReadOnlyNoBlock(dirRoot *os.Root, name string) (*os.File, error) {
	return dirRoot.Open(name)
}
