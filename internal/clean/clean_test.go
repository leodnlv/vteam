package clean

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/git"
	"github.com/leodnlv/vteam/internal/git/gittest"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/reconcile"
	"github.com/leodnlv/vteam/internal/runlog"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/statedir"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/tasks/taskstest"
)

func writeLock(t *testing.T, cwd, name string, pid int) {
	writeRunLock(t, cwd, name, pid, "")
}

func writeRunLock(t *testing.T, cwd, name string, pid int, runID string) {
	dir := filepath.Join(runstate.LocksDir(cwd), name+".lock")
	_ = os.MkdirAll(dir, 0o755)
	data, _ := json.Marshal(lock.Info{PID: pid, Timestamp: time.Now().UnixMilli(), Agent: name, RunID: runID})
	_ = os.WriteFile(filepath.Join(dir, "info.json"), data, 0o644)
}

type cleanupCall struct {
	dir   string
	inUse []string
}

type noBranches struct{ reconcile.BranchGit }

func (noBranches) LeftoverBranches(context.Context, string) ([]string, error) { return nil, nil }

func TestRun(t *testing.T) {
	cwd := t.TempDir()
	state := filepath.Join(cwd, "state")
	_ = os.MkdirAll(filepath.Join(cwd, "vteam"), 0o755)
	_ = os.MkdirAll(filepath.Join(cwd, ".wt"), 0o755)
	_ = os.WriteFile(filepath.Join(cwd, "vteam", "vteam.config.json"), []byte(`{"worktreeDir":".wt","bogus":1}`), 0o644)
	writeLock(t, state, "coder", os.Getpid())
	writeLock(t, state, "improver", 999999)
	_ = runstate.Write(state, model.RunState{RunID: "20200101-000000-coder", Agent: "coder", StartedAt: "2020-01-01T00:00:00Z", WorktreePath: "/wt/busy"})

	pid := strconv.Itoa(999999)
	fake := taskstest.New(
		model.Task{Ref: "A", Title: "Dead claim", Status: "active", Metadata: map[string]string{"claimed-pid": pid, "claimed-host": "box"}},
		model.Task{Ref: "B", Title: "Other host", Status: "active", Metadata: map[string]string{"claimed-pid": pid, "claimed-host": "far"}},
		model.Task{Ref: "C", Title: "No claim", Status: "active"},
	)
	var calls []cleanupCall
	var out bytes.Buffer
	Run(context.Background(), Deps{
		Cwd: cwd, State: state, Out: &out, Host: "box", IsAlive: lock.IsProcessAlive, Git: noBranches{},
		Cleanup: func(_ context.Context, _, dir string, inUse func() []string) ([]string, error) {
			calls = append(calls, cleanupCall{dir, inUse()})
			return []string{filepath.Join(dir, "idle")}, nil
		},
		Tasks: func() (tasks.Manager, error) { return fake, nil },
	})

	worktrees := filepath.Join(state, "worktrees")
	wantCalls := []cleanupCall{{worktrees, []string{"/wt/busy"}}}
	if diff := cmp.Diff(wantCalls, calls, cmp.AllowUnexported(cleanupCall{})); diff != "" {
		t.Error(diff)
	}
	want := `=== vteam clean ===

Kept 1 worktree(s) in use by a running agent.
Removed 1 worktree(s):
  ` + filepath.Join(worktrees, "idle") + `
No leftover local branches found.
Broke stale lock: improver.lock
Returned 1 orphaned task(s) to todo:
  A Dead claim
Left active (claimed on another host):
  B Other host
Left active (no vteam claim, reset manually if stuck):
  C No claim

Done.
`
	if diff := cmp.Diff(want, out.String()); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
	if fake.Task("A").Status != "todo" {
		t.Error("orphaned task not released")
	}
	if _, err := os.Stat(filepath.Join(runstate.LocksDir(state), "coder.lock")); err != nil {
		t.Error("live lock was broken")
	}
}

