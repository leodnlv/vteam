package retention

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/runlog"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/session"
)

var now = time.Date(2026, 6, 15, 12, 0, 0, 0, time.Local)

const day = 24 * time.Hour

func touch(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func addState(t *testing.T, state, agent string, started time.Time) string {
	return touch(t, filepath.Join(runstate.RunsDir(state), started.Format("20060102-150405")+"-"+agent+".json"))
}

func addLog(t *testing.T, state, agent string, started time.Time) string {
	return touch(t, runlog.Path(state, agent, started))
}

// addRecent adds n states and n logs, one per minute, the newest a minute old.
func addRecent(t *testing.T, state, agent string, n int) {
	for i := range n {
		started := now.Add(-time.Duration(i+1) * time.Minute)
		addState(t, state, agent, started)
		addLog(t, state, agent, started)
	}
}

func holdLock(t *testing.T, state, agent string, pid int, since time.Time) {
	t.Helper()
	data, _ := json.Marshal(lock.Info{PID: pid, Timestamp: since.UnixMilli(), Agent: agent})
	path := touch(t, filepath.Join(runstate.LocksDir(state), agent+".lock", "info.json"))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func requireKept(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if !exists(p) {
			t.Errorf("%s was removed", p)
		}
	}
}

func requireRemoved(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if exists(p) {
			t.Errorf("%s was kept", p)
		}
	}
}

func prune(t *testing.T, state, agent string, want Removed) {
	t.Helper()
	got, err := Prune(state, agent, now)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

func TestPruneByAge(t *testing.T) {
	state := t.TempDir()
	addRecent(t, state, "coder", 20)
	limit := now.Add(-30 * day)
	onLimitState, onLimitLog := addState(t, state, "coder", limit), addLog(t, state, "coder", limit)
	oldState, oldLog := addState(t, state, "coder", limit.Add(-time.Second)), addLog(t, state, "coder", limit.Add(-time.Millisecond))
	overviewWindow := addState(t, state, "coder", now.Add(-7*day))

	prune(t, state, "coder", Removed{States: 1, Logs: 1})
	requireKept(t, onLimitState, onLimitLog, overviewWindow)
	requireRemoved(t, oldState, oldLog)
	prune(t, state, "coder", Removed{})
}

func TestPruneKeepsTheNewestHoweverOld(t *testing.T) {
	state := t.TempDir()
	var states, logs []string
	for i := range 21 {
		started := now.Add(-time.Duration(100+i) * day)
		states = append(states, addState(t, state, "coder", started))
		logs = append(logs, addLog(t, state, "coder", started))
	}
	prune(t, state, "coder", Removed{States: 1, Logs: 1})
	requireKept(t, append(states[:20:20], logs[:20]...)...)
	requireRemoved(t, states[20], logs[20])
}

func TestPruneCapsLogsButNotStates(t *testing.T) {
	state := t.TempDir()
	addRecent(t, state, "coder", 500)
	prune(t, state, "coder", Removed{})

	started := now.Add(-2 * day)
	oldestState, oldestLog := addState(t, state, "coder", started), addLog(t, state, "coder", started)
	prune(t, state, "coder", Removed{Logs: 1})
	requireKept(t, oldestState)
	requireRemoved(t, oldestLog)
}

func TestPruneMatchesTheAgentExactly(t *testing.T) {
	state := t.TempDir()
	var others []string
	for _, agent := range []string{"coder", "test-coder", "coder-2"} {
		addRecent(t, state, agent, 20)
		old := now.Add(-40 * day)
		s, l := addState(t, state, agent, old), addLog(t, state, agent, old)
		if agent != "coder" {
			others = append(others, s, l)
		}
	}
	prune(t, state, "coder", Removed{States: 1, Logs: 1})
	requireKept(t, others...)
}

func TestPruneLeavesForeignFilesAlone(t *testing.T) {
	state := t.TempDir()
	addRecent(t, state, "coder", 20)
	runs, logs := runstate.RunsDir(state), runlog.AgentDir(state, "coder")
	foreign := []string{
		touch(t, filepath.Join(runs, "20200101-000000-coder.json.tmp")),
		touch(t, filepath.Join(runs, "20200101-coder.json")),
		touch(t, filepath.Join(runs, "20201399-000000-coder.json")),
		touch(t, filepath.Join(runs, "backup-old-coder.json")),
		touch(t, filepath.Join(logs, "notes.log")),
		touch(t, filepath.Join(logs, "2020-01-01T00-00-00-000Z.log.gz")),
		touch(t, filepath.Join(logs, "2020-01-01T00-00-00Z.log")),
		touch(t, filepath.Join(logs, "2020-01-01T00-00-00-000Z-copy.log")),
	}
	dir := filepath.Join(logs, "2020-01-01T00-00-00-000Z.log")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	prune(t, state, "coder", Removed{})
	requireKept(t, append(foreign, dir)...)
}

func TestPruneTakesTheAgeFromTheNameNotTheMtime(t *testing.T) {
	state := t.TempDir()
	addRecent(t, state, "coder", 20)
	recent := addLog(t, state, "coder", now.Add(-day))
	if err := os.Chtimes(recent, now.Add(-90*day), now.Add(-90*day)); err != nil {
		t.Fatal(err)
	}
	old := addLog(t, state, "coder", now.Add(-31*day))
	prune(t, state, "coder", Removed{Logs: 1})
	requireKept(t, recent)
	requireRemoved(t, old)
}

func TestPruneKeepsTheLiveRun(t *testing.T) {
	lockedAt := now.Add(-40 * day)
	add := func(t *testing.T, state string, started time.Time) []string {
		return []string{addState(t, state, "coder", started), addLog(t, state, "coder", started)}
	}
	for _, tc := range []struct {
		name    string
		pid     int
		started time.Duration
		kept    bool
	}{
		{"started just before the lock", os.Getpid(), -time.Second, true},
		{"waited long for the lock", os.Getpid(), -3 * time.Hour, true},
		{"dead holder", 999999, -time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			addRecent(t, state, "coder", 20)
			holdLock(t, state, "coder", tc.pid, lockedAt)
			run := add(t, state, lockedAt.Add(tc.started))
			before := add(t, state, lockedAt.Add(-5*time.Hour))
			after := add(t, state, lockedAt.Add(time.Hour))
			want := Removed{States: 2, Logs: 2}
			if !tc.kept {
				want = Removed{States: 3, Logs: 3}
			}
			prune(t, state, "coder", want)
			if tc.kept {
				requireKept(t, run...)
			} else {
				requireRemoved(t, run...)
			}
			requireRemoved(t, append(before, after...)...)
		})
	}

	t.Run("another run waiting for the lock started its log later", func(t *testing.T) {
		state := t.TempDir()
		addRecent(t, state, "coder", 500)
		holdLock(t, state, "coder", os.Getpid(), lockedAt)
		live := addLog(t, state, "coder", lockedAt.Add(-20*time.Second))
		addLog(t, state, "coder", lockedAt.Add(-10*time.Second))
		prune(t, state, "coder", Removed{})
		requireKept(t, live)
	})
}

