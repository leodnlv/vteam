package tui

import (
	"context"
	"encoding/json"
	flagpkg "flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/runlog"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/scaffold"
	"github.com/leodnlv/vteam/internal/schedule"
	"github.com/leodnlv/vteam/internal/statedir"
	"github.com/leodnlv/vteam/internal/status"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/tasks/taskstest"
)

var screenshotTour = flagpkg.String("screenshot.tour", "",
	"run the screenshot scenes in this terminal, one at a time, handshaking with scripts/screenshots.sh through this directory")

const (
	screenshotWidth  = 140
	screenshotHeight = 40
	fixtureHost      = "fixture-host"
	// fixturePID stands in for the scheduler and agent processes: init is always alive, so the screens never depend
	// on this test's own pid.
	fixturePID = 1
)

var screenshotNow = time.Date(2026, 12, 3, 13, 45, 0, 0, time.UTC)

type screenshotScene struct {
	name  string
	build func(Model) Model
}

func screenshotScenes(t *testing.T, f screenshotFixture) []screenshotScene {
	return []screenshotScene{
		{"tui-agents", func(m Model) Model { return m }},
		{"tui-overview", func(m Model) Model { return press(t, f.loadOverview(t, m), "2") }},
		{"tui-run-dialog", func(m Model) Model { return f.loadTaskChoices(t, press(t, m, "r")) }},
		{"tui-task-picker", func(m Model) Model { return press(t, f.loadTaskChoices(t, press(t, m, "r")), "t") }},
		{"tui-info", func(m Model) Model { return press(t, m, "3") }},
	}
}

// TestScreenshotScenes renders every screenshot scene, so the fixture breaks here before it breaks the docs.
func TestScreenshotScenes(t *testing.T) {
	f := newScreenshotFixture(t)
	for _, s := range screenshotScenes(t, f) {
		if screen(s.build(f.model(t))) == "" {
			t.Errorf("%s: empty screen", s.name)
		}
	}
}

// TestScreenshotTour shows each scene full screen in the terminal it runs in, for scripts/screenshots.sh to capture:
// it writes the scene's name to <dir>/ready, waits for the script to delete it, and writes <dir>/finished at the end.
func TestScreenshotTour(t *testing.T) {
	dir := *screenshotTour
	if dir == "" {
		t.Skip("run by scripts/screenshots.sh")
	}
	ready := filepath.Join(dir, "ready")
	f := newScreenshotFixture(t)
	for _, s := range screenshotScenes(t, f) {
		p := tea.NewProgram(s.build(f.model(t)))
		exited := make(chan error, 1)
		go func() {
			_, err := p.Run()
			exited <- err
		}()
		time.Sleep(time.Second)
		writeFile(t, ready+".tmp", s.name)
		if err := os.Rename(ready+".tmp", ready); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(time.Minute); fileExists(ready); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				p.Quit()
				t.Fatalf("%s: no screenshot taken within a minute", s.name)
			}
		}
		p.Quit()
		if err := <-exited; err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "finished"), "")
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

type screenshotProject struct {
	repo  string
	state statedir.Project
	tasks *taskstest.Fake
}

type screenshotFixture struct {
	root     string
	projects []screenshotProject
}

func newScreenshotFixture(t *testing.T) screenshotFixture {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("FORCE_COLOR", "1")
	t.Setenv("NO_COLOR", "")
	t.Setenv("COLORTERM", "truecolor")
	local := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = local })

	root := filepath.Join(home, ".local", "state", "vteam")
	writeFile(t, schedule.PIDPath(root), strconv.Itoa(fixturePID))
	f := screenshotFixture{root: root}
	f.projects = []screenshotProject{
		f.addProject(t, home, "shop-api", shopAPITasks(), map[string]string{
			"coder": "*/5 * * * *", "improver": "0 */6 * * *", "reviewer": "*/10 * * * *", "merge-ensurer": "*/15 * * * *",
		}),
		f.addProject(t, home, "shop-web", shopWebTasks(), map[string]string{
			"coder": "*/5 * * * *", "merge-ensurer": "*/15 * * * *",
		}),
	}
	api := f.projects[0]
	writeLog(t, api.state, "coder", screenshotNow.Add(-75*time.Minute), "picked task API-3K2D: Rate limiter ignores X-Forwarded-For behind the proxy (high)")
	writeLog(t, api.state, "coder", screenshotNow.Add(-40*time.Minute), "picked task API-7QX4: Webhook retries resend already acknowledged events (medium)")
	writeFile(t, filepath.Join(runlog.AgentDir(api.state.Dir(), "coder"), runlog.FormatFilename(screenshotNow.Add(-2*time.Minute))), coderLog)
	writeLog(t, api.state, "improver", screenshotNow.Add(-2*time.Hour), "scanning internal/billing")
	f.holdLock(t, api.state, "improver", screenshotNow.Add(-3*time.Minute))
	f.holdLock(t, f.projects[1].state, "coder", screenshotNow.Add(-6*time.Minute))
	return f
}

