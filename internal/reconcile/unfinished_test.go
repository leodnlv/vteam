package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leodnlv/vteam/internal/git"
	"github.com/leodnlv/vteam/internal/git/gittest"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/statedir"
)

type killedRun struct {
	repo, origin, state string
	git                 *git.Git
	run                 model.RunState
}

// newKilledRun is a coder run that was killed right after its worktree was ready.
func newKilledRun(t *testing.T) *killedRun {
	t.Helper()
	k := &killedRun{state: t.TempDir(), git: git.New(log.Discard())}
	k.repo, k.origin = gittest.InitWithOrigin(t)
	wt, err := k.git.CreateWorktree(context.Background(), k.repo, "fix-run-1", "main", statedir.WorktreesDir(k.state))
	if err != nil {
		t.Fatal(err)
	}
	k.run = model.RunState{RunID: "20260101-100000-coder", Agent: "coder", Status: model.RunClaudeRunning,
		StartedAt: "2026-01-01T10:00:00.000Z", WorktreePath: wt.Path, BranchName: wt.Branch}
	k.save(t, k.run)
	return k
}

func (k *killedRun) save(t *testing.T, run model.RunState) {
	t.Helper()
	if err := runstate.Write(k.state, run); err != nil {
		t.Fatal(err)
	}
}

func (k *killedRun) recover(t *testing.T) []WorktreeCheck {
	t.Helper()
	checks, err := RecoverWorktrees(context.Background(), k.repo, k.state, k.git)
	if err != nil {
		t.Fatal(err)
	}
	return checks
}

func (k *killedRun) holdLock(t *testing.T, run model.RunState) {
	t.Helper()
	k.writeLock(t, lock.Info{PID: os.Getpid(), Timestamp: time.Now().UnixMilli(), Agent: run.Agent, RunID: run.RunID})
}

func (k *killedRun) writeLock(t *testing.T, info lock.Info) {
	t.Helper()
	data, _ := json.Marshal(info)
	gittest.WriteFile(t, runstate.LocksDir(k.state), info.Agent+".lock/info.json", string(data))
}

func TestRecoverWorktreesRemovesWhatIsOnTheRemote(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, *killedRun){
		"nothing changed": func(*testing.T, *killedRun) {},
		"nothing changed and the base branch moved on": func(t *testing.T, k *killedRun) {
			gittest.Commit(t, k.origin, "later.txt", "later\n")
		},
		"committed and pushed": func(t *testing.T, k *killedRun) {
			gittest.Commit(t, k.run.WorktreePath, "fix.txt", "fix\n")
			gittest.Run(t, k.run.WorktreePath, "push", "-q", "origin", "HEAD:refs/heads/"+k.run.BranchName)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k := newKilledRun(t)
			prepare(t, k)
			checks := k.recover(t)
			if len(checks) != 1 || checks[0].Kept != "" || checks[0].RunID != k.run.RunID {
				t.Fatalf("checks = %+v", checks)
			}
			if gittest.Exists(k.run.WorktreePath) || gittest.Exists(filepath.Dir(k.run.WorktreePath)) {
				t.Error("the worktree or its empty parent is still there")
			}
			if left := gittest.Run(t, k.repo, "branch", "--list", k.run.BranchName); left != "" {
				t.Errorf("the local branch is still there: %s", left)
			}
			if again := k.recover(t); again != nil {
				t.Errorf("second sweep = %+v", again)
			}
		})
	}
}

