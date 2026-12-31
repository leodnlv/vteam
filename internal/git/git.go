// Package git manages the worktrees agents run in and pushes their branches.
package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/leodnlv/vteam/internal/execx"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/slugify"
)

type Session struct {
	Path   string
	Branch string
	// RemoteSHA is the branch's commit on origin when the session started, "" for a new branch.
	// Pushes use it as the --force-with-lease expectation.
	RemoteSHA string
	// StartSHA is the commit CreateWorktree started the branch at.
	StartSHA string
}

type Worktree struct {
	Path string
	// Branch is "" when the worktree's HEAD is detached.
	Branch string
}

type Git struct {
	Exec        execx.Runner
	Log         *log.Logger
	Sleep       func(ctx context.Context, d time.Duration) error
	RetryDelays []time.Duration
}

func New(logger *log.Logger) *Git {
	return &Git{Exec: execx.OS{}, Log: logger, Sleep: sleep, RetryDelays: []time.Duration{5 * time.Second, 15 * time.Second}}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (g *Git) run(ctx context.Context, dir string, args ...string) (string, error) {
	return g.Exec.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: dir})
}

// requireAbs refuses a relative worktree directory: it would resolve against the process's working directory,
// and git commands run in the worktree would then act on whatever repository that is.
func requireAbs(worktreeDir string) error {
	if !filepath.IsAbs(worktreeDir) {
		return fmt.Errorf("worktree directory %q is not an absolute path", worktreeDir)
	}
	return nil
}

// TaskBranch is the branch CreateWorktree creates for taskSlug.
func TaskBranch(taskSlug string) string { return "vteam/" + slugify.Slugify(taskSlug) }

// WorktreePath is where CreateWorktree and CheckoutWorktree put the worktree of branch.
func WorktreePath(worktreeDir, branch string) string { return filepath.Join(worktreeDir, branch) }

func (g *Git) CreateWorktree(ctx context.Context, repoRoot, taskSlug, baseBranch, worktreeDir string) (Session, error) {
	if err := requireAbs(worktreeDir); err != nil {
		return Session{}, err
	}
	branch := TaskBranch(taskSlug)
	path := WorktreePath(worktreeDir, branch)
	if err := g.ensureCleanPath(ctx, repoRoot, path); err != nil {
		return Session{}, err
	}
	_, _ = g.run(ctx, repoRoot, "branch", "-D", branch)
	if _, err := g.run(ctx, repoRoot, "fetch", "origin", baseBranch); err != nil {
		return Session{}, err
	}
	if _, err := g.run(ctx, repoRoot, "worktree", "add", "--no-track", "-b", branch, path, "origin/"+baseBranch); err != nil {
		g.RemoveWorktree(context.WithoutCancel(ctx), repoRoot, path)
		_ = g.DeleteBranch(context.WithoutCancel(ctx), repoRoot, branch)
		return Session{}, err
	}
	sha, err := g.CommitSHA(context.WithoutCancel(ctx), path)
	if err != nil {
		g.RemoveWorktree(context.WithoutCancel(ctx), repoRoot, path)
		_ = g.DeleteBranch(context.WithoutCancel(ctx), repoRoot, branch)
		return Session{}, err
	}
	return Session{Path: path, Branch: branch, StartSHA: sha}, nil
}

func (g *Git) CheckoutWorktree(ctx context.Context, repoRoot, remoteBranch, worktreeDir string) (Session, error) {
	if err := requireAbs(worktreeDir); err != nil {
		return Session{}, err
	}
	path := WorktreePath(worktreeDir, remoteBranch)
	if err := g.ensureCleanPath(ctx, repoRoot, path); err != nil {
		return Session{}, err
	}
	if _, err := g.run(ctx, repoRoot, "fetch", "origin", remoteBranch); err != nil {
		return Session{}, err
	}
	if _, err := g.run(ctx, repoRoot, "worktree", "add", "--detach", path, "origin/"+remoteBranch); err != nil {
		g.RemoveWorktree(context.WithoutCancel(ctx), repoRoot, path)
		return Session{}, err
	}
	// The worktree is complete, so a stop from here on is the caller's to handle: it may want to keep it.
	sha, err := g.CommitSHA(context.WithoutCancel(ctx), path)
	if err != nil {
		g.RemoveWorktree(context.WithoutCancel(ctx), repoRoot, path)
		return Session{}, err
	}
	return Session{Path: path, Branch: remoteBranch, RemoteSHA: sha}, nil
}