func (f screenshotFixture) addProject(t *testing.T, home, name string, list []fixtureTask, crons map[string]string) screenshotProject {
	repo := filepath.Join(home, "src", name)
	if _, err := scaffold.Init(repo); err != nil {
		t.Fatal(err)
	}
	p, _, err := statedir.OpenIn(f.root, repo)
	if err != nil {
		t.Fatal(err)
	}
	for job, expr := range crons {
		if err := schedule.Enable(p, job, expr); err != nil {
			t.Fatal(err)
		}
	}
	fake := taskstest.New()
	for _, ft := range list {
		fake.Add(ft.task(name))
		recordRun(t, p, ft)
	}
	return screenshotProject{repo: repo, state: p, tasks: fake}
}

// holdLock marks agent as running in p: a live lock held by this process.
func (f screenshotFixture) holdLock(t *testing.T, p statedir.Project, agent string, since time.Time) {
	info, err := json.Marshal(lock.Info{PID: fixturePID, Timestamp: since.UnixMilli(), Agent: agent})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(runstate.LocksDir(p.Dir()), agent+".lock", "info.json"), string(info))
}

func (f screenshotFixture) model(t *testing.T) Model {
	api := f.projects[0]
	return update(t, New(context.Background(), Deps{
		Project:      Project{Name: api.state.Name, FromAven: true, Label: "vteam", Branch: "main", Dir: api.repo, State: api.state.Dir()},
		RenderStatus: f.renderStatus,
		Agents:       func(now time.Time) []Agent { return LoadAgents(api.repo, api.state.Dir(), now) },
		LoadConfig:   func() (*config.Config, error) { return config.Load(api.repo) },
		SchedulerPID: func() int { return schedule.ReadPID(f.root) },
		Now:          func() time.Time { return screenshotNow },
		TaskChoices: func(ctx context.Context, name string) ([]TaskChoice, error) {
			agent, err := config.ResolveAgent(name, api.repo)
			if err != nil {
				return nil, err
			}
			return LoadTaskChoices(ctx, api.tasks, agent, 3)
		},
	}), tea.WindowSizeMsg{Width: screenshotWidth, Height: screenshotHeight})
}

func (f screenshotFixture) renderStatus(ctx context.Context, window time.Duration) (status.Overview, error) {
	projects := make([]status.Project, len(f.projects))
	for i, p := range f.projects {
		cfg, err := config.Load(p.repo)
		if err != nil {
			return status.Overview{}, err
		}
		projects[i] = status.Project{Name: p.state.Name, Repo: p.repo, Deps: status.Deps{
			Cwd: p.repo, Project: p.state, Config: cfg, Tasks: p.tasks, Now: func() time.Time { return screenshotNow },
			Host: fixtureHost, IsAlive: lock.IsProcessAlive,
			Orphans: func(context.Context, string, string, []string) ([]string, error) { return nil, nil },
		}}
	}
	return status.LoadOverview(ctx, f.root, projects, screenshotNow, window), nil
}

func (f screenshotFixture) loadOverview(t *testing.T, m Model) Model {
	overview, err := f.renderStatus(context.Background(), m.overview.window)
	if err != nil {
		t.Fatal(err)
	}
	return update(t, m, statusMsg{gen: m.overview.gen, overview: overview, started: screenshotNow})
}

func (f screenshotFixture) loadTaskChoices(t *testing.T, m Model) Model {
	choices, err := m.deps.TaskChoices(context.Background(), m.dialog.agent)
	if err != nil {
		t.Fatal(err)
	}
	return update(t, m, taskChoicesMsg{agent: m.dialog.agent, choices: choices})
}

func writeLog(t *testing.T, p statedir.Project, agent string, started time.Time, step string) {
	body := fmt.Sprintf("vteam ▸ %s\n\n▍ Setup  ───\n 00:00 │ • lock acquired\n 00:00 │ • %s\n\n✓ %s completed in 4m 12s\n", agent, step, agent)
	writeFile(t, filepath.Join(runlog.AgentDir(p.Dir(), agent), runlog.FormatFilename(started)), body)
}

