package run

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/leodnlv/vteam/internal/git"
	"github.com/leodnlv/vteam/internal/statedir"
)

func (r *runner) prepareWorktree() error {
	var session git.Session
	var err error
	dir := statedir.WorktreesDir(r.State)
	code := r.work.checkout(r.agent.Name)
	if code.prBranch != "" {
		r.Log.Step("checking out PR branch " + code.prBranch)
		// A directory of its own, because an earlier run's worktree of this branch may still hold unsaved work.
		r.prDir = filepath.Join(dir, code.dirPrefix+"-"+r.runID)
		r.markWorktreeInUse(r.prDir, code.prBranch)
		session, err = r.Git.CheckoutWorktree(r.ctx, r.Cwd, code.prBranch, r.prDir)
	} else {
		slug := code.newBranch + "-" + r.runID
		r.markWorktreeInUse(dir, git.TaskBranch(slug))
		session, err = r.Git.CreateWorktree(r.ctx, r.Cwd, slug, r.Config.BaseBranch, dir)
	}
	if err != nil {
		removeEmptyParents(r.state.WorktreePath, r.prDir)
		r.state.WorktreePath = ""
		return err
	}
	r.worktree = &session
	if err := r.work.prepare(r); err != nil {
		return err
	}
	r.worktreeReady()
	return nil
}

// markWorktreeInUse records the worktree's path before it exists, so `vteam clean` leaves it alone while it is created.
func (r *runner) markWorktreeInUse(worktreeDir, branch string) {
	r.state.WorktreePath = git.WorktreePath(worktreeDir, branch)
	r.writeState()
}

func (r *runner) worktreeReady() {
	r.state.WorktreePath = r.worktree.Path
	r.state.BranchName = r.worktree.Branch
	r.writeState()
	r.Log.Step("worktree ready")
	r.Log.Field("path", statedir.Short(r.worktree.Path))
	r.Log.Field("branch", r.worktree.Branch)
}

// deleteLocalBranch deletes the branch created with the worktree, unless it holds commits this run did not push.
// Work on a PR branch checks out a detached HEAD, so a local branch named like the PR's is not the run's.
func (r *runner) deleteLocalBranch() {
	if r.work.checkout(r.agent.Name).prBranch != "" {
		return
	}
	deleted, err := r.Git.DeleteBranchAt(r.ctx, r.Cwd, r.worktree.Branch, r.worktree.StartSHA, r.pushedSHA)
	switch {
	case err != nil:
		r.Log.Warn("failed to delete the local branch: " + err.Error())
	case !deleted:
		r.Log.Warn("local branch kept, it has commits that were not pushed")
		r.Log.Field("branch", r.worktree.Branch)
	default:
		r.Log.Step("local branch deleted")
	}
}

// removeEmptyParents deletes the empty directories from path's parent up to and including root. A branch name with
// slashes nests the worktree, so there can be more than one.
func removeEmptyParents(path, root string) {
	if root == "" {
		return
	}
	for dir := filepath.Dir(path); strings.HasPrefix(dir, root); dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil {
			return
		}
	}
}
