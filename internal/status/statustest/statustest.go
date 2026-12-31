// Package statustest builds registered projects that show every kind of row of the status sections, so the tests of
// vteam status and of the TUI's Overview pin the same data.
package statustest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/memory"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/schedule"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/statedir"
	"github.com/leodnlv/vteam/internal/status"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/tasks/taskstest"
)

// Now is the time everything in the fixture is relative to.
var Now = time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

// Root is the state root, relative to the directory New changes to.
const Root = "state"

const (
	host = "box"
	// livePID is a process that always runs, so the output does not depend on the test's own pid.
	livePID = 1
	deadPID = 999999
)

// ForceColors makes the output the same on every machine: true color, no terminal width, and a fixed home.
func ForceColors(t *testing.T) {
	t.Helper()
	for name, value := range map[string]string{"NO_COLOR": "", "FORCE_COLOR": "1", "COLORTERM": "truecolor", "TERM": "xterm-256color", "HOME": "/home/me"} {
		t.Setenv(name, value)
	}
	width := log.TerminalWidth
	log.TerminalWidth = func() int { return 0 }
	t.Cleanup(func() { log.TerminalWidth = width })
}

// New changes to a temp directory and writes the projects there: app (a row of every kind), blog, broken (its config
// does not load), down (its tasks cannot be read), and quiet (nothing to show).
func New(t *testing.T) []status.Project {
	t.Helper()
	t.Chdir(t.TempDir())
	write(t, filepath.Join(schedule.Dir(Root), "cron.pid"), fmt.Sprint(livePID))
	write(t, filepath.Join(Root, "projects.json"), `{"projects":{"app":{"name":"app","repo":"src/app"},"blog":{"name":"blog","repo":"src/blog"}}}`)
	return []status.Project{
		app(t),
		blog(t),
		{Name: "broken", Repo: "/home/me/src/broken", Err: errors.New("invalid vteam.config.json:\n  - tasks.project: Required")},
		{Name: "down", Repo: "/srv/down", Deps: deps("down", unreadable{taskstest.New()}, nil)},
		{Name: "quiet", Repo: "/srv/quiet", Deps: deps("quiet", taskstest.New(), nil)},
	}
}

type unreadable struct{ *taskstest.Fake }

func (unreadable) ListReady(context.Context) ([]model.Task, error) {
	return nil, errors.New("aven: database is locked")
}

