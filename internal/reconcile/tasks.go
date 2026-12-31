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
}

// ReleaseOrphaned returns active tasks claimed on this host by a dead process to todo. Tasks in review hold no claim and are skipped.
func ReleaseOrphaned(ctx context.Context, m tasks.Manager, isAlive func(int) bool, host string) (OrphanSweep, error) {
	var sweep OrphanSweep
	idx, err := m.GetIndex(ctx)
	if err != nil {
		return sweep, err
	}
	for _, t := range idx.ByStatus[model.StatusActive] {
		switch tasks.HolderOf(t, host, isAlive) {
		case tasks.HolderSession:
			sweep.Sessions = append(sweep.Sessions, t)
		case tasks.HolderNone:
			sweep.Unclaimed = append(sweep.Unclaimed, t)
		case tasks.HolderOtherHost:
			sweep.ForeignHost = append(sweep.ForeignHost, t)
		case tasks.HolderDeadProcess:
			if err := m.Update(ctx, t.Ref, tasks.Update{Status: model.StatusTodo, RemoveMetadata: tasks.ClaimKeys}); err != nil {
				return sweep, err
			}
			sweep.Released = append(sweep.Released, t)
		}
	}
	return sweep, nil
}
