package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/reconcile"
	"github.com/leodnlv/vteam/internal/schedule"
	"github.com/leodnlv/vteam/internal/session"
)

// fakeActions records what the TUI asked for and keeps the agent list and scheduler pid in step with it.
type fakeActions struct {
	agents   []Agent
	pid      int
	calls    []string
	runErr   error
	startPID int
}

func (f *fakeActions) setCron(name, expr string) {
	for i := range f.agents {
		if f.agents[i].Name == name {
			f.agents[i].Cron = expr
		}
	}
}

func actionsModel(t *testing.T, f *fakeActions) Model {
	t.Helper()
	m := newTestModel(t, nil)
	m.deps.Agents = func(time.Time) []Agent { return slices.Clone(f.agents) }
	m.deps.SchedulerPID = func() int { return f.pid }
	m.deps.RunOnce = func(name string, opts schedule.RunOptions) error {
		call := "run " + name
		if opts.Focus != "" {
			call += " --focus " + opts.Focus
		}
		if opts.Task != "" {
			call += " --task " + opts.Task
		}
		if opts.Interactive {
			call += " --interactive"
		}
		f.calls = append(f.calls, call)
		return f.runErr
	}
	m.deps.EnableCron = func(name, expr string) error {
		f.calls = append(f.calls, "enable "+name+" "+expr)
		f.setCron(name, expr)
		return nil
	}
	m.deps.DisableCron = func(name string) error {
		f.calls = append(f.calls, "disable "+name)
		f.setCron(name, "")
		return nil
	}
	m.deps.SaveCron = func(name, expr string) error {
		f.calls = append(f.calls, "save "+name+" "+expr)
		return nil
	}
	m.deps.StartScheduler = func() (int, error) {
		f.calls = append(f.calls, "start scheduler")
		f.pid = f.startPID
		return f.startPID, nil
	}
	m = m.refreshAfterAction()
	return press(t, m, "1")
}

func testAgents() []Agent {
	return []Agent{
		{Name: "improver", Config: &config.Agent{Cron: "0 * * * *"}, DefaultCron: "0 * * * *"},
		{Name: "test-writer", Config: &config.Agent{}},
		{Name: "coder", Config: &config.Agent{}, Running: &lock.Info{PID: 7, Timestamp: fixedNow.UnixMilli()}},
	}
}

func assertCalls(t *testing.T, f *fakeActions, want ...string) {
	t.Helper()
	if strings.Join(f.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls = %q, want %q", f.calls, want)
	}
}

func assertScreen(t *testing.T, m Model, wants ...string) {
	t.Helper()
	out := screen(m)
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("screen is missing %q:\n%s", want, out)
		}
	}
}

func TestEnablingACronFromTheActionMenu(t *testing.T) {
	f := &fakeActions{agents: testAgents(), startPID: 999}
	m := actionsModel(t, f)

	m = press(t, m, "space")
	assertScreen(t, m, "Run once now…", "Stop run…", "Run on cron…", "Stop cron", "Open log")
	m = press(t, m, "j", "enter")
	if m.dialog.kind != dialogMenu {
		t.Fatal("Stop run is disabled while the agent is idle")
	}
	m = press(t, m, "j", "enter")
	if m.dialog.kind != dialogCron || m.dialog.input.Value() != "0 * * * *" {
		t.Fatalf("cron dialog should open prefilled with the agent.json default: %+v", m.dialog)
	}
	assertScreen(t, m, "Run improver on cron", "every hour at :00", "next", "default  0 * * * * (agent.json)")

	m = press(t, m, "ctrl+u", "q", "2", "enter")
	if m.dialog.kind != dialogCron || m.tab != TabAgents {
		t.Fatal("keys typed into the dialog must not quit, switch tabs, or submit an invalid pattern")
	}
	assertScreen(t, m, "✗ expected 5 fields")

	m = press(t, m, "ctrl+u")
	for _, k := range strings.Split("*/30", "") {
		m = press(t, m, k)
	}
	m = press(t, m, "space", "*", "space", "*", "space", "*", "space", "*", "tab", "enter")
	if m.dialog.kind != dialogNone {
		t.Fatal("dialog should close after a valid pattern")
	}
	assertCalls(t, f, "enable improver */30 * * * *", "save improver */30 * * * *", "start scheduler")
	assertScreen(t, m, "◷ improver on cron */30 * * * *", "saved to agent.json", "scheduler started (pid 999)")

	m.toast = toast{}
	assertScreen(t, m, "◷ on cron */30 * * * * · every 30 minutes", "◷ 1 on cron")
}

