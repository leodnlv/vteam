package schedule

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/runlog"
	"github.com/leodnlv/vteam/internal/statedir"
	"golang.org/x/sys/unix"
)

// TestMain doubles as a stand-in vteam binary for the detached-spawn tests, which re-exec os.Executable.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && (os.Args[1] == "run" || os.Args[1] == "cron" || os.Args[1] == "session") {
		fakeVteam(os.Args[1:])
		return
	}
	os.Unsetenv(runlog.Env)
	os.Setenv("NO_COLOR", "1")
	os.Exit(m.Run())
}

func fakeVteam(args []string) {
	line := strings.Join(args, " ") + " sid-leader=" + strconv.FormatBool(isSessionLeader())
	if path := os.Getenv(runlog.Env); path != "" {
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		_ = os.WriteFile(path, []byte(line), 0o644)
		return
	}
	fmt.Println(line)
}

func isSessionLeader() bool {
	sid, err := unix.Getsid(0)
	return err == nil && sid == os.Getpid()
}

func waitForFile(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, _ := os.ReadFile(path)
		if strings.Contains(string(data), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s = %q, want it to contain %q", path, data, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// newProject registers a vteam project named name under root, in a fresh repository directory.
func newProject(t *testing.T, root, name string) statedir.Project {
	t.Helper()
	repo := filepath.Join(t.TempDir(), name)
	_ = os.MkdirAll(filepath.Join(repo, "vteam"), 0o755)
	_ = os.WriteFile(config.ConfigPath(repo), []byte(`{"baseBranch":"main","platform":"github","tasks":{"project":"`+name+`","maxRetries":3}}`), 0o644)
	p, _, err := statedir.OpenIn(root, repo)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSpawnRunStartsADetachedRunWithItsLogPath(t *testing.T) {
	p := newProject(t, t.TempDir(), "app")
	path, err := SpawnRun(p, "improver", RunOptions{}, time.Date(2026, 3, 7, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if path != runlog.Path(p.Dir(), "improver", time.Date(2026, 3, 7, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("log path = %s", path)
	}
	waitForFile(t, path, "run improver sid-leader=true")
}

func TestSpawnFinalizeAppendsToTheRunLog(t *testing.T) {
	cwd := t.TempDir()
	path := filepath.Join(cwd, "run.log")
	if err := SpawnFinalize(cwd, "20261106-120000-coder", path); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, path, "session finalize 20261106-120000-coder sid-leader=true")
}

func TestSpawnRunPassesItsOptions(t *testing.T) {
	p := newProject(t, t.TempDir(), "app")
	opts := RunOptions{Focus: "look at\nthe parser", Task: "APP-7KQ9", Interactive: true}
	path, err := SpawnRun(p, "improver", opts, time.Date(2026, 3, 7, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	waitForFile(t, path, "run improver --focus look at\nthe parser --task APP-7KQ9 --interactive sid-leader=true")
}

func TestStartDetachedWritesToTheSchedulerLog(t *testing.T) {
	root := t.TempDir()
	pid, err := StartDetached(root)
	if err != nil || pid <= 0 {
		t.Fatalf("pid = %d, err = %v", pid, err)
	}
	waitForFile(t, LogPath(root), "cron start sid-leader=true")

	_ = os.WriteFile(PIDPath(root), []byte(strconv.Itoa(os.Getpid())), 0o644)
	if _, err := StartDetached(root); err == nil {
		t.Error("a second scheduler should not start while one is running")
	}
}

func writeAgent(t *testing.T, cwd, name, agentJSON string) {
	t.Helper()
	dir := filepath.Join(cwd, "vteam", "agents", name)
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "AGENT.md"), []byte("prompt"), 0o644)
	if agentJSON != "" {
		_ = os.WriteFile(filepath.Join(dir, "agent.json"), []byte(agentJSON), 0o644)
	}
}

func enable(t *testing.T, p statedir.Project, name, expr string) {
	t.Helper()
	if err := Enable(p, name, expr); err != nil {
		t.Fatal(err)
	}
}

func TestFindJobs(t *testing.T) {
	t.Run("returns the enabled crons, not the agent.json defaults", func(t *testing.T) {
		root := t.TempDir()
		p := newProject(t, root, "app")
		writeAgent(t, p.Repo, "improver", `{"cron":"0 */6 * * *"}`)
		writeAgent(t, p.Repo, "coder", `{"cron":"*/5 * * * *"}`)
		if jobs := FindJobs(root); len(jobs) != 0 {
			t.Errorf("jobs before enabling = %v", jobs)
		}
		enable(t, p, "improver", "0 * * * *")
		enable(t, p, "coder", "*/5 * * * *")
		want := []Job{{p, "coder", "*/5 * * * *", []string{"run", "coder"}}, {p, "improver", "0 * * * *", []string{"run", "improver"}}}
		if diff := cmp.Diff(want, FindJobs(root)); diff != "" {
			t.Error(diff)
		}
	})
	t.Run("collects the crons of every project and skips projects whose repository is gone", func(t *testing.T) {
		root := t.TempDir()
		app, blog, gone := newProject(t, root, "app"), newProject(t, root, "blog"), newProject(t, root, "gone")
		for _, p := range []statedir.Project{app, blog, gone} {
			writeAgent(t, p.Repo, "coder", ``)
			enable(t, p, "coder", "*/5 * * * *")
		}
		_ = os.RemoveAll(gone.Repo)
		var ids []string
		for _, j := range FindJobs(root) {
			ids = append(ids, j.ID())
		}
		if diff := cmp.Diff([]string{"app/coder", "blog/coder"}, ids); diff != "" {
			t.Error(diff)
		}
	})
	t.Run("skips agents that no longer load", func(t *testing.T) {
		root := t.TempDir()
		p := newProject(t, root, "app")
		writeAgent(t, p.Repo, "good", ``)
		writeAgent(t, p.Repo, "broken", ``)
		enable(t, p, "good", "*/5 * * * *")
		enable(t, p, "broken", "*/5 * * * *")
		writeAgent(t, p.Repo, "broken", `{"bogus":1}`)
		if jobs := FindJobs(root); len(jobs) != 1 || jobs[0].Name != "good" {
			t.Errorf("jobs = %v", jobs)
		}
	})
	t.Run("runs the merge ensurer with ensure-merge", func(t *testing.T) {
		root := t.TempDir()
		p := newProject(t, root, "app")
		enable(t, p, "merge-ensurer", "*/15 * * * *")
		if diff := cmp.Diff([]Job{{p, "merge-ensurer", "*/15 * * * *", []string{"ensure-merge"}}}, FindJobs(root)); diff != "" {
			t.Error(diff)
		}
	})
}

func TestEnableAndDisable(t *testing.T) {
	p := newProject(t, t.TempDir(), "app")
	writeAgent(t, p.Repo, "coder", ``)
	if err := Enable(p, "coder", "every minute"); err == nil || !strings.Contains(err.Error(), "invalid cron expression") {
		t.Errorf("bad pattern: %v", err)
	}
	if err := Enable(p, "ghost", "* * * * *"); err == nil {
		t.Error("unknown agent enabled")
	}
	for _, expr := range []string{"0 0 31 2 *", "0 0 30 2 *", "0 0 31 4 *"} {
		if err := Enable(p, "coder", expr); err == nil || !strings.Contains(err.Error(), "never fires") {
			t.Errorf("Enable(%q) = %v", expr, err)
		}
	}
	enable(t, p, "coder", "* * * * *")
	enable(t, p, "coder", "*/5 * * * *")
	if got, _ := Enabled(p.Dir()); !cmp.Equal(map[string]string{"coder": "*/5 * * * *"}, got) {
		t.Errorf("enabled = %v", got)
	}
	if _, err := os.Stat(StatePath(p.Dir())); err != nil {
		t.Errorf("state not in the project state directory: %v", err)
	}
	if err := Disable(p, "coder"); err != nil {
		t.Fatal(err)
	}
	if err := Disable(p, "coder"); err == nil {
		t.Error("disabling twice should fail")
	}
	if got, _ := Enabled(p.Dir()); len(got) != 0 {
		t.Errorf("enabled = %v", got)
	}
}

func TestMergeKeepsEnabledCrons(t *testing.T) {
	state := t.TempDir()
	if err := writeState(state, map[string]string{"coder": "*/5 * * * *"}); err != nil {
		t.Fatal(err)
	}
	added, err := Merge(state, map[string]string{"coder": "0 * * * *", "improver": "0 0 * * *"})
	if err != nil || added != 1 {
		t.Fatalf("added = %d, err = %v", added, err)
	}
	if got, _ := Enabled(state); !cmp.Equal(map[string]string{"coder": "*/5 * * * *", "improver": "0 0 * * *"}, got) {
		t.Errorf("enabled = %v", got)
	}
}

func TestDefaultCron(t *testing.T) {
	cwd := t.TempDir()
	writeAgent(t, cwd, "coder", `{"cron":"*/5 * * * *"}`)
	writeAgent(t, cwd, "manual", ``)
	_ = os.WriteFile(config.ConfigPath(cwd), []byte(`{"baseBranch":"main","platform":"github","tasks":{"project":"p","maxRetries":3},"mergeEnsurer":{"cron":"0 * * * *"}}`), 0o644)
	for name, want := range map[string]string{"coder": "*/5 * * * *", "manual": "", "merge-ensurer": "0 * * * *", "ghost": ""} {
		if got := DefaultCron(cwd, name); got != want {
			t.Errorf("DefaultCron(%s) = %q, want %q", name, got, want)
		}
	}
	if err := SaveDefaultCron(cwd, "manual", "15 * * * *"); err != nil {
		t.Fatal(err)
	}
	if err := SaveDefaultCron(cwd, "merge-ensurer", "*/30 * * * *"); err != nil {
		t.Fatal(err)
	}
	if DefaultCron(cwd, "manual") != "15 * * * *" || DefaultCron(cwd, "merge-ensurer") != "*/30 * * * *" {
		t.Errorf("saved defaults not read back: %q %q", DefaultCron(cwd, "manual"), DefaultCron(cwd, "merge-ensurer"))
	}
}

func TestReadPID(t *testing.T) {
	root := t.TempDir()
	if ReadPID(root) != 0 {
		t.Error("pid without a pid file")
	}
	_ = os.MkdirAll(filepath.Dir(PIDPath(root)), 0o755)
	_ = os.WriteFile(PIDPath(root), []byte(strconv.Itoa(os.Getpid())), 0o644)
	if ReadPID(root) != os.Getpid() {
		t.Error("live scheduler not found")
	}
	_ = os.WriteFile(PIDPath(root), []byte("999999"), 0o644)
	if ReadPID(root) != 0 {
		t.Error("dead scheduler reported running")
	}
}

func TestRenderScheduler(t *testing.T) {
	now := time.Date(2026, 3, 7, 10, 2, 0, 0, time.Local)

	t.Run("says when no cron is enabled", func(t *testing.T) {
		root := t.TempDir()
		p := newProject(t, root, "app")
		writeAgent(t, p.Repo, "coder", `{"cron":"*/5 * * * *"}`)
		want := []string{
			log.FormatSection("Scheduler"),
			"  · not running",
			"  · no crons enabled (enable one in the vteam TUI or with 'vteam cron enable <agent>')",
		}
		if diff := cmp.Diff(want, RenderScheduler(root, &p, now)); diff != "" {
			t.Error(diff)
		}
	})

	t.Run("lists each enabled cron with its next run and the scheduler state", func(t *testing.T) {
		root := t.TempDir()
		p, other := newProject(t, root, "app"), newProject(t, root, "blog")
		writeAgent(t, p.Repo, "coder", ``)
		writeAgent(t, p.Repo, "improver", ``)
		writeAgent(t, other.Repo, "coder", ``)
		enable(t, p, "coder", "*/5 * * * *")
		enable(t, p, "improver", "0 0 * * *")
		enable(t, other, "coder", "0 * * * *")
		want := []string{
			log.FormatSection("Scheduler"),
			"  ! not running, crons paused (start it with 'vteam cron start')",
			"  • coder     */5 * * * *  next 10:05 (in 3m)",
			"  • improver  0 0 * * *    next Mar 8 00:00 (in 13h 58m)",
		}
		if diff := cmp.Diff(want, RenderScheduler(root, &p, now)); diff != "" {
			t.Error(diff)
		}
		_ = os.MkdirAll(filepath.Dir(PIDPath(root)), 0o755)
		_ = os.WriteFile(PIDPath(root), []byte(strconv.Itoa(os.Getpid())), 0o644)
		if got := RenderScheduler(root, &p, now)[1]; got != "  ✓ running (pid "+strconv.Itoa(os.Getpid())+")" {
			t.Errorf("state line = %q", got)
		}
	})

	t.Run("lists the crons of every project by ID without a project", func(t *testing.T) {
		root := t.TempDir()
		app, blog := newProject(t, root, "app"), newProject(t, root, "blog")
		writeAgent(t, app.Repo, "coder", ``)
		writeAgent(t, blog.Repo, "improver", ``)
		enable(t, app, "coder", "*/5 * * * *")
		enable(t, blog, "improver", "0 0 * * *")
		want := []string{
			log.FormatSection("Scheduler"),
			"  ! not running, crons paused (start it with 'vteam cron start')",
			"  • app/coder      */5 * * * *  next 10:05 (in 3m)",
			"  • blog/improver  0 0 * * *    next Mar 8 00:00 (in 13h 58m)",
		}
		if diff := cmp.Diff(want, RenderScheduler(root, nil, now)); diff != "" {
			t.Error(diff)
		}
	})
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// harness runs a Scheduler on a fake clock: each value sent on ticks ends one Sleep, advancing the clock past it.
type harness struct {
	root  string
	p     statedir.Project
	out   *syncBuffer
	ticks chan string
	s     *Scheduler
}

func newHarness(t *testing.T, script map[string]string) *harness {
	root := t.TempDir()
	p := newProject(t, root, "app")
	for name := range script {
		writeAgent(t, p.Repo, name, ``)
		enable(t, p, name, "* * * * *")
	}
	clock := &fakeClock{now: time.Date(2026, 3, 7, 10, 0, 30, 0, time.Local)}
	h := &harness{root: root, p: p, out: &syncBuffer{}, ticks: make(chan string)}
	h.s = &Scheduler{
		Root: root, Log: log.New(h.out, h.out), Now: clock.Now, Poll: time.Hour,
		Sleep: func(ctx context.Context, d time.Duration) error {
			select {
			case <-h.ticks:
				clock.advance(d)
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		Command: func(job Job, logPath string) (*exec.Cmd, error) {
			if job.Name == "unstartable" {
				return nil, errors.New("no binary")
			}
			out := filepath.Join(root, job.Name)
			return exec.Command("sh", "-c", `echo "$`+runlog.Env+`" > "`+out+`.env"; pwd -P > "`+out+`.pwd"; `+script[job.Name]), nil
		},
	}
	return h
}

func (h *harness) waitFor(t *testing.T, text string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(h.out.String(), text) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q in:\n%s", text, h.out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (h *harness) start(t *testing.T) (cancel func() error, done chan error) {
	ctx, stop := context.WithCancel(context.Background())
	done = make(chan error, 1)
	go func() { done <- h.s.Run(ctx) }()
	h.waitFor(t, "waiting for jobs")
	return func() error {
		stop()
		return <-done
	}, done
}

func TestSchedulerRunsJobsAndReportsTheirEnd(t *testing.T) {
	h := newHarness(t, map[string]string{"coder": "exit 0"})
	stop, _ := h.start(t)
	if ReadPID(h.root) != os.Getpid() {
		t.Error("pid file not written")
	}
	h.ticks <- "tick"
	h.waitFor(t, "coder finished in")
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	out := h.out.String()
	logDir := filepath.Join(h.p.Dir(), "logs", "coder")
	for _, want := range []string{"vteam ▸ cron start   pid", "▍ Scheduler", "▍ Activity", "• app/coder started", "log       " + statedir.Short(logDir), "scheduler stopped"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	env, _ := os.ReadFile(filepath.Join(h.root, "coder.env"))
	if !strings.HasPrefix(string(env), logDir) {
		t.Errorf("child %s = %q", runlog.Env, env)
	}
	if pwd, _ := os.ReadFile(filepath.Join(h.root, "coder.pwd")); strings.TrimSpace(string(pwd)) != h.p.Repo {
		t.Errorf("child ran in %q, want %q", pwd, h.p.Repo)
	}
	if _, err := os.Stat(PIDPath(h.root)); !os.IsNotExist(err) {
		t.Error("pid file left behind")
	}
}

func TestSchedulerSkipsATickWhileTheJobStillRuns(t *testing.T) {
	h := newHarness(t, map[string]string{"coder": "sleep 30"})
	stop, _ := h.start(t)
	h.ticks <- "tick"
	h.waitFor(t, "coder started")
	h.ticks <- "tick"
	h.waitFor(t, "coder skipped (still running)")
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"! killed app/coder", "app/coder killed by SIGTERM after"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, h.out.String())
		}
	}
}

func TestSchedulerReportsFailedJobs(t *testing.T) {
	h := newHarness(t, map[string]string{"coder": "exit 3", "unstartable": ""})
	stop, _ := h.start(t)
	h.ticks <- "tick"
	h.ticks <- "tick"
	h.waitFor(t, "coder exited 3 after")
	h.waitFor(t, "unstartable could not start: no binary")
	_ = stop()
}

func TestSchedulerReportsStoppedJobs(t *testing.T) {
	h := newHarness(t, map[string]string{"coder": "exit 143"})
	stop, _ := h.start(t)
	h.ticks <- "tick"
	h.waitFor(t, "! app/coder stopped after")
	_ = stop()
}

func TestSchedulerRefusesToRunTwice(t *testing.T) {
	h := newHarness(t, map[string]string{"coder": "exit 0"})
	_ = os.MkdirAll(filepath.Dir(PIDPath(h.root)), 0o755)
	_ = os.WriteFile(PIDPath(h.root), []byte(strconv.Itoa(os.Getpid())), 0o644)
	if err := h.s.Run(context.Background()); !errors.Is(err, log.ErrReported) {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(h.out.String(), "vteam cron is already running") {
		t.Errorf("output:\n%s", h.out.String())
	}
}

func TestSchedulerWithoutJobs(t *testing.T) {
	h := newHarness(t, nil)
	if err := h.s.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.out.String(), "No crons enabled.") {
		t.Errorf("output:\n%s", h.out.String())
	}
	if _, err := os.Stat(PIDPath(h.root)); !os.IsNotExist(err) {
		t.Error("pid file written")
	}
}

func TestSchedulerPicksUpCronChangesAndStopsWhenNoneAreLeft(t *testing.T) {
	h := newHarness(t, map[string]string{"coder": "exit 0"})
	writeAgent(t, h.p.Repo, "improver", ``)
	_, done := h.start(t)
	enable(t, h.p, "improver", "*/5 * * * *")
	enable(t, h.p, "coder", "*/2 * * * *")
	h.ticks <- "tick"
	h.waitFor(t, "improver cron enabled */5 * * * *")
	h.waitFor(t, "coder cron changed */2 * * * *")
	_ = Disable(h.p, "improver")
	_ = Disable(h.p, "coder")
	h.ticks <- "tick"
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("scheduler did not stop:\n%s", h.out.String())
	}
	for _, want := range []string{"improver cron disabled", "coder cron disabled", "no crons enabled, stopping", "scheduler stopped"} {
		if !strings.Contains(h.out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, h.out.String())
		}
	}
	if _, err := os.Stat(PIDPath(h.root)); !os.IsNotExist(err) {
		t.Error("pid file left behind")
	}
}

func TestSchedulerNeverStartsAJobWhoseCronNeverFires(t *testing.T) {
	h := newHarness(t, map[string]string{"coder": "exit 0"})
	writeAgent(t, h.p.Repo, "improver", ``)
	stop, _ := h.start(t)
	if err := writeState(h.p.Dir(), map[string]string{"coder": "* * * * *", "improver": "0 0 31 2 *"}); err != nil {
		t.Fatal(err)
	}
	h.ticks <- "tick"
	h.waitFor(t, "improver cron 0 0 31 2 * never fires, skipping")
	h.ticks <- "tick"
	h.ticks <- "tick"
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(h.out.String(), "improver started") {
		t.Errorf("never-firing job started:\n%s", h.out.String())
	}
}

func TestNextRun(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	if got := NextRun("* * * * *", now); !got.Equal(now.Truncate(time.Minute).Add(time.Minute)) {
		t.Errorf("got %v", got)
	}
	if !NextRun("bad", now).IsZero() {
		t.Error("invalid expression has a next run")
	}
}
