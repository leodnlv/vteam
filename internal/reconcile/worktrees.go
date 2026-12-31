package reconcile

import (
	"context"

	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/statedir"
)

// RemoveWorktrees removes worktrees under worktreeDir that no path inUse returns refers to, and returns them.
type RemoveWorktrees func(ctx context.Context, repoRoot, worktreeDir string, inUse func() []string) ([]string, error)

type WorktreeSweep struct {
	Removed []string
	// UsedByRuns and UsedBySessions count the worktrees in use when the sweep started.
	UsedByRuns, UsedBySessions int
}

// RemoveUnusedWorktrees removes every worktree no live run or unsettled session uses, with whatever is in it.
func RemoveUnusedWorktrees(ctx context.Context, repoRoot, state string, remove RemoveWorktrees) (WorktreeSweep, error) {
	sweep := WorktreeSweep{UsedByRuns: len(usedByRuns(state)), UsedBySessions: len(session.WorktreePaths(state))}
	var err error
	sweep.Removed, err = remove(ctx, repoRoot, statedir.WorktreesDir(state), func() []string { return worktreesInUse(state) })
	return sweep, err
}

func usedByRuns(state string) []string {
	return runstate.LiveWorktreePaths(runstate.FindLive(state))
}

func worktreesInUse(state string) []string {
	return append(usedByRuns(state), session.WorktreePaths(state)...)
}