// CreateBranch fetches origin/<remoteBranch> and creates the local branch at it, without tracking, for a worktree
// someone else (workmux) creates. It returns the commit the branch starts at.
func (g *Git) CreateBranch(ctx context.Context, repoRoot, branch, remoteBranch string) (string, error) {
	if _, err := g.run(ctx, repoRoot, "fetch", "origin", remoteBranch); err != nil {
		return "", err
	}
	if _, err := g.run(ctx, repoRoot, "branch", "--no-track", branch, "origin/"+remoteBranch); err != nil {
		return "", err
	}
	out, err := g.run(ctx, repoRoot, "rev-parse", "origin/"+remoteBranch)
	return strings.TrimSpace(out), err
}

// MergeBaseBranch merges origin/<base> into the worktree. On conflicts it leaves the merge in progress
// and returns the conflicted files; MERGE_HEAD makes the next commit the merge commit.
func (g *Git) MergeBaseBranch(ctx context.Context, worktree, baseBranch string) ([]string, error) {
	if _, err := g.run(ctx, worktree, "fetch", "origin", baseBranch); err != nil {
		return nil, err
	}
	_, mergeErr := g.run(ctx, worktree, "merge", "--no-edit", "origin/"+baseBranch)
	if mergeErr == nil {
		return nil, nil
	}
	out, err := g.run(ctx, worktree, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	conflicted := strings.Fields(out)
	if len(conflicted) == 0 {
		return nil, mergeErr
	}
	return conflicted, nil
}

var conflictMarker = regexp.MustCompile(`(?m)^(<{7}|>{7})( |$)`)

func FindUnresolvedConflicts(worktree string, files []string) []string {
	var unresolved []string
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(worktree, f))
		if err == nil && conflictMarker.Match(data) {
			unresolved = append(unresolved, f)
		}
	}
	return unresolved
}

// ensureCleanPath removes the worktree at path, or whatever else is there. An interrupted `git worktree add` leaves its
// worktree locked, which takes a second -f to remove, and prune never drops a locked registration.
func (g *Git) ensureCleanPath(ctx context.Context, repoRoot, path string) error {
	remove := func() error {
		_, err := g.run(ctx, repoRoot, "worktree", "remove", "-f", "-f", path)
		return err
	}
	if remove() == nil {
		return nil
	}
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	// git refuses a damaged worktree, but drops the registration of a missing one.
	if remove() == nil {
		return nil
	}
	_, err := g.run(ctx, repoRoot, "worktree", "prune")
	return err
}

// DeleteBranch deletes a local branch, merged or not.
func (g *Git) DeleteBranch(ctx context.Context, repoRoot, branch string) error {
	_, err := g.run(ctx, repoRoot, "branch", "-D", branch)
	return err
}

// DeleteBranchAt deletes a local branch if it is at one of the commits, and reports whether it was.
func (g *Git) DeleteBranchAt(ctx context.Context, repoRoot, branch string, commits ...string) (bool, error) {
	tip, err := g.run(ctx, repoRoot, "rev-parse", "--verify", "refs/heads/"+branch)
	if err != nil || !slices.Contains(commits, strings.TrimSpace(tip)) {
		return false, err
	}
	return true, g.DeleteBranch(ctx, repoRoot, branch)
}

// runBranch matches the branches vteam creates: vteam/<slug>-<runId>, with the run ID slugified too and
// no slug for a title without Latin letters or digits, and vteam-session/<runId>.
var runBranch = regexp.MustCompile(`^(vteam/([a-z0-9]+-)*` + runStamp + `(-[a-z0-9]+)+|vteam-session/` + runStamp + `-[a-z0-9][a-z0-9._-]*)$`)

const runStamp = `20\d\d[01]\d[0-3]\d-[0-2]\d[0-5]\d[0-5]\d`

// LeftoverBranches lists the local branches in the format of a run's branch that no worktree has checked out.
func (g *Git) LeftoverBranches(ctx context.Context, repoRoot string) ([]string, error) {
	out, err := g.run(ctx, repoRoot, "for-each-ref", "--format=%(refname)", "refs/heads/vteam/", "refs/heads/vteam-session/")
	if err != nil {
		return nil, err
	}
	worktrees, err := g.ListWorktrees(ctx, repoRoot)
	if err != nil {
		return nil, err
	}
	var branches []string
	for _, ref := range strings.Fields(out) {
		branch := strings.TrimPrefix(ref, "refs/heads/")
		checkedOut := slices.ContainsFunc(worktrees, func(wt Worktree) bool { return wt.Branch == ref })
		if runBranch.MatchString(branch) && !checkedOut {
			branches = append(branches, branch)
		}
	}
	return branches, nil
}

