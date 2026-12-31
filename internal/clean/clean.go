// Package clean removes worktrees no running agent uses, breaks stale locks, releases orphaned active tasks, and
// deletes old run states and logs.
package clean

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/retention"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/statedir"
	"github.com/leodnlv/vteam/internal/tasks"
)

type Deps struct {
	Cwd string
	// State is the project state directory (statedir.Project.Dir).
	State string
	Out   io.Writer
	// Cleanup removes worktrees under worktreeDir that no path inUse returns refers to, and returns them.
	Cleanup func(ctx context.Context, repoRoot, worktreeDir string, inUse func() []string) ([]string, error)
	// Tasks returns the task manager, or an error when the config cannot be loaded.
	Tasks   func() (tasks.Manager, error)
	IsAlive func(pid int) bool
	Host    string
}

func Run(ctx context.Context, d Deps) {
	p := func(format string, args ...any) { fmt.Fprintf(d.Out, format+"\n", args...) }
	p("=== vteam clean ===\n")

	inUse := runstate.LiveWorktreePaths(runstate.FindLive(d.State))
	sessions := session.WorktreePaths(d.State)
	if cleaned, err := cleanup(ctx, d); err != nil {
		p("No worktrees to clean (or not a git repo).")
	} else {
		if len(inUse) > 0 {
			p("Kept %d worktree(s) in use by a running agent.", len(inUse))
		}
		if len(sessions) > 0 {
			p("Kept %d interactive session worktree(s); clean up abandoned ones from the TUI's Overview (c) or with `workmux remove`.", len(sessions))
		}
		if len(cleaned) > 0 {
			p("Removed %d worktree(s):", len(cleaned))
			for _, path := range cleaned {
				p("  %s", path)
			}
		} else {
			p("No orphaned worktrees found.")
		}
	}

	breakStaleLocks(d.State, p)
	releaseOrphanedTasks(ctx, d, p)
	pruneOldFiles(d.State, p)
	p("\nDone.")
}

func cleanup(ctx context.Context, d Deps) ([]string, error) {
	inUse := func() []string {
		return append(runstate.LiveWorktreePaths(runstate.FindLive(d.State)), session.WorktreePaths(d.State)...)
	}
	var cleaned []string
	for _, dir := range statedir.WorktreeDirs(d.State, d.Cwd) {
		removed, err := d.Cleanup(ctx, d.Cwd, dir, inUse)
		if err != nil {
			return nil, err
		}
		cleaned = append(cleaned, removed...)
	}
	return cleaned, nil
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
	entries, err := os.ReadDir(runstate.LocksDir(state))
	if err != nil {
		return
	}
	broken := 0
	for _, e := range entries {
		name, isLock := strings.CutSuffix(e.Name(), ".lock")
		if isLock && lock.BreakStale(filepath.Join(runstate.LocksDir(state), name)) {
			p("Broke stale lock: %s", e.Name())
			broken++
		}
	}
	if broken == 0 {
		p("No stale locks found.")
	}
}

func releaseOrphanedTasks(ctx context.Context, d Deps, p func(string, ...any)) {
	manager, err := d.Tasks()
	var sweep tasks.OrphanSweep
	if err == nil {
		sweep, err = tasks.ReleaseOrphaned(ctx, manager, d.IsAlive, d.Host)
	}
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
	if len(sweep.Released) == 0 {
		p("No orphaned active tasks found.")
	}
	list(fmt.Sprintf("Returned %d orphaned task(s) to todo:", len(sweep.Released)), sweep.Released)
	list("Left active (claimed on another host):", sweep.ForeignHost)
	list("Left active (no vteam claim, reset manually if stuck):", sweep.Unclaimed)
	list("Left active (held by an interactive session):", sweep.Sessions)
}
