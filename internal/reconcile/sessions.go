package reconcile

import (
	"context"
	"fmt"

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
	// WindowOpen means the session goes on and nothing was changed. Otherwise it was abandoned, unless Err is set.
	WindowOpen bool
	// TaskReleased means the session's task went back to todo; false when the session no longer held it.
	TaskReleased bool
	NoteErr, Err error
}

// AbandonClosedSessions marks open sessions whose workmux window is gone as abandoned and returns their tasks to todo.
// The worktree is left for the user. It returns ctx's error when stopped between two sessions.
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
	var idx *tasks.Index
	var checks []WindowCheck
	for _, s := range open {
		if ctx.Err() != nil {
			return checks, ctx.Err()
		}
		if windowOpen[s.Handle] {
			checks = append(checks, WindowCheck{Session: s, WindowOpen: true})
			continue
		}
		ctx := context.WithoutCancel(ctx)
		if s.Task != nil && idx == nil {
			loaded, err := m.GetIndex(ctx)
			if err != nil {
				return checks, fmt.Errorf("skipped abandoning sessions: %w", err)
			}
			idx = &loaded
		}
		checks = append(checks, abandon(ctx, state, m, s, idx))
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

func abandon(ctx context.Context, state string, m tasks.Manager, s session.Session, idx *tasks.Index) WindowCheck {
	c := WindowCheck{Session: s}
	if s.Task != nil && heldBy(idx, s.Task.Ref, s.RunID) {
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
func heldBy(idx *tasks.Index, ref, runID string) bool {
	for _, t := range idx.All {
		if t.Ref == ref {
			return t.Status == model.StatusActive && t.Metadata[model.MetaClaimedSession] == runID
		}
	}
	return false
}
