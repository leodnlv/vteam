package reconcile

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"time"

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
}

type WorktreeCheck struct {
	RunID, Path string
	// Kept is why the worktree was left alone, "" when it was removed.
	Kept string
}

// RecoverWorktrees removes the worktrees of runs that were killed, as long as everything in them is on the remote.
// Worktrees in use, and those no killed run explains (kept by the user, say), are not even reported. It returns ctx's
// error when stopped between two worktrees.
func RecoverWorktrees(ctx context.Context, repoRoot, state string, g WorktreeGit) ([]WorktreeCheck, error) {
	killed := killedRuns(state)
	if len(killed) == 0 {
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
		run, ok := killed[realPath(path)]
		if !ok {
			continue
		}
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
			if err := g.RemoveSavedWorktree(context.WithoutCancel(ctx), repoRoot, statedir.WorktreesDir(state), path); err != nil {
				c.Kept = "it could not be removed: " + err.Error()
			}
		}
		checks = append(checks, c)
	}
	return checks, nil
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

// killedRuns maps the real path of each worktree that still exists to the last run that used it, when that run neither
// ended nor may still be alive.
func killedRuns(state string) map[string]model.RunState {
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
	// A live run whose state cannot be told from an earlier one's may be any of its agent's unfinished runs.
	unidentified := map[string]bool{}
	for _, live := range runstate.FindLive(state) {
		unidentified[live.Name] = live.State == nil
	}
	for path, run := range last {
		if run.CompletedAt != "" || run.Status == model.RunInteractive || unidentified[run.Agent] {
			delete(last, path)
		}
	}
	return last
}

func realPath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return filepath.Clean(path)
}