func TestRecoverWorktreesKeepsAndReports(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*testing.T, *killedRun)
		reason  string
	}{
		"changed file": {func(t *testing.T, k *killedRun) {
			gittest.WriteFile(t, k.run.WorktreePath, "file.txt", "wip\n")
		}, "it has uncommitted changes"},
		"untracked file git is configured to hide": {func(t *testing.T, k *killedRun) {
			gittest.Run(t, k.repo, "config", "status.showUntrackedFiles", "no")
			gittest.WriteFile(t, k.run.WorktreePath, "new.txt", "wip\n")
		}, "it has uncommitted changes"},
		"commit that was not pushed": {func(t *testing.T, k *killedRun) {
			gittest.Commit(t, k.run.WorktreePath, "fix.txt", "fix\n")
		}, "it has commits that are missing on the remote"},
		"pushed branch deleted on the remote": {func(t *testing.T, k *killedRun) {
			gittest.Commit(t, k.run.WorktreePath, "fix.txt", "fix\n")
			gittest.Run(t, k.run.WorktreePath, "push", "-q", "origin", "HEAD:refs/heads/"+k.run.BranchName)
			gittest.Run(t, k.origin, "branch", "-D", k.run.BranchName)
		}, "it has commits that are missing on the remote"},
		"remote out of reach": {func(t *testing.T, k *killedRun) {
			gittest.Run(t, k.repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone"))
		}, "cannot tell whether its commits are on the remote"},
		"unreadable worktree": {func(t *testing.T, k *killedRun) {
			if err := os.WriteFile(filepath.Join(k.run.WorktreePath, ".git"), []byte("garbage"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, "cannot tell whether it has uncommitted changes"},
		"locked worktree": {func(t *testing.T, k *killedRun) {
			gittest.Run(t, k.repo, "worktree", "lock", k.run.WorktreePath)
		}, "it could not be removed"},
		"killed before its worktree was ready": {func(t *testing.T, k *killedRun) {
			run := k.run
			run.BranchName = ""
			k.save(t, run)
		}, "while it was creating the worktree"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k := newKilledRun(t)
			tc.prepare(t, k)
			checks := k.recover(t)
			if len(checks) != 1 || !strings.Contains(checks[0].Kept, tc.reason) {
				t.Errorf("checks = %+v, want reason %q", checks, tc.reason)
			}
			if !gittest.Exists(filepath.Join(k.run.WorktreePath, "file.txt")) {
				t.Error("the worktree was removed")
			}
		})
	}
}

func TestRecoverWorktreesLeavesALocalBranchOfThePRAlone(t *testing.T) {
	k := newKilledRun(t)
	gittest.Run(t, k.repo, "worktree", "remove", k.run.WorktreePath)
	gittest.Run(t, k.repo, "branch", "--no-track", "feature-branch", "origin/feature-branch")
	wt, err := k.git.CheckoutWorktree(context.Background(), k.repo, "feature-branch", filepath.Join(statedir.WorktreesDir(k.state), "followup-"+k.run.RunID))
	if err != nil {
		t.Fatal(err)
	}
	k.run.WorktreePath, k.run.BranchName = wt.Path, wt.Branch
	k.save(t, k.run)
	if checks := k.recover(t); len(checks) != 1 || checks[0].Kept != "" {
		t.Fatalf("checks = %+v", checks)
	}
	gittest.Run(t, k.repo, "rev-parse", "--verify", "refs/heads/feature-branch")
}

func TestRecoverWorktreesIgnoresWorktreesNoUnfinishedRunLeft(t *testing.T) {
	later := func(run model.RunState) model.RunState {
		run.RunID, run.StartedAt = "20260102-100000-coder", "2026-01-02T10:00:00.000Z"
		return run
	}
	for name, prepare := range map[string]func(*testing.T, *killedRun){
		"kept when stopping the run": func(t *testing.T, k *killedRun) {
			k.run.Status, k.run.CompletedAt = model.RunStopped, "2026-01-01T11:00:00.000Z"
			k.save(t, k.run)
		},
		"kept by a later run on the same path": func(t *testing.T, k *killedRun) {
			run := later(k.run)
			run.Status, run.CompletedAt = model.RunStopped, "2026-01-02T11:00:00.000Z"
			k.save(t, run)
		},
		"no run state": func(t *testing.T, k *killedRun) {
			if err := os.RemoveAll(runstate.RunsDir(k.state)); err != nil {
				t.Fatal(err)
			}
		},
		"handed off to an interactive session": func(t *testing.T, k *killedRun) {
			k.run.Status = model.RunInteractive
			k.save(t, k.run)
		},
		"abandoned session": func(t *testing.T, k *killedRun) {
			saveSession(t, k, session.Abandoned)
		},
		"open session": func(t *testing.T, k *killedRun) {
			saveSession(t, k, session.Open)
		},
		"live run": func(t *testing.T, k *killedRun) {
			k.holdLock(t, k.run)
		},
		"live run whose old lock has no run ID": func(t *testing.T, k *killedRun) {
			k.writeLock(t, lock.Info{PID: os.Getpid(), Timestamp: time.Now().UnixMilli(), Agent: "coder"})
		},
		"live run of another agent on the same path": func(t *testing.T, k *killedRun) {
			run := later(k.run)
			run.RunID, run.Agent = "20260102-100000-fixer", "fixer"
			k.save(t, run)
			k.holdLock(t, run)
		},
		"live run in its on-finish hook": func(t *testing.T, k *killedRun) {
			k.run.Status, k.run.CompletedAt = model.RunCompleted, model.ISOTime(time.Now())
			k.holdLock(t, k.run)
			k.save(t, k.run)
		},
		"live run that waited for a run that started later and ended": func(t *testing.T, k *killedRun) {
			done := later(k.run)
			done.Status, done.WorktreePath, done.CompletedAt = model.RunCompleted, "", "2026-01-02T11:00:00.000Z"
			k.save(t, done)
			k.holdLock(t, k.run)
		},
		"live run that waited for a run that started later and was killed": func(t *testing.T, k *killedRun) {
			killed := later(k.run)
			killed.WorktreePath = ""
			k.save(t, killed)
			k.holdLock(t, k.run)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k := newKilledRun(t)
			prepare(t, k)
			if checks := k.recover(t); len(checks) != 0 {
				t.Errorf("checks = %+v", checks)
			}
			if !gittest.Exists(filepath.Join(k.run.WorktreePath, "file.txt")) {
				t.Error("the worktree was removed")
			}
		})
	}
}

func TestRecoverWorktreesByRunStatus(t *testing.T) {
	const ended = "2026-01-01T11:00:00.000Z"
	for name, tc := range map[string]struct {
		status      model.RunStatus
		completedAt string
		kept        bool
		recovered   bool
	}{
		"started":                            {status: model.RunStarted, recovered: true},
		"claude running":                     {status: model.RunClaudeRunning, recovered: true},
		"processing":                         {status: model.RunProcessing, recovered: true},
		"completed":                          {status: model.RunCompleted, completedAt: ended, recovered: true},
		"failed":                             {status: model.RunFailed, completedAt: ended, recovered: true},
		"completed, worktree kept on a stop": {status: model.RunCompleted, completedAt: ended, kept: true},
		"failed, worktree kept on a stop":    {status: model.RunFailed, completedAt: ended, kept: true},
		"stopped":                            {status: model.RunStopped, completedAt: ended},
		"interactive":                        {status: model.RunInteractive},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k := newKilledRun(t)
			k.run.Status, k.run.CompletedAt, k.run.WorktreeKept = tc.status, tc.completedAt, tc.kept
			k.save(t, k.run)
			checks := k.recover(t)
			if removed := len(checks) == 1 && checks[0].Kept == ""; removed != tc.recovered || len(checks) > 1 {
				t.Errorf("checks = %+v", checks)
			}
			if exists := gittest.Exists(k.run.WorktreePath); exists == tc.recovered {
				t.Errorf("worktree exists = %v", exists)
			}
		})
	}
}