// recordRun writes the run state the Overview's activity and lead time read for a task a coder picked.
func recordRun(t *testing.T, p statedir.Project, ft fixtureTask) {
	if ft.pickedAfter == 0 {
		return
	}
	started := screenshotNow.Add(-ft.age + ft.pickedAfter)
	state := model.RunState{
		RunID: started.Format("20060102-150405") + "-coder", Agent: "coder", Status: model.RunCompleted,
		StartedAt: model.ISOTime(started), CompletedAt: model.ISOTime(started.Add(9 * time.Minute)), TaskRef: ft.ref, CommitSHA: "0f3c2a1",
	}
	if err := runstate.Write(p.Dir(), state); err != nil {
		t.Fatal(err)
	}
}

type fixtureTask struct {
	ref, title, foundBy string
	severity            model.Severity
	status              model.TaskStatus
	age                 time.Duration
	pr                  int
	merged, inReview    bool
	pickedAfter         time.Duration
	retries             int
	claimed             string
}

func (ft fixtureTask) task(repo string) model.Task {
	created := screenshotNow.Add(-ft.age)
	t := model.Task{
		Ref: ft.ref, Title: ft.title, Status: ft.status, Severity: ft.severity, RetryCount: ft.retries,
		Metadata:    map[string]string{},
		Labels:      []string{"vteam"},
		CreatedAt:   model.ISOTime(created),
		Description: "The finding, its suggested fix, and the affected files.",
	}
	if ft.foundBy != "" {
		t.Metadata[model.MetaFoundBy] = ft.foundBy
	}
	if ft.pr > 0 {
		url := fmt.Sprintf("https://github.com/acme/%s/pull/%d", repo, ft.pr)
		pushed := created.Add(ft.pickedAfter + 9*time.Minute)
		t.Metadata[model.MetaPRURL] = url
		t.Metadata[model.MetaCompleted] = model.ISOTime(pushed)
		t.Notes = append(t.Notes, model.TaskNote{
			Body:      tasks.NoteHeadline("coder", "completed") + "\n\nFixed it.\n\n" + tasks.PRParagraph(url),
			CreatedAt: model.ISOTime(pushed),
		})
	}
	if ft.merged {
		t.Metadata[model.MetaMerged] = "true"
	}
	if ft.inReview {
		t.Labels = append(t.Labels, tasks.ReviewLabel)
	}
	if ft.claimed != "" {
		t.Metadata[model.MetaClaimedBy] = ft.claimed
		t.Metadata[model.MetaClaimedPID] = strconv.Itoa(fixturePID)
		t.Metadata[model.MetaClaimedHost] = fixtureHost
	}
	return t
}

func shopAPITasks() []fixtureTask {
	const h, d = time.Hour, 24 * time.Hour
	return []fixtureTask{
		{ref: "API-9F1C", title: "Order export loads every line item into memory", foundBy: "improver", severity: model.SeverityMedium, status: model.StatusInbox, age: 3 * h},
		{ref: "API-2M8T", title: "Session cookie is missing the Secure flag", foundBy: "security-analyst", severity: model.SeverityHigh, status: model.StatusInbox, age: 30 * h},
		{ref: "API-5LBA", title: "Duplicate currency rounding in invoice totals", foundBy: "improver", severity: model.SeverityLow, status: model.StatusInbox, age: 52 * h},
		{ref: "API-H4W0", title: "Admin search builds SQL with string concatenation", foundBy: "security-analyst", severity: model.SeverityCritical, status: model.StatusTodo, age: 20 * h},
		{ref: "API-6RZP", title: "Cart service swallows inventory timeouts", foundBy: "improver", severity: model.SeverityMedium, status: model.StatusTodo, age: 2 * d},
		{ref: "API-Q0NS", title: "Add tests for coupon stacking rules", severity: model.SeverityLow, status: model.StatusTodo, age: 4 * d},
		{ref: "API-T7YE", title: "Password reset tokens never expire", foundBy: "security-analyst", severity: model.SeverityHigh, status: model.StatusTodo, age: 3 * d, retries: 3},
		{ref: "API-3K2D", title: "Rate limiter ignores X-Forwarded-For behind the proxy", foundBy: "security-analyst", severity: model.SeverityHigh, status: model.StatusActive, age: 26 * h, pickedAfter: 24 * h, pr: 141, inReview: true},
		{ref: "API-7QX4", title: "Webhook retries resend already acknowledged events", foundBy: "improver", severity: model.SeverityMedium, status: model.StatusActive, age: 40 * h, pickedAfter: 38 * h, pr: 143, inReview: true},
		{ref: "API-A2YY", title: "Refund handler logs full card numbers", foundBy: "security-analyst", severity: model.SeverityCritical, status: model.StatusDone, age: 4 * d, pickedAfter: 2 * h, pr: 132, merged: true},
		{ref: "API-8CJV", title: "N+1 queries on the order history endpoint", foundBy: "improver", severity: model.SeverityMedium, status: model.StatusDone, age: 5 * d, pickedAfter: 20 * h, pr: 128, merged: true},
		{ref: "API-UD3M", title: "Cover the shipping quote fallback with tests", foundBy: "test-writer", severity: model.SeverityLow, status: model.StatusDone, age: 6 * d, pr: 125, merged: true},
		{ref: "API-B5GK", title: "Retry budget shared across tenants", foundBy: "improver", severity: model.SeverityLow, status: model.StatusCanceled, age: 5 * d},
	}
}

