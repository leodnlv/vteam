package ensuremerge

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/platform"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/statedir"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/tasks/taskstest"
)

// countingTasks records the reads, each of which costs aven calls.
type countingTasks struct {
	*taskstest.Fake
	reads []string
}

func (c *countingTasks) ListActive(ctx context.Context) ([]model.Task, error) {
	c.reads = append(c.reads, "active")
	return c.Fake.ListActive(ctx)
}

func (c *countingTasks) GetIndex(ctx context.Context) (tasks.Index, error) {
	c.reads = append(c.reads, "index")
	return c.Fake.GetIndex(ctx)
}

func (c *countingTasks) Get(ctx context.Context, ref string) (model.Task, error) {
	c.reads = append(c.reads, "get "+ref)
	return c.Fake.Get(ctx, ref)
}

type fakeGit struct {
	leftovers []string
	err       error
	dirty     bool
	calls     int
	onCheck   func()
}

func (f *fakeGit) FindOrphaned(context.Context, string, string, []string) ([]string, error) {
	f.calls++
	return f.leftovers, f.err
}

func (f *fakeGit) UncommittedChanges(context.Context, string) (bool, error) {
	if f.onCheck != nil {
		f.onCheck()
	}
	return f.dirty, nil
}

func (f *fakeGit) HasUnpushedCommits(context.Context, string) (bool, error) { return false, nil }

func (f *fakeGit) RemoveSavedWorktree(_ context.Context, _, _, path string) error {
	return os.RemoveAll(path)
}

func (f *fakeGit) CommitSHA(context.Context, string) (string, error) { return "sha", nil }

func (f *fakeGit) DeleteBranchAt(context.Context, string, string, ...string) (bool, error) {
	return true, nil
}

func claimedTask(ref string, pid int) model.Task {
	return model.Task{Ref: ref, Title: "Task " + ref, Status: "active", Metadata: tasks.ClaimMetadata("run-"+ref, pid, "box")}
}

func killedWorktree(t *testing.T, state string) string {
	t.Helper()
	path := filepath.Join(statedir.WorktreesDir(state), "vteam", "fix")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := runstate.Write(state, model.RunState{RunID: "20260101-100000-coder", Agent: "coder", Status: model.RunClaudeRunning,
		StartedAt: "2026-01-01T10:00:00.000Z", WorktreePath: path, BranchName: "vteam/fix"}); err != nil {
		t.Fatal(err)
	}
	return path
}

func sweepKilled(t *testing.T, ctx context.Context, state string, m tasks.Manager, g *fakeGit) (Result, *fakePlatform, string) {
	t.Helper()
	var out bytes.Buffer
	l := log.New(&out, &out)
	p := &fakePlatform{pr: pr(nil), calls: &[]string{}}
	res, err := Sweep(ctx, Deps{Cwd: state, State: state, Config: cfg, Log: l, Tasks: m, Platform: platform.Fixed(p), Git: g, IsAlive: lock.IsProcessAlive, Host: "box"})
	if err != nil {
		t.Fatal(err)
	}
	LogSummary(l, res)
	return res, p, out.String()
}

func TestSweepWithNothingToRecover(t *testing.T) {
	m := &countingTasks{Fake: taskstest.New(claimedTask("LIVE", os.Getpid()), reviewTask("A", map[string]string{"pr-url": prURL}))}
	g := &fakeGit{}
	_, _, out := sweepKilled(t, context.Background(), t.TempDir(), m, g)
	if diff := cmp.Diff([]string{"active"}, m.reads); diff != "" {
		t.Error(diff)
	}
	if g.calls != 0 || strings.Contains(out, "nfinished runs") {
		t.Errorf("git calls = %d, output:\n%s", g.calls, out)
	}
}