func TestRunListsReleasedAndFailedTasks(t *testing.T) {
	dead := map[string]string{"claimed-by": "run", "claimed-pid": "999999", "claimed-host": "box"}
	for name, tc := range map[string]struct {
		locked []string
		want   string
	}{
		"some fail": {[]string{"A", "C"}, `Returned 1 orphaned task(s) to todo:
  B Second
Failed to return 2 orphaned task(s) to todo:
  A First: A is locked
  C Third: C is locked
Left active (no vteam claim, reset manually if stuck):
  D No claim
`},
		"all fail": {[]string{"A", "B", "C"}, `Failed to return 3 orphaned task(s) to todo:
  A First: A is locked
  B Second: B is locked
  C Third: C is locked
Left active (no vteam claim, reset manually if stuck):
  D No claim
`},
	} {
		t.Run(name, func(t *testing.T) {
			fake := taskstest.New(
				model.Task{Ref: "A", Title: "First", Status: "active", Metadata: maps.Clone(dead)},
				model.Task{Ref: "B", Title: "Second", Status: "active", Metadata: maps.Clone(dead)},
				model.Task{Ref: "C", Title: "Third", Status: "active", Metadata: maps.Clone(dead)},
				model.Task{Ref: "D", Title: "No claim", Status: "active"},
			)
			fake.FailUpdate = func(ref string, _ tasks.Update) error {
				if slices.Contains(tc.locked, ref) {
					return errors.New(ref + " is locked")
				}
				return nil
			}
			state := t.TempDir()
			_ = os.MkdirAll(runstate.LocksDir(state), 0o755)
			var out bytes.Buffer
			Run(context.Background(), Deps{
				Cwd: t.TempDir(), State: state, Out: &out, Host: "box", IsAlive: lock.IsProcessAlive, Git: noBranches{},
				Cleanup: func(context.Context, string, string, func() []string) ([]string, error) { return nil, nil },
				Tasks:   func() (tasks.Manager, error) { return fake, nil },
			})
			want := "=== vteam clean ===\n\nNo orphaned worktrees found.\nNo leftover local branches found.\nNo stale locks found.\n" + tc.want + "\nDone.\n"
			if diff := cmp.Diff(want, out.String()); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
		})
	}
}

func TestRunOnAQuietProject(t *testing.T) {
	cwd, state := t.TempDir(), t.TempDir()
	_ = os.MkdirAll(runstate.LocksDir(state), 0o755)
	var out bytes.Buffer
	Run(context.Background(), Deps{
		Cwd: cwd, State: state, Out: &out, IsAlive: lock.IsProcessAlive, Git: noBranches{},
		Cleanup: func(_ context.Context, _, dir string, _ func() []string) ([]string, error) {
			if dir != filepath.Join(state, "worktrees") {
				t.Errorf("default worktree dir = %q", dir)
			}
			return nil, nil
		},
		Tasks: func() (tasks.Manager, error) { return taskstest.New(), nil },
	})
	want := "=== vteam clean ===\n\nNo orphaned worktrees found.\nNo leftover local branches found.\nNo stale locks found.\nNo orphaned active tasks found.\n\nDone.\n"
	if diff := cmp.Diff(want, out.String()); diff != "" {
		t.Error(diff)
	}
}

func TestRunWithoutGitOrConfig(t *testing.T) {
	var out bytes.Buffer
	Run(context.Background(), Deps{
		Cwd: t.TempDir(), Out: &out, IsAlive: lock.IsProcessAlive, Git: noBranches{},
		Cleanup: func(context.Context, string, string, func() []string) ([]string, error) {
			return nil, errors.New("not a git repo")
		},
		Tasks: func() (tasks.Manager, error) { return nil, errors.New("vteam.config.json not found") },
	})
	want := "=== vteam clean ===\n\nNo worktrees to clean (or not a git repo).\nSkipped task cleanup: vteam.config.json not found\n\nDone.\n"
	if diff := cmp.Diff(want, out.String()); diff != "" {
		t.Error(diff)
	}
}

