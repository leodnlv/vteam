package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/execx"
	"github.com/leodnlv/vteam/internal/git/gittest"
	"github.com/leodnlv/vteam/internal/log"
)

const wtDir = ".vteam-worktrees"

var ctx = context.Background()

func TestMain(m *testing.M) {
	os.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	os.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	os.Exit(m.Run())
}

// newParallelGit marks the test parallel, since every test works in its own temp repositories.
func newParallelGit(t *testing.T) *Git {
	t.Parallel()
	g := New(log.Discard())
	g.Sleep = func(context.Context, time.Duration) error { return nil }
	return g
}

func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func TestCreateWorktree(t *testing.T) {
	t.Run("creates a worktree from scratch", func(t *testing.T) {
		g := newParallelGit(t)
		local, _ := gittest.InitWithOrigin(t)
		wt := must(g.CreateWorktree(ctx, local, "my-task", "main", filepath.Join(local, wtDir)))(t)
		if wt.Branch != "vteam/my-task" || wt.RemoteSHA != "" || !gittest.Exists(filepath.Join(wt.Path, "file.txt")) {
			t.Errorf("session = %+v", wt)
		}
	})

	t.Run("slugifies the branch name", func(t *testing.T) {
		g := newParallelGit(t)
		local, _ := gittest.InitWithOrigin(t)
		wt := must(g.CreateWorktree(ctx, local, "Fix SQL Injection!-20260101-coder", "main", filepath.Join(local, wtDir)))(t)
		if wt.Branch != "vteam/fix-sql-injection-20260101-coder" {
			t.Errorf("branch = %q", wt.Branch)
		}
	})

	t.Run("succeeds when worktree already exists at the same path", func(t *testing.T) {
		g := newParallelGit(t)
		local, _ := gittest.InitWithOrigin(t)
		must(g.CreateWorktree(ctx, local, "my-task", "main", filepath.Join(local, wtDir)))(t)
		wt := must(g.CreateWorktree(ctx, local, "my-task", "main", filepath.Join(local, wtDir)))(t)
		if !gittest.Exists(wt.Path) || wt.Branch != "vteam/my-task" {
			t.Errorf("session = %+v", wt)
		}
	})

	t.Run("succeeds when orphaned directory exists without git metadata", func(t *testing.T) {
		g := newParallelGit(t)
		local, _ := gittest.InitWithOrigin(t)
		gittest.WriteFile(t, filepath.Join(local, wtDir, "vteam/my-task"), "stale.txt", "leftover")
		wt := must(g.CreateWorktree(ctx, local, "my-task", "main", filepath.Join(local, wtDir)))(t)
		if !gittest.Exists(filepath.Join(wt.Path, "file.txt")) || gittest.Exists(filepath.Join(wt.Path, "stale.txt")) {
			t.Error("stale directory was not replaced")
		}
	})

	t.Run("succeeds when git metadata is stale (directory manually deleted)", func(t *testing.T) {
		g := newParallelGit(t)
		local, _ := gittest.InitWithOrigin(t)
		first := must(g.CreateWorktree(ctx, local, "my-task", "main", filepath.Join(local, wtDir)))(t)
		_ = os.RemoveAll(first.Path)
		wt := must(g.CreateWorktree(ctx, local, "my-task", "main", filepath.Join(local, wtDir)))(t)
		if !gittest.Exists(wt.Path) || wt.Branch != "vteam/my-task" {
			t.Errorf("session = %+v", wt)
		}
	})

	t.Run("branches from the latest remote base branch when local main is behind", func(t *testing.T) {
		g := newParallelGit(t)
		local, origin := gittest.InitWithOrigin(t)
		gittest.Commit(t, origin, "upstream.txt", "x\n")
		wt := must(g.CreateWorktree(ctx, local, "my-task", "main", filepath.Join(local, wtDir)))(t)
		if !gittest.Exists(filepath.Join(wt.Path, "upstream.txt")) {
			t.Error("upstream commit missing")
		}
	})

	t.Run("leaves out unpushed commits on local main", func(t *testing.T) {
		g := newParallelGit(t)
		local, _ := gittest.InitWithOrigin(t)
		gittest.Commit(t, local, "local-only.txt", "x\n")
		wt := must(g.CreateWorktree(ctx, local, "my-task", "main", filepath.Join(local, wtDir)))(t)
		if gittest.Exists(filepath.Join(wt.Path, "local-only.txt")) {
			t.Error("unpushed local commit included")
		}
	})
}

