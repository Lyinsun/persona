package node

// A new agent in a Git worktree of its own (#6115, docs/integrations/terminal.md "A new agent in a worktree"): worktree.add makes one
// of the repository a folder is in, under the directory the computer already puts this repository's checkouts in (#2431,
// worktreesDir), on a branch of its own (persona/<the agent's name>), and opens nothing: the agent's start opens its
// workspace. worktree.status tells whether a folder is such a worktree and what removing it would lose; worktree.remove
// takes one of them away when the agent is closed and the user says so. Nothing is forced unless the user confirmed it
// (force): uncommitted changes, or a branch with commits the main checkout's branch lacks, are refusals first.

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/herdr"
	"github.com/nwverse/persona/server/internal/host"
	"github.com/nwverse/persona/server/internal/node/managedworkspace"
	"github.com/nwverse/persona/server/internal/proto"
)

// agentBranchPrefix is the branch prefix of a new agent's worktree.
const agentBranchPrefix = "persona/"

// maxSlug bounds the part of a branch taken from the agent's name.
const maxSlug = 40

// agentBranch is the branch a new agent's worktree gets from its name: persona/<slug>, "agent" when the name has no
// ASCII letters or digits.
func agentBranch(nameHint string) string {
	slug := herdr.WorktreeSlug(nameHint)
	if len(slug) > maxSlug {
		slug = strings.TrimRight(slug[:maxSlug], "-")
	}
	if slug == "" {
		slug = "agent"
	}
	return agentBranchPrefix + slug
}

// worktreeAdd makes a worktree of the repository cwd is in, for a new agent. An empty branch is the agent's own
// (agentBranch, made unique: -2, -3… while the branch or its folder is taken); a branch given is used as it is: an
// existing one checked out, a new one made from the repository's HEAD.
func (n *Node) worktreeAdd(ctx context.Context, kind, cwd, branch, nameHint string) (proto.WorktreeAdded, error) {
	var res proto.WorktreeAdded
	// On an engine runtime (Paseo) the runtime makes it, as a workspace of its own its start then finds
	// (runtimeworkspaces.go): a bare git worktree would be a folder it files under a project of its own.
	if rt, runtime, err := n.worktreeRuntime(ctx, kind); runtime {
		if err != nil {
			return res, refusal("worktree_failed", err.Error(), nil)
		}
		return n.runtimeWorktreeAdd(ctx, rt, cwd, branch, nameHint)
	}
	dir := proto.ExpandHome(strings.TrimSpace(cwd), n.home)
	if dir == "" || !filepath.IsAbs(dir) {
		return res, refusal("not_a_repository", "the folder is not in a Git repository", nil)
	}
	repo, err := repoAt(ctx, dir)
	if err != nil {
		return res, refusal("not_a_repository", "the folder is not in a Git repository", nil)
	}
	h, _ := n.hostOfKind(kind) // the host's checkouts directory; without one, herdr's
	branch = strings.TrimSpace(branch)
	// On Orca, Orca makes it, under the Orca worktree the folder is (hostorca_agentworktree.go).
	if o, ok := h.(*orcaHost); ok {
		if res, done, err := n.orcaAgentWorktreeAdd(ctx, o, repo, branch, nameHint); done {
			return res, err
		}
	}
	base := n.worktreesDir(h, repo.name)
	candidates := []string{branch}
	if branch == "" {
		own := agentBranch(nameHint)
		candidates = []string{own}
		for i := 2; i <= 50; i++ {
			candidates = append(candidates, own+"-"+strconv.Itoa(i))
		}
	}
	for _, b := range candidates {
		dest := filepath.Join(base, herdr.WorktreeDirName(b))
		exists := branchExists(ctx, repo.root, b)
		if len(candidates) > 1 && (exists || pathTaken(dest)) {
			continue // the agent's own name is taken: the next
		}
		if err := checkBranch(ctx, repo.root, b); err != nil {
			return res, err
		}
		if dest, err = n.checkoutPath(ctx, repo.root, dest); err != nil {
			return res, err
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return res, err
		}
		args := []string{"worktree", "add", "-b", b, "--", dest}
		if exists {
			args = []string{"worktree", "add", "--", dest, b}
		}
		if err := n.addWorktree(ctx, repo.root, dest, args...); err != nil {
			return res, refusal("worktree_failed", gitFailure(err), nil)
		}
		n.worktreeLocalFiles(ctx, repo.root, dest)
		return proto.WorktreeAdded{Path: dest, Branch: b, Root: repo.root}, nil
	}
	return res, noAgentBranch(ctx)
}

// noAgentBranch is the refusal when the agent's own branch name and the next 49 are all taken.
func noAgentBranch(ctx context.Context) error {
	return refusal("worktree_failed", composerError(ctx, "agent_branch_exhausted").Error(), nil)
}

