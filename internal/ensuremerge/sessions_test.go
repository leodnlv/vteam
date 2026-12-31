package ensuremerge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/platform"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/tasks/taskstest"
	"github.com/leodnlv/vteam/internal/workmux"
)

type fakeWorkmux struct {
	workmux.Client
	list []workmux.Worktree
	// onList runs after the sweep read the sessions and before it abandons any.
	onList func()
}

func (f *fakeWorkmux) List(context.Context, string) ([]workmux.Worktree, error) {
	if f.onList != nil {
		f.onList()
	}
	return f.list, nil
}

func activeTask(ref, runID string) model.Task {
	return model.Task{Ref: ref, Title: "Task " + ref, Status: "active", Severity: "medium", CreatedAt: "2026-10-01T00:00:00Z",
		Metadata: map[string]string{"claimed-by": runID, "claimed-host": "h", "claimed-session": runID}}
}

func saveSession(t *testing.T, cwd, runID, handle string, status session.Status, task *model.Task) {
	t.Helper()
	err := session.Save(cwd, session.Session{RunID: runID, Agent: "coder", Status: status, StartedAt: runID, Handle: handle,
		WorktreePath: "/w/" + handle, Task: task})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSweepAbandonsSessionsWhoseWindowWasClosed(t *testing.T) {
	cwd := t.TempDir()
	closed, open, stolen := activeTask("A", "run-1"), activeTask("B", "run-2"), activeTask("C", "other-run")
	saveSession(t, cwd, "run-1", "closed", session.Open, &closed)
	saveSession(t, cwd, "run-2", "open", session.Open, &open)
	saveSession(t, cwd, "run-3", "gone", session.Open, &model.Task{Ref: "C"})
	saveSession(t, cwd, "run-4", "scratch", session.Open, nil)
	saveSession(t, cwd, "run-5", "submitting", session.Submitting, &model.Task{Ref: "D"})
	fake := taskstest.New(closed, open, stolen)
	wm := &fakeWorkmux{list: []workmux.Worktree{{Handle: "closed"}, {Handle: "open", IsOpen: true}, {Handle: "scratch"}}}

	var out bytes.Buffer
	res, err := Sweep(context.Background(), Deps{Cwd: cwd, State: cwd, Config: cfg, Log: log.New(&out, &out), Tasks: fake, Platform: platform.Fixed(&fakePlatform{}), Workmux: wm})
	if err != nil {
		t.Fatal(err)
	}

	var handles []string
	for _, s := range res.Abandoned {
		handles = append(handles, s.Handle)
	}
	if diff := cmp.Diff([]string{"closed", "gone", "scratch"}, handles); diff != "" {
		t.Error(diff)
	}
	updates := fake.Updates()
	if len(updates) != 1 || updates[0].Ref != "A" || updates[0].Update.Status != "todo" {
		t.Fatalf("updates = %+v", updates)
	}
	if diff := cmp.Diff(tasks.SessionClaimKeys, updates[0].Update.RemoveMetadata); diff != "" {
		t.Error(diff)
	}
	notes := fake.Notes()
	if len(notes) != 1 || !strings.Contains(notes[0].Text, "coder: abandoned") || !strings.Contains(notes[0].Text, "/w/closed") {
		t.Errorf("notes = %+v", notes)
	}
	statuses := map[string]session.Status{}
	for _, s := range session.List(cwd) {
		statuses[s.Handle] = s.Status
	}
	want := map[string]session.Status{"closed": "abandoned", "open": "open", "gone": "abandoned", "scratch": "abandoned", "submitting": "submitting"}
	if diff := cmp.Diff(want, statuses); diff != "" {
		t.Error(diff)
	}
	for _, line := range []string{"Interactive sessions", "open coder session open", "task C no longer held by it", "abandoned 3 interactive session(s)"} {
		LogSummary(log.New(&out, &out), res)
		if !strings.Contains(out.String(), line) {
			t.Errorf("missing %q in:\n%s", line, out.String())
		}
	}
}

func sweepClosedWindows(t *testing.T, state string, fake *taskstest.Fake, onList func()) (Result, string) {
	t.Helper()
	var out bytes.Buffer
	res, err := Sweep(context.Background(), Deps{Cwd: state, State: state, Config: cfg, Log: log.New(&out, &out), Tasks: fake,
		Platform: platform.Fixed(&fakePlatform{}), Workmux: &fakeWorkmux{onList: onList}})
	if err != nil {
		t.Fatal(err)
	}
	return res, out.String()
}

func loadSession(t *testing.T, state, runID string) session.Session {
	t.Helper()
	s, err := session.Load(state, runID)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSweepLeavesSessionWithRunningSubmitForTheNextSweep(t *testing.T) {
	state := t.TempDir()
	task := activeTask("A", "run-1")
	saveSession(t, state, "run-1", "closed", session.Open, &task)
	holdLock(t, session.SubmitLock(state, "run-1"), os.Getpid())
	fake := taskstest.New(task)

	res, out := sweepClosedWindows(t, state, fake, nil)

	if len(res.Abandoned) != 0 || len(fake.Updates()) != 0 || len(fake.Notes()) != 0 {
		t.Errorf("abandoned %+v, updates %+v, notes %+v", res.Abandoned, fake.Updates(), fake.Notes())
	}
	if s := loadSession(t, state, "run-1"); s.Status != session.Open {
		t.Errorf("status = %s", s.Status)
	}
	if want := "closed coder session submitting, checking again on the next sweep"; !strings.Contains(out, want) {
		t.Errorf("missing %q in:\n%s", want, out)
	}

	holdLock(t, session.SubmitLock(state, "run-1"), deadPID(t))
	res, _ = sweepClosedWindows(t, state, fake, nil)

	if len(res.Abandoned) != 1 || fake.Task("A").Status != model.StatusTodo {
		t.Errorf("abandoned %+v, task %+v", res.Abandoned, fake.Task("A"))
	}
	if s := loadSession(t, state, "run-1"); s.Status != session.Abandoned {
		t.Errorf("status = %s", s.Status)
	}
	if _, err := os.Stat(lock.Dir(session.SubmitLock(state, "run-1"))); !os.IsNotExist(err) {
		t.Errorf("submit lock left behind: %v", err)
	}
}

func TestSweepKeepsWhatASubmitSavedMeanwhile(t *testing.T) {
	created := []session.CreatedTask{{Ref: "N", Title: "New"}}
	tests := []struct {
		name          string
		saved, want   session.Status
		wantAbandoned int
		wantTask      model.TaskStatus
	}{
		{"submit finished", session.Submitting, session.Submitting, 0, model.StatusActive},
		{"submit failed", session.Open, session.Abandoned, 1, model.StatusTodo},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := t.TempDir()
			task := activeTask("A", "run-1")
			saveSession(t, state, "run-1", "closed", session.Open, &task)
			fake := taskstest.New(task)

			res, _ := sweepClosedWindows(t, state, fake, func() {
				s := loadSession(t, state, "run-1")
				s.Status, s.RemoteSHA, s.CreatedTasks = tt.saved, "pushed", created
				if err := session.Save(state, s); err != nil {
					t.Fatal(err)
				}
			})

			s := loadSession(t, state, "run-1")
			if s.Status != tt.want || s.RemoteSHA != "pushed" || !cmp.Equal(s.CreatedTasks, created) {
				t.Errorf("session = %+v", s)
			}
			if len(res.Abandoned) != tt.wantAbandoned || fake.Task("A").Status != tt.wantTask {
				t.Errorf("abandoned %+v, task %+v", res.Abandoned, fake.Task("A"))
			}
		})
	}
}

