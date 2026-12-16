//go:build !unix

package readonlycmd

import "os"

func singleLink(os.FileInfo) bool { return false }
