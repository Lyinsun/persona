package checkpointrewind

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// repoPort runs real Git in one test repository; Backup writes the pre-restore safety ref the way the node does.
type repoPort struct {
	t        *testing.T
	root     string
	base     string
	rootBase bool
}

func (p repoPort) Git(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (p repoPort) GitDir(cwd string) (string, error) { return cwd, nil }

func (p repoPort) SessionCwd(string) string { return "" }

func (p repoPort) Lock(string) func() { return func() {} }

func (p repoPort) WorktreeBase(root string) string {
	if p.rootBase {
		return filepath.Join(filepath.Dir(p.base), filepath.Base(filepath.Clean(root)), "forks")
	}
	return p.base
}

func (p repoPort) Backup(ctx context.Context, cwd, _, ref string) (string, string, error) {
	idx := filepath.Join(p.t.TempDir(), "backup-index")
	env := []string{"GIT_INDEX_FILE=" + idx}
	if _, err := p.Git(ctx, cwd, env, "add", "-A"); err != nil {
		return "", "", err
	}
	tree, err := p.Git(ctx, cwd, env, "write-tree")
	if err != nil {
		return "", "", err
	}
	hash, err := p.Git(ctx, cwd, nil, "commit-tree", strings.TrimSpace(tree), "-m", "backup")
	if err != nil {
		return "", "", err
	}
	hash = strings.TrimSpace(hash)
	if _, err := p.Git(ctx, cwd, nil, "update-ref", ref, hash); err != nil {
		return "", "", err
	}
	return ref, hash, nil
}

func newRepo(t *testing.T) (string, repoPort) {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"}, {"config", "user.email", "test@example.com"}, {"config", "user.name", "test"},
	} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir, repoPort{t: t, root: dir, base: filepath.Join(t.TempDir(), "forks")}
}

func (p repoPort) write(name, text string) {
	p.t.Helper()
	if err := os.WriteFile(filepath.Join(p.root, name), []byte(text), 0o644); err != nil {
		p.t.Fatal(err)
	}
}

