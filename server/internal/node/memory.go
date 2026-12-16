package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/identity"
	"github.com/nwverse/persona/server/internal/lazyre"
)

// The assistant's memory is Claude Code's auto-memory for its directory: one Markdown file per fact under
// ~/.claude/projects/<encoded cwd>/memory, indexed by MEMORY.md. The app lists, edits and deletes the files. On a
// Codex launcher the assistant reads and writes the same directory (codexMemoryPrompt), and a Claude conversation in
// any profile is told to (autoMemoryDirectory, memory_merge.go), so it is one memory either way.

type memoryAuditParams struct {
	Cwd string `json:"cwd"`
}

func init() { nodeRPC("assistant.memory.audit", (*Node).assistantMemoryAuditRPC) }

func (n *Node) assistantMemoryAuditRPC(_ context.Context, raw json.RawMessage) (map[string]any, error) {
	var a memoryAuditParams
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	return n.auditMemoryDir(a.Cwd)
}

type memoryOp struct {
	Op            string                   `json:"op"` // list | write | edit | delete | dream-read | dream-write | dream-apply | dream-undo | merges
	Cwd           string                   `json:"cwd"`
	Name          string                   `json:"name"`
	Content       string                   `json:"content"`
	Previous      *string                  `json:"previous"`
	PreviousIndex string                   `json:"previous_index"`
	OperationID   string                   `json:"operation_id"`
	Revision      string                   `json:"revision"`
	ResumeOnly    bool                     `json:"resume_only"`
	After         string                   `json:"after"` // merges: only the runs after this id
	Cards         bool                     `json:"cards"`
	Edit          assistantwire.MemoryEdit `json:"edit"`
}

type MemoryFile struct {
	Name      string    `json:"name"` // file name, e.g. "lark-access.md"
	Content   string    `json:"content"`
	UpdatedAt time.Time `json:"updated_at"`
	// CreatedAt is when the file was made, where the file system keeps it (fileBirth); absent otherwise.
	CreatedAt *time.Time                `json:"created_at,omitempty"`
	Card      *assistantwire.MemoryCard `json:"card,omitempty"`
	regular   bool
}

var (
	projectKeyRe = lazyre.New(`[^a-zA-Z0-9]`)
	memoryNameRe = lazyre.New(`^[A-Za-z0-9][A-Za-z0-9._-]{0,100}\.md$`)
)

// memoryDir is the memory for cwd. The assistant's own directory has one, whichever Claude profile a conversation
// runs in: the project's memory in the node's default config directory, a fixed place that does not depend on which
// directories exist (#9440). Any other directory (the Health space) keeps where Claude Code puts it: the first config
// directory that has the project.
func (n *Node) memoryDir(cwd string) string {
	key := memoryKey(cwd)
	if oneMemory(cwd) {
		return filepath.Join(n.defaultClaudeDir(), "projects", key, "memory")
	}
	dirs := n.projectDirs()
	for _, p := range dirs { // the config directory the assistant's claude actually writes to
		if _, err := os.Stat(filepath.Join(p, key)); err == nil {
			return filepath.Join(p, key, "memory")
		}
	}
	if len(dirs) == 0 {
		return filepath.Join(n.defaultClaudeDir(), "projects", key, "memory")
	}
	return filepath.Join(dirs[0], key, "memory")
}

func (n *Node) assistantMemory(a memoryOp) (any, error) {
	if a.Cwd == "" || !identity.IsAssistantDir(filepath.Clean(a.Cwd)) {
		return nil, errors.New("memory is only available for the assistant directory")
	}
	if a.Op == "audit" {
		// Strictly read-only: bypass mergedMemoryDir and memoryMu so auditing never merges,
		// creates backups, or rewrites MEMORY.md.
		return n.auditMemoryDir(a.Cwd)
	}
	n.memoryMu.Lock()
	defer n.memoryMu.Unlock()
	dir := n.mergedMemoryDir(a.Cwd) // the other profiles' copies are in before anything reads it
	switch a.Op {
	case "merges":
		return map[string]any{"runs": n.memoryMerges(a.Cwd, a.After), "dir": dir}, nil
	case "list":
		entries, err := os.ReadDir(dir)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		files := []MemoryFile{}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			path := filepath.Join(dir, e.Name())
			b, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			info, _ := e.Info()
			f := MemoryFile{Name: e.Name(), Content: string(b)}
			if info != nil {
				f.regular = info.Mode().IsRegular()
				f.UpdatedAt = info.ModTime().UTC()
				if born, ok := fileBirth(path, info); ok {
					f.CreatedAt = &born
				}
			}
			files = append(files, f)
		}
		sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
		if a.Cards {
			files = memoryCards(files)
		}
		return map[string]any{"files": files, "dir": dir}, nil
	case "dream-read", "dream-write", "dream-apply", "dream-undo":
		if err := checkDreamMemoryDir(a.Cwd); err != nil {
			return nil, err
		}
		if a.Op == "dream-apply" || a.Op == "dream-undo" {
			return runMemoryDreamChange(dir, n.memoryDreamReceiptsDir(a.Cwd), a, time.Now())
		}
		return dreamMemory(dir, a)
	case "write":
		if !memoryNameRe.MatchString(a.Name) {
			return nil, errors.New("bad memory file name")
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		return ok(os.WriteFile(filepath.Join(dir, a.Name), []byte(a.Content), 0o600))
	case "edit":
		return editMemoryCard(dir, a.Name, a.Edit)
	case "delete":
		if !memoryNameRe.MatchString(a.Name) || a.Name == "MEMORY.md" {
			return nil, errors.New("bad memory file name")
		}
		if err := os.Remove(filepath.Join(dir, a.Name)); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		return ok(dropIndexLine(filepath.Join(dir, "MEMORY.md"), a.Name))
	}
	return nil, errors.New("unknown memory op " + a.Op)
}

