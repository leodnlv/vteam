package reconcile

import (
	"context"
	"errors"
	"fmt"

	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/workmux"
)

type FinalizeCheck struct {
	session.Session
	// Finalizing means a live process is at it, so nothing was started.
	Finalizing bool
	Err        error
}

// RestartDeadFinalizes calls start for each submitted session no live process is finalizing. A finalize that has just
// been started may not hold its lock yet; the lock then makes the extra one exit without doing anything.
func RestartDeadFinalizes(ctx context.Context, state string, start func(session.Session) error) []FinalizeCheck {
	var checks []FinalizeCheck
	for _, s := range session.List(state) {
		if s.Status != session.Submitting {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		c := FinalizeCheck{Session: s, Finalizing: session.Finalizing(state, s.RunID)}
		if !c.Finalizing {
			c.Err = start(s)
		}
		checks = append(checks, c)
	}
	return checks
}

type WindowLister interface {
	List(ctx context.Context, repoRoot string) ([]workmux.Worktree, error)
}

type WindowCheck struct {
	session.Session
	// WindowOpen means the session goes on and nothing was changed. Otherwise it was abandoned, unless Submitting or Err
	// is set.
	WindowOpen bool
	// Submitting means a live process holds the session's submit lock, so nothing was changed.
	Submitting bool
	// TaskReleased means the session's task went back to todo; false when the session no longer held it.
	TaskReleased bool
	NoteErr, Err error
}

// AbandonClosedSessions marks open sessions whose workmux window is gone as abandoned and returns their tasks to todo.
// The worktree is left for the user. A session that is no longer open once its submit lock is taken is left out. It
// returns ctx's error when stopped between two sessions.
func AbandonClosedSessions(ctx context.Context, repoRoot, state string, windows WindowLister, m tasks.Manager) ([]WindowCheck, error) {
	open := openSessions(state)
	if len(open) == 0 {
		return nil, nil
	}
	worktrees, err := windows.List(ctx, repoRoot)
	if err != nil {
		return nil, fmt.Errorf("skipped checking interactive sessions: %w", err)
	}
	windowOpen := map[string]bool{}
	for _, w := range worktrees {
		windowOpen[w.Handle] = w.IsOpen
	}
	var checks []WindowCheck
	for _, s := range open {
		if ctx.Err() != nil {
			return checks, ctx.Err()
		}
		if windowOpen[s.Handle] {
			checks = append(checks, WindowCheck{Session: s, WindowOpen: true})
			continue
		}
		if c, stillOpen := abandonUnlessSubmitting(context.WithoutCancel(ctx), state, m, s); stillOpen {
			checks = append(checks, c)
		}
	}
	return checks, nil
}

func openSessions(state string) []session.Session {
	var open []session.Session
	for _, s := range session.List(state) {
		if s.Status == session.Open {
			open = append(open, s)
		}
	}
	return open
}

// abandonUnlessSubmitting reads the session again under its submit lock, because a submit may have run since it was
// listed. It reports false when the session is no longer open.
func abandonUnlessSubmitting(ctx context.Context, state string, m tasks.Manager, listed session.Session) (WindowCheck, bool) {
	l, err := lock.TryAcquire(session.SubmitLock(state, listed.RunID), "abandon")
	if errors.Is(err, lock.ErrHeld) {
		return WindowCheck{Session: listed, Submitting: true}, true
	}
	if err != nil {
		return WindowCheck{Session: listed, Err: err}, true
	}
	defer l.Release()
	s, err := session.Load(state, listed.RunID)
	if err != nil {
		return WindowCheck{Session: listed, Err: err}, true
	}
	if s.Status != session.Open {
		return WindowCheck{}, false
	}
	return abandon(ctx, state, m, s), true
}

func abandon(ctx context.Context, state string, m tasks.Manager, s session.Session) WindowCheck {
	c := WindowCheck{Session: s}
	var active []model.Task
	if s.Task != nil {
		if active, c.Err = m.ListActive(ctx); c.Err != nil {
			return c
		}
	}
	if s.Task != nil && heldBy(active, s.Task.Ref, s.RunID) {
		if c.Err = m.Update(ctx, s.Task.Ref, tasks.Update{Status: model.StatusTodo, RemoveMetadata: tasks.SessionClaimKeys}); c.Err != nil {
			return c
		}
		c.TaskReleased = true
		c.NoteErr = m.AddNote(ctx, s.Task.Ref, tasks.NoteHeadline(s.Agent, "abandoned")+
			fmt.Sprintf("\n\nThe interactive session's window was closed without a submit. Its worktree was kept at %s.", s.WorktreePath))
	}
	s.Status = session.Abandoned
	c.Err = session.Save(state, s)
	return c
}

// heldBy reports whether the task ref is still active under the session's claim.
func heldBy(active []model.Task, ref, runID string) bool {
	for _, t := range active {
		if t.Ref == ref {
			return t.Metadata[model.MetaClaimedSession] == runID
		}
	}
	return false
}