func (g *Git) RemoveWorktree(ctx context.Context, repoRoot, path string) {
	_ = g.ensureCleanPath(ctx, repoRoot, path)
}

// ListWorktrees lists every worktree of the repository, the main checkout first.
func (g *Git) ListWorktrees(ctx context.Context, repoRoot string) ([]Worktree, error) {
	out, err := g.run(ctx, repoRoot, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var worktrees []Worktree
	for _, line := range strings.Split(out, "\n") {
		if path, ok := strings.CutPrefix(line, "worktree "); ok {
			worktrees = append(worktrees, Worktree{Path: path})
		} else if branch, ok := strings.CutPrefix(line, "branch "); ok && len(worktrees) > 0 {
			worktrees[len(worktrees)-1].Branch = branch
		}
	}
	return worktrees, nil
}

// canonicalPath resolves symlinks in the part of path that exists.
func canonicalPath(path string) string {
	abs, _ := filepath.Abs(path)
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	if parent := filepath.Dir(abs); parent != abs {
		return filepath.Join(canonicalPath(parent), filepath.Base(abs))
	}
	return abs
}

func contains(dir, path string) bool {
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

// overlapsAny reports whether path is, contains, or is inside one of paths.
func overlapsAny(path string, paths []string) bool {
	path = canonicalPath(path)
	return slices.ContainsFunc(paths, func(p string) bool {
		if p == "" {
			return false
		}
		p = canonicalPath(p)
		return contains(p, path) || contains(path, p)
	})
}

// FindOrphaned lists worktrees under worktreeDir (an absolute path) that no path in inUse refers to. Paths compare by
// real path. A worktree that contains one in use, or is inside one, counts as in use too, and the main checkout is
// never listed.
func (g *Git) FindOrphaned(ctx context.Context, repoRoot, worktreeDir string, inUse []string) ([]string, error) {
	if err := requireAbs(worktreeDir); err != nil {
		return nil, err
	}
	base := canonicalPath(worktreeDir) + string(filepath.Separator)
	worktrees, err := g.ListWorktrees(ctx, repoRoot)
	if err != nil {
		return nil, err
	}
	var orphaned []string
	for _, wt := range worktrees[min(1, len(worktrees)):] {
		if strings.HasPrefix(canonicalPath(wt.Path), base) && !overlapsAny(wt.Path, inUse) {
			orphaned = append(orphaned, wt.Path)
		}
	}
	return orphaned, nil
}

// CleanupOrphaned removes the worktrees FindOrphaned lists, with the parent directories that leaves empty, and returns
// the worktrees. It calls inUse again before each removal, because a run may start while earlier ones are removed.
func (g *Git) CleanupOrphaned(ctx context.Context, repoRoot, worktreeDir string, inUse func() []string) ([]string, error) {
	candidates, err := g.FindOrphaned(ctx, repoRoot, worktreeDir, nil)
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, p := range candidates {
		if overlapsAny(p, inUse()) {
			continue
		}
		real := canonicalPath(p)
		g.RemoveWorktree(ctx, repoRoot, p)
		removeEmptyParents(real, canonicalPath(worktreeDir))
		removed = append(removed, p)
	}
	return removed, nil
}

// removeEmptyParents deletes the empty directories from path's parent up to, but not including, root.
func removeEmptyParents(path, root string) {
	for dir := filepath.Dir(path); dir != root && contains(root, dir); dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil {
			return
		}
	}
}

// RemoveSavedWorktree removes the worktree at path with the parent directories that leaves empty. Unlike RemoveWorktree
// it does not force, so git refuses when the worktree is locked or has modified or untracked files.
func (g *Git) RemoveSavedWorktree(ctx context.Context, repoRoot, worktreeDir, path string) error {
	real := canonicalPath(path)
	if _, err := g.run(ctx, repoRoot, "worktree", "remove", path); err != nil {
		return err
	}
	removeEmptyParents(real, canonicalPath(worktreeDir))
	return nil
}

// UncommittedChanges is HasUncommittedChanges for callers that must know when git could not tell. It counts untracked
// files even when the user's git config hides them.
func (g *Git) UncommittedChanges(ctx context.Context, dir string) (bool, error) {
	out, err := g.run(ctx, dir, "status", "--porcelain", "--untracked-files=normal")
	return strings.TrimSpace(out) != "", err
}

// HasUnpushedCommits reports whether HEAD has commits no branch on origin contains. It fetches, and asks origin for its
// branches because remote-tracking refs outlive branches deleted there.
func (g *Git) HasUnpushedCommits(ctx context.Context, worktree string) (bool, error) {
	head, err := g.CommitSHA(ctx, worktree)
	if err != nil {
		return false, err
	}
	onRemote, err := g.excludeRemote(ctx, worktree)
	if err != nil {
		return false, err
	}
	return g.hasCommits(ctx, worktree, head, onRemote)
}

// UnpushedBranches returns those of the local branches with commits no branch on origin contains. It asks origin once,
// the way HasUnpushedCommits does.
func (g *Git) UnpushedBranches(ctx context.Context, repoRoot string, branches []string) ([]string, error) {
	onRemote, err := g.excludeRemote(ctx, repoRoot)
	if err != nil {
		return nil, err
	}
	var unpushed []string
	for _, branch := range branches {
		missing, err := g.hasCommits(ctx, repoRoot, "refs/heads/"+branch, onRemote)
		if err != nil {
			return nil, err
		}
		if missing {
			unpushed = append(unpushed, branch)
		}
	}
	return unpushed, nil
}

// excludeRemote fetches and returns the rev-list input that leaves out every commit on a branch of origin.
func (g *Git) excludeRemote(ctx context.Context, dir string) (string, error) {
	if _, err := g.run(ctx, dir, "fetch", "--no-tags", "origin"); err != nil {
		return "", err
	}
	branches, err := g.run(ctx, dir, "ls-remote", "--heads", "origin")
	if err != nil {
		return "", err
	}
	var exclude strings.Builder
	for line := range strings.Lines(branches) {
		sha, _, _ := strings.Cut(line, "\t")
		exclude.WriteString("^" + sha + "\n")
	}
	return exclude.String(), nil
}

func (g *Git) hasCommits(ctx context.Context, dir, revision, exclude string) (bool, error) {
	out, err := g.Exec.Run(ctx, execx.Cmd{Name: "git", Dir: dir, Stdin: revision + "\n" + exclude,
		Args: []string{"rev-list", "--max-count=1", "--ignore-missing", "--stdin"}})
	return strings.TrimSpace(out) != "", err
}

var transientPushError = regexp.MustCompile(`(?i)connection reset|broken pipe|remote end hung up|unexpected disconnect|early EOF|RPC failed|timed out|could not resolve host|connection closed by|kex_exchange_identification`)

func IsTransientPushError(err error) bool {
	return err != nil && transientPushError.MatchString(err.Error())
}

// RemoteBranchSHA asks origin for the branch's commit, "" when the branch does not exist there.
func (g *Git) RemoteBranchSHA(ctx context.Context, worktree, branch string) (string, error) {
	out, err := g.run(ctx, worktree, "ls-remote", "origin", "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return "", nil
	}
	return fields[0], nil
}

// Push pushes HEAD to origin/<branch>, leased on expectedRemoteSHA so commits someone else pushed
// during the run are never overwritten. Transient network errors are retried after RetryDelays.
func (g *Git) Push(ctx context.Context, worktree, branch, expectedRemoteSHA string) error {
	head, err := g.CommitSHA(ctx, worktree)
	if err != nil {
		return err
	}
	lease := fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", branch, expectedRemoteSHA)
	for attempt := 0; ; attempt++ {
		_, err := g.run(ctx, worktree, "push", lease, "origin", "HEAD:refs/heads/"+branch)
		if err == nil {
			return nil
		}
		if attempt >= len(g.RetryDelays) || !IsTransientPushError(err) {
			return err
		}
		delay := g.RetryDelays[attempt]
		g.Log.Warn(fmt.Sprintf("push failed with a network error, retrying in %s", log.FormatDuration(delay)))
		if err := g.Sleep(ctx, delay); err != nil {
			return errors.Join(err, ctx.Err())
		}
		// A dropped connection can still land the push, and the lease would then reject the retry.
		if remote, err := g.RemoteBranchSHA(ctx, worktree, branch); err == nil && remote == head {
			return nil
		}
	}
}

func (g *Git) CommitSHA(ctx context.Context, dir string) (string, error) {
	out, err := g.run(ctx, dir, "rev-parse", "HEAD")
	return strings.TrimSpace(out), err
}

func (g *Git) HasUncommittedChanges(ctx context.Context, dir string) bool {
	out, err := g.run(ctx, dir, "status", "--porcelain")
	return err == nil && strings.TrimSpace(out) != ""
}

func (g *Git) CommitAll(ctx context.Context, dir, subject, body string) error {
	if _, err := g.run(ctx, dir, "add", "-A"); err != nil {
		return err
	}
	_, err := g.run(ctx, dir, "commit", "-m", subject, "-m", body)
	return err
}