func TestSweepRecoversKilledRuns(t *testing.T) {
	state := t.TempDir()
	path := killedWorktree(t, state)
	m := &countingTasks{Fake: taskstest.New(claimedTask("DEAD", deadPID(t)), reviewTask("A", map[string]string{"pr-url": prURL}))}
	res, p, out := sweepKilled(t, context.Background(), state, m, &fakeGit{leftovers: []string{path}})
	if diff := cmp.Diff([]string{"active", "get DEAD"}, m.reads); diff != "" {
		t.Error(diff)
	}
	if m.Task("DEAD").Status != "todo" || len(res.Waiting) != 1 || len(p.lookups) != 1 {
		t.Errorf("task = %+v, result = %+v", m.Task("DEAD"), res)
	}
	for _, want := range []string{"Unfinished runs", "action    worktree removed", "✓ DEAD Task DEAD", "run       run-DEAD",
		"action    task moved to todo", "recovered 1 task(s) and 1 worktree(s) of unfinished runs"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestSweepCountsAKillAsARetryAndNotesIt(t *testing.T) {
	const runID = "20260101-100000-coder"
	for name, tc := range map[string]struct {
		git  fakeGit
		prep func(t *testing.T, state, path string)
		want string
	}{
		"worktree removed": {want: "Its worktree was removed."},
		"worktree kept":    {git: fakeGit{dirty: true}, want: "Its worktree was kept at PATH: it has uncommitted changes."},
		"worktrees could not be listed": {git: fakeGit{err: errors.New("not a repository")},
			want: "Its worktree was kept at PATH."},
		"worktree already gone": {prep: func(t *testing.T, _, path string) {
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
		}, want: "It left no worktree behind."},
	} {
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			path := killedWorktree(t, state)
			if tc.prep != nil {
				tc.prep(t, state, path)
			}
			tc.git.leftovers = []string{path}
			task := claimedTask("A", deadPID(t))
			task.RetryCount = 1
			task.Metadata["claimed-by"] = runID
			fake := taskstest.New(task)
			_, _, out := sweepKilled(t, context.Background(), state, fake, &tc.git)

			want := []taskstest.UpdateCall{{Ref: "A", Update: tasks.Update{Status: "todo", Metadata: map[string]string{"retry-count": "2"}, RemoveMetadata: tasks.ClaimKeys}}}
			if diff := cmp.Diff(want, fake.Updates()); diff != "" {
				t.Error(diff)
			}
			note := "coder: killed\n\nThe run was killed before it finished. " + strings.ReplaceAll(tc.want, "PATH", path) + "\n\nThis counts as a retry (2/3)."
			if diff := cmp.Diff([]taskstest.Note{{Ref: "A", Text: note}}, fake.Notes()); diff != "" {
				t.Error(diff)
			}
			if !strings.Contains(out, "retries   2/3") {
				t.Errorf("output:\n%s", out)
			}
		})
	}
}

func TestSweepOnlyWarnsWhenTheKilledNoteFails(t *testing.T) {
	fake := taskstest.New(claimedTask("A", deadPID(t)))
	fake.FailNotes = true
	res, _, out := sweepKilled(t, context.Background(), t.TempDir(), fake, &fakeGit{})
	if len(res.Released) != 1 || len(res.Failed) != 0 || !strings.Contains(out, "! failed to add note to task A") {
		t.Errorf("result = %+v, output:\n%s", res, out)
	}
}

func TestSweepGoesOnWhenARecoveryRuleFails(t *testing.T) {
	state := t.TempDir()
	path := killedWorktree(t, state)
	dead := deadPID(t)
	fake := taskstest.New(claimedTask("BAD", dead), claimedTask("GOOD", dead), reviewTask("A", map[string]string{"pr-url": prURL}))
	fake.FailUpdate = func(ref string, _ tasks.Update) error {
		if ref == "BAD" {
			return errors.New("db locked")
		}
		return nil
	}
	res, _, out := sweepKilled(t, context.Background(), state, fake, &fakeGit{leftovers: []string{path}, err: errors.New("not a repository")})
	if !cmp.Equal([]string{"BAD"}, refs(res.Failed)) || !cmp.Equal([]string{"GOOD"}, refs(res.Released)) || !cmp.Equal([]string{"A"}, refs(res.Waiting)) {
		t.Errorf("result = %+v", res)
	}
	for _, want := range []string{"skipped the worktrees of unfinished runs: not a repository", "✗ BAD Task BAD", "db locked"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestSweepSaysWhyAWorktreeIsKept(t *testing.T) {
	state := t.TempDir()
	path := killedWorktree(t, state)
	res, _, out := sweepKilled(t, context.Background(), state, taskstest.New(), &fakeGit{leftovers: []string{path}, dirty: true})
	if len(res.RemovedWorktrees) != 0 || !strings.Contains(out, "reason    it has uncommitted changes") || strings.Contains(out, "recovered") {
		t.Errorf("result = %+v, output:\n%s", res, out)
	}
}

func TestSweepStopsWhileRecovering(t *testing.T) {
	state := t.TempDir()
	path := killedWorktree(t, state)
	ctx, cancel := context.WithCancel(context.Background())
	m := &countingTasks{Fake: taskstest.New(claimedTask("DEAD", deadPID(t)))}
	_, _, out := sweepKilled(t, ctx, state, m, &fakeGit{leftovers: []string{path}, onCheck: cancel})
	if len(m.reads) != 0 || !strings.Contains(out, "stopped before checking the remaining worktrees") {
		t.Errorf("reads = %v, output:\n%s", m.reads, out)
	}
	if _, err := os.Stat(path); err != nil {
		t.Error("the worktree was removed after the stop")
	}
}