func app(t *testing.T) status.Project {
	const repo, state = "src/app", Root + "/projects/app"

	write(t, repo+"/vteam/vteam.config.json", `{"tasks":{"project":"app"}}`)
	agent(t, repo, "coder", `{"input":"task","worktree":true,"autoPR":true,"taskFilter":{"found-by":["improver"]}}`)
	agent(t, repo, "improver", `{"output":"task"}`)
	agent(t, repo, "reviewer", `{"input":"review","worktree":true,"readOnly":true,"reviewFilter":{"authors":["amy","bob"]}}`)
	agent(t, repo, "test-writer", `{"worktree":true,"autoPR":true}`)
	agent(t, repo, "bogus", `{"bogus":true}`)
	write(t, repo+"/vteam/agents/improver/MEMORY.md", "curate")
	write(t, memory.FactsPath(state, "improver"), strings.Repeat("- fact\n", memory.FactsWarnLines+3))
	write(t, schedule.StatePath(state), `{"jobs":{"improver":{"cron":"0 */6 * * *"},"reviewer":{"cron":"*/30 * * * *"},"merge-ensurer":{"cron":"5 0 * * *"}}}`)

	info, err := json.Marshal(lock.Info{PID: livePID, Timestamp: Now.Add(-5 * time.Minute).UnixMilli(), Agent: "coder"})
	must(t, err)
	write(t, filepath.Join(runstate.LocksDir(state), "coder.lock", "info.json"), string(info))
	run(t, state, model.RunState{Agent: "coder", Status: model.RunClaudeRunning, StartedAt: ago(6 * time.Minute), TaskRef: "APP-1", WorktreePath: "/home/me/wt/fix"})
	run(t, state, model.RunState{Agent: "coder", Status: model.RunCompleted, StartedAt: ago(20 * time.Hour), TaskRef: "APP-5"})
	run(t, state, model.RunState{Agent: "coder", Status: model.RunCompleted, StartedAt: ago(50 * time.Hour), TaskRef: "APP-5"})
	run(t, state, model.RunState{Agent: "coder", Status: model.RunCompleted, StartedAt: ago(20 * 24 * time.Hour), TaskRef: "APP-6"})
	for i := range 3 {
		run(t, state, model.RunState{Agent: "improver", Status: model.RunFailed, StartedAt: ago(time.Duration(3+i) * time.Hour), Error: "claude exited with code 1:\n  overloaded"})
	}

	must(t, os.MkdirAll("wt/left", 0o755))
	saveSession(t, state, session.Session{RunID: "run-open", Agent: "coder", Status: session.Open, Handle: "fix-by-hand", WorktreePath: "/home/me/wt/hand", StartedAt: ago(time.Hour),
		Task: &model.Task{Ref: "APP-10", Title: "Fix by hand", Severity: model.SeverityHigh}})
	saveSession(t, state, session.Session{RunID: "run-left", Agent: "improver", Status: session.Abandoned, Handle: "left", WorktreePath: "wt/left", StartedAt: ago(26 * time.Hour)})
	saveSession(t, state, session.Session{RunID: "run-gone", Agent: "improver", Status: session.Abandoned, Handle: "gone", WorktreePath: "wt/gone", StartedAt: ago(27 * time.Hour)})
	saveSession(t, state, session.Session{RunID: "run-done", Agent: "coder", Status: session.Submitted, Handle: "done", WorktreePath: "wt/done", StartedAt: ago(3 * time.Hour)})

	retried := task("APP-3", "Second try", model.StatusTodo, model.SeverityMedium, 8*24*time.Hour, "improver", nil)
	retried.RetryCount = 1
	exhausted := task("APP-4", "Tried too often", model.StatusTodo, model.SeverityMedium, 9*24*time.Hour, "improver", nil)
	exhausted.RetryCount = 3
	reopened := task("APP-5", "Reopened for changes", model.StatusActive, model.SeverityLow, 3*24*time.Hour, "improver", map[string]string{model.MetaPRURL: "https://github.com/o/app/pull/5"})
	reopened.Notes = []model.TaskNote{
		{Body: "coder: completed\n\nFixed.\n\n" + tasks.PRParagraph("https://github.com/o/app/pull/5"), CreatedAt: ago(49 * time.Hour)},
		{Body: "merge-ensurer: reopened\n\nChanges requested.", CreatedAt: ago(21 * time.Hour)},
	}
	merged := task("APP-6", "Shipped", model.StatusDone, model.SeverityLow, 21*24*time.Hour, "improver", map[string]string{model.MetaPRURL: "u6", model.MetaMerged: "true", model.MetaCompleted: ago(5 * time.Hour)})
	closed := task("APP-7", "Turned down", model.StatusCanceled, model.SeverityLow, 4*24*time.Hour, "test-writer", map[string]string{model.MetaPRURL: "u7"})
	closed.Notes = []model.TaskNote{{Body: "merge-ensurer: canceled\n\nThe PR was closed.", CreatedAt: ago(30 * time.Hour)}}
	parked := task("APP-8", "Parked", model.StatusBacklog, model.SeverityHigh, 2*24*time.Hour, "improver", map[string]string{model.MetaBranch: "vteam/parked-1"})
	all := []model.Task{
		task("APP-1", "Fix the thing", model.StatusActive, model.SeverityHigh, 2*time.Hour, "improver", tasks.ClaimMetadata("run-1", livePID, host)),
		task("APP-2", "Next up", model.StatusTodo, model.SeverityCritical, 7*time.Hour, "improver", map[string]string{model.MetaPRURL: "https://github.com/o/app/pull/2"}),
		retried, exhausted, reopened, merged, closed, parked,
		task("APP-9", "Nobody wants me", model.StatusTodo, model.SeverityLow, 6*time.Hour, "", nil),
		task("APP-10", "Fix by hand", model.StatusActive, model.SeverityHigh, 5*time.Hour, "improver", tasks.SessionClaimMetadata("run-open", host)),
		task("APP-11", "Dead claim", model.StatusActive, model.SeverityLow, 4*time.Hour, "improver", tasks.ClaimMetadata("run-2", deadPID, host)),
		task("APP-12", "Set by hand", model.StatusActive, model.SeverityLow, 3*time.Hour, "", nil),
		task("APP-13", "Done without a PR", model.StatusDone, model.SeverityLow, 26*time.Hour, "", nil),
		task("APP-14", "Not worth it", model.StatusCanceled, model.SeverityLow, 5*24*time.Hour, "improver", nil),
	}
	for i := range 6 {
		all = append(all, task(fmt.Sprintf("APP-%d", 20+i), fmt.Sprintf("Finding %d", i+1), model.StatusInbox, model.SeverityMedium, time.Duration(i*9+1)*time.Hour, "improver", nil))
	}
	return status.Project{Name: "app", Repo: "/home/me/src/app", Deps: deps("app", taskstest.New(all...), []string{"/home/me/wt/idle", "/srv/wt/idle"})}
}