func TestCheckoutWorktree(t *testing.T) {
	t.Run("checks out a remote branch into a worktree", func(t *testing.T) {
		g := newParallelGit(t)
		local, origin := gittest.InitWithOrigin(t)
		wt := must(g.CheckoutWorktree(ctx, local, "feature-branch", filepath.Join(local, wtDir)))(t)
		if wt.Branch != "feature-branch" || !gittest.Exists(filepath.Join(wt.Path, "feature.txt")) {
			t.Errorf("session = %+v", wt)
		}
		if want := gittest.Run(t, origin, "rev-parse", "feature-branch"); wt.RemoteSHA != want {
			t.Errorf("remote sha = %q, want %q", wt.RemoteSHA, want)
		}
	})

	t.Run("succeeds when worktree already exists at the same path", func(t *testing.T) {
		g := newParallelGit(t)
		local, _ := gittest.InitWithOrigin(t)
		must(g.CheckoutWorktree(ctx, local, "feature-branch", filepath.Join(local, wtDir)))(t)
		if wt := must(g.CheckoutWorktree(ctx, local, "feature-branch", filepath.Join(local, wtDir)))(t); !gittest.Exists(wt.Path) {
			t.Error("worktree missing")
		}
	})

	t.Run("succeeds when orphaned directory exists without git metadata", func(t *testing.T) {
		g := newParallelGit(t)
		local, _ := gittest.InitWithOrigin(t)
		gittest.WriteFile(t, filepath.Join(local, wtDir, "feature-branch"), "stale.txt", "leftover")
		wt := must(g.CheckoutWorktree(ctx, local, "feature-branch", filepath.Join(local, wtDir)))(t)
		if !gittest.Exists(filepath.Join(wt.Path, "feature.txt")) || gittest.Exists(filepath.Join(wt.Path, "stale.txt")) {
			t.Error("stale directory was not replaced")
		}
	})

	t.Run("succeeds when git metadata is stale (directory manually deleted)", func(t *testing.T) {
		g := newParallelGit(t)
		local, _ := gittest.InitWithOrigin(t)
		first := must(g.CheckoutWorktree(ctx, local, "feature-branch", filepath.Join(local, wtDir)))(t)
		_ = os.RemoveAll(first.Path)
		if wt := must(g.CheckoutWorktree(ctx, local, "feature-branch", filepath.Join(local, wtDir)))(t); !gittest.Exists(wt.Path) {
			t.Error("worktree missing")
		}
	})

	t.Run("succeeds when branch is already checked out in another worktree", func(t *testing.T) {
		g := newParallelGit(t)
		local, _ := gittest.InitWithOrigin(t)
		gittest.Run(t, local, "fetch", "-q", "origin", "feature-branch")
		gittest.Run(t, local, "worktree", "add", "-q", filepath.Join(local, "dev-worktree"), "origin/feature-branch", "-b", "feature-branch")
		wt := must(g.CheckoutWorktree(ctx, local, "feature-branch", filepath.Join(local, wtDir)))(t)
		if !gittest.Exists(filepath.Join(wt.Path, "feature.txt")) {
			t.Error("feature.txt missing")
		}
	})

	t.Run("resets to latest remote state when local branch exists", func(t *testing.T) {
		g := newParallelGit(t)
		local, _ := gittest.InitWithOrigin(t)
		gittest.Run(t, local, "fetch", "-q", "origin", "feature-branch")
		gittest.Run(t, local, "branch", "feature-branch", "origin/feature-branch")
		wt := must(g.CheckoutWorktree(ctx, local, "feature-branch", filepath.Join(local, wtDir)))(t)
		if msg := gittest.Run(t, wt.Path, "log", "--format=%s", "-1"); msg != "feature.txt" {
			t.Errorf("HEAD = %q", msg)
		}
	})
}

type mergeRepo struct {
	clone string
}

func newMergeRepo(t *testing.T) mergeRepo {
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin.git")
	clone := filepath.Join(tmp, "clone")
	gittest.Run(t, tmp, "init", "-q", "--bare", "-b", "main", origin)
	gittest.Run(t, tmp, "clone", "-q", origin, clone)
	gittest.Run(t, clone, "config", "user.email", "test@test.com")
	gittest.Run(t, clone, "config", "user.name", "Test")
	gittest.Run(t, clone, "checkout", "-q", "-b", "main")
	gittest.Commit(t, clone, "thing.ts", "one\n")
	gittest.Commit(t, clone, "other.ts", "a\n")
	gittest.Run(t, clone, "push", "-q", "origin", "main")
	gittest.Run(t, clone, "checkout", "-q", "-b", "feature")
	gittest.Commit(t, clone, "thing.ts", "feature\n")
	return mergeRepo{clone: clone}
}

