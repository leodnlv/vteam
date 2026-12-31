package status

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/leodnlv/vteam/internal/ansi"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/memory"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/statedir"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/tasks/taskstest"
)

func TestMain(m *testing.M) {
	os.Setenv("NO_COLOR", "1")
	os.Exit(m.Run())
}

func write(t *testing.T, path, content string) {
	t.Helper()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func agent(t *testing.T, cwd, name, agentJSON string) {
	write(t, filepath.Join(cwd, "vteam", "agents", name, "AGENT.md"), "prompt")
	write(t, filepath.Join(cwd, "vteam", "agents", name, "agent.json"), agentJSON)
}

var cfg = &config.Config{Tasks: config.Tasks{MaxRetries: 3, Project: "app", Label: "vteam"}, MergeEnsurer: config.MergeEnsurer{Label: "x"}}

func project(cwd string) statedir.Project {
	return statedir.Project{Name: "app", Key: "app", Repo: cwd, Root: filepath.Join(cwd, "state")}
}

// stateDir is the project state directory deps gives the project in cwd.
func stateDir(cwd string) string { return project(cwd).Dir() }

func deps(cwd string, fake *taskstest.Fake, now time.Time, orphans []string) Deps {
	return Deps{
		Cwd: cwd, Project: project(cwd), Config: cfg, Tasks: fake, Now: func() time.Time { return now }, Host: "box",
		IsAlive: func(pid int) bool { return pid == os.Getpid() },
		Orphans: func(context.Context, string, string, []string) ([]string, error) { return orphans, nil },
	}
}

func task(ref, title string, status model.TaskStatus, sev model.Severity, meta map[string]string) model.Task {
	return model.Task{Ref: ref, Title: title, Status: status, Severity: sev, Metadata: meta, CreatedAt: "2026-01-01T00:00:00Z"}
}

func inReview(ref, title string, sev model.Severity, prURL string) model.Task {
	t := task(ref, title, model.StatusActive, sev, map[string]string{model.MetaPRURL: prURL})
	t.Labels = []string{"vteam", tasks.ReviewLabel}
	return t
}

func TestRenderEverything(t *testing.T) {
	cwd := t.TempDir()
	now := time.Now()
	agent(t, cwd, "coder", `{"input":"task","worktree":true,"taskFilter":{"found-by":["improver"]}}`)
	agent(t, cwd, "reviewer", `{"input":"review","worktree":true,"readOnly":true}`)
	agent(t, cwd, "teamrev", `{"input":"review","worktree":true,"readOnly":true,"reviewFilter":{"authors":["amy","bob"]}}`)
	agent(t, cwd, "broken", `{"bogus":true}`)

	pid := strconv.Itoa(os.Getpid())
	lockDir := filepath.Join(runstate.LocksDir(stateDir(cwd)), "coder.lock")
	info, _ := json.Marshal(lock.Info{PID: os.Getpid(), Timestamp: now.Add(-5 * time.Minute).UnixMilli(), Agent: "coder"})
	write(t, filepath.Join(lockDir, "info.json"), string(info))
	_ = runstate.Write(stateDir(cwd), model.RunState{RunID: "20260101-000000-coder", Agent: "coder", StartedAt: model.ISOTime(now.Add(-6 * time.Minute)),
		WorktreePath: filepath.Join(cwd, ".wt", "vteam", "fix")})

	exhausted := task("APP-4", "Tried too often", "todo", "medium", map[string]string{"found-by": "improver"})
	exhausted.RetryCount = 3
	fake := taskstest.New(
		task("APP-1", "Fix the thing", "active", "high", map[string]string{"claimed-pid": pid, "claimed-host": "box"}),
		task("APP-2", "Next up", "todo", "critical", map[string]string{"found-by": "improver", "pr-url": "u2"}),
		task("APP-3", "Nobody wants me", "todo", "low", map[string]string{"found-by": "human"}),
		exhausted,
		inReview("APP-5", "Awaiting", "low", "https://github.com/o/r/pull/5"),
		task("APP-6", "Merged", "done", "low", map[string]string{"pr-url": "u6", "merged": "true"}),
		task("APP-7", "Inbox one", "inbox", "low", nil),
		task("APP-8", "Hand-set active", "active", "low", nil),
		task("APP-9", "Orphaned", "active", "low", map[string]string{"claimed-pid": "999999", "claimed-host": "box"}),
		task("APP-10", "Elsewhere", "active", "low", map[string]string{"claimed-pid": "999999", "claimed-host": "other"}),
	)

	lines, err := Render(context.Background(), deps(cwd, fake, now, []string{filepath.Join(cwd, ".wt", "vteam", "idle")}))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"vteam ▸ status   aven: app · label: vteam",
		log.FormatSection("Running"),
		"  ● coder  pid " + pid + " · 5m  APP-1 [high] Fix the thing",
		"    worktree " + filepath.Join(cwd, ".wt", "vteam", "fix"),
		log.FormatSection("Scheduler"),
		"  · not running",
		"  · no crons enabled (enable one in the vteam TUI or with 'vteam cron enable <agent>')",
		log.FormatSection("Up next"),
		"  • coder     APP-2 [critical] Next up (PR follow-up) · PRs that need changes go first",
		"  • reviewer  any open PR, once per head commit",
		"  • teamrev   open PRs by amy, bob, once per head commit",
		log.FormatSection("Awaiting merge (1)"),
		"  • APP-5 Awaiting  https://github.com/o/r/pull/5",
		log.FormatSection("Waiting on you"),
		`  ✗ agent "broken" failed to load: invalid config in broken/agent.json:` + "\n" + `      - (root): Unrecognized key: "bogus"`,
		"  ✗ APP-3 matches no agent's taskFilter and will never be picked",
		"  ✗ APP-4 hit max retries (3/3) and will not be picked",
		"  ! APP-8 is active without a vteam claim (reset it by hand if it is stuck)",
		"  ✗ APP-9 is active but its process (pid 999999) is dead (run 'vteam clean')",
		"  ! 1 worktree(s) with no running agent (run 'vteam clean')\n    " + filepath.Join(cwd, ".wt", "vteam", "idle"),
		"  ! triage  " + log.PadEnd(log.FormatAge(now.Sub(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))), 9) + "APP-7 [low] Inbox one  by hand",
	}
	if diff := cmp.Diff(want, lines); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