func TestPruneKeepsLogsOfUnsettledSessions(t *testing.T) {
	state := t.TempDir()
	addRecent(t, state, "coder", 500)
	add := func(i int, agent string, status session.Status) string {
		started := now.Add(-time.Duration(40+i) * day)
		path := addLog(t, state, "coder", started)
		// The state directory moves when the project is renamed, but the saved path does not change.
		saved := filepath.Join("/renamed/logs/coder", filepath.Base(path))
		if err := session.Save(state, session.Session{RunID: started.Format("20060102-150405") + "-" + agent, Agent: agent, Status: status, LogPath: saved}); err != nil {
			t.Fatal(err)
		}
		return path
	}
	kept := []string{add(0, "coder", session.Open), add(1, "coder", session.Submitting), add(2, "coder", session.Abandoned)}
	gone := []string{add(3, "coder", session.Submitted), add(4, "coder", session.Removed), add(5, "test-coder", session.Open)}
	prune(t, state, "coder", Removed{Logs: 3})
	requireKept(t, kept...)
	requireRemoved(t, gone...)
	if got := len(session.List(state)); got != 6 {
		t.Errorf("%d sessions left, want 6", got)
	}
}

func TestPruneAllCoversEveryAgent(t *testing.T) {
	state := t.TempDir()
	old := now.Add(-40 * day)
	var removed []string
	for _, agent := range []string{"coder", "gone", "merge-ensurer"} {
		addRecent(t, state, agent, 20)
		removed = append(removed, addLog(t, state, agent, old))
		if agent != "merge-ensurer" {
			removed = append(removed, addState(t, state, agent, old))
		}
	}
	for i := range 21 {
		path := addState(t, state, "states-only", old.Add(-time.Duration(i)*time.Hour))
		if i == 20 {
			removed = append(removed, path)
		}
	}
	untouched := []string{
		touch(t, filepath.Join(state, "memory", "coder", "store.md")),
		touch(t, filepath.Join(state, "schedules.json")),
		touch(t, filepath.Join(state, "logs", "2020-01-01T00-00-00-000Z.log")),
	}
	got, err := PruneAll(state, now)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(Removed{States: 3, Logs: 3}, got); diff != "" {
		t.Error(diff)
	}
	requireRemoved(t, removed...)
	requireKept(t, untouched...)
}

func TestPruneWithoutState(t *testing.T) {
	prune(t, filepath.Join(t.TempDir(), "missing"), "coder", Removed{})
}

func TestPruneReportsFailuresAndCountsTheRest(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	state := t.TempDir()
	addRecent(t, state, "coder", 20)
	oldState, oldLog := addState(t, state, "coder", now.Add(-40*day)), addLog(t, state, "coder", now.Add(-40*day))
	dir := runlog.AgentDir(state, "coder")
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	got, err := Prune(state, "coder", now)
	if err == nil || got != (Removed{States: 1}) {
		t.Errorf("Prune = %+v, %v", got, err)
	}
	requireRemoved(t, oldState)
	requireKept(t, oldLog)
}

func TestPrunedStatesKeepTheReadersWorking(t *testing.T) {
	state := t.TempDir()
	for i := range 40 {
		started := now.Add(-time.Duration(60-i) * day)
		if err := runstate.Write(state, model.RunState{RunID: started.Format("20060102-150405") + "-coder", Agent: "coder",
			Status: model.RunFailed, StartedAt: model.ISOTime(started), Error: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	prune(t, state, "coder", Removed{States: 20})
	if s := runstate.FindLatest(state, "coder", now); s == nil || s.Error != "39" {
		t.Errorf("FindLatest = %+v", s)
	}
	if got := runstate.Failing(state, []string{"coder"}, 3)["coder"].Error; got != "39" {
		t.Errorf("Failing = %q", got)
	}
	errs := []string{}
	for _, s := range runstate.ListSince(state, time.Time{}) {
		errs = append(errs, s.Error)
	}
	if len(errs) != 20 || !slices.Contains(errs, "20") {
		t.Errorf("states = %v", errs)
	}
}