func (r mergeRepo) advanceMain(t *testing.T, file, content string) {
	gittest.Run(t, r.clone, "checkout", "-q", "main")
	gittest.Commit(t, r.clone, file, content)
	gittest.Run(t, r.clone, "push", "-q", "origin", "main")
	gittest.Run(t, r.clone, "checkout", "-q", "feature")
}

func (r mergeRepo) parentCount(t *testing.T) int {
	return len(strings.Fields(gittest.Run(t, r.clone, "rev-list", "--parents", "-n", "1", "HEAD"))) - 1
}

func TestMergeBaseBranch(t *testing.T) {
	t.Run("merges the base branch and reports no conflicts when it applies cleanly", func(t *testing.T) {
		g := newParallelGit(t)
		r := newMergeRepo(t)
		r.advanceMain(t, "other.ts", "b\n")
		conflicted := must(g.MergeBaseBranch(ctx, r.clone, "main"))(t)
		if len(conflicted) != 0 || r.parentCount(t) != 2 {
			t.Errorf("conflicted %v parents %d", conflicted, r.parentCount(t))
		}
	})

	t.Run("leaves the merge in progress and lists conflicted files, which commit as a merge once resolved", func(t *testing.T) {
		g := newParallelGit(t)
		r := newMergeRepo(t)
		r.advanceMain(t, "thing.ts", "main\n")
		conflicted := must(g.MergeBaseBranch(ctx, r.clone, "main"))(t)
		if diff := cmp.Diff([]string{"thing.ts"}, conflicted); diff != "" {
			t.Fatal(diff)
		}
		if diff := cmp.Diff([]string{"thing.ts"}, FindUnresolvedConflicts(r.clone, conflicted)); diff != "" {
			t.Error(diff)
		}
		gittest.WriteFile(t, r.clone, "thing.ts", "feature and main\n")
		if got := FindUnresolvedConflicts(r.clone, conflicted); len(got) != 0 {
			t.Errorf("unresolved = %v", got)
		}
		if err := g.CommitAll(ctx, r.clone, "vteam: resolve conflicts", "Merged main."); err != nil {
			t.Fatal(err)
		}
		if r.parentCount(t) != 2 {
			t.Error("resolution did not commit as a merge")
		}
	})

	t.Run("returns the merge error when it fails without conflicts", func(t *testing.T) {
		g := newParallelGit(t)
		r := newMergeRepo(t)
		if _, err := g.MergeBaseBranch(ctx, r.clone, "no-such-branch"); err == nil {
			t.Error("expected an error")
		}
	})
}

func TestFindUnresolvedConflictsIgnoresLookalikes(t *testing.T) {
	dir := t.TempDir()
	gittest.WriteFile(t, dir, "doc.md", "Title\n=======\n<<<<<<<not a marker\n")
	if got := FindUnresolvedConflicts(dir, []string{"doc.md", "deleted.ts"}); len(got) != 0 {
		t.Errorf("got %v", got)
	}
}