func TestRecoverWorktreesKeepsUnsavedWorkOfAnEndedRun(t *testing.T) {
	k := newKilledRun(t)
	k.run.Status, k.run.CompletedAt = model.RunFailed, "2026-01-01T11:00:00.000Z"
	k.save(t, k.run)
	gittest.WriteFile(t, k.run.WorktreePath, "file.txt", "wip\n")
	if checks := k.recover(t); len(checks) != 1 || checks[0].Kept != "it has uncommitted changes" || !gittest.Exists(k.run.WorktreePath) {
		t.Errorf("checks = %+v", checks)
	}
}

func TestRecoverWorktreesWhileALaterRunOfTheAgentIsLive(t *testing.T) {
	k := newKilledRun(t)
	later := model.RunState{RunID: "20260102-100000-coder", Agent: "coder", Status: model.RunClaudeRunning, StartedAt: "2026-01-02T10:00:00.000Z"}
	k.save(t, later)
	k.holdLock(t, later)
	if checks := k.recover(t); len(checks) != 1 || checks[0].Kept != "" {
		t.Errorf("checks = %+v", checks)
	}
}

func saveSession(t *testing.T, k *killedRun, status session.Status) {
	t.Helper()
	if err := session.Save(k.state, session.Session{RunID: k.run.RunID, Agent: "coder", Status: status, WorktreePath: k.run.WorktreePath}); err != nil {
		t.Fatal(err)
	}
}

// hookedGit calls onPushCheck during the check for unpushed commits, the slow one.
type hookedGit struct {
	*git.Git
	onPushCheck func()
}

func (g hookedGit) HasUnpushedCommits(ctx context.Context, worktree string) (bool, error) {
	g.onPushCheck()
	return g.Git.HasUnpushedCommits(ctx, worktree)
}

func TestRecoverWorktreesKeepsAWorktreeTakenIntoUseMeanwhile(t *testing.T) {
	k := newKilledRun(t)
	g := hookedGit{k.git, func() {
		run := model.RunState{RunID: "20260102-100000-fixer", Agent: "fixer", Status: model.RunStarted,
			StartedAt: "2026-01-02T10:00:00.000Z", WorktreePath: k.run.WorktreePath}
		k.save(t, run)
		k.holdLock(t, run)
	}}
	checks, err := RecoverWorktrees(context.Background(), k.repo, k.state, g)
	if err != nil || len(checks) != 0 || !gittest.Exists(k.run.WorktreePath) {
		t.Errorf("checks = %+v, err = %v", checks, err)
	}
}

func TestRecoverWorktreesStops(t *testing.T) {
	k := newKilledRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	checks, err := RecoverWorktrees(ctx, k.repo, k.state, hookedGit{k.git, cancel})
	if !errors.Is(err, context.Canceled) || len(checks) != 0 || !gittest.Exists(k.run.WorktreePath) {
		t.Errorf("checks = %+v, err = %v", checks, err)
	}
}