func TestRunRemovesOnlyUnusedDetachedWorktrees(t *testing.T) {
	ctx := context.Background()
	g := git.New(log.Discard())
	repo, _ := gittest.InitWithOrigin(t)
	state := t.TempDir()
	checkout := func(name string) string {
		t.Helper()
		wt, err := g.CheckoutWorktree(ctx, repo, "feature-branch", filepath.Join(statedir.WorktreesDir(state), name))
		if err != nil {
			t.Fatal(err)
		}
		return wt.Path
	}
	leftover, live, open, abandoned := checkout("review-old"), checkout("review-live"), checkout("open"), checkout("abandoned")
	outside := filepath.Join(t.TempDir(), "outside")
	gittest.Run(t, repo, "worktree", "add", "-q", "--detach", outside)

	writeLock(t, state, "reviewer", os.Getpid())
	if err := runstate.Write(state, model.RunState{RunID: "20200101-000000-reviewer", Agent: "reviewer", StartedAt: "2020-01-01T00:00:00Z", WorktreePath: live}); err != nil {
		t.Fatal(err)
	}
	for path, status := range map[string]session.Status{open: session.Open, abandoned: session.Abandoned} {
		if err := session.Save(state, session.Session{RunID: "run-" + string(status), Agent: "coder", Status: status, WorktreePath: path}); err != nil {
			t.Fatal(err)
		}
	}

	Run(ctx, Deps{
		Cwd: repo, State: state, Out: &bytes.Buffer{}, IsAlive: lock.IsProcessAlive, Cleanup: g.CleanupOrphaned, Git: g,
		Tasks: func() (tasks.Manager, error) { return taskstest.New(), nil },
	})

	if gittest.Exists(leftover) {
		t.Error("leftover worktree was kept")
	}
	for _, path := range []string{live, open, abandoned, outside} {
		if !gittest.Exists(filepath.Join(path, "file.txt")) {
			t.Errorf("%s was removed", path)
		}
	}
}

func TestRunKeepsTheWorktreeOfARunThatWaitedForAKilledOne(t *testing.T) {
	g := git.New(log.Discard())
	repo, _ := gittest.InitWithOrigin(t)
	state := t.TempDir()
	addRun := func(runID, startedAt string) string {
		t.Helper()
		wt, err := g.CreateWorktree(context.Background(), repo, "fix-"+runID, "main", statedir.WorktreesDir(state))
		if err != nil {
			t.Fatal(err)
		}
		if err := runstate.Write(state, model.RunState{RunID: runID, Agent: "coder", Status: model.RunClaudeRunning, StartedAt: startedAt, WorktreePath: wt.Path}); err != nil {
			t.Fatal(err)
		}
		return wt.Path
	}
	live := addRun("20260101-100000-coder", "2026-01-01T10:00:00Z")
	killed := addRun("20260101-100100-coder", "2026-01-01T10:01:00Z")
	writeRunLock(t, state, "coder", os.Getpid(), "20260101-100000-coder")

	Run(context.Background(), Deps{
		Cwd: repo, State: state, Out: &bytes.Buffer{}, IsAlive: lock.IsProcessAlive, Cleanup: g.CleanupOrphaned, Git: g,
		Tasks: func() (tasks.Manager, error) { return taskstest.New(), nil },
	})

	if !gittest.Exists(filepath.Join(live, "file.txt")) {
		t.Error("the live run's worktree was removed")
	}
	if gittest.Exists(killed) {
		t.Error("the killed run's worktree was kept")
	}
}

func TestRunPrunesOldRunStatesAndLogs(t *testing.T) {
	state := t.TempDir()
	var logs []string
	for i := range 22 {
		started := time.Now().AddDate(0, 0, -40-i)
		path := runlog.Path(state, "gone", started)
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		logs = append(logs, path)
		if i < 21 {
			if err := runstate.Write(state, model.RunState{RunID: started.Format("20060102-150405") + "-gone", Agent: "gone"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	var out bytes.Buffer
	Run(context.Background(), Deps{
		Cwd: t.TempDir(), State: state, Out: &out, IsAlive: lock.IsProcessAlive, Git: noBranches{},
		Cleanup: func(context.Context, string, string, func() []string) ([]string, error) { return nil, nil },
		Tasks:   func() (tasks.Manager, error) { return taskstest.New(), nil },
	})
	if want := "Removed 1 old run state(s) and 2 old log(s).\n"; !strings.Contains(out.String(), want) {
		t.Errorf("output is missing %q:\n%s", want, out.String())
	}
	if !gittest.Exists(logs[19]) || gittest.Exists(logs[20]) {
		t.Error("clean should keep exactly the 20 newest logs of an agent that is gone")
	}
}