// snapshot writes the working tree as a commit and points the turn ref at it, as a turn's capture does.
func (p repoPort) snapshot(turn int64) string {
	p.t.Helper()
	ctx := context.Background()
	idx := filepath.Join(p.t.TempDir(), "turn-index")
	env := []string{"GIT_INDEX_FILE=" + idx}
	if _, err := p.Git(ctx, p.root, env, "add", "-A"); err != nil {
		p.t.Fatal(err)
	}
	tree, err := p.Git(ctx, p.root, env, "write-tree")
	if err != nil {
		p.t.Fatal(err)
	}
	args := []string{"commit-tree", strings.TrimSpace(tree), "-m", "turn"}
	if turn > 1 {
		if parent, err := p.Git(ctx, p.root, nil, "rev-parse", "refs/persona/checkpoints/session-1/"+itoa(turn-1)); err == nil {
			args = append(args, "-p", strings.TrimSpace(parent))
		}
	}
	hash, err := p.Git(ctx, p.root, nil, args...)
	if err != nil {
		p.t.Fatal(err)
	}
	hash = strings.TrimSpace(hash)
	if _, err := p.Git(ctx, p.root, nil, "update-ref", RefName("session-1", turn), hash); err != nil {
		p.t.Fatal(err)
	}
	return hash
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func read(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestListAndRestore(t *testing.T) {
	dir, port := newRepo(t)
	port.write("a.txt", "base\n")
	port.write(".gitignore", "ignored.txt\n")
	mustGit(t, port, "add", "-A")
	mustGit(t, port, "commit", "-q", "-m", "base")
	port.write("a.txt", "one\ntwo\n")
	port.write("new.txt", "new at turn one\n")
	port.write("ignored.txt", "ignored\n")
	first := port.snapshot(1)
	port.write("a.txt", "one\ntwo\nthree\n")
	port.write("new.txt", "new at turn two\n")
	second := port.snapshot(2)

	points, err := List(context.Background(), port, "session-1", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 2 || points[0]["turn"] != int64(1) || points[1]["turn"] != int64(2) ||
		points[0]["hash"] != first || points[1]["hash"] != second {
		t.Fatalf("checkpoints = %+v, want turns 1 and 2 with their hashes", points)
	}
	if points[0]["changed"] == 0 || points[0]["created_at"].(time.Time).IsZero() {
		t.Fatalf("checkpoint one = %+v, want its changed count and time", points[0])
	}

	// What the user has now: one turn past the second, with edits, a new file and a deletion.
	gitDir := filepath.Join(dir, ".git")
	indexBefore, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		t.Fatal(err)
	}
	headBefore := strings.TrimSpace(mustGit(t, port, "rev-parse", "HEAD"))
	port.write("a.txt", "local edit\n")
	port.write("new.txt", "local untracked edit\n")
	port.write("later.txt", "created after the checkpoint\n")

	res, err := RestoreTurn(context.Background(), port, "session-1", 1, dir)
	if err != nil {
		t.Fatal(err)
	}
	if res["restored"].(int) == 0 || res["backup_ref"] == "" || res["backup_hash"] == "" {
		t.Fatalf("restore = %+v, want restored files and a backup", res)
	}
	if got := read(t, dir, "a.txt"); got != "one\ntwo\n" {
		t.Fatalf("a.txt after restore = %q, want turn one's", got)
	}
	if got := read(t, dir, "new.txt"); got != "new at turn one\n" {
		t.Fatalf("new.txt after restore = %q, want turn one's untracked content", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "later.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("later.txt still exists: %v", err)
	}
	if got := read(t, dir, "ignored.txt"); got != "ignored\n" {
		t.Fatalf("ignored.txt = %q, want the ignored file untouched", got)
	}
	if got := strings.TrimSpace(mustGit(t, port, "rev-parse", "HEAD")); got != headBefore {
		t.Fatalf("HEAD moved to %s, want %s", got, headBefore)
	}
	indexAfter, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		t.Fatal(err)
	}
	if string(indexAfter) != string(indexBefore) {
		t.Fatal("the real index changed during restore")
	}

	// The safety snapshot is the before-state, so the restore can itself be undone.
	backupRef := res["backup_ref"].(string)
	if got := strings.TrimSpace(mustGit(t, port, "show", backupRef+":a.txt")); got != "local edit" {
		t.Fatalf("backup a.txt = %q, want the pre-restore edit", got)
	}
	points, err = List(context.Background(), port, "session-1", dir)
	if err != nil || len(points) != 2 {
		t.Fatalf("checkpoints after restore = %+v, %v, want the two turns only", points, err)
	}
}

func TestRestoreMissingTouchesNothing(t *testing.T) {
	dir, port := newRepo(t)
	port.write("a.txt", "one\n")
	mustGit(t, port, "add", "-A")
	mustGit(t, port, "commit", "-q", "-m", "base")
	port.write("a.txt", "local\n")
	before := read(t, dir, "a.txt")
	if _, err := RestoreTurn(context.Background(), port, "session-1", 7, dir); err == nil {
		t.Fatal("restoring a turn that was never captured succeeded")
	}
	if got := read(t, dir, "a.txt"); got != before {
		t.Fatal("a refused restore changed the working tree")
	}
	refs, err := port.Git(context.Background(), dir, nil, "for-each-ref", "--format=%(refname)", "refs/persona/checkpoints/")
	if err != nil || strings.TrimSpace(refs) != "" {
		t.Fatalf("a refused restore wrote refs: %q %v", refs, err)
	}
}

func mustGit(t *testing.T, port repoPort, args ...string) string {
	t.Helper()
	out, err := port.Git(context.Background(), port.root, nil, args...)
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return out
}