func TestRenderListsTasksWhosePRCouldNotBeCreated(t *testing.T) {
	cwd := t.TempDir()
	now := time.Now()
	parked := task("APP-1", "Parked", "backlog", "high", map[string]string{"branch": "vteam/parked-1"})
	parked.Notes = []model.TaskNote{
		{Body: "coder: completed\n\nFixed.\n\n" + tasks.PRFailedParagraph("vteam/parked-1", "HTTP 502"), CreatedAt: model.ISOTime(now.Add(-50 * time.Hour))},
		{Body: "opened the PR by hand", CreatedAt: model.ISOTime(now.Add(-time.Hour))},
	}
	fake := taskstest.New(
		parked,
		task("APP-2", "PR closed", "backlog", "high", map[string]string{"branch": "vteam/closed-1", "pr-url": "u", "completed": "2026-01-01T00:00:00Z"}),
		task("APP-3", "Later", "backlog", "high", nil),
	)
	d := deps(cwd, fake, now, nil)
	render := func() string {
		t.Helper()
		lines, err := Render(context.Background(), d)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}
	got := render()
	want := "  ✗ APP-1 is pushed to vteam/parked-1 but creating its PR failed\n" +
		"    (open the PR, then run 'aven edit APP-1 --status active --metadata pr-url=<url>')"
	if !strings.Contains(got, want) || strings.Contains(got, "APP-2") || strings.Contains(got, "APP-3") {
		t.Errorf("output:\n%s", got)
	}
	loaded := load(context.Background(), Project{Name: "app", Deps: d}, now, 0)
	if loaded.Err != nil {
		t.Fatal(loaded.Err)
	}
	if _, summary := loaded.summary(); !strings.Contains(summary, "1 problems") {
		t.Errorf("summary = %q", summary)
	}

	if err := fake.Update(context.Background(), "APP-1", tasks.Update{Status: model.StatusActive, Metadata: map[string]string{"pr-url": "https://github.com/o/r/pull/9"}}); err != nil {
		t.Fatal(err)
	}
	got = render()
	if strings.Contains(got, "creating its PR failed") || !strings.Contains(got, "• APP-1 Parked  https://github.com/o/r/pull/9") {
		t.Errorf("after following the hint:\n%s", got)
	}
	if want := "  ! review  " + log.PadEnd("2d 2h", 9) + "APP-1 [high] Parked"; !strings.Contains(got, want) {
		t.Errorf("missing %q in:\n%s", want, got)
	}
}