func branchExists(ctx context.Context, root, branch string) bool {
	_, err := git(ctx, root, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

// pathTaken: something is there (an empty directory is not something).
func pathTaken(p string) bool {
	entries, err := os.ReadDir(p)
	if err != nil {
		_, statErr := os.Stat(p)
		return statErr == nil // a file
	}
	return len(entries) > 0
}

// worktreeStatus says what cwd is: a linked worktree or not, Persona's or not, and what removing it would lose; and,
// for any folder in a repository, where worktree.add would put a new agent's worktree. A folder outside any repository
// is simply not a worktree.
func (n *Node) worktreeStatus(ctx context.Context, kind, cwd string) (proto.WorktreeStatus, error) {
	rt, runtime, _ := n.worktreeRuntime(ctx, kind)
	return n.worktreeStatusOn(ctx, kind, cwd, rt, runtime)
}

// worktreeStatusOn is worktreeStatus where rt makes kind's worktrees (runtime: an engine runtime, nil when it cannot;
// not runtime: a terminal host, whose worktrees the node makes itself).
func (n *Node) worktreeStatusOn(ctx context.Context, kind, cwd string, rt *runtimeConn, runtime bool) (proto.WorktreeStatus, error) {
	var st proto.WorktreeStatus
	dir := proto.ExpandHome(strings.TrimSpace(cwd), n.home)
	if dir == "" || !filepath.IsAbs(dir) {
		return st, nil
	}
	repo, err := repoAt(ctx, dir) // its root is git's top level, in native form
	if err != nil {
		return st, nil
	}
	st.Path, st.Branch = repo.root, repo.branch
	var h host.Host
	if runtime {
		st.Checkouts = n.runtimeCheckoutsOf(ctx, rt, st.Path) // the runtime's folder ("" when it cannot say)
	} else {
		h, _ = n.hostOfKind(kind)
		st.Checkouts = n.worktreesDir(h, repo.name)
	}
	gitDir, err1 := absGit(ctx, st.Path, "--git-dir")
	common, err2 := absGit(ctx, st.Path, "--git-common-dir")
	if err1 != nil || err2 != nil || gitDir == common {
		return st, nil // the main checkout, not a linked worktree
	}
	st.Worktree = true
	// A runtime's worktree is its workspace too: Persona's to remove only when it is the folder of a worktree workspace
	// the runtime made, which worktree.remove then has the runtime archive (runtimeAgentWorktreeRemove); removing only
	// the checkout would leave the runtime a workspace in a folder that is gone.
	if runtime {
		_, st.Ours = rt.ownedWorktreeAt(st.Path)
	} else {
		st.Ours = within(realPath(st.Path), realPath(st.Checkouts))
		// On Orca: any linked worktree Orca made, wherever its workspace folder is (worktreeRemove has Orca remove it).
		if o, ok := h.(*orcaHost); ok && !st.Ours {
			st.Ours = o.agentWorktreeAt(ctx, st.Path) != nil
		}
	}
	if out, err := git(ctx, st.Path, "status", "--porcelain"); err == nil {
		for _, line := range strings.Split(out, "\n") {
			if strings.TrimSpace(line) != "" {
				st.Dirty++
			}
		}
	}
	// the main checkout: the first worktree git lists
	if out, err := git(ctx, st.Path, "worktree", "list", "--porcelain"); err == nil {
		for _, line := range strings.Split(out, "\n") {
			if p, ok := strings.CutPrefix(line, "worktree "); ok {
				st.Root = managedworkspace.GitPath(p)
				break
			}
		}
		// the ports its start tabs get for dev servers (worktree_ports.go); a runtime's tabs get no such environment
		if !runtime {
			if base, ok := worktreePortFor(parseWorktreeList(out), st.Path); ok {
				st.Port, st.PortRange = base, worktreePortRange(base)
			}
		}
	}
	if st.Root != "" {
		if b, err := git(ctx, st.Root, "branch", "--show-current"); err == nil {
			st.MainBranch = strings.TrimSpace(b)
		}
	}
	if st.Branch != "" {
		if st.MainBranch != "" {
			if st.Branch != st.MainBranch {
				if out, err := git(ctx, st.Path, "rev-list", "--count", "refs/heads/"+st.MainBranch+"..refs/heads/"+st.Branch, "--"); err == nil {
					st.Unmerged, _ = strconv.Atoi(strings.TrimSpace(out))
				}
			}
		} else if st.Root != "" {
			// When the main checkout has a detached HEAD, git branch -d checks reachability against st.Root's HEAD;
			// count unmerged commits against that HEAD so worktreeRemove refuses before deleting the worktree folder.
			if out, err := git(ctx, st.Root, "rev-list", "--count", "HEAD..refs/heads/"+st.Branch, "--"); err == nil {
				st.Unmerged, _ = strconv.Atoi(strings.TrimSpace(out))
			}
		}
	}
	return st, nil
}

// absGit is a rev-parse path option's answer as an absolute, clean path (git before 2.31 has no --path-format).
func absGit(ctx context.Context, dir, option string) (string, error) {
	out, err := git(ctx, dir, "rev-parse", option)
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(out)
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	return realPath(filepath.Clean(p)), nil
}

// worktreeRemove takes away one of Persona's worktrees, and its branch when asked. Refused: a folder that is not
// one of them (the worktree's own folder, not one inside it), one an agent still runs in, uncommitted changes, and
// deleting a branch with commits the main checkout's branch lacks, unless the user confirmed it (force).
func (n *Node) worktreeRemove(ctx context.Context, kind, path string, deleteBranch, force bool) (proto.WorktreeRemoved, error) {
	var res proto.WorktreeRemoved
	p := proto.ExpandHome(strings.TrimSpace(path), n.home)
	if filepath.IsAbs(p) {
		if err := n.guardBackendDeletion(p); err != nil {
			return res, err
		}
	}
	rt, runtime, _ := n.worktreeRuntime(ctx, kind)
	// A reviewer's copy is a plain worktree in the node's own checkouts folder on every engine, and goes the way the node
	// made it (reviewsnapshot.go). An engine runtime made no workspace of it, so the runtime's way refused it as
	// not_our_worktree, which the manager reads as gone already: every copy stayed on the disk (#8135).
	if runtime && n.isReviewCopy(ctx, kind, p) {
		rt, runtime = nil, false
	}
	if runtime { // the checks and the runtime's archive, inside the hub's 150 s
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, runtimeRemoveDeadline)
		defer cancel()
	}
	st, err := n.worktreeStatusOn(ctx, kind, p, rt, runtime)
	if err != nil {
		return res, err
	}
	if !st.Worktree || !st.Ours || st.Root == "" || realPath(filepath.Clean(p)) != realPath(st.Path) {
		return res, refusal("not_our_worktree", "this folder is not a worktree Persona made", nil)
	}
	if n.agentRunsIn(st.Path) {
		return res, refusal("worktree_in_use", "an agent still runs in this worktree", nil)
	}
	if st.Dirty > 0 && !force {
		return res, refusal("worktree_dirty", "the worktree has uncommitted changes", map[string]any{"dirty": st.Dirty})
	}
	if deleteBranch && st.Unmerged > 0 && !force {
		return res, refusal("worktree_unmerged", "the branch has commits that are not on the main branch",
			map[string]any{"unmerged": st.Unmerged, "main_branch": st.MainBranch})
	}
	if runtime { // ours: a worktree workspace the runtime made
		return n.runtimeAgentWorktreeRemove(ctx, rt, st, deleteBranch, force)
	}
	// One of Orca's worktrees goes through Orca, which then drops it from its sidebar (hostorca_agentworktree.go). One
	// Orca holds as a project of its own (a folder project's, made with Git, #13363) goes the git way, and Orca then
	// forgets the project.
	var forget func()
	if h, _ := n.hostOfKind(kind); h != nil {
		if o, ok := h.(*orcaHost); ok {
			if w := o.agentWorktreeAt(ctx, st.Path); w != nil {
				if project := o.orcaProjectRootAt(ctx, w); project != "" {
					if len(w.ChildWorktreeIDs) > 0 {
						return res, refusal("worktree_failed", composerError(ctx, "children").Error(), nil)
					}
					forget = func() {
						if err := o.c.RepoRemove(ctx, project); err != nil {
							n.logf("worktree %s: removed, but Orca still lists its project: %v", st.Path, err)
						}
						_ = n.refreshHosts(ctx, o) // the worktree leaves the workspaces
					}
				} else if res, done, err := n.orcaAgentWorktreeRemove(ctx, o, w, deleteBranch, force); done {
					return res, err
				}
			}
		}
	}
	n.harvestWorktreeTargetCache(ctx, st.Path)
	commonDir, _, _ := resolveWorktreeGitInfo(ctx, st.Path)
	seeded := prepareSeededWorktreeRemoval(st.Path)
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	runRemove := func() error {
		_, err := gitTimed(ctx, st.Root, time.Minute, append(args, "--", st.Path)...)
		return err
	}
	if err := runRemove(); err != nil {
		if !removeSeededPaths(seeded) {
			return res, refusal("worktree_failed", gitFailure(err), nil)
		}
		if retryErr := runRemove(); retryErr != nil {
			return res, refusal("worktree_failed", gitFailure(retryErr), nil)
		}
	}
	res.Removed = true
	n.pruneOrphanWorktreeCacheByCommon(ctx, commonDir)
	if forget != nil {
		forget()
	}
	if deleteBranch && st.Branch != "" {
		flag := "-d"
		if force {
			flag = "-D"
		}
		if _, err := git(ctx, st.Root, "branch", flag, st.Branch); err != nil {
			return res, refusal("worktree_failed", gitFailure(err), map[string]any{"removed": true})
		}
		res.BranchDeleted = true
	}
	return res, nil
}

// agentRunsIn: a live agent's folder is dir or inside it.
func (n *Node) agentRunsIn(dir string) bool {
	_, _, ok := n.agentRunningIn(dir)
	return ok
}

// agentRunningIn returns a live agent's session id and directory when it runs in dir or inside it.
func (n *Node) agentRunningIn(dir string) (string, string, bool) {
	d := realPath(filepath.Clean(dir))
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, a := range n.agents {
		if a.AgentStatus == proto.StatusOffline {
			continue
		}
		for _, cwd := range []string{a.Cwd, a.ForegroundCwd} {
			if cwd != "" && within(realPath(filepath.Clean(cwd)), d) {
				return id, cwd, true
			}
		}
	}
	return "", "", false
}
