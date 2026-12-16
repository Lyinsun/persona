//go:build linux

package node

import (
	"os"
	"strconv"

	"github.com/nwverse/persona/server/internal/node/nodekit"
)

// procfsProcs lists processes from <root>/<pid>/stat (Linux; parseStat). It runs every port sweep over every process
// on the machine, so it reads the stat files into one reused buffer through openat on the root's descriptor instead of
// os.ReadFile: a process costs its directory name and the string parseStat copies out, not an *os.File, a path and a
// buffer each.
func procfsProcs(root string) (map[int]proc, error) {
	dir, err := os.Open(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	dirfd := int(dir.Fd())
	procs := make(map[int]proc, len(names))
	path, buf := make([]byte, 0, 32), make([]byte, 0, 1024)
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		path = append(append(path[:0], name...), "/stat\x00"...)
		if buf, err = nodekit.ReadFileAt(dirfd, path, buf[:0]); err != nil {
			continue // the process exited since the directory was read
		}
		if p, ok := parseStat(buf); ok {
			procs[pid] = p
		}
	}
	return procs, nil
}
