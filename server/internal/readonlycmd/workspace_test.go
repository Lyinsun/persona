package readonlycmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func workspaceInput(line string) json.RawMessage {
	raw, _ := json.Marshal(map[string]string{"command": line})
	return raw
}
func TestWorkspaceOutput(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "report"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(cwd, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(cwd, "dangling")); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"cat a > out.json", "jq '.name' data.json > report", "wc -l a 2> errors"} {
		raw := workspaceInput(line)
		if !SafeWorkspaceWrite(raw, cwd) || Safe(raw, cwd) {
			t.Errorf("incorrect write classification for %s", line)
		}
	}
	for _, line := range []string{"cat a", "cat a >> out", "cat a > ../out", "cat a > .env", "cat a > .git/config", "cat a > .claude/settings", "cat a > auth.json", "cat alias/file > out", "cat a > alias/file", "cat a > dangling", "cat a > /etc/config", "cat a > $(pwd)", "cat $(id) > out", "cat a > x 2> y", "cat a > out; rm a", "rm a > out", "git push > out", "cat a > $out", "cat a &> out", "cat a 3> out", "cat .env > out", "cat a > out &", "(cat a) > out"} {
		if SafeWorkspaceWrite(workspaceInput(line), cwd) {
			t.Errorf("accepted %s", line)
		}
	}
}
func TestWorkspaceNativePaths(t *testing.T) {
	cwd := t.TempDir()
	for _, tool := range []string{"Edit", "Write", "MultiEdit", "NotebookEdit"} {
		key := "file_path"
		if tool == "NotebookEdit" {
			key = "notebook_path"
		}
		for _, path := range []string{"draft", filepath.Join(cwd, "notes")} {
			raw, _ := json.Marshal(map[string]string{key: path})
			if !WorkspaceTool(tool, raw, cwd) {
				t.Errorf("rejected %s %s", tool, path)
			}
		}
		for _, path := range []string{"", cwd, "../escape", "a/../out", ".git/config", ".env.local", ".claude/settings", "credentials.json", filepath.Join(t.TempDir(), "file")} {
			raw, _ := json.Marshal(map[string]string{key: path})
			if WorkspaceTool(tool, raw, cwd) {
				t.Errorf("accepted %s %s", tool, path)
			}
		}
	}
	if WorkspaceTool("Write", json.RawMessage(`{"file_path":"../bad","file_path":"a"}`), cwd) {
		t.Fatal("duplicate path")
	}
}
func TestFixedReadLoop(t *testing.T) {
	cwd := t.TempDir()
	for _, line := range []string{`for f in a b; do cat "$f"; wc -l $f; done`, `for file in a.json b.json; do jq '.name' "${file}"; done`} {
		if !Safe(workspaceInput(line), cwd) || SafeCard(workspaceInput(line), cwd, false) || !SafeCard(workspaceInput(line), cwd, true) {
			t.Errorf("rejected %s", line)
		}
	}
	for _, line := range []string{`for f in a ../b; do cat $f; done`, `for f in --flag; do cat "$f"; done`, `for f in a; do cat $other; done`, `for f in a; do cat $f > out; done`, `for f in a; do (cat $f); done`, `for f in $(ls); do cat $f; done`, `for f in a; do $f; done`, `for f in a; do rm $f; done`, `for f in a; do jq "$f" data; done`, `for PATH in a; do cat "$PATH"; done`, `for f in .env .git/a .claude/b; do cat $f; done`} {
		if Safe(workspaceInput(line), cwd) {
			t.Errorf("accepted %s", line)
		}
	}
}