var (
	keyEnter      = tea.KeyPressMsg{Code: tea.KeyEnter}
	keyShiftEnter = tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift}
	keyCtrlJ      = tea.KeyPressMsg{Code: 'j', Mod: tea.ModCtrl}
	keyEsc        = tea.KeyPressMsg{Code: tea.KeyEscape}
)

func typeText(t *testing.T, m Model, text string) Model {
	t.Helper()
	for _, r := range text {
		m = update(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	return m
}

func TestRunOnceAsksForAnOptionalFocus(t *testing.T) {
	f := &fakeActions{agents: testAgents()}
	m := press(t, actionsModel(t, f), "j", "r")
	assertScreen(t, m, "Run test-writer once", "f  focus   none", "i  mode    headless", "⏎ run", "esc cancel")
	if strings.Contains(screen(m), "t  task") {
		t.Error("an agent without input: task has no task row")
	}
	m = update(t, m, keyEsc)
	assertCalls(t, f)
	if m.dialog.kind != dialogNone {
		t.Fatal("esc should close the run dialog")
	}

	m = update(t, press(t, m, "r"), keyEnter)
	assertCalls(t, f, "run test-writer")
	assertScreen(t, m, "● started test-writer")

	m = press(t, m, "r", "f")
	assertScreen(t, m, "Run test-writer once › focus", "Passed as --focus", "⏎ save", "new line", "esc discard")
	m = typeText(t, m, "  the parser")
	m = typeText(t, update(t, m, keyShiftEnter), "and q")
	m = typeText(t, update(t, m, keyCtrlJ), "x")
	m = update(t, m, tea.PasteMsg{Content: "  pasted\n"})
	m = update(t, m, keyEnter)
	assertCalls(t, f, "run test-writer")
	assertScreen(t, m, "f  focus   ┃ the parser", "┃ and q", "┃ x  pasted")
	m = update(t, m, keyEnter)
	assertCalls(t, f, "run test-writer", "run test-writer --focus the parser\nand q\nx  pasted")
	assertScreen(t, m, "● started test-writer with focus")

	f.runErr = errors.New("no binary")
	m = update(t, press(t, m, "r"), keyEnter)
	assertScreen(t, m, "✗ test-writer could not start: no binary")
}

func TestRunFocusEditorDiscardsOnEsc(t *testing.T) {
	f := &fakeActions{agents: testAgents()}
	m := update(t, typeText(t, press(t, actionsModel(t, f), "j", "r", "f"), "keep"), keyEnter)
	m = update(t, typeText(t, press(t, m, "f"), " and drop"), keyEsc)
	assertScreen(t, m, "┃ keep")
	m = press(t, m, "f")
	assertScreen(t, m, "keep")
	if strings.Contains(screen(m), "drop") {
		t.Error("esc should discard the edit")
	}
	update(t, update(t, m, keyEsc), keyEnter)
	assertCalls(t, f, "run test-writer --focus keep")
}

func TestRunFocusPreviewIsCut(t *testing.T) {
	f := &fakeActions{agents: testAgents()}
	m := press(t, actionsModel(t, f), "j", "r", "f")
	m = update(t, m, tea.PasteMsg{Content: "one\ntwo\nthree\nfour"})
	m = update(t, m, keyEnter)
	assertScreen(t, m, "┃ one", "┃ two", "┃ three …")
	if strings.Contains(screen(m), "four") {
		t.Error("the summary shows more than three lines of focus")
	}
}

func TestRunOnceCanOpenAnInteractiveSession(t *testing.T) {
	f := &fakeActions{agents: testAgents()}
	m := press(t, actionsModel(t, f), "j", "r")
	assertScreen(t, m, "i  mode    headless", "Keeps running after you quit the TUI.")
	m = press(t, m, "i")
	assertScreen(t, m, "i  mode    interactive", "workmux window")
	m = update(t, typeText(t, press(t, m, "f"), "pair on it"), keyEnter)
	m = update(t, m, keyEnter)
	assertCalls(t, f, "run test-writer --focus pair on it --interactive")
	assertScreen(t, m, "● started test-writer interactively with focus")

	update(t, press(t, m, "r"), keyEnter)
	assertCalls(t, f, "run test-writer --focus pair on it --interactive", "run test-writer")
}

func TestMergeEnsurerRunsWithoutFocus(t *testing.T) {
	f := &fakeActions{agents: []Agent{{Name: "merge-ensurer", Builtin: true}}}
	m := press(t, actionsModel(t, f), "r")
	assertScreen(t, m, "Run merge-ensurer once?")
	if strings.Contains(screen(m), "--focus") {
		t.Error("the merge ensurer takes no focus")
	}
	press(t, m, "enter")
	assertCalls(t, f, "run merge-ensurer")
}

func TestActionsExplainWhyTheyCannotRun(t *testing.T) {
	f := &fakeActions{agents: append(testAgents(), Agent{Name: "retired"})}
	m := press(t, actionsModel(t, f), "j", "j", "r")
	if m.dialog.kind != dialogNone {
		t.Fatal("a running agent should not open the run confirmation")
	}
	assertScreen(t, m, "! coder is already running")
	m = press(t, m, "space")
	assertScreen(t, m, "Run once (running)", "Stop run…")
	m = press(t, m, "enter")
	if m.dialog.kind != dialogMenu {
		t.Error("choosing a disabled item should keep the menu open")
	}
	m = press(t, m, "esc", "j", "c")
	assertScreen(t, m, "! retired can't be scheduled")
	m = press(t, m, "s")
	assertScreen(t, m, "! retired has no cron enabled")
	m = press(t, m, "x")
	assertScreen(t, m, "! retired is not running")
	assertCalls(t, f)
}

func stopModel(t *testing.T, agents []Agent) (Model, *fakeActions) {
	t.Helper()
	f := &fakeActions{agents: agents}
	m := actionsModel(t, f)
	m.deps.StopRun = func(name string, keep bool) error {
		call := "stop " + name
		if keep {
			call += " --keep-worktree"
		}
		f.calls = append(f.calls, call)
		return f.runErr
	}
	return m, f
}

func TestStoppingARun(t *testing.T) {
	running := &lock.Info{PID: 7, Timestamp: fixedNow.UnixMilli()}
	worktreeCoder := []Agent{{Name: "coder", Config: &config.Agent{Worktree: true, Input: config.InputTask}, Running: running}}

	t.Run("removes the worktree by default", func(t *testing.T) {
		m, f := stopModel(t, worktreeCoder)
		m = press(t, m, "space", "j", "enter")
		assertScreen(t, m, "Stop coder?", "Its task goes back to", "› Stop and remove worktree", "Stop and keep worktree")
		m = press(t, m, "enter")
		assertCalls(t, f, "stop coder")
		assertScreen(t, m, "■ stopping coder")
	})

	t.Run("keeps the worktree when chosen", func(t *testing.T) {
		m, f := stopModel(t, worktreeCoder)
		m = press(t, m, "x", "j")
		assertScreen(t, m, "› Stop and keep worktree")
		m = press(t, m, "enter")
		assertCalls(t, f, "stop coder --keep-worktree")
		assertScreen(t, m, "■ stopping coder · keeping its worktree")
	})

	t.Run("esc cancels", func(t *testing.T) {
		m, f := stopModel(t, worktreeCoder)
		m = press(t, m, "x", "esc")
		if m.dialog.kind != dialogNone {
			t.Error("dialog still open")
		}
		assertCalls(t, f)
	})

	t.Run("offers a plain stop without a worktree", func(t *testing.T) {
		m, f := stopModel(t, []Agent{{Name: "merge-ensurer", Builtin: true, Running: running}})
		m = press(t, m, "x")
		assertScreen(t, m, "Stop merge-ensurer?", "It finishes the PR it is on, then stops.")
		if strings.Contains(screen(m), "keep worktree") {
			t.Error("offered to keep a worktree the merge ensurer does not have")
		}
		press(t, m, "enter")
		assertCalls(t, f, "stop merge-ensurer")
	})

	t.Run("shows why the stop failed", func(t *testing.T) {
		m, f := stopModel(t, worktreeCoder)
		f.runErr = errors.New("coder is not running")
		m = press(t, m, "x", "enter")
		assertScreen(t, m, "✗ coder is not running")
	})
}

func TestStoppingACron(t *testing.T) {
	agents := testAgents()
	agents[0].Cron = "0 * * * *"
	f := &fakeActions{agents: agents, pid: 42}
	m := actionsModel(t, f)
	assertScreen(t, m, "◷ on cron 0 * * * *", "cron   0 * * * *")
	m = press(t, m, "s")
	assertCalls(t, f, "disable improver")
	assertScreen(t, m, "improver cron stopped · scheduler stops once idle")
}

func TestPausedCronsCanStartTheScheduler(t *testing.T) {
	agents := testAgents()
	agents[0].Cron = "0 * * * *"
	f := &fakeActions{agents: agents, startPID: 77}
	m := actionsModel(t, f)
	assertScreen(t, m, "◷ cron 0 * * * * paused · scheduler not running", "◷ 1 paused", "0 * * * * paused")
	m = press(t, m, "space")
	assertScreen(t, m, "Start scheduler")
	m = press(t, m, "S")
	assertCalls(t, f, "start scheduler")
	assertScreen(t, m, "scheduler started (pid 77)")
}

func TestEnablingWithARunningSchedulerDoesNotStartAnother(t *testing.T) {
	f := &fakeActions{agents: testAgents(), pid: 5}
	_ = press(t, actionsModel(t, f), "c", "enter")
	assertCalls(t, f, "enable improver 0 * * * *")
}

func TestDescribeCron(t *testing.T) {
	for expr, want := range map[string]string{
		"* * * * *":    "every minute",
		"*/5 * * * *":  "every 5 minutes",
		"0 * * * *":    "every hour at :00",
		"15 */4 * * *": "every 4 hours at :15",
		"30 9 * * *":   "at 09:30 every day",
		"0 9 * * 1-5":  "at 09:00 on weekdays",
		"0 9 * * 6":    "",
		"0 9 * * 0,6":  "",
		"0 9 * * sat":  "",
		"0 0 1 * *":    "",
	} {
		if got := describeCron(expr); got != want {
			t.Errorf("describeCron(%q) = %q, want %q", expr, got, want)
		}
	}
}

func TestCronInputEditing(t *testing.T) {
	f := &fakeActions{agents: testAgents()}
	m := press(t, actionsModel(t, f), "c")
	m = press(t, m, "home", "ctrl+d", "1", "5", "end", "backspace", "space", "x", "left", "ctrl+w")
	if got := m.dialog.input.Value(); got != "15 * * x" {
		t.Errorf("text = %q", got)
	}
	m = update(t, press(t, m, "end"), tea.PasteMsg{Content: " *"})
	if got := cronExpr(m.dialog.input); got != "15 * * x *" {
		t.Errorf("after paste = %q", got)
	}
}

func TestSidebarShowsOpenInteractiveSessions(t *testing.T) {
	agents := testAgents()
	agents[0].Sessions = []string{"vteam-fix-it-1", "vteam-other-2"}
	m := actionsModel(t, &fakeActions{agents: agents})
	assertScreen(t, m, "◆2", "open   ◆ vteam-fix-it-1", "◆ vteam-other-2")
}

func TestSidebarDetailsExplainCronAndShowConfig(t *testing.T) {
	m := actionsModel(t, &fakeActions{agents: testAgents()})
	a := Agent{
		Name:        "coder",
		DefaultCron: "*/15 * * * *",
		Config: &config.Agent{
			Model: "sonnet", Input: "task", Worktree: true, AutoPR: true,
			AllowedTools: []string{"Read", "Bash(git *)"},
			TaskFilter:   config.TaskFilter{"found-by": {"improver"}},
		},
	}
	out := xansi.Strip(strings.Join(m.agentDetails(a), "\n"))
	for _, want := range []string{"off (*/15 * * * *)", "every 15 minutes", "sonnet", "task", "generic", "worktree", "└ found-by improver", "Read, Bash(git *)"} {
		if !strings.Contains(out, want) {
			t.Errorf("details are missing %q:\n%s", want, out)
		}
	}
	assertFitsSidebar(t, m.agentDetails(a))
}

func TestSidebarDetailsIndentNestedFilters(t *testing.T) {
	m := actionsModel(t, &fakeActions{agents: testAgents()})
	a := Agent{
		Name: "reviewer",
		Config: &config.Agent{
			Input: "review", Worktree: true, ReadOnly: true,
			TaskFilter: config.TaskFilter{"found-by": {"improver", "security-analyst", ""}},
			ReviewFilter: &config.ReviewFilter{
				Authors: []string{"leoniddanilov", "alice-smith"}, Drafts: true,
				SkipLabels: []string{"no-bot-review", "wip"},
			},
		},
	}
	details := m.agentDetails(a)
	out := xansi.Strip(strings.Join(details, "\n"))
	want := strings.Join([]string{
		"filter",
		"└ found-by improver",
		"           security-analyst",
		"           (unset)",
		"reviews",
		"├ authors leoniddanilov",
		"│         alice-smith",
		"├ drafts  yes",
		"└ skip    no-bot-review",
		"          wip",
	}, "\n")
	if !strings.Contains(out, want) {
		t.Errorf("details = \n%s\nwant them to contain\n%s", out, want)
	}
	assertFitsSidebar(t, details)
}

func assertFitsSidebar(t *testing.T, rows []string) {
	t.Helper()
	for _, row := range rows {
		if w := xansi.StringWidth(row); w > sidebarWidth-2 {
			t.Errorf("row %q is %d wide, sidebar fits %d", xansi.Strip(row), w, sidebarWidth-2)
		}
	}
}

type fakeSessions struct {
	leftovers []reconcile.SessionLeftover
	cleaned   []bool
	res       reconcile.SessionCleanup
}

func cleanSessionsModel(t *testing.T, f *fakeSessions) Model {
	t.Helper()
	m := overviewModel(t, func(context.Context) ([]string, error) { return statusLines(3), nil })
	m.deps.AbandonedSessions = func(context.Context) []reconcile.SessionLeftover { return f.leftovers }
	m.deps.CleanSessions = func(_ context.Context, discard bool) reconcile.SessionCleanup {
		f.cleaned = append(f.cleaned, discard)
		return f.res
	}
	return m
}

// pressRunning presses k and feeds the message of the command it returns back into the model.
func pressRunning(t *testing.T, m Model, k string) Model {
	t.Helper()
	next, cmd := m.Update(keyPress(k))
	m = next.(Model)
	if cmd == nil {
		t.Fatalf("%s returned no command", k)
	}
	return update(t, m, cmd())
}

func leftover(runID string, unsaved bool) reconcile.SessionLeftover {
	return reconcile.SessionLeftover{
		Session:     session.Session{RunID: runID, Agent: "coder", Handle: "h-" + runID, StartedAt: "2026-11-24T10:00:00.000Z"},
		Uncommitted: unsaved,
	}
}

func TestCleaningUpAbandonedSessions(t *testing.T) {
	t.Run("says so when there are none", func(t *testing.T) {
		f := &fakeSessions{}
		m := press(t, cleanSessionsModel(t, f), "c")
		if m.dialog.kind != dialogNone {
			t.Error("dialog opened")
		}
		assertScreen(t, m, "no abandoned interactive sessions to clean up")
	})

	t.Run("confirms before cleaning up", func(t *testing.T) {
		f := &fakeSessions{leftovers: []reconcile.SessionLeftover{leftover("a", false), leftover("b", false)}}
		f.res = reconcile.SessionCleanup{Removed: f.leftovers}
		m := press(t, cleanSessionsModel(t, f), "c")
		assertScreen(t, m, "Clean up 2 abandoned session(s)?", "h-a", "h-b", "⏎ clean up")
		if strings.Contains(screen(m), "discarding") {
			t.Error("offered to discard work none of the sessions has")
		}
		m = pressRunning(t, m, "enter")
		if !slices.Equal(f.cleaned, []bool{false}) {
			t.Errorf("cleaned = %v", f.cleaned)
		}
		assertScreen(t, m, "✓ cleaned up 2 session(s)")
	})

	t.Run("keeps unsaved work unless chosen", func(t *testing.T) {
		f := &fakeSessions{leftovers: []reconcile.SessionLeftover{leftover("a", false), leftover("b", true)}}
		m := press(t, cleanSessionsModel(t, f), "c")
		assertScreen(t, m, "! uncommitted changes", "› Clean ones only (keep 1 with unsaved work)", "All, discarding unsaved work")
		f.res = reconcile.SessionCleanup{Removed: f.leftovers[:1], Kept: f.leftovers[1:]}
		m = pressRunning(t, m, "enter")
		assertScreen(t, m, "✓ cleaned up 1 session(s) · kept 1 with unsaved work")

		m = press(t, m, "c", "j")
		assertScreen(t, m, "› All, discarding unsaved work")
		pressRunning(t, m, "enter")
		if !slices.Equal(f.cleaned, []bool{false, true}) {
			t.Errorf("cleaned = %v", f.cleaned)
		}
	})

	t.Run("esc cancels", func(t *testing.T) {
		f := &fakeSessions{leftovers: []reconcile.SessionLeftover{leftover("a", false)}}
		m := press(t, cleanSessionsModel(t, f), "c", "esc")
		if m.dialog.kind != dialogNone || len(f.cleaned) != 0 {
			t.Errorf("dialog = %v, cleaned = %v", m.dialog.kind, f.cleaned)
		}
	})

	t.Run("shows failures", func(t *testing.T) {
		f := &fakeSessions{leftovers: []reconcile.SessionLeftover{leftover("a", false)}}
		f.res = reconcile.SessionCleanup{Failed: []reconcile.SessionCleanupFailure{{SessionLeftover: f.leftovers[0], Err: errors.New("busy")}}}
		m := pressRunning(t, press(t, cleanSessionsModel(t, f), "c"), "enter")
		assertScreen(t, m, "✗ 1 failed: h-a busy")
	})
}