func TestRenderQuietProject(t *testing.T) {
	cwd := t.TempDir()
	agent(t, cwd, "improver", `{"output":"task"}`)
	lines, err := Render(context.Background(), deps(cwd, taskstest.New(), time.Now(), nil))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "· nothing running") {
		t.Errorf("output:\n%s", joined)
	}
	for _, absent := range []string{"Up next", "Awaiting merge", "Waiting on you"} {
		if strings.Contains(joined, absent) {
			t.Errorf("unexpected %q in:\n%s", absent, joined)
		}
	}
}

func TestRenderNothingReady(t *testing.T) {
	cwd := t.TempDir()
	agent(t, cwd, "coder", `{"input":"task"}`)
	lines, _ := Render(context.Background(), deps(cwd, taskstest.New(), time.Now(), nil))
	if !strings.Contains(strings.Join(lines, "\n"), "  • coder  nothing ready") {
		t.Errorf("output:\n%s", strings.Join(lines, "\n"))
	}
}

func TestRenderIgnoresOrphanLookupErrors(t *testing.T) {
	cwd := t.TempDir()
	d := deps(cwd, taskstest.New(), time.Now(), nil)
	d.Orphans = func(context.Context, string, string, []string) ([]string, error) {
		return nil, errors.New("not a git repo")
	}
	if _, err := Render(context.Background(), d); err != nil {
		t.Fatal(err)
	}
}

