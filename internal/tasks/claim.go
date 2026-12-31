package tasks

import (
	"context"
	"os"
	"strconv"

	"github.com/leodnlv/vteam/internal/model"
)

var ClaimKeys = []string{model.MetaClaimedBy, model.MetaClaimedPID, model.MetaClaimedHost}

func ClaimMetadata(runID string, pid int, host string) map[string]string {
	return map[string]string{
		model.MetaClaimedBy:   runID,
		model.MetaClaimedPID:  strconv.Itoa(pid),
		model.MetaClaimedHost: host,
	}
}

// SessionClaimKeys are the claim metadata of an interactive session, which has no live process to check.
var SessionClaimKeys = []string{model.MetaClaimedBy, model.MetaClaimedHost, model.MetaClaimedSession}

func SessionClaimMetadata(runID, host string) map[string]string {
	return map[string]string{
		model.MetaClaimedBy:      runID,
		model.MetaClaimedHost:    host,
		model.MetaClaimedSession: runID,
	}
}

// HeldBySession reports whether t is claimed by an interactive session.
func HeldBySession(t model.Task) bool {
	return t.Metadata[model.MetaClaimedSession] != ""
}

func Hostname() string {
	host, _ := os.Hostname()
	return host
}

func ClaimedPID(t model.Task) int {
	pid, _ := strconv.Atoi(t.Metadata[model.MetaClaimedPID])
	return pid
}

// Holder is who holds an active task.
type Holder int

const (
	// HolderReview is a pull request waiting for review and merge.
	HolderReview Holder = iota
	HolderSession
	// HolderNone is a task set active without a vteam claim, e.g. by a human.
	HolderNone
	// HolderOtherHost is a process on another machine, whose liveness cannot be checked here.
	HolderOtherHost
	HolderLiveProcess
	HolderDeadProcess
)

// HolderOf classifies who holds the active task t, as seen from host.
func HolderOf(t model.Task, host string, isAlive func(pid int) bool) Holder {
	pid := ClaimedPID(t)
	switch {
	case InReview(t):
		return HolderReview
	case HeldBySession(t):
		return HolderSession
	case pid == 0:
		return HolderNone
	case t.Metadata[model.MetaClaimedHost] != host:
		return HolderOtherHost
	case isAlive(pid):
		return HolderLiveProcess
	}
	return HolderDeadProcess
}

type OrphanSweep struct {
	Released    []model.Task
	ForeignHost []model.Task
	Unclaimed   []model.Task
	// Sessions are held by interactive sessions; the merge ensurer releases those whose window was closed.
	Sessions []model.Task
}

// ReleaseOrphaned returns active tasks claimed on this host by a dead process to todo. Tasks in review hold no claim and are skipped.
func ReleaseOrphaned(ctx context.Context, m Manager, isAlive func(int) bool, host string) (OrphanSweep, error) {
	var sweep OrphanSweep
	idx, err := m.GetIndex(ctx)
	if err != nil {
		return sweep, err
	}
	for _, t := range idx.ByStatus[model.StatusActive] {
		switch HolderOf(t, host, isAlive) {
		case HolderSession:
			sweep.Sessions = append(sweep.Sessions, t)
		case HolderNone:
			sweep.Unclaimed = append(sweep.Unclaimed, t)
		case HolderOtherHost:
			sweep.ForeignHost = append(sweep.ForeignHost, t)
		case HolderDeadProcess:
			if err := m.Update(ctx, t.Ref, Update{Status: model.StatusTodo, RemoveMetadata: ClaimKeys}); err != nil {
				return sweep, err
			}
			sweep.Released = append(sweep.Released, t)
		}
	}
	return sweep, nil
}
