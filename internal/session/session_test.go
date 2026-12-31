package session

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/model"
)

func TestSaveLoadAndList(t *testing.T) {
	cwd := t.TempDir()
	newer := Session{RunID: "run-2", Agent: "coder", Status: Open, StartedAt: "2026-11-06T12:00:00.000Z", WorktreePath: "/w/b",
		Task: &model.Task{Ref: "APP-1"}, FollowUp: &model.PRFollowUpContext{Threads: []model.ReviewThread{{ID: "T"}}}}
	older := Session{RunID: "run-1", Agent: "improver", Status: Submitted, StartedAt: "2026-11-06T11:00:00.000Z", WorktreePath: "/w/a"}
	for _, s := range []Session{newer, older} {
		if err := Save(cwd, s); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Load(cwd, "run-2")
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(newer, got); diff != "" {
		t.Error(diff)
	}
	if list := List(cwd); len(list) != 2 || list[0].RunID != "run-1" {
		t.Errorf("list = %+v", list)
	}
	if open := ListOpen(cwd); len(open) != 1 || open[0].RunID != "run-2" {
		t.Errorf("open = %+v", open)
	}
	if diff := cmp.Diff([]string{"/w/b"}, WorktreePaths(cwd)); diff != "" {
		t.Error(diff)
	}
	if _, err := os.Stat(filepath.Join(cwd, "sessions", "run-1", "session.json")); err != nil {
		t.Errorf("session not under the state directory: %v", err)
	}
	if _, err := Load(cwd, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

func TestLoadsSessionsSavedWithoutAPushingSHA(t *testing.T) {
	state := t.TempDir()
	if err := EnsureDir(state, "run-1"); err != nil {
		t.Fatal(err)
	}
	old := `{"runId":"run-1","agent":"coder","status":"open","branch":"b","pushBranch":"b","remoteSha":"abc","startSha":"abc"}`
	if err := os.WriteFile(filepath.Join(Dir(state, "run-1"), "session.json"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(state, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	want := Session{RunID: "run-1", Agent: "coder", Status: Open, Branch: "b", PushBranch: "b", RemoteSHA: "abc", StartSHA: "abc"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Error(diff)
	}
}

func TestLoadsSessionsSavedWithTheRemovedPRReview(t *testing.T) {
	state := t.TempDir()
	if err := EnsureDir(state, "run-1"); err != nil {
		t.Fatal(err)
	}
	old := `{"runId":"run-1","agent":"fixer","status":"abandoned","branch":"b","pushBranch":"feature","startSha":"abc",
		"review":{"pr":{"number":5,"title":"T","branch":"feature","url":"u"},"comments":[{"author":"amy","body":"Rename it."}],"repoSlug":"o/r"}}`
	if err := os.WriteFile(filepath.Join(Dir(state, "run-1"), "session.json"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(state, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	want := Session{RunID: "run-1", Agent: "fixer", Status: Abandoned, Branch: "b", PushBranch: "feature", StartSHA: "abc"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Error(diff)
	}
}

func TestLoadsSessionsSavedWithCommentPositionsAndDates(t *testing.T) {
	state := t.TempDir()
	if err := EnsureDir(state, "run-1"); err != nil {
		t.Fatal(err)
	}
	threads := `[{"id":"T","path":"a.go","line":3,"comments":[{"author":"amy","body":"Rename it.","path":"a.go","line":3,"createdAt":"2026-01-01T00:00:00Z"}]}]`
	old := `{"runId":"run-1","agent":"coder","status":"open","followUp":{"threads":` + threads + `},"codeReview":{"threads":` + threads + `}}`
	if err := os.WriteFile(filepath.Join(Dir(state, "run-1"), "session.json"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(state, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	want := []model.ReviewThread{{ID: "T", Path: "a.go", Line: 3, Comments: []model.ReviewComment{{Author: "amy", Body: "Rename it."}}}}
	if diff := cmp.Diff(want, got.FollowUp.Threads); diff != "" {
		t.Error(diff)
	}
	if diff := cmp.Diff(want, got.CodeReview.Threads); diff != "" {
		t.Error(diff)
	}
}

func TestFindByDir(t *testing.T) {
	cwd, wt := t.TempDir(), t.TempDir()
	if err := Save(cwd, Session{RunID: "run-1", WorktreePath: wt}); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(wt, "pkg")
	_ = os.MkdirAll(sub, 0o755)
	for _, dir := range []string{wt, sub} {
		if s, err := FindByDir(cwd, dir); err != nil || s.RunID != "run-1" {
			t.Errorf("%s: %+v %v", dir, s, err)
		}
	}
	if _, err := FindByDir(cwd, wt+"-other"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

func TestProjectDirFindsTheMainCheckoutFromAWorktree(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	main := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	git(main, "init", "-q", "-b", "main")
	_ = os.MkdirAll(filepath.Join(main, "vteam"), 0o755)
	git(main, "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(main, "worktree", "add", "-q", "-b", "b", wt)

	got, err := ProjectDir(context.Background(), wt)
	if err != nil {
		t.Fatal(err)
	}
	if real, _ := filepath.EvalSymlinks(main); canonical(got) != real {
		t.Errorf("got %s, want %s", got, main)
	}
	if _, err := ProjectDir(context.Background(), t.TempDir()); err == nil {
		t.Error("expected an error outside a repository")
	}
}

func TestLoadAcceptsSessionsSavedBeforeProgressWasRecorded(t *testing.T) {
	state := t.TempDir()
	if err := EnsureDir(state, "run-1"); err != nil {
		t.Fatal(err)
	}
	old := `{"runId":"run-1","agent":"coder","status":"submitting","startedAt":"2026-11-06T12:00:00.000Z","handle":"h",
"worktreePath":"/w","branch":"b","pushBranch":"b","startSha":"abc","logPath":"/l","outcome":{"agent":"coder","status":"completed"},"memoryUpdate":"m"}`
	if err := os.WriteFile(path(state, "run-1"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Load(state, "run-1")
	if err != nil || s.Status != Submitting || s.Outcome == nil || s.HookDone || s.MemoryDone || len(s.CreatedTasks)+len(s.RepliedThreads) != 0 {
		t.Errorf("session = %+v, err = %v", s, err)
	}
	if Finalizing(state, "run-1") {
		t.Error("a session without a finalize lock counts as being finalized")
	}
}
