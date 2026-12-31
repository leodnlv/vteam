// Package clean removes worktrees no running agent uses, deletes the local branches of earlier runs, breaks stale locks, releases orphaned active tasks, and
// deletes old run states and logs.
package clean

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/reconcile"
	"github.com/leodnlv/vteam/internal/retention"
	"github.com/leodnlv/vteam/internal/tasks"
)

type Deps struct {
	Cwd string
	// State is the project state directory (statedir.Project.Dir).
	State   string
	Out     io.Writer
	Cleanup reconcile.RemoveWorktrees
	Git     reconcile.BranchGit
	// Tasks returns the task manager, or an error when the config cannot be loaded.
	Tasks   func() (tasks.Manager, error)
	IsAlive func(pid int) bool
	Host    string
}

func Run(ctx context.Context, d Deps) {
	p := func(format string, args ...any) { fmt.Fprintf(d.Out, format+"\n", args...) }
	p("=== vteam clean ===\n")

	if sweep, err := reconcile.RemoveUnusedWorktrees(ctx, d.Cwd, d.State, d.Cleanup); err != nil {
		p("No worktrees to clean (or not a git repo).")
	} else {
		if sweep.UsedByRuns > 0 {
			p("Kept %d worktree(s) in use by a running agent.", sweep.UsedByRuns)
		}
		if sweep.UsedBySessions > 0 {
			p("Kept %d interactive session worktree(s); clean up abandoned ones from the TUI's Overview (c) or with `workmux remove`.", sweep.UsedBySessions)
		}
		if len(sweep.Removed) > 0 {
			p("Removed %d worktree(s):", len(sweep.Removed))
			for _, path := range sweep.Removed {
				p("  %s", path)
			}
		} else {
			p("No orphaned worktrees found.")
		}
		deleteLeftoverBranches(ctx, d, p)
	}

	breakStaleLocks(d.State, p)
	releaseOrphanedTasks(ctx, d, p)
	pruneOldFiles(d.State, p)
	p("\nDone.")
}

func deleteLeftoverBranches(ctx context.Context, d Deps, p func(string, ...any)) {
	sweep, err := reconcile.DeleteLeftoverBranches(ctx, d.Cwd, d.State, d.Git)
	if err != nil {
		p("Skipped branch cleanup: %s", err)
		return
	}
	if sweep.CheckErr != nil {
		p("Kept %d local branch(es) of earlier runs, cannot tell whether their commits are on the remote: %s", len(sweep.Unchecked), sweep.CheckErr)
		return
	}
	if len(sweep.Deleted)+len(sweep.Unpushed)+len(sweep.Failed) == 0 {
		p("No leftover local branches found.")
	}
	if len(sweep.Deleted) > 0 {
		p("Deleted %d local branch(es) of earlier runs.", len(sweep.Deleted))
	}
	if len(sweep.Unpushed) > 0 {
		p("Kept %d local branch(es) with commits that are missing on the remote. A squash-merged PR leaves such a branch. To delete by hand:", len(sweep.Unpushed))
		for _, branch := range sweep.Unpushed {
			p("  git branch -D %s", branch)
		}
	}
	if len(sweep.Failed) > 0 {
		p("Failed to delete %d local branch(es):", len(sweep.Failed))
		for _, f := range sweep.Failed {
			p("  %s: %s", f.Branch, f.Err)
		}
	}
}

func pruneOldFiles(state string, p func(string, ...any)) {
	removed, err := retention.PruneAll(state, time.Now())
	if removed != (retention.Removed{}) {
		p("Removed %s.", removed)
	}
	if err != nil {
		p("Failed to remove some old run states and logs: %s", err)
	}
}

func breakStaleLocks(state string, p func(string, ...any)) {
	broken, err := reconcile.BreakStaleLocks(state)
	if err != nil {
		return
	}
	for _, name := range broken {
		p("Broke stale lock: %s", name)
	}
	if len(broken) == 0 {
		p("No stale locks found.")
	}
}

func releaseOrphanedTasks(ctx context.Context, d Deps, p func(string, ...any)) {
	sweep, err := sweepTasks(ctx, d)
	if err != nil {
		p("Skipped task cleanup: %s", err)
		return
	}
	list := func(header string, ts []model.Task) {
		if len(ts) == 0 {
			return
		}
		p("%s", header)
		for _, t := range ts {
			p("  %s %s", t.Ref, t.Title)
		}
	}
	if len(sweep.Released)+len(sweep.Failed) == 0 {
		p("No orphaned active tasks found.")
	}
	list(fmt.Sprintf("Returned %d orphaned task(s) to todo:", len(sweep.Released)), sweep.Released)
	if len(sweep.Failed) > 0 {
		p("Failed to return %d orphaned task(s) to todo:", len(sweep.Failed))
		for _, f := range sweep.Failed {
			p("  %s %s: %s", f.Task.Ref, f.Task.Title, f.Err)
		}
	}
	list("Left active (claimed on another host):", sweep.ForeignHost)
	list("Left active (no vteam claim, reset manually if stuck):", sweep.Unclaimed)
	list("Left active (held by an interactive session):", sweep.Sessions)
}

func sweepTasks(ctx context.Context, d Deps) (reconcile.OrphanSweep, error) {
	manager, err := d.Tasks()
	if err != nil {
		return reconcile.OrphanSweep{}, err
	}
	active, err := manager.ListActive(ctx)
	if err != nil {
		return reconcile.OrphanSweep{}, err
	}
	return reconcile.ReleaseOrphaned(ctx, manager, active, d.IsAlive, d.Host, reconcile.ReleaseUnchanged)
}
