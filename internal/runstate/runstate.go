// Package runstate persists per-run state under <project state>/runs and finds the runs that are live right now.
package runstate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/leodnlv/vteam/internal/atomicfile"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/model"
)

const claimLock = "task-claim"

// transientLocks are held only for a moment and never mark a running job.
var transientLocks = map[string]bool{claimLock: true}

// RunsDir and LocksDir take the project state directory (statedir.Project.Dir).
func RunsDir(dir string) string  { return filepath.Join(dir, "runs") }
func LocksDir(dir string) string { return filepath.Join(dir, "locks") }

// ClaimLock is the lock resource every agent of the project holds while it picks a task or a pull request to work on.
func ClaimLock(dir string) string { return filepath.Join(LocksDir(dir), claimLock) }

func Write(dir string, state model.RunState) error {
	runs := RunsDir(dir)
	if err := os.MkdirAll(runs, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(runs, state.RunID+".json"), data, 0o644)
}

type LiveRun struct {
	Name  string
	Lock  lock.Info
	State *model.RunState
}

// FindLive turns live agent locks into running jobs, each with the state of the run that holds the lock. The state is
// nil while that run has not written one yet.
func FindLive(dir string) []LiveRun {
	entries, err := os.ReadDir(LocksDir(dir))
	if err != nil {
		return nil
	}
	var runs []LiveRun
	for _, e := range entries {
		name, isLock := strings.CutSuffix(e.Name(), ".lock")
		if !isLock || transientLocks[name] {
			continue
		}
		info, ok := lock.ReadLive(filepath.Join(LocksDir(dir), e.Name()))
		if !ok {
			continue
		}
		runs = append(runs, LiveRun{Name: name, Lock: info, State: holderState(dir, name, info)})
	}
	return runs
}

// holderState guesses for a lock without a run ID, written by an older version: it takes the newest run started before
// the lock, unless that one ended before it.
func holderState(dir, agent string, info lock.Info) *model.RunState {
	if info.RunID != "" {
		if state, ok := read(filepath.Join(RunsDir(dir), info.RunID+".json")); ok {
			return &state
		}
		return nil
	}
	state := FindLatest(dir, agent, info.Time())
	if state != nil && endedBefore(*state, info.Time()) {
		return nil
	}
	return state
}

func endedBefore(state model.RunState, t time.Time) bool {
	ended, err := time.Parse(time.RFC3339Nano, state.CompletedAt)
	return err == nil && ended.Before(t)
}

func LiveWorktreePaths(runs []LiveRun) []string {
	var paths []string
	for _, r := range runs {
		if r.State != nil && r.State.WorktreePath != "" {
			paths = append(paths, r.State.WorktreePath)
		}
	}
	return paths
}

func FindLatest(dir, agent string, startedBefore time.Time) *model.RunState {
	entries, err := os.ReadDir(RunsDir(dir))
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "-"+agent+".json") {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	slices.Reverse(names)
	for _, name := range names {
		state, ok := read(filepath.Join(RunsDir(dir), name))
		if !ok || state.Agent != agent {
			continue
		}
		if started, err := time.Parse(time.RFC3339Nano, state.StartedAt); err == nil && !started.After(startedBefore) {
			return &state
		}
	}
	return nil
}

// Failing returns the newest failed run of each of the agents whose last n runs all failed. Stopped, unfinished, and
// unreadable runs are skipped: they neither count nor end a streak. It reads files newest first and stops at the
// first run that settles an agent, so the number of old runs does not matter.
func Failing(dir string, agents []string, n int) map[string]model.RunState {
	entries, err := os.ReadDir(RunsDir(dir))
	if err != nil {
		return nil
	}
	undecided := map[string]bool{}
	for _, agent := range agents {
		undecided[agent] = true
	}
	failures := map[string]int{}
	latest := map[string]model.RunState{}
	failing := map[string]model.RunState{}
	for _, e := range slices.Backward(entries) {
		if len(undecided) == 0 {
			break
		}
		agent := agentOf(e.Name())
		if !undecided[agent] {
			continue
		}
		state, ok := read(filepath.Join(RunsDir(dir), e.Name()))
		if !ok {
			continue
		}
		switch state.Status {
		case model.RunStopped, model.RunStarted, model.RunClaudeRunning, model.RunProcessing:
		case model.RunFailed:
			if failures[agent] == 0 {
				latest[agent] = state
			}
			failures[agent]++
			if failures[agent] == n {
				failing[agent] = latest[agent]
				delete(undecided, agent)
			}
		default:
			delete(undecided, agent)
		}
	}
	return failing
}

// agentOf is the agent in a state file name, "<date>-<time>-<agent>.json", or "" for any other file.
func agentOf(file string) string {
	id, isState := strings.CutSuffix(file, ".json")
	parts := strings.SplitN(id, "-", 3)
	if !isState || len(parts) < 3 {
		return ""
	}
	return parts[2]
}

const stampLayout = "20060102-150405"

// ParseFilename returns the agent and the start time, to the second, in the name of a run state file; ok is false for
// any other file.
func ParseFilename(name string) (agent string, started time.Time, ok bool) {
	agent = agentOf(name)
	stamp, _ := strings.CutSuffix(name, "-"+agent+".json")
	if agent == "" || len(stamp) != len(stampLayout) {
		return "", time.Time{}, false
	}
	started, err := time.ParseInLocation(stampLayout, stamp, time.Local)
	return agent, started, err == nil
}

func read(path string) (model.RunState, bool) {
	var state model.RunState
	data, err := os.ReadFile(path)
	if err != nil {
		return state, false
	}
	return state, json.Unmarshal(data, &state) == nil
}

// nameMargin covers how far the local time in a file name can be off when read back: the machine may have been in any
// time zone, and those span 26 hours, or at either side of a daylight saving change.
const nameMargin = 27 * time.Hour

// ListSince reads the run states under RunsDir, skipping files that do not parse and files whose name shows that the
// run started before since. It leaves nameMargin of room, so callers still have to check StartedAt.
func ListSince(dir string, since time.Time) []model.RunState {
	entries, err := os.ReadDir(RunsDir(dir))
	if err != nil {
		return nil
	}
	var states []model.RunState
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		if _, started, ok := ParseFilename(e.Name()); ok && started.Before(since.Add(-nameMargin)) {
			continue
		}
		if state, ok := read(filepath.Join(RunsDir(dir), e.Name())); ok {
			states = append(states, state)
		}
	}
	return states
}