func TestRenderLooksForOrphansOnlyInTheStateDirectory(t *testing.T) {
	cwd := t.TempDir()
	write(t, config.ConfigPath(cwd), `{"worktreeDir":".wt"}`)
	for _, dir := range []string{".wt", ".vteam-worktrees"} {
		if err := os.MkdirAll(filepath.Join(cwd, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	d := deps(cwd, taskstest.New(), time.Now(), nil)
	var searched []string
	d.Orphans = func(_ context.Context, _, dir string, _ []string) ([]string, error) {
		searched = append(searched, dir)
		return nil, nil
	}
	if _, err := Render(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{statedir.WorktreesDir(stateDir(cwd))}, searched); diff != "" {
		t.Error(diff)
	}
}

type failingTasks struct{ *taskstest.Fake }

func (failingTasks) ListReady(context.Context) ([]model.Task, error) {
	return nil, errors.New("aven down")
}

func TestRenderFailsWhenTasksCannotBeRead(t *testing.T) {
	d := deps(t.TempDir(), taskstest.New(), time.Now(), nil)
	d.Tasks = failingTasks{taskstest.New()}
	if _, err := Render(context.Background(), d); err == nil || !strings.Contains(err.Error(), "aven down") {
		t.Errorf("err = %v", err)
	}
}

func TestRenderSessions(t *testing.T) {
	cwd := t.TempDir()
	render := func(now time.Time) []string {
		p := LoadedProject{Sessions: loadSessions(stateDir(cwd))}
		return report{projects: []taggedProject{{LoadedProject: p}}, now: now}.renderSessions()
	}
	if lines := render(time.Now()); lines != nil {
		t.Errorf("lines = %v", lines)
	}
	kept := t.TempDir()
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	save := func(runID, handle string, status session.Status, path string) {
		err := session.Save(stateDir(cwd), session.Session{RunID: runID, Agent: "coder", Status: status, Handle: handle, WorktreePath: path,
			StartedAt: "2026-11-06T11:00:00.000Z", Task: &model.Task{Ref: "APP-1", Title: "Fix it", Severity: "high"}})
		if err != nil {
			t.Fatal(err)
		}
	}
	save("run-1", "open-one", session.Open, "/w/open-one")
	save("run-2", "left", session.Abandoned, kept)
	save("run-3", "cleaned", session.Abandoned, filepath.Join(cwd, "gone"))
	save("run-4", "done", session.Submitted, "/w/done")

	text := ansi.Strip(strings.Join(render(now), "\n"))
	for _, want := range []string{"Interactive sessions", "coder  open-one · 1h", "APP-1 [high] Fix it", "left · abandoned", "workmux remove left"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	for _, unwanted := range []string{"cleaned", "/w/done"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("unexpected %q in:\n%s", unwanted, text)
		}
	}
}

func TestRenderWarnsAboutLargeMemoryFacts(t *testing.T) {
	cwd := t.TempDir()
	for _, name := range []string{"improver", "coder"} {
		agent(t, cwd, name, `{}`)
		write(t, filepath.Join(cwd, "vteam", "agents", name, "MEMORY.md"), "curate")
	}
	write(t, memory.FactsPath(stateDir(cwd), "improver"), strings.Repeat("- fact\n\n", memory.FactsWarnLines+1))
	write(t, memory.FactsPath(stateDir(cwd), "coder"), strings.Repeat("- fact\n", memory.FactsWarnLines))
	lines, err := Render(context.Background(), deps(cwd, taskstest.New(), time.Now(), nil))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(lines, "\n")
	want := fmt.Sprintf("  ! improver has %d memory facts (prune %s)", memory.FactsWarnLines+1, memory.FactsPath(stateDir(cwd), "improver"))
	if !strings.Contains(joined, want) || strings.Contains(joined, "coder has") {
		t.Errorf("output:\n%s", joined)
	}
}

func TestLoadOverviewMergesProjectsIntoOneSetOfSections(t *testing.T) {
	app, blog := t.TempDir(), t.TempDir()
	agent(t, app, "coder", `{"input":"task"}`)
	agent(t, blog, "coder", `{"input":"task"}`)
	now := time.Now()
	appTasks := taskstest.New(
		task("APP-1", "Old finding", "inbox", "low", nil),
		inReview("APP-2", "In review", "low", "https://github.com/o/app/pull/2"),
	)
	blogInbox := task("BLOG-1", "Older finding", "inbox", "high", nil)
	blogInbox.CreatedAt = "2025-12-01T00:00:00Z"
	appDeps, blogDeps := deps(app, appTasks, now, nil), deps(blog, taskstest.New(blogInbox), now, nil)
	blogDeps.Project.Name, blogDeps.Project.Key = "blog", "blog"
	blogDeps.Project.Root = appDeps.Project.Root
	projects := []Project{{Name: "app", Deps: appDeps}, {Name: "blog", Deps: blogDeps}, {Name: "broken", Err: errors.New("invalid vteam.config.json")}}

	lines := LoadOverview(context.Background(), appDeps.Project.Root, projects, now, 0).Lines()
	out := ansi.Strip(strings.Join(lines, "\n"))
	for _, want := range []string{
		"vteam ▸ status   3 projects",
		"  • app     coder  nothing ready\n  • blog    coder  nothing ready",
		"  • app     APP-2 In review  https://github.com/o/app/pull/2",
		"  ✗ broken  invalid vteam.config.json",
		"blog    triage  ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, section := range []string{"Projects (3)", "Running", "Scheduler", "Up next", "Awaiting merge (1)", "Waiting on you"} {
		if n := strings.Count(out, "▍ "+section); n != 1 {
			t.Errorf("%d %q sections, want 1:\n%s", n, section, out)
		}
	}
	if strings.Index(out, "BLOG-1") > strings.Index(out, "APP-1") {
		t.Errorf("want waiting tasks merged oldest first:\n%s", out)
	}
	if strings.Contains(out, "Projects · last") {
		t.Errorf("want no pipeline without a window:\n%s", out)
	}
}

func TestLoadOverviewRendersEachProjectsOwnSections(t *testing.T) {
	app, blog := t.TempDir(), t.TempDir()
	agent(t, app, "coder", `{"input":"task"}`)
	agent(t, blog, "coder", `{"input":"task"}`)
	now := time.Now()
	appTasks := taskstest.New(inReview("APP-2", "In review", "low", "https://github.com/o/app/pull/2"))
	appDeps, blogDeps := deps(app, appTasks, now, nil), deps(blog, taskstest.New(), now, nil)
	blogDeps.Project.Name, blogDeps.Project.Key = "blog", "blog"
	blogDeps.Project.Root = appDeps.Project.Root
	projects := []Project{{Name: "app", Deps: appDeps}, {Name: "blog", Deps: blogDeps}, {Name: "broken", Err: errors.New("invalid vteam.config.json")}}

	o := LoadOverview(context.Background(), appDeps.Project.Root, projects, now, 0)
	sections := map[string]string{}
	for _, p := range o.Projects {
		sections[p.Name] = ansi.Strip(strings.Join(o.Sections(p.Name), "\n"))
	}
	if s := sections["app"]; !strings.Contains(s, "Awaiting merge (1)") || !strings.Contains(s, "  • app     APP-2 In review") || !strings.Contains(s, "  • app     coder  nothing ready") {
		t.Errorf("app's sections should be its own, rows tagged:\n%s", s)
	}
	if s := sections["blog"]; strings.Contains(s, "APP-2") || strings.Contains(s, "Awaiting merge") || strings.Contains(s, "broken") {
		t.Errorf("blog's sections should leave out the other projects:\n%s", s)
	}
	if s := sections["broken"]; !strings.Contains(s, "  ✗ broken  invalid vteam.config.json") || strings.Contains(s, "APP-2") {
		t.Errorf("broken's sections:\n%s", s)
	}
}

func TestLoadOverviewOmitsTheTagForOneProject(t *testing.T) {
	cwd := t.TempDir()
	agent(t, cwd, "coder", `{"input":"task"}`)
	d := deps(cwd, taskstest.New(), time.Now(), nil)
	out := ansi.Strip(strings.Join(LoadOverview(context.Background(), d.Project.Root, []Project{{Name: "app", Deps: d}}, time.Now(), 0).Lines(), "\n"))
	if !strings.Contains(out, "  • coder  nothing ready") {
		t.Errorf("output:\n%s", out)
	}
}

func TestLoadOverviewShowsWhyAProjectFailedToLoad(t *testing.T) {
	d := deps(t.TempDir(), taskstest.New(), time.Now(), nil)
	d.Tasks = failingTasks{taskstest.New()}
	out := ansi.Strip(strings.Join(LoadOverview(context.Background(), d.Project.Root, []Project{{Name: "app", Deps: d}}, time.Now(), 0).Lines(), "\n"))
	if !strings.Contains(out, "  ✗ app: aven down") {
		t.Errorf("output:\n%s", out)
	}
}

func TestLoadOverviewListsEveryProjectFirst(t *testing.T) {
	app, blog := t.TempDir(), t.TempDir()
	agent(t, app, "coder", `{"input":"task"}`)
	agent(t, blog, "coder", `{"input":"task"}`)
	now := time.Now()
	stuck := task("APP-3", "Tried too often", "todo", "low", nil)
	stuck.RetryCount = 3
	appTasks := taskstest.New(
		task("APP-1", "Finding", "inbox", "low", nil),
		inReview("APP-2", "In review", "low", "u2"),
		stuck,
	)
	appDeps, blogDeps := deps(app, appTasks, now, nil), deps(blog, taskstest.New(), now, nil)
	blogDeps.Project.Name, blogDeps.Project.Key = "blog", "blog"
	blogDeps.Project.Root = appDeps.Project.Root
	projects := []Project{
		{Name: "app", Repo: "/src/app", Deps: appDeps},
		{Name: "blog", Repo: "/src/blog", Deps: blogDeps},
		{Name: "broken", Repo: "/src/broken-repo", Err: errors.New("invalid vteam.config.json")},
	}

	lines := LoadOverview(context.Background(), appDeps.Project.Root, projects, now, 0).Lines()
	want := []string{
		"vteam ▸ status   3 projects",
		log.FormatSection("Projects (3)"),
		"  ! ▌app     /src/app          ████████▒▒▒▒▒▒▒▒████████  1 problems · 1 to triage · 1 PRs open",
		"  • ▌blog    /src/blog         ░░░░░░░░░░░░░░░░░░░░░░░░  idle",
		"  ✗ ▌broken  /src/broken-repo  failed to load",
		log.FormatSection("Running"),
	}
	if diff := cmp.Diff(want, lines[:len(want)]); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

func TestRenderListsAgentsWhoseLastRunsAllFailed(t *testing.T) {
	cwd := t.TempDir()
	now := time.Now()
	for _, name := range []string{"coder", "improver", "reviewer"} {
		agent(t, cwd, name, `{}`)
	}
	record := func(name string, i int, status model.RunStatus, message string) {
		t.Helper()
		started := now.Add(time.Duration(i-10) * time.Hour)
		if err := runstate.Write(stateDir(cwd), model.RunState{RunID: started.Format("20060102-150405") + "-" + name, Agent: name, Status: status,
			StartedAt: model.ISOTime(started), Error: message}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range failedRunsThreshold {
		record("improver", i, model.RunFailed, fmt.Sprintf("claude exited with code 1:\n  attempt %d", i+1))
		record("coder", i, model.RunFailed, "offline")
	}
	record("coder", failedRunsThreshold, model.RunCompleted, "")
	record("reviewer", 0, model.RunFailed, "offline")

	lines, err := Render(context.Background(), deps(cwd, taskstest.New(), now, nil))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(lines, "\n")
	want := "  ✗ improver failed its last 3 runs, latest 8h 0m ago\n    error claude exited with code 1: attempt 3"
	if !strings.Contains(joined, want) || strings.Contains(joined, "coder failed") || strings.Contains(joined, "reviewer failed") {
		t.Errorf("output:\n%s", joined)
	}
}

func TestRunsFollowingUpOnPRs(t *testing.T) {
	cwd := t.TempDir()
	now := time.Now()
	agent(t, cwd, "coder", `{"input":"task","worktree":true}`)
	agent(t, cwd, "fixer", `{"input":"task","worktree":true}`)
	live := func(name string, pid int, taskRef string, pr model.ReviewablePR) {
		info, _ := json.Marshal(lock.Info{PID: pid, Timestamp: now.Add(-5 * time.Minute).UnixMilli(), Agent: name})
		write(t, filepath.Join(runstate.LocksDir(stateDir(cwd)), name+".lock", "info.json"), string(info))
		if err := runstate.Write(stateDir(cwd), model.RunState{RunID: "20260101-000000-" + name, Agent: name, TaskRef: taskRef, FollowUp: &pr,
			StartedAt: model.ISOTime(now.Add(-6 * time.Minute))}); err != nil {
			t.Fatal(err)
		}
	}
	live("coder", os.Getpid(), "APP-1", model.ReviewablePR{Number: 5, Title: "Fix it"})
	live("fixer", os.Getppid(), "", model.ReviewablePR{Number: 6, Title: "By hand"})
	fake := taskstest.New(inReview("APP-1", "Fix it", "low", "https://x/pull/5"), inReview("APP-2", "Session", "low", "https://x/pull/7"), inReview("APP-3", "Waiting", "low", "https://x/pull/8"))
	sessionTask := fake.Task("APP-2")
	for _, s := range []session.Session{
		{RunID: "s1", Agent: "coder", Status: session.Open, Handle: "h1", PickedPR: true, Task: &sessionTask, FollowUp: &model.PRFollowUpContext{}, StartedAt: model.ISOTime(now)},
		{RunID: "s2", Agent: "coder", Status: session.Open, Handle: "h2", PickedPR: true, StartedAt: model.ISOTime(now),
			FollowUp: &model.PRFollowUpContext{PR: model.PullRequestInfo{ReviewablePR: model.ReviewablePR{Number: 9, Title: "In a session"}}}},
	} {
		if err := session.Save(stateDir(cwd), s); err != nil {
			t.Fatal(err)
		}
	}

	d := deps(cwd, fake, now, nil)
	o := LoadOverview(context.Background(), d.Project.Root, []Project{{Name: "app", Deps: d}}, now, 0)
	out := strings.Join(o.Lines(), "\n")
	for _, want := range []string{"5m  APP-1 [low] Fix it", "5m  PR #6 By hand", "PR #9 In a session", "Awaiting merge (1)", "APP-3 Waiting"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for ref, want := range map[string]BoardTask{
		"APP-1": {Stage: StageWorking},
		"APP-2": {Stage: StageWorking, ClaimedBy: "coder", Interactive: true},
		"APP-3": {Stage: StageNeedsYou, Need: NeedReview},
	} {
		i := slices.IndexFunc(o.Board.Tasks, func(bt BoardTask) bool { return bt.Ref == ref })
		got := o.Board.Tasks[i]
		if got.Stage != want.Stage || got.Need != want.Need || got.Interactive != want.Interactive || (want.ClaimedBy != "" && got.ClaimedBy != want.ClaimedBy) {
			t.Errorf("%s = %+v", ref, got)
		}
	}
	if fake.Task("APP-1").Metadata[model.MetaClaimedBy] != "" {
		t.Error("the claim must only be shown, not stored")
	}
}