func blog(t *testing.T) status.Project {
	const repo, state = "src/blog", Root + "/projects/blog"
	write(t, repo+"/vteam/vteam.config.json", `{"tasks":{"project":"blog"}}`)
	agent(t, repo, "coder", `{"input":"task"}`)
	write(t, schedule.StatePath(state), `{"jobs":{"coder":{"cron":"15 * * * *"}}}`)
	run(t, state, model.RunState{Agent: "coder", Status: model.RunCompleted, StartedAt: ago(2 * time.Hour), TaskRef: "BLOG-1"})
	saveSession(t, state, session.Session{RunID: "run-blog", Agent: "coder", Status: session.Submitting, Handle: "blog-fix", WorktreePath: "/srv/wt/blog", StartedAt: ago(10 * time.Minute)})
	var all []model.Task
	for i := range 5 {
		all = append(all, task(fmt.Sprintf("BLOG-%d", i+1), fmt.Sprintf("Blog finding %d", i+1), model.StatusInbox, model.SeverityLow, time.Duration(i*20+2)*time.Hour, "", nil))
	}
	all = append(all,
		task("BLOG-6", "Waiting for review", model.StatusActive, model.SeverityMedium, 60*time.Hour, "improver", map[string]string{model.MetaPRURL: "https://github.com/o/blog/pull/6", model.MetaCompleted: ago(40 * time.Hour)}),
		task("BLOG-7", "Write a post", model.StatusTodo, model.SeverityLow, 30*time.Hour, "", nil),
	)
	return status.Project{Name: "blog", Repo: "/srv/blog", Deps: deps("blog", taskstest.New(all...), nil)}
}

func deps(name string, manager tasks.Manager, orphans []string) status.Deps {
	repo := filepath.Join("src", name)
	return status.Deps{
		Cwd: repo, Project: statedir.Project{Name: name, Key: name, Repo: repo, Root: Root}, Tasks: manager,
		Config: &config.Config{Tasks: config.Tasks{MaxRetries: 3, Project: name, Label: "vteam"}},
		Now:    func() time.Time { return Now }, Host: host,
		IsAlive: func(pid int) bool { return pid == livePID },
		Orphans: func(context.Context, string, string, []string) ([]string, error) { return orphans, nil },
	}
}

func ago(d time.Duration) string { return model.ISOTime(Now.Add(-d)) }

func task(ref, title string, st model.TaskStatus, sev model.Severity, age time.Duration, foundBy string, meta map[string]string) model.Task {
	t := model.Task{Ref: ref, Title: title, Status: st, Severity: sev, CreatedAt: ago(age), Metadata: map[string]string{}}
	for k, v := range meta {
		t.Metadata[k] = v
	}
	if foundBy != "" {
		t.Metadata[model.MetaFoundBy] = foundBy
	}
	return t
}

func agent(t *testing.T, repo, name, agentJSON string) {
	write(t, filepath.Join(repo, "vteam", "agents", name, "AGENT.md"), "prompt")
	write(t, filepath.Join(repo, "vteam", "agents", name, "agent.json"), agentJSON)
}

func run(t *testing.T, state string, s model.RunState) {
	started, err := time.Parse(time.RFC3339Nano, s.StartedAt)
	must(t, err)
	s.RunID = started.Format("20060102-150405") + "-" + s.Agent
	must(t, runstate.Write(state, s))
}

func saveSession(t *testing.T, state string, s session.Session) {
	must(t, session.Save(state, s))
}

func write(t *testing.T, path, content string) {
	must(t, os.MkdirAll(filepath.Dir(path), 0o755))
	must(t, os.WriteFile(path, []byte(content), 0o644))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
