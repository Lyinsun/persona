package readonlycmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/nwverse/persona/server/internal/shellread"
)

// SafeWorkspaceWrite runs on the executing computer. It never contributes
// to Safe, which grants no file output even for a workspace inspection.
func SafeWorkspaceWrite(raw json.RawMessage, cwd string) bool {
	value, ok := shellread.InputCommand(raw, false)
	var line string
	if !ok || json.Unmarshal(value, &line) != nil {
		return false
	}
	words, target, ok := shellread.OutputQuery(line)
	if !ok || !workspaceFile(target, cwd) {
		return false
	}
	switch words[0] {
	case "cat", "jq", "wc", "grep", "rg", "head", "tail", "stat", "pwd", "ls", "git":
	default:
		return false
	}
	root, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return false
	}
	lexical := scope{rootHint: cwd}
	physical := scope{root: root, strictWorkspace: true}
	return lexical.safeReadonlySegment(words, cwd) && physical.safeReadonlySegment(words, root)
}

// WorkspaceTool verifies only the native tools with one unambiguous path.
func WorkspaceTool(tool string, raw json.RawMessage, cwd string) bool {
	key := "file_path"
	switch tool {
	case "Bash":
		return SafeWorkspaceWrite(raw, cwd)
	case "Edit", "Write", "MultiEdit":
	case "NotebookEdit":
		key = "notebook_path"
	default:
		return false
	}
	if !json.Valid(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	var target string
	found := false
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return false
		}
		name, ok := k.(string)
		if !ok {
			return false
		}
		switch strings.ToLower(name) {
		case "file_path", "notebook_path", "path", "cwd":
			if name != key || found || d.Decode(&target) != nil {
				return false
			}
			found = true
		default:
			if d.Decode(new(json.RawMessage)) != nil {
				return false
			}
		}
	}
	return found && workspaceFile(target, cwd)
}

// Reject aliases even when they currently resolve inside the workspace.
// A missing leaf is allowed only beneath an existing directory.
func workspaceFile(name, cwd string) bool {
	if !filepath.IsAbs(cwd) || cwd != filepath.Clean(cwd) || filepath.Dir(cwd) == cwd || name == "" || strings.TrimSpace(name) != name || strings.ContainsAny(name, "\x00\r\n\\:") || name != filepath.Clean(name) {
		return false
	}
	root, err := filepath.EvalSymlinks(cwd)
	if err != nil || protected(root) || protected(cwd) || filepath.Dir(root) == root {
		return false
	}
	rel := name
	if filepath.IsAbs(name) {
		rel, err = filepath.Rel(cwd, name)
		if err != nil {
			return false
		}
	}
	if !filepath.IsLocal(rel) || readonlyGuardedDir(rel) {
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") || strings.EqualFold(part, "CLAUDE.md") || strings.EqualFold(part, "AGENTS.md") {
			return false
		}
	}
	target := filepath.Join(root, rel)
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil || parent != filepath.Dir(target) || protected(target) {
		return false
	}
	info, err := os.Lstat(target)
	return os.IsNotExist(err) || err == nil && info.Mode().IsRegular() && singleLink(info)
}
