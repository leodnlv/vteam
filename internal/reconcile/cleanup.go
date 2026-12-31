package reconcile

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/leodnlv/vteam/internal/session"
)

// SessionLeftover is an abandoned session still to clean up, and what removing its worktree would throw away.
type SessionLeftover struct {
	session.Session
	// Gone means the worktree no longer exists, so cleaning up only marks the session removed.
	Gone        bool
	Uncommitted bool
	// Commits means HEAD moved past StartSHA (or could not be read): commits made in the session that were never submitted.
	Commits bool
}

func (l SessionLeftover) Unsaved() bool { return l.Uncommitted || l.Commits }

type CleanupGit interface {
	CommitSHA(ctx context.Context, dir string) (string, error)
	HasUncommittedChanges(ctx context.Context, dir string) bool
	RemoveWorktree(ctx context.Context, repoRoot, path string)
	DeleteBranch(ctx context.Context, repoRoot, branch string) error
}

type CleanupWorkmux interface {
	Remove(ctx context.Context, repoRoot, handle string) error
}

// SessionCleaner removes the worktrees and local branches of abandoned sessions.
type SessionCleaner struct {
	Cwd string
	// State is the project state directory the sessions live in.
	State   string
	Git     CleanupGit
	Workmux CleanupWorkmux
}

type SessionCleanupFailure struct {
	SessionLeftover
	Err error
}

type SessionCleanup struct {
	Removed []SessionLeftover
	// Kept are sessions with unsaved work, left alone because the cleanup did not discard it.
	Kept   []SessionLeftover
	Failed []SessionCleanupFailure
}

// Leftovers lists the abandoned sessions, oldest first.
func (c SessionCleaner) Leftovers(ctx context.Context) []SessionLeftover {
	var leftovers []SessionLeftover
	for _, s := range session.List(c.State) {
		if s.Status == session.Abandoned {
			leftovers = append(leftovers, c.inspect(ctx, s))
		}
	}
	return leftovers
}

func (c SessionCleaner) inspect(ctx context.Context, s session.Session) SessionLeftover {
	l := SessionLeftover{Session: s}
	if _, err := os.Stat(s.WorktreePath); err != nil {
		l.Gone = true
		return l
	}
	l.Uncommitted = c.Git.HasUncommittedChanges(ctx, s.WorktreePath)
	head, err := c.Git.CommitSHA(ctx, s.WorktreePath)
	l.Commits = err != nil || head != s.StartSHA
	return l
}

// Clean removes every abandoned session's worktree and local branch, deletes its prompt files, and marks it removed;
// session.json stays for the Overview's pipeline stats. Sessions with unsaved work are kept unless discardUnsaved.
func (c SessionCleaner) Clean(ctx context.Context, discardUnsaved bool) SessionCleanup {
	var res SessionCleanup
	for _, l := range c.Leftovers(ctx) {
		if l.Unsaved() && !discardUnsaved {
			res.Kept = append(res.Kept, l)
			continue
		}
		if err := c.remove(ctx, l); err != nil {
			res.Failed = append(res.Failed, SessionCleanupFailure{SessionLeftover: l, Err: err})
			continue
		}
		res.Removed = append(res.Removed, l)
	}
	return res
}

func (c SessionCleaner) remove(ctx context.Context, l SessionLeftover) error {
	if !l.Gone {
		if err := c.Workmux.Remove(ctx, c.Cwd, l.Handle); err != nil {
			c.Git.RemoveWorktree(ctx, c.Cwd, l.WorktreePath)
			if l.Branch != "" {
				_ = c.Git.DeleteBranch(ctx, c.Cwd, l.Branch)
			}
		}
		if _, err := os.Stat(l.WorktreePath); err == nil {
			return fmt.Errorf("worktree %s could not be removed", l.WorktreePath)
		}
	}
	for _, p := range []string{session.SystemPromptPath(c.State, l.RunID), session.PromptPath(c.State, l.RunID), session.WorkmuxConfigPath(c.State, l.RunID)} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	s := l.Session
	s.Status = session.Removed
	return session.Save(c.State, s)
}
