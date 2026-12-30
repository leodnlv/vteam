// Package retention removes old run states and logs from a project's state directory.
package retention

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/runlog"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/session"
)

const (
	maxAge = 30 * 24 * time.Hour
	// keepNewest files per agent stay however old they are.
	keepNewest = 20
	// maxLogs is the most logs per agent, because every tick of a cron writes one even when it finds no work.
	maxLogs = 500
	// maxLockWait is more than a run waits for its agent lock, so a live run's files are named at most this long before it.
	maxLockWait = time.Minute
)

// Removed counts the files a prune deleted.
type Removed struct {
	States, Logs int
}

func (r Removed) String() string {
	var parts []string
	if r.States > 0 {
		parts = append(parts, fmt.Sprintf("%d old run state(s)", r.States))
	}
	if r.Logs > 0 {
		parts = append(parts, fmt.Sprintf("%d old log(s)", r.Logs))
	}
	return strings.Join(parts, " and ")
}

type file struct {
	name    string
	started time.Time
}

// Prune removes the old run states and logs of one agent, or of the merge ensurer. state is the project state
// directory. Files that cannot be removed do not keep it from removing the rest.
func Prune(state, agent string, now time.Time) (Removed, error) {
	states, err := listStates(state)
	return pruneAgent(state, agent, states[agent], now, err)
}

// PruneAll prunes every name that has run states or logs, including agents that no longer exist.
func PruneAll(state string, now time.Time) (Removed, error) {
	states, err := listStates(state)
	agents := map[string]bool{}
	for agent := range states {
		agents[agent] = true
	}
	logDirs, dirErr := readDir(runlog.Dir(state))
	for _, e := range logDirs {
		if e.IsDir() {
			agents[e.Name()] = true
		}
	}
	err = errors.Join(err, dirErr)
	var total Removed
	for agent := range agents {
		var removed Removed
		removed, err = pruneAgent(state, agent, states[agent], now, err)
		total.States += removed.States
		total.Logs += removed.Logs
	}
	return total, err
}

// PruneAndLog prunes one agent at the end of its run and reports to logger only what was removed or went wrong.
func PruneAndLog(state, agent string, now time.Time, logger *log.Logger) {
	removed, err := Prune(state, agent, now)
	if removed != (Removed{}) {
		logger.Step("removed " + removed.String())
	}
	if err != nil {
		logger.Warn("failed to remove old run states and logs: " + err.Error())
	}
}

// pruneAgent adds its first failure per directory to err.
func pruneAgent(state, agent string, states []file, now time.Time, err error) (Removed, error) {
	logs, listErr := listLogs(state, agent)
	oldStates, oldLogs := expired(states, now, 0), expired(logs, now, maxLogs)
	if len(oldStates)+len(oldLogs) == 0 {
		return Removed{}, errors.Join(err, listErr)
	}

	// The lock is read before the sessions, so a run that is handing off right now is seen as one or the other.
	keepStates, keepLogs := map[string]bool{}, map[string]bool{}
	if info, live := lock.ReadLive(lock.Dir(filepath.Join(runstate.LocksDir(state), agent))); live {
		keepStates, keepLogs = ofLiveRun(states, info.Time()), ofLiveRun(logs, info.Time())
	}
	if len(oldLogs) > 0 {
		for _, name := range unsettledSessionLogs(state, agent) {
			keepLogs[name] = true
		}
	}
	var removed Removed
	var statesErr, logsErr error
	removed.States, statesErr = remove(runstate.RunsDir(state), oldStates, keepStates)
	removed.Logs, logsErr = remove(runlog.AgentDir(state, agent), oldLogs, keepLogs)
	return removed, errors.Join(err, listErr, statesErr, logsErr)
}

func listStates(state string) (map[string][]file, error) {
	entries, err := readDir(runstate.RunsDir(state))
	states := map[string][]file{}
	for _, e := range entries {
		if agent, started, ok := runstate.ParseFilename(e.Name()); ok && e.Type().IsRegular() {
			states[agent] = append(states[agent], file{e.Name(), started})
		}
	}
	for _, files := range states {
		sortNewestFirst(files)
	}
	return states, err
}

func listLogs(state, agent string) ([]file, error) {
	entries, err := readDir(runlog.AgentDir(state, agent))
	var logs []file
	for _, e := range entries {
		if started, ok := runlog.ParseFilename(e.Name()); ok && e.Type().IsRegular() {
			logs = append(logs, file{e.Name(), started})
		}
	}
	sortNewestFirst(logs)
	return logs, err
}

func readDir(dir string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}

func sortNewestFirst(files []file) {
	slices.SortFunc(files, func(a, b file) int {
		if c := b.started.Compare(a.started); c != 0 {
			return c
		}
		return strings.Compare(b.name, a.name)
	})
}

// expired takes files newest first. A maxCount of 0 means no limit.
func expired(files []file, now time.Time, maxCount int) []file {
	oldest := now.Add(-maxAge)
	for i, f := range files {
		if i >= keepNewest && (f.started.Before(oldest) || maxCount > 0 && i >= maxCount) {
			return files[i:]
		}
	}
	return nil
}

// ofLiveRun names the files, given newest first, that may belong to the run that took the agent lock at lockedAt. A run
// names its files before it waits for the lock, and other waiting runs may have named theirs in between.
func ofLiveRun(files []file, lockedAt time.Time) map[string]bool {
	names := map[string]bool{}
	for _, f := range files {
		if f.started.After(lockedAt) {
			continue
		}
		if len(names) > 0 && lockedAt.Sub(f.started) > maxLockWait {
			break
		}
		names[f.name] = true
	}
	return names
}

// unsettledSessionLogs returns file names, not paths: the saved path is outdated once the state directory has moved.
func unsettledSessionLogs(state, agent string) []string {
	entries, _ := os.ReadDir(session.Root(state))
	var names []string
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), "-"+agent) {
			continue
		}
		s, err := session.Load(state, e.Name())
		if err == nil && s.Agent == agent && s.Status != session.Submitted && s.Status != session.Removed {
			names = append(names, filepath.Base(s.LogPath))
		}
	}
	return names
}

func remove(dir string, files []file, keep map[string]bool) (int, error) {
	removed := 0
	var firstErr error
	for _, f := range files {
		if keep[f.name] {
			continue
		}
		err := os.Remove(filepath.Join(dir, f.name))
		switch {
		case err == nil:
			removed++
		case firstErr == nil && !errors.Is(err, fs.ErrNotExist):
			firstErr = err
		}
	}
	return removed, firstErr
}
