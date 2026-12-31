package reconcile

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/git/gittest"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/session"
)

func (k *killedRun) branch(t *testing.T, name string, commit bool) string {
	t.Helper()
	gittest.Run(t, k.repo, "checkout", "-q", "-b", name, "origin/main")
	if commit {
		gittest.Commit(t, k.repo, filepath.Base(name)+".txt", "fix\n")
	}
	gittest.Run(t, k.repo, "checkout", "-q", "main")
	return name
}

func (k *killedRun) deleteBranches(t *testing.T) BranchSweep {
	t.Helper()
	sweep, err := DeleteLeftoverBranches(context.Background(), k.repo, k.state, k.git)
	if err != nil {
		t.Fatal(err)
	}
	return sweep
}

func (k *killedRun) localBranches(t *testing.T) string {
	t.Helper()
	return gittest.Run(t, k.repo, "for-each-ref", "--format=%(refname:short)", "refs/heads/")
}

func TestDeleteLeftoverBranches(t *testing.T) {
	t.Parallel()
	k := newKilledRun(t)
	push := func(branch string) { gittest.Run(t, k.repo, "push", "-q", "origin", branch) }

	pushed := k.branch(t, "vteam/a-pushed-20260101-100000-coder", true)
	push(pushed)
	merged := k.branch(t, "vteam/b-merged-20260101-100000-coder", true)
	push(merged)
	gittest.Run(t, k.origin, "merge", "-q", "--no-ff", "-m", "merge", merged)
	gittest.Run(t, k.origin, "branch", "-D", merged)
	squashed := k.branch(t, "vteam/c-squashed-20260101-100000-coder", true)
	push(squashed)
	gittest.Run(t, k.origin, "merge", "-q", "--squash", squashed)
	gittest.Run(t, k.origin, "commit", "-q", "-m", "squashed")
	gittest.Run(t, k.origin, "branch", "-D", squashed)
	neverPushed := k.branch(t, "vteam/d-never-pushed-20260101-100000-coder", true)
	empty := k.branch(t, "vteam/e-nothing-committed-20260101-100000-coder", false)
	settled := k.branch(t, "vteam-session/20260101-100000-coder", false)
	checkedOut := k.branch(t, "vteam/f-checked-out-20260101-100000-coder", false)
	gittest.Run(t, k.repo, "worktree", "add", "-q", filepath.Join(t.TempDir(), "elsewhere"), checkedOut)
	noSlug := k.branch(t, "vteam/20260101-100000-coder", false)
	noSlugUnpushed := k.branch(t, "vteam/20260101-110000-coder", true)
	k.branch(t, "vteam/foo", false)
	k.branch(t, "mine", false)
	onRemote := gittest.Run(t, k.origin, "for-each-ref", "refs/heads/")

	sweep := k.deleteBranches(t)
	want := BranchSweep{Deleted: []string{settled, noSlug, pushed, merged, empty}, Unpushed: []string{noSlugUnpushed, squashed, neverPushed}}
	if diff := cmp.Diff(want, sweep); diff != "" {
		t.Error(diff)
	}
	left := strings.Join([]string{"main", "mine", noSlugUnpushed, squashed, neverPushed, checkedOut, k.run.BranchName, "vteam/foo"}, "\n")
	if diff := cmp.Diff(left, k.localBranches(t)); diff != "" {
		t.Error(diff)
	}
	if diff := cmp.Diff(onRemote, gittest.Run(t, k.origin, "for-each-ref", "refs/heads/")); diff != "" {
		t.Errorf("remote branches changed: %s", diff)
	}
}

func TestDeleteLeftoverBranchesWithoutTheRemote(t *testing.T) {
	t.Parallel()
	k := newKilledRun(t)
	branch := k.branch(t, "vteam/fix-20260101-100000-coder", false)
	gittest.Run(t, k.repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone"))
	before := k.localBranches(t)
	sweep := k.deleteBranches(t)
	if sweep.CheckErr == nil || !cmp.Equal(sweep.Unchecked, []string{branch}) || len(sweep.Deleted) != 0 {
		t.Errorf("sweep = %+v", sweep)
	}
	if diff := cmp.Diff(before, k.localBranches(t)); diff != "" {
		t.Error(diff)
	}
}

func TestDeleteLeftoverBranchesKeepsThoseInUse(t *testing.T) {
	t.Parallel()
	k := newKilledRun(t)
	// None has a worktree yet, as while git or workmux is creating it.
	k.branch(t, "vteam/fix-20260102-100000-my-agent", false)
	k.branch(t, "vteam/20260102-100000-my-agent", false)
	k.branch(t, "vteam-session/20260102-100000-my.agent", false)
	k.save(t, model.RunState{RunID: "20260102-100000-my.agent", Agent: "my.agent", Status: model.RunStarted, StartedAt: "2026-01-02T10:00:00.000Z"})
	k.holdLock(t, "my.agent", time.Now())
	var settled []string
	for i, status := range []session.Status{session.Open, session.Submitting, session.Abandoned, session.Submitted, session.Removed} {
		runID := "2026010" + string(rune('3'+i)) + "-100000-coder"
		branch := k.branch(t, "vteam/fix-"+runID, false)
		if err := session.Save(k.state, session.Session{RunID: runID, Agent: "coder", Status: status, Branch: branch}); err != nil {
			t.Fatal(err)
		}
		if status == session.Submitted || status == session.Removed {
			settled = append(settled, branch)
		}
	}
	if diff := cmp.Diff(BranchSweep{Deleted: settled}, k.deleteBranches(t)); diff != "" {
		t.Error(diff)
	}
}
