package reconcile

import (
	"context"
	"strconv"

	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/tasks"
)

// ReleaseMode is what releasing a task does to its retry count.
type ReleaseMode int

const (
	ReleaseUnchanged ReleaseMode = iota
	// ReleaseAsRetry is for unattended callers: it ends the loop of a task whose run is killed every time.
	ReleaseAsRetry
)

type OrphanSweep struct {
	// Released are as they were read right before the update, with the new retry count.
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
func ReleaseOrphaned(ctx context.Context, m tasks.Manager, active []model.Task, isAlive func(int) bool, host string, mode ReleaseMode) (OrphanSweep, error) {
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
			current, released, err := releaseDead(context.WithoutCancel(ctx), m, t, mode)
			if err != nil {
				sweep.Failed = append(sweep.Failed, TaskFailure{Task: t, Err: err})
			} else if released {
				sweep.Released = append(sweep.Released, current)
			}
		}
	}
	return sweep, nil
}

// releaseDead reads the task again first: t may date from before the run settled the task and exited, and only a claim
// that is still there after its process died is orphaned.
func releaseDead(ctx context.Context, m tasks.Manager, t model.Task, mode ReleaseMode) (current model.Task, released bool, err error) {
	current, err = m.Get(ctx, t.Ref)
	if err != nil || current.Status != model.StatusActive || !sameClaim(t, current) {
		return current, false, err
	}
	u := tasks.Update{Status: model.StatusTodo, RemoveMetadata: tasks.ClaimKeys}
	if mode == ReleaseAsRetry {
		current.RetryCount++
		u.Metadata = map[string]string{model.MetaRetryCount: strconv.Itoa(current.RetryCount)}
	}
	return current, true, m.Update(ctx, t.Ref, u)
}

func sameClaim(a, b model.Task) bool {
	for _, key := range tasks.ClaimKeys {
		if a.Metadata[key] != b.Metadata[key] {
			return false
		}
	}
	return true
}