// dropIndexLine removes the MEMORY.md pointer to a deleted file.
func dropIndexLine(index, name string) error {
	b, err := os.ReadFile(index)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var keep []string
	for _, l := range strings.Split(string(b), "\n") {
		if memoryIndexLinks(l, name) {
			continue
		}
		keep = append(keep, l)
	}
	return os.WriteFile(index, []byte(strings.Join(keep, "\n")), 0o600)
}

const (
	memoryAuditMaxReadBytes int64 = 512 * 1024
	memoryMergeReportFile         = "memory-merge.md"
)

// auditMemoryDir performs a strictly read-only, root-confined audit of the assistant's memory directory.
// It never runs mergedMemoryDir, never follows symlinks, never opens non-regular files (e.g. FIFOs),
// bounds MEMORY.md reads to memoryAuditMaxReadBytes, and never reads other .md file contents.
func (n *Node) auditMemoryDir(cwd string) (map[string]any, error) {
	dir := n.memoryDir(cwd)
	dirRoot, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return map[string]any{
				"has_index":    false,
				"index_bytes":  int64(0),
				"index_lines":  0,
				"total_files":  0,
				"orphan_files": 0,
			}, nil
		}
		return nil, err
	}
	defer dirRoot.Close()

	entries, err := fs.ReadDir(dirRoot.FS(), ".")
	if err != nil {
		return nil, err
	}
	var (
		hasIndex      bool
		indexBytes    int64
		indexLines    int
		indexText     string
		indexTooLarge bool
		noteNames     []string
	)
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(strings.ToLower(name), ".md") {
			continue
		}
		info, err := dirRoot.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if name != "MEMORY.md" {
			if name != memoryMergeReportFile {
				noteNames = append(noteNames, name)
			}
			continue
		}
		hasIndex = true
		if info.Size() > memoryAuditMaxReadBytes {
			indexBytes = info.Size()
			indexTooLarge = true
			continue
		}
		f, err := openRootReadOnlyNoBlock(dirRoot, name)
		if err != nil {
			return nil, err
		}
		opened, statErr := f.Stat()
		if statErr != nil || !opened.Mode().IsRegular() {
			_ = f.Close()
			hasIndex = false
			continue
		}
		if opened.Size() > memoryAuditMaxReadBytes {
			_ = f.Close()
			indexBytes = opened.Size()
			indexTooLarge = true
			continue
		}
		buf, readErr := io.ReadAll(io.LimitReader(f, memoryAuditMaxReadBytes+1))
		_ = f.Close()
		if readErr != nil {
			return nil, readErr
		}
		if int64(len(buf)) > memoryAuditMaxReadBytes {
			indexBytes = max(opened.Size(), int64(len(buf)))
			indexTooLarge = true
			continue
		}
		indexBytes = int64(len(buf))
		indexText = string(buf)
		if len(buf) > 0 {
			indexLines = strings.Count(indexText, "\n")
			if indexText[len(indexText)-1] != '\n' {
				indexLines++
			}
		}
	}

	orphans := 0
	if !indexTooLarge {
		lines := strings.Split(indexText, "\n")
		for _, name := range noteNames {
			linked := false
			if hasIndex {
				for _, line := range lines {
					if memoryIndexLinks(line, name) {
						linked = true
						break
					}
				}
			}
			if !linked {
				orphans++
			}
		}
	}
	return map[string]any{
		"has_index":    hasIndex,
		"index_bytes":  indexBytes,
		"index_lines":  indexLines,
		"total_files":  len(noteNames),
		"orphan_files": orphans,
	}, nil
}