func installPrePushHook(t *testing.T, repo, script string) {
	hooks := gittest.Run(t, repo, "rev-parse", "--git-path", "hooks")
	if !filepath.IsAbs(hooks) {
		hooks = filepath.Join(repo, hooks)
	}
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "pre-push"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

var leaseRejected = regexp.MustCompile(`stale info|rejected`)

func TestPush(t *testing.T) {
	t.Run("pushes a new branch", func(t *testing.T) {
		g := newParallelGit(t)
		local, origin := gittest.InitWithOrigin(t)
		wt := must(g.CreateWorktree(ctx, local, "new-task", "main", filepath.Join(local, wtDir)))(t)
		head := gittest.Commit(t, wt.Path, "change.txt", "x\n")
		if err := g.Push(ctx, wt.Path, wt.Branch, wt.RemoteSHA); err != nil {
			t.Fatal(err)
		}
		if got := gittest.Run(t, origin, "rev-parse", wt.Branch); got != head {
			t.Errorf("origin = %s, want %s", got, head)
		}
	})

	t.Run("refuses to overwrite a new branch that already exists on the remote", func(t *testing.T) {
		g := newParallelGit(t)
		g.RetryDelays = nil
		local, origin := gittest.InitWithOrigin(t)
		wt := must(g.CreateWorktree(ctx, local, "new-task", "main", filepath.Join(local, wtDir)))(t)
		gittest.Commit(t, wt.Path, "change.txt", "x\n")
		gittest.Run(t, origin, "branch", wt.Branch, "feature-branch")
		err := g.Push(ctx, wt.Path, wt.Branch, wt.RemoteSHA)
		if err == nil || !leaseRejected.MatchString(err.Error()) {
			t.Fatalf("err = %v", err)
		}
		if gittest.Run(t, origin, "rev-parse", wt.Branch) != gittest.Run(t, origin, "rev-parse", "feature-branch") {
			t.Error("remote branch was overwritten")
		}
	})

	t.Run("pushes to an existing PR branch", func(t *testing.T) {
		g := newParallelGit(t)
		local, origin := gittest.InitWithOrigin(t)
		wt := must(g.CheckoutWorktree(ctx, local, "feature-branch", filepath.Join(local, wtDir)))(t)
		head := gittest.Commit(t, wt.Path, "fix.txt", "x\n")
		if err := g.Push(ctx, wt.Path, wt.Branch, wt.RemoteSHA); err != nil {
			t.Fatal(err)
		}
		if got := gittest.Run(t, origin, "rev-parse", "feature-branch"); got != head {
			t.Errorf("origin = %s, want %s", got, head)
		}
	})

	t.Run("refuses to overwrite commits pushed to the PR branch after checkout", func(t *testing.T) {
		g := newParallelGit(t)
		g.RetryDelays = nil
		local, origin := gittest.InitWithOrigin(t)
		wt := must(g.CheckoutWorktree(ctx, local, "feature-branch", filepath.Join(local, wtDir)))(t)
		gittest.Commit(t, wt.Path, "fix.txt", "x\n")
		gittest.Run(t, origin, "checkout", "-q", "feature-branch")
		human := gittest.Commit(t, origin, "human.txt", "x\n")
		gittest.Run(t, origin, "checkout", "-q", "main")
		err := g.Push(ctx, wt.Path, wt.Branch, wt.RemoteSHA)
		if err == nil || !leaseRejected.MatchString(err.Error()) {
			t.Fatalf("err = %v", err)
		}
		if got := gittest.Run(t, origin, "rev-parse", "feature-branch"); got != human {
			t.Error("human commit was overwritten")
		}
	})

	t.Run("retries after a network error", func(t *testing.T) {
		g := newParallelGit(t)
		g.RetryDelays = []time.Duration{0}
		local, origin := gittest.InitWithOrigin(t)
		wt := must(g.CreateWorktree(ctx, local, "new-task", "main", filepath.Join(local, wtDir)))(t)
		head := gittest.Commit(t, wt.Path, "change.txt", "x\n")
		marker := filepath.Join(local, "push-failed-once")
		installPrePushHook(t, local, `[ -f "`+marker+`" ] && exit 0
touch "`+marker+`"
echo "Read from remote host: Connection reset by peer" >&2
exit 1`)
		if err := g.Push(ctx, wt.Path, wt.Branch, wt.RemoteSHA); err != nil {
			t.Fatal(err)
		}
		if got := gittest.Run(t, origin, "rev-parse", wt.Branch); got != head {
			t.Errorf("origin = %s", got)
		}
	})

	t.Run("treats a dropped connection as success when the push already landed", func(t *testing.T) {
		g := newParallelGit(t)
		g.RetryDelays = []time.Duration{0}
		local, origin := gittest.InitWithOrigin(t)
		wt := must(g.CreateWorktree(ctx, local, "new-task", "main", filepath.Join(local, wtDir)))(t)
		head := gittest.Commit(t, wt.Path, "change.txt", "x\n")
		installPrePushHook(t, local, `git push --no-verify origin "HEAD:refs/heads/`+wt.Branch+`" 2>/dev/null
echo "fatal: the remote end hung up unexpectedly" >&2
exit 1`)
		if err := g.Push(ctx, wt.Path, wt.Branch, wt.RemoteSHA); err != nil {
			t.Fatal(err)
		}
		if got := gittest.Run(t, origin, "rev-parse", wt.Branch); got != head {
			t.Errorf("origin = %s", got)
		}
	})

	t.Run("gives up after the last retry", func(t *testing.T) {
		g := newParallelGit(t)
		g.RetryDelays = []time.Duration{0, 0}
		local, _ := gittest.InitWithOrigin(t)
		wt := must(g.CreateWorktree(ctx, local, "new-task", "main", filepath.Join(local, wtDir)))(t)
		gittest.Commit(t, wt.Path, "change.txt", "x\n")
		installPrePushHook(t, local, `echo "client_loop: send disconnect: Broken pipe" >&2
exit 1`)
		if err := g.Push(ctx, wt.Path, wt.Branch, wt.RemoteSHA); err == nil || !strings.Contains(err.Error(), "Broken pipe") {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("waits the configured delays between attempts", func(t *testing.T) {
		var waited []time.Duration
		fake := &execx.Fake{Handler: func(c execx.Cmd) (string, error) {
			if c.Args[0] == "push" {
				return "", execx.Failure(c, "fatal: the remote end hung up unexpectedly")
			}
			if c.Args[0] == "ls-remote" {
				return "def\trefs/heads/b\n", nil
			}
			return "abc\n", nil
		}}
		g := &Git{Exec: fake, Log: log.Discard(), RetryDelays: []time.Duration{5 * time.Second, 15 * time.Second},
			Sleep: func(_ context.Context, d time.Duration) error { waited = append(waited, d); return nil }}
		if err := g.Push(ctx, "/wt", "b", ""); err == nil {
			t.Fatal("expected failure")
		}
		if diff := cmp.Diff([]time.Duration{5 * time.Second, 15 * time.Second}, waited); diff != "" {
			t.Error(diff)
		}
	})
}

func TestIsTransientPushError(t *testing.T) {
	t.Run("recognises network failures from git push", func(t *testing.T) {
		err := &execx.Error{Cmd: execx.Cmd{Name: "git", Args: []string{"push"}},
			Stderr: "send-pack: unexpected disconnect while reading sideband packet\nfatal: the remote end hung up unexpectedly"}
		if !IsTransientPushError(err) {
			t.Error("not transient")
		}
	})
	t.Run("does not retry lease rejections", func(t *testing.T) {
		err := &execx.Error{Cmd: execx.Cmd{Name: "git", Args: []string{"push"}},
			Stderr: " ! [rejected]        HEAD -> feature (stale info)\nerror: failed to push some refs"}
		if IsTransientPushError(err) {
			t.Error("transient")
		}
	})
	t.Run("handles nil and plain errors", func(t *testing.T) {
		if IsTransientPushError(nil) || !IsTransientPushError(errors.New("dial tcp: i/o timed out")) {
			t.Error("wrong classification")
		}
	})
}

func TestCleanupOrphaned(t *testing.T) {
	g := newParallelGit(t)
	repo := gittest.Init(t)
	busy := filepath.Join(repo, wtDir, "vteam", "busy")
	idle := filepath.Join(repo, wtDir, "vteam", "idle")
	outside := filepath.Join(t.TempDir(), "outside")
	gittest.Run(t, repo, "worktree", "add", "-q", "-b", "vteam/busy", busy)
	gittest.Run(t, repo, "worktree", "add", "-q", "-b", "vteam/idle", idle)
	gittest.Run(t, repo, "worktree", "add", "-q", "-b", "outside", outside)

	orphaned := must(g.FindOrphaned(ctx, repo, filepath.Join(repo, wtDir), []string{busy}))(t)
	if len(orphaned) != 1 || !strings.HasSuffix(orphaned[0], "vteam/idle") {
		t.Fatalf("orphaned = %v", orphaned)
	}
	cleaned := must(g.CleanupOrphaned(ctx, repo, filepath.Join(repo, wtDir), func() []string { return []string{busy} }))(t)
	if len(cleaned) != 1 || gittest.Exists(idle) || !gittest.Exists(busy) || !gittest.Exists(outside) {
		t.Errorf("cleaned = %v", cleaned)
	}
}

func registered(t *testing.T, repo, path string) bool {
	t.Helper()
	return strings.Contains(gittest.Run(t, repo, "worktree", "list", "--porcelain"), "worktree "+canonicalPath(path)+"\n")
}

func TestCleanupOrphanedRemovesDetachedWorktrees(t *testing.T) {
	g := newParallelGit(t)
	local, _ := gittest.InitWithOrigin(t)
	dir := filepath.Join(t.TempDir(), "worktrees")
	leftover := must(g.CheckoutWorktree(ctx, local, "feature-branch", filepath.Join(dir, "review-old")))(t)
	busy := must(g.CheckoutWorktree(ctx, local, "feature-branch", filepath.Join(dir, "review-live")))(t)
	outside := filepath.Join(t.TempDir(), "outside")
	sibling := dir + "-mine"
	for _, path := range []string{outside, sibling} {
		gittest.Run(t, local, "worktree", "add", "-q", "--detach", path)
	}

	want := []string{canonicalPath(leftover.Path)}
	if diff := cmp.Diff(want, must(g.FindOrphaned(ctx, local, dir, []string{busy.Path}))(t)); diff != "" {
		t.Fatal(diff)
	}
	if diff := cmp.Diff(want, must(g.CleanupOrphaned(ctx, local, dir, func() []string { return []string{busy.Path} }))(t)); diff != "" {
		t.Fatal(diff)
	}
	if gittest.Exists(leftover.Path) || registered(t, local, leftover.Path) {
		t.Error("leftover worktree still there")
	}
	for _, path := range []string{busy.Path, outside, sibling} {
		if !gittest.Exists(path) || !registered(t, local, path) {
			t.Errorf("%s was removed", path)
		}
	}
}

func TestCleanupOrphanedRemovesEmptyParents(t *testing.T) {
	g := newParallelGit(t)
	repo := gittest.Init(t)
	dir := filepath.Join(t.TempDir(), "worktrees")
	add := func(name string) string {
		path := filepath.Join(dir, name)
		gittest.Run(t, repo, "worktree", "add", "-q", "--detach", path)
		return path
	}
	add("review-old/team/feature")
	add("shared/leftover")
	busy := add("shared/busy")
	add("notes/leftover")
	note := filepath.Join(dir, "notes", "todo.txt")
	gittest.WriteFile(t, filepath.Dir(note), "todo.txt", "mine")
	clean := func(inUse ...string) {
		t.Helper()
		must(g.CleanupOrphaned(ctx, repo, dir, func() []string { return inUse }))(t)
	}

	clean(busy)
	if gittest.Exists(filepath.Join(dir, "review-old")) {
		t.Error("empty review directory left behind")
	}
	if !gittest.Exists(filepath.Join(busy, "file.txt")) || !registered(t, repo, busy) {
		t.Error("the worktree in use was removed with its sibling")
	}
	if !gittest.Exists(note) {
		t.Error("a parent holding a file was removed")
	}

	clean()
	if gittest.Exists(filepath.Join(dir, "shared")) {
		t.Error("parent left behind after its last worktree was removed")
	}
	if err := os.Remove(note); err != nil {
		t.Fatal(err)
	}
	add("last/leftover")
	if err := os.Remove(filepath.Join(dir, "notes")); err != nil {
		t.Fatal(err)
	}
	clean()
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("worktree directory = %v, %v; want it kept and empty", entries, err)
	}
}

func TestCleanupOrphanedKeepsAWorktreeTakenIntoUseMeanwhile(t *testing.T) {
	g := newParallelGit(t)
	repo := gittest.Init(t)
	dir := filepath.Join(t.TempDir(), "worktrees")
	paths := []string{filepath.Join(dir, "a"), filepath.Join(dir, "b")}
	for _, path := range paths {
		gittest.Run(t, repo, "worktree", "add", "-q", "--detach", path)
	}
	var inUse []string
	cleaned := must(g.CleanupOrphaned(ctx, repo, dir, func() []string {
		now := inUse
		inUse = paths
		return now
	}))(t)
	if len(cleaned) != 1 {
		t.Fatalf("cleaned = %v, want one", cleaned)
	}
	kept := 0
	for _, path := range paths {
		if gittest.Exists(path) {
			kept++
		}
	}
	if kept != 1 {
		t.Errorf("%d worktrees left, want the one taken into use", kept)
	}
}

func TestFindOrphanedKeepsWorktreesNestedWithOneInUse(t *testing.T) {
	g := newParallelGit(t)
	repo := gittest.Init(t)
	dir := filepath.Join(t.TempDir(), "worktrees")
	outer := filepath.Join(dir, "feature")
	inner := filepath.Join(outer, "part")
	gittest.Run(t, repo, "worktree", "add", "-q", "--detach", outer)
	gittest.Run(t, repo, "worktree", "add", "-q", "--detach", inner)
	for _, inUse := range []string{outer, inner} {
		if got := must(g.FindOrphaned(ctx, repo, dir, []string{inUse}))(t); len(got) != 0 {
			t.Errorf("with %s in use, orphaned = %v", inUse, got)
		}
	}
	if got := must(g.FindOrphaned(ctx, repo, dir, []string{""}))(t); len(got) != 2 {
		t.Errorf("an empty path kept worktrees, orphaned = %v", got)
	}
}

func TestFindOrphanedNeverListsTheMainCheckout(t *testing.T) {
	g := newParallelGit(t)
	repo := gittest.Init(t)
	gittest.Run(t, repo, "checkout", "-q", "--detach")
	if got := must(g.FindOrphaned(ctx, repo, filepath.Dir(repo), nil))(t); len(got) != 0 {
		t.Errorf("orphaned = %v", got)
	}
}

func TestFindOrphanedResolvesSymlinksOfAMissingPath(t *testing.T) {
	g := newParallelGit(t)
	repo := gittest.Init(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(link, "feature")
	gittest.Run(t, repo, "worktree", "add", "-q", "--detach", path)
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if got := must(g.FindOrphaned(ctx, repo, link, []string{path}))(t); len(got) != 0 {
		t.Errorf("orphaned = %v", got)
	}
}

type runnerFunc func(context.Context, execx.Cmd) (string, error)

func (f runnerFunc) Run(ctx context.Context, c execx.Cmd) (string, error) { return f(ctx, c) }

func isWorktreeAdd(c execx.Cmd) bool {
	return strings.HasPrefix(strings.Join(c.Args, " "), "worktree add")
}

// slowCheckout makes checkouts of the origin's branches create the returned file and then take a while.
func slowCheckout(t *testing.T, local, origin string) string {
	t.Helper()
	started := filepath.Join(t.TempDir(), "started")
	for _, branch := range []string{"feature-branch", "main"} {
		gittest.Run(t, origin, "checkout", "-q", branch)
		gittest.Commit(t, origin, ".gitattributes", "*.slow filter=slow\n")
		gittest.Commit(t, origin, "z.slow", "slow\n")
	}
	gittest.Run(t, local, "config", "filter.slow.smudge", "touch '"+started+"'; sleep 0.5; cat")
	return started
}

func TestCancelledCreationLeavesNoWorktree(t *testing.T) {
	for name, create := range map[string]func(g *Git, ctx context.Context, repo, dir string) (Session, error){
		"create": func(g *Git, ctx context.Context, repo, dir string) (Session, error) {
			return g.CreateWorktree(ctx, repo, "my-task", "main", dir)
		},
		"checkout": func(g *Git, ctx context.Context, repo, dir string) (Session, error) {
			return g.CheckoutWorktree(ctx, repo, "feature-branch", dir)
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newParallelGit(t)
			local, origin := gittest.InitWithOrigin(t)
			started := slowCheckout(t, local, origin)
			dir := filepath.Join(t.TempDir(), "worktrees")
			cctx, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() {
				for cctx.Err() == nil && !gittest.Exists(started) {
					time.Sleep(5 * time.Millisecond)
				}
				cancel()
			}()

			if _, err := create(g, cctx, local, dir); err == nil {
				t.Fatal("creation succeeded")
			}
			if !gittest.Exists(started) {
				t.Fatal("cancelled before the checkout started")
			}
			for _, path := range []string{WorktreePath(dir, "feature-branch"), WorktreePath(dir, TaskBranch("my-task"))} {
				if gittest.Exists(path) {
					t.Errorf("%s left behind", path)
				}
			}
			if list := must(g.ListWorktrees(ctx, local))(t); len(list) != 1 {
				t.Errorf("worktrees = %+v, want only the main checkout", list)
			}
			if left := gittest.Run(t, local, "branch", "--list", "vteam/*"); left != "" {
				t.Errorf("branch left behind: %s", left)
			}
		})
	}
}

func TestCheckoutWorktreeKeepsAWorktreeCreatedBeforeTheStop(t *testing.T) {
	g := newParallelGit(t)
	local, origin := gittest.InitWithOrigin(t)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	g.Exec = runnerFunc(func(ctx context.Context, c execx.Cmd) (string, error) {
		out, err := execx.OS{}.Run(ctx, c)
		if isWorktreeAdd(c) {
			cancel()
		}
		return out, err
	})
	wt := must(g.CheckoutWorktree(cctx, local, "feature-branch", filepath.Join(t.TempDir(), "worktrees")))(t)
	if !gittest.Exists(filepath.Join(wt.Path, "feature.txt")) || wt.RemoteSHA != gittest.Run(t, origin, "rev-parse", "feature-branch") {
		t.Errorf("session = %+v", wt)
	}
}

func TestRemoveWorktreeOfALockedOne(t *testing.T) {
	for name, damage := range map[string]func(path string) error{
		"intact":                  func(string) error { return nil },
		"without its .git file":   func(path string) error { return os.Remove(filepath.Join(path, ".git")) },
		"with its directory gone": os.RemoveAll,
	} {
		t.Run(name, func(t *testing.T) {
			g := newParallelGit(t)
			local, _ := gittest.InitWithOrigin(t)
			dir := filepath.Join(t.TempDir(), "worktrees")
			wt := must(g.CheckoutWorktree(ctx, local, "feature-branch", dir))(t)
			gittest.Run(t, local, "worktree", "lock", wt.Path)
			if err := damage(wt.Path); err != nil {
				t.Fatal(err)
			}
			g.RemoveWorktree(ctx, local, wt.Path)
			if gittest.Exists(wt.Path) || registered(t, local, wt.Path) {
				t.Error("worktree left behind")
			}
			must(g.CheckoutWorktree(ctx, local, "feature-branch", dir))(t)
			gittest.Run(t, local, "worktree", "lock", wt.Path)
			if err := damage(wt.Path); err != nil {
				t.Fatal(err)
			}
			must(g.CheckoutWorktree(ctx, local, "feature-branch", dir))(t)
		})
	}
}

func TestListWorktreesAndHelpers(t *testing.T) {
	g := newParallelGit(t)
	repo := gittest.Init(t)
	worktrees := must(g.ListWorktrees(ctx, repo))(t)
	if len(worktrees) != 1 || worktrees[0].Branch != "refs/heads/main" {
		t.Errorf("worktrees = %+v", worktrees)
	}
	if g.HasUncommittedChanges(ctx, repo) {
		t.Error("clean repo reported dirty")
	}
	gittest.WriteFile(t, repo, "new.txt", "x")
	if !g.HasUncommittedChanges(ctx, repo) {
		t.Error("dirty repo reported clean")
	}
	if err := g.CommitAll(ctx, repo, "subject", "body"); err != nil {
		t.Fatal(err)
	}
	if msg := gittest.Run(t, repo, "log", "-1", "--format=%B"); msg != "subject\n\nbody" {
		t.Errorf("message = %q", msg)
	}
	if g.HasUncommittedChanges(ctx, t.TempDir()) {
		t.Error("non-repo reported dirty")
	}
	g.RemoveWorktree(ctx, repo, filepath.Join(repo, "missing"))
}

func TestCreateBranch(t *testing.T) {
	g := newParallelGit(t)
	local, origin := gittest.InitWithOrigin(t)
	want := strings.TrimSpace(gittest.Run(t, origin, "rev-parse", "feature-branch"))
	sha := must(g.CreateBranch(ctx, local, "vteam-session/run-1", "feature-branch"))(t)
	if sha != want {
		t.Errorf("sha = %q, want %q", sha, want)
	}
	if got := strings.TrimSpace(gittest.Run(t, local, "rev-parse", "vteam-session/run-1")); got != want {
		t.Errorf("branch at %q", got)
	}
	if upstream, err := g.run(ctx, local, "rev-parse", "--abbrev-ref", "vteam-session/run-1@{upstream}"); err == nil {
		t.Errorf("branch tracks %q", upstream)
	}
	if _, err := g.CreateBranch(ctx, local, "vteam-session/run-1", "feature-branch"); err == nil {
		t.Error("expected an error for an existing branch")
	}
}

func TestDeleteBranch(t *testing.T) {
	g := newParallelGit(t)
	local, _ := gittest.InitWithOrigin(t)
	must(g.CreateBranch(ctx, local, "vteam/gone", "main"))(t)
	if err := g.DeleteBranch(ctx, local, "vteam/gone"); err != nil {
		t.Fatal(err)
	}
	if out := gittest.Run(t, local, "branch", "--list", "vteam/gone"); strings.TrimSpace(out) != "" {
		t.Errorf("branch still there: %q", out)
	}
}

func TestDeleteBranchAt(t *testing.T) {
	g := newParallelGit(t)
	local, _ := gittest.InitWithOrigin(t)
	start := must(g.CreateBranch(ctx, local, "vteam/fix", "main"))(t)
	if must(g.DeleteBranchAt(ctx, local, "vteam/fix", "", "0123456789"))(t) {
		t.Error("deleted a branch that is at another commit")
	}
	if !must(g.DeleteBranchAt(ctx, local, "vteam/fix", start, ""))(t) {
		t.Error("kept a branch that is at the commit")
	}
	if _, err := g.DeleteBranchAt(ctx, local, "vteam/fix", start); err == nil {
		t.Error("expected an error for a missing branch")
	}
}

func TestLeftoverBranchesMatchesOnlyVteamsOwnFormat(t *testing.T) {
	g := newParallelGit(t)
	repo := gittest.Init(t)
	want := []string{
		"vteam-session/20260101-100000-my_agent.v2",
		"vteam/20260101-100000-coder",
		"vteam/fix-20260101-100000-coder",
		"vteam/fix-the-2-things-20260101-235959-test-writer",
	}
	for _, branch := range append([]string{
		"fix-20260101-100000-coder",
		"mine/vteam/fix-20260101-100000-coder",
		"vteam-session/mine",
		"vteam-session/fix-20260101-100000-coder",
		"vteam/20260101-100000",
		"vteam/Upper-20260101-100000-coder",
		"vteam/fix-20260101-100000",
		"vteam/fix-20260101-coder",
		"vteam/fix-20269901-100000-coder",
		"vteam/fix/20260101-100000-coder",
		"vteam/foo",
	}, want...) {
		gittest.Run(t, repo, "branch", branch)
	}
	if diff := cmp.Diff(want, must(g.LeftoverBranches(ctx, repo))(t)); diff != "" {
		t.Error(diff)
	}
}