func TestSweepHoldsTheSubmitLockAndReadsTheTaskUnderIt(t *testing.T) {
	state := t.TempDir()
	first, second := activeTask("A", "run-1"), activeTask("B", "run-2")
	saveSession(t, state, "run-1", "first", session.Open, &first)
	saveSession(t, state, "run-2", "second", session.Open, &second)
	fake := taskstest.New(first, second)
	fake.FailUpdate = func(ref string, _ tasks.Update) error {
		if ref != "A" {
			return nil
		}
		if _, live := lock.ReadLive(lock.Dir(session.SubmitLock(state, "run-1"))); !live {
			t.Error("the task was released without the submit lock")
		}
		// The second session's submit puts its task in review, then dies before it saves the session.
		return fake.Update(context.Background(), "B", tasks.Update{RemoveMetadata: tasks.SessionClaimKeys})
	}

	res, _ := sweepClosedWindows(t, state, fake, nil)

	if len(res.Abandoned) != 2 || fake.Task("B").Status != model.StatusActive {
		t.Errorf("abandoned %+v, task %+v", res.Abandoned, fake.Task("B"))
	}
}

func TestSweepSkipsSessionsWithoutWorkmux(t *testing.T) {
	cwd := t.TempDir()
	saveSession(t, cwd, "run-1", "closed", session.Open, nil)
	var out bytes.Buffer
	res, err := Sweep(context.Background(), Deps{Cwd: cwd, State: cwd, Config: cfg, Log: log.New(&out, &out), Tasks: taskstest.New(), Platform: platform.Fixed(&fakePlatform{})})
	if err != nil || len(res.Abandoned) != 0 {
		t.Errorf("res %+v err %v", res, err)
	}
}

func holdLock(t *testing.T, resource string, pid int) {
	t.Helper()
	dir := lock.Dir(resource)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	info, _ := json.Marshal(lock.Info{PID: pid, Agent: "test"})
	if err := os.WriteFile(filepath.Join(dir, "info.json"), info, 0o644); err != nil {
		t.Fatal(err)
	}
}

func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func TestSweepRestartsOnlyDeadFinalizes(t *testing.T) {
	cwd := t.TempDir()
	saveSession(t, cwd, "run-1", "never-started", session.Submitting, nil)
	saveSession(t, cwd, "run-2", "killed", session.Submitting, nil)
	saveSession(t, cwd, "run-3", "slow", session.Submitting, nil)
	saveSession(t, cwd, "run-4", "done", session.Submitted, nil)
	holdLock(t, session.FinalizeLock(cwd, "run-2"), deadPID(t))
	holdLock(t, session.FinalizeLock(cwd, "run-3"), os.Getpid())

	var started []string
	var out bytes.Buffer
	d := Deps{Cwd: cwd, State: cwd, Config: cfg, Log: log.New(&out, &out), Tasks: taskstest.New(), Platform: platform.Fixed(&fakePlatform{}),
		Finalize: func(s session.Session) error {
			started = append(started, s.Handle)
			if s.Handle == "never-started" {
				return errors.New("no such binary")
			}
			return nil
		}}
	if _, err := Sweep(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"never-started", "killed"}, started); diff != "" {
		t.Error(diff)
	}
	for _, line := range []string{"no such binary", "killed coder session was not finalized", "slow coder session finalizing"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("missing %q in:\n%s", line, out.String())
		}
	}
}