func shopWebTasks() []fixtureTask {
	const h, d = time.Hour, 24 * time.Hour
	return []fixtureTask{
		{ref: "WEB-4NQE", title: "Checkout button re-renders on every keystroke", foundBy: "improver", severity: model.SeverityMedium, status: model.StatusInbox, age: 7 * h},
		{ref: "WEB-1XRC", title: "Product images ship without width and height", foundBy: "improver", severity: model.SeverityLow, status: model.StatusTodo, age: 2 * d},
		{ref: "WEB-K8PD", title: "Address form loses input on validation errors", foundBy: "improver", severity: model.SeverityHigh, status: model.StatusActive, age: 9 * h, claimed: "fixture"},
		{ref: "WEB-W2LZ", title: "Analytics script blocks first paint", foundBy: "improver", severity: model.SeverityMedium, status: model.StatusDone, age: 3 * d, pickedAfter: 5 * h, pr: 77, merged: true},
		{ref: "WEB-0SHT", title: "Unescaped search term in results heading", foundBy: "security-analyst", severity: model.SeverityHigh, status: model.StatusCanceled, age: 4 * d, pickedAfter: 3 * h, pr: 74},
	}
}

const coderLog = `vteam ▸ coder   log: ~/.local/state/vteam/projects/shop-api/logs/coder/2026-12-03T13-43-00-000Z.log

▍ Setup  ───────────────────────────────────────────────────────────────
 00:00 │ • lock acquired
 00:00 │ • picked task API-A2YY: Refund handler logs full card numbers (critical)
 00:02 │ • worktree ready
       │   path      ~/.local/state/vteam/projects/shop-api/worktrees/refund-handler-logs-full-card-numbers-20261203-134300-coder
       │   branch    vteam/refund-handler-logs-full-card-numbers-20261203-134300-coder
 00:02 │ • prompt built

▍ Agent: coder (sonnet)  ───────────────────────────────────────────────
       │   system    /tmp/vteam-1905617728/system-prompt.md
       │   prompt    /tmp/vteam-1905617728/user-prompt.md

 00:07 │ ⚙ Read   internal/refunds/handler.go
 00:08 │ ⚙ Grep   "card" in internal/refunds
 00:10 │ ❯ The handler logs the whole request body on failure, card number included. I'll log the refund id and a masked PAN instead.
 00:10 │ ⚙ Read   internal/refunds/handler_test.go
 00:12 │ ⚙ Edit   internal/refunds/handler.go
       │   ✗ <tool_use_error>String to replace not found in file.
 00:14 │ ⚙ Read   internal/refunds/handler.go
 00:16 │ ❯ Indentation mismatch (tabs); retrying with less context.
 00:17 │ ⚙ Edit   internal/refunds/handler.go
 00:19 │ ⚙ Edit   internal/refunds/handler_test.go
 00:21 │ ⚙ Bash   go test ./internal/refunds/ 2>&1 | tail -15; go vet ./internal/refunds/
 00:40 │ ⚙ StructuredOutput
       │
 00:41 │ ✓ claude exited 0 · 36s · 11 turns · $0.41

▍ Result  ──────────────────────────────────────────────────────────────
 00:41 │ ✓ agent completed
       │   summary   The refund handler logged the raw request body when the payment provider rejected a refund, which included the full card number. It now logs the refund id, the provider's error code, and the card's last four digits. Added a test that fails if a PAN-shaped string reaches the log.
 00:42 │ ✓ committed refunds: stop logging card numbers on failed refunds
 00:44 │ ✓ pushed vteam/refund-handler-logs-full-card-numbers-20261203-134300-coder
 00:51 │ ✓ created PR https://github.com/acme/shop-api/pull/132
 00:51 │ ✓ task API-A2YY in review

▍ Memory (haiku)  ──────────────────────────────────────────────────────
 00:51 │ ✓ 1 memory fact(s) recorded
 00:51 │ ✓ memory log updated (31/40 lines)

▍ Cleanup  ─────────────────────────────────────────────────────────────
 00:51 │ • worktree removed

✓ coder completed in 51s
`
