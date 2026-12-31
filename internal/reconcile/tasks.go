package reconcile

import (
	"context"

	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/tasks"
)

type OrphanSweep struct {
	Released    []model.Task
	ForeignHost []model.Task
	Unclaimed   []model.Task
	// Sessions are held by interactive sessions; AbandonClosedSessions releases those whose window was closed.
	Sessions []model.Task
	// Failed are tasks of dead processes that could not be read again or updated.
	Failed []TaskFailure
}

type TaskFailure struct {
	Task model.Task
	Err  error
}

// ReleaseOrphaned returns those of the active tasks that a dead process on this host claimed to todo. Tasks in review
// hold no claim and are skipped. It returns ctx's error when stopped between two tasks.
func ReleaseOrphaned(ctx context.Context, m tasks.Manager, active []model.Task, isAlive func(int) bool, host string) (OrphanSweep, error) {
	var sweep OrphanSweep
	for _, t := range active {
		switch tasks.HolderOf(t, host, isAlive) {
		case tasks.HolderSession:
			sweep.Sessions = append(sweep.Sessions, t)
		case tasks.HolderNone:
			sweep.Unclaimed = append(sweep.Unclaimed, t)
		case tasks.HolderOtherHost:
			sweep.ForeignHost = append(sweep.ForeignHost, t)
		case tasks.HolderDeadProcess:
			if ctx.Err() != nil {
				return sweep, ctx.Err()
			}
			released, err := releaseDead(context.WithoutCancel(ctx), m, t)
			if err != nil {
				sweep.Failed = append(sweep.Failed, TaskFailure{Task: t, Err: err})
			} else if released {
				sweep.Released = append(sweep.Released, t)
			}
		}
	}
	return sweep, nil
}

// releaseDead reads the task again first: t may date from before the run settled the task and exited, and only a claim
// that is still there after its process died is orphaned.
func releaseDead(ctx context.Context, m tasks.Manager, t model.Task) (bool, error) {
	current, err := m.Get(ctx, t.Ref)
	if err != nil {
		return false, err
	}
	if current.Status != model.StatusActive || !sameClaim(t, current) {
		return false, nil
	}
	return true, m.Update(ctx, t.Ref, tasks.Update{Status: model.StatusTodo, RemoveMetadata: tasks.ClaimKeys})
}

func sameClaim(a, b model.Task) bool {
	for _, key := range tasks.ClaimKeys {
		if a.Metadata[key] != b.Metadata[key] {
			return false
		}
	}
	return true
}
