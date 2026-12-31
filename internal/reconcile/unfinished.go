package reconcile

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/leodnlv/vteam/internal/git"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/statedir"
)

// WorktreeGit is the git work RecoverWorktrees does; *git.Git implements it.
type WorktreeGit interface {
	FindOrphaned(ctx context.Context, repoRoot, worktreeDir string, inUse []string) ([]string, error)
	UncommittedChanges(ctx context.Context, dir string) (bool, error)
	HasUnpushedCommits(ctx context.Context, worktree string) (bool, error)
	RemoveSavedWorktree(ctx context.Context, repoRoot, worktreeDir, path string) error
	CommitSHA(ctx context.Context, dir string) (string, error)
	DeleteBranchAt(ctx context.Context, repoRoot, branch string, commits ...string) (bool, error)
}

type WorktreeCheck struct {
	RunID, Path string
	// Kept is why the worktree was left alone, "" when it was removed.
	Kept string
	// Branch is the run's local branch, "" when the run created none or the worktree was kept.
	Branch string
	// BranchKept is why Branch was left alone, "" when it was deleted.
	BranchKept string
}

// RecoverWorktrees removes the worktrees of unfinished runs, those that ended or were killed without removing theirs, as
// long as everything in them is on the remote. Worktrees in use, and those no unfinished run explains (kept by the user,
// say), are not even reported. It returns ctx's error when stopped between two worktrees.
func RecoverWorktrees(ctx context.Context, repoRoot, state string, g WorktreeGit) ([]WorktreeCheck, error) {
	unfinished := unfinishedRuns(state)
	if len(unfinished) == 0 {
		return nil, nil
	}
	unused := func() ([]string, error) {
		return g.FindOrphaned(ctx, repoRoot, statedir.WorktreesDir(state), worktreesInUse(state))
	}
	leftovers, err := unused()
	if err != nil {
		return nil, err
	}
	var checks []WorktreeCheck
	for _, path := range leftovers {
		run, ok := unfinished[realPath(path)]
		if !ok {
			continue
		}
		head, headErr := g.CommitSHA(ctx, path)
		c := WorktreeCheck{RunID: run.RunID, Path: path, Kept: reasonToKeep(ctx, g, run, path)}
		if ctx.Err() != nil {
			return checks, ctx.Err()
		}
		if c.Kept == "" {
			// The checks take a while, so look again whether anything uses the worktree by now.
			now, err := unused()
			if err != nil {
				return checks, err
			}
			if !slices.Contains(now, path) {
				continue
			}
			ownBranch := createdBranch(state, run, path)
			if err := g.RemoveSavedWorktree(context.WithoutCancel(ctx), repoRoot, statedir.WorktreesDir(state), path); err != nil {
				c.Kept = "it could not be removed: " + err.Error()
			} else if ownBranch && headErr == nil {
				c.Branch = run.BranchName
				c.BranchKept = deleteBranchAt(context.WithoutCancel(ctx), g, repoRoot, c.Branch, head)
			}
		}
		checks = append(checks, c)
	}
	return checks, nil
}

// createdBranch reports whether run created its branch with the worktree. Follow-ups and reviews record the PR's branch,
// but have a worktree directory of their own and a detached HEAD.
func createdBranch(state string, run model.RunState, path string) bool {
	return realPath(git.WorktreePath(statedir.WorktreesDir(state), run.BranchName)) == realPath(path)
}

// deleteBranchAt deletes the branch if it is at commit, which is on the remote, and otherwise returns why it was kept.
func deleteBranchAt(ctx context.Context, g WorktreeGit, repoRoot, branch, commit string) string {
	deleted, err := g.DeleteBranchAt(ctx, repoRoot, branch, commit)
	switch {
	case err != nil:
		return "it could not be deleted: " + err.Error()
	case !deleted:
		return "it is not at the commit the worktree had checked out"
	}
	return ""
}

func reasonToKeep(ctx context.Context, g WorktreeGit, run model.RunState, path string) string {
	// The branch is recorded once the worktree is ready. Before that, the worktree may be half created.
	if run.BranchName == "" {
		return "the run was killed while it was creating the worktree"
	}
	if changed, err := g.UncommittedChanges(ctx, path); err != nil {
		return "cannot tell whether it has uncommitted changes: " + err.Error()
	} else if changed {
		return "it has uncommitted changes"
	}
	if unpushed, err := g.HasUnpushedCommits(ctx, path); err != nil {
		return "cannot tell whether its commits are on the remote: " + err.Error()
	} else if unpushed {
		return "it has commits that are missing on the remote"
	}
	return ""
}

// unfinishedRuns maps the real path of each worktree that still exists to the last run that used it, when that run should
// have removed it and is not alive.
func unfinishedRuns(state string) map[string]model.RunState {
	if entries, err := os.ReadDir(statedir.WorktreesDir(state)); err != nil || len(entries) == 0 {
		return nil
	}
	last := map[string]model.RunState{}
	for _, run := range runstate.ListSince(state, time.Time{}) {
		if run.WorktreePath == "" {
			continue
		}
		if _, err := os.Stat(run.WorktreePath); err != nil {
			continue
		}
		path := realPath(run.WorktreePath)
		if run.StartedAt >= last[path].StartedAt {
			last[path] = run
		}
	}
	live := runstate.FindLive(state)
	for path, run := range last {
		if !leavesWorktreeBehind(run) || mayBeLive(state, run, live) {
			delete(last, path)
		}
	}
	return last
}

// leavesWorktreeBehind reports whether a worktree that still exists is one the run did not get to remove. A run records
// its end before the on-finish hook, memory curation, and cleanup, so it may be killed as completed or failed too.
func leavesWorktreeBehind(run model.RunState) bool {
	switch run.Status {
	case model.RunStarted, model.RunClaudeRunning, model.RunProcessing, model.RunCompleted, model.RunFailed:
		return !run.WorktreeKept
	}
	return false
}

// mayBeLive reports whether run may be the one holding its agent's lock. FindLive can take another run for it: one that
// started later, got the lock first, and was killed. The holder writes its state only after it got the lock, so a
// state last written before that is an earlier run's.
func mayBeLive(state string, run model.RunState, live []runstate.LiveRun) bool {
	for _, l := range live {
		if l.Name == run.Agent {
			info, err := os.Stat(filepath.Join(runstate.RunsDir(state), run.RunID+".json"))
			return err != nil || !info.ModTime().Before(l.Lock.Time())
		}
	}
	return false
}

func realPath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return filepath.Clean(path)
}
