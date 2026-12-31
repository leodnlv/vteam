package tui

import (
	"charm.land/lipgloss/v2"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/status"
	"github.com/leodnlv/vteam/internal/tasks"
)

func boardTask(project, ref, title string, stage status.Stage, age time.Duration) status.BoardTask {
	return status.BoardTask{
		Project: project, Stage: stage, Created: fixedNow.Add(-age), MaxRetries: 3, Ready: true, Routed: true,
		Task: model.Task{Ref: ref, Title: title, Status: model.StatusTodo, Severity: model.SeverityMedium, Metadata: map[string]string{"found-by": "improver"}},
	}
}

func needing(t status.BoardTask, need status.Need, st model.TaskStatus) status.BoardTask {
	t.Need, t.Status = need, st
	return t
}

func testBoard() status.Board {
	stuck := needing(boardTask("app", "APP-4", "Tried too often", status.StageNeedsYou, time.Hour), status.NeedStuck, model.StatusTodo)
	stuck.RetryCount = 3
	active := needing(boardTask("app", "APP-5", "Being fixed", status.StageWorking, time.Hour), status.NeedNone, model.StatusActive)
	active.ClaimedBy = "coder"
	review := needing(boardTask("blog", "BLOG-2", "Waiting for review", status.StageNeedsYou, 50*time.Hour), status.NeedReview, model.StatusActive)
	review.PROpened = fixedNow.Add(-30 * time.Hour)
	review.Metadata["pr-url"] = "https://github.com/o/blog/pull/12"
	merged := needing(boardTask("app", "APP-9", "Shipped", status.StageDone, 90*time.Hour), status.NeedNone, model.StatusDone)
	merged.Outcome, merged.Closed = "merged", fixedNow.Add(-3*time.Hour)
	return status.Board{
		SchedulerRunning: true,
		Agents: []status.BoardAgent{
			{Project: "app", Name: "improver", Role: status.RoleFinder, State: status.AgentCron, Next: fixedNow.Add(8 * time.Minute)},
			{Project: "app", Name: "coder", Role: status.RoleBuilder, State: status.AgentRunning, Since: fixedNow.Add(-4 * time.Minute), Target: "APP-5"},
			{Project: "blog", Name: "reviewer", Role: status.RoleReviewer, State: status.AgentCron, Next: fixedNow.Add(14 * time.Minute)},
			{Project: "blog", Name: "merge-ensurer", Role: status.RoleEnsurer},
		},
		Tasks: []status.BoardTask{
			needing(boardTask("app", "APP-1", "Fresh finding", status.StageNeedsYou, time.Hour), status.NeedTriage, model.StatusInbox),
			needing(boardTask("blog", "BLOG-1", "Old finding", status.StageNeedsYou, 30*time.Hour), status.NeedTriage, model.StatusInbox),
			boardTask("app", "APP-3", "Ready to go", status.StageQueued, 2*time.Hour),
			stuck, active, review, merged,
		},
	}
}

func testOverview() status.Overview {
	review := model.Task{Ref: "BLOG-2", Title: "Waiting for review", Status: model.StatusActive, Metadata: map[string]string{"pr-url": "https://github.com/o/blog/pull/12"}}
	return status.Overview{
		Taken: fixedNow,
		Projects: []status.LoadedProject{
			{Name: "app", Repo: "~/src/app", Running: []status.RunningJob{{LiveRun: runstate.LiveRun{Name: "coder"}}}},
			{Name: "blog", Repo: "~/src/blog", Tasks: tasks.NewIndex([]model.Task{review})},
		},
		Board: testBoard(),
	}
}

func boardModel(t *testing.T, width, height int) Model {
	t.Helper()
	m := newTestModel(t, func(context.Context) ([]string, error) { return nil, nil })
	m = update(t, m, tea.WindowSizeMsg{Width: width, Height: height})
	m = update(t, m, statusMsg{overview: testOverview(), started: fixedNow})
	return press(t, m, "2")
}

func TestOverviewDrawsProjectsAndThePipeline(t *testing.T) {
	m := boardModel(t, 160, 40)
	view := screen(m)
	if os.Getenv("VTEAM_SHOW_OVERVIEW") != "" {
		t.Log("\n" + view)
	}
	if strings.Contains(view, "improver") {
		t.Errorf("the pipeline lists agents:\n%s", view)
	}
	for _, want := range []string{
		"Projects (2)", "▌app   ~/src/app", "Pipeline",
		"Needs you 4", "Queued 1", "Working 1", "Done 1",
		"! 2 to triage (1 over 24h)", "! 1 to review (1 over 24h)", "✗ 1 stuck", "• 1 pickable now", "● 1 headless",
		"● ▌coder APP-5", "◷ review in 14m", "last 7d", "✓ 1 merged", "Running", "h/l stage",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q in:\n%s", want, view)
		}
	}
}

func TestOverviewStageDialogListsTheFocusedStage(t *testing.T) {
	m := press(t, boardModel(t, 160, 40), "l", "enter")
	view := screen(m)
	for _, want := range []string{"Queued  1 tasks", "APP-3 [medium] Ready to go"} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q in:\n%s", want, view)
		}
	}
	if strings.Contains(view, "Fresh finding") {
		t.Errorf("the Queued dialog lists an inbox task:\n%s", view)
	}
	m = press(t, m, "l")
	if view := screen(m); !strings.Contains(view, "Working  1 tasks") || !strings.Contains(view, "● coder") {
		t.Errorf("l in the dialog should switch to Working:\n%s", view)
	}
	view = screen(press(t, m, "l", "l"))
	for _, want := range []string{"Needs you  4 tasks", "To triage (2)", "To review (1)", "Stuck (1)", "max retries (3/3)", "PR open 1d"} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q in the Needs you dialog:\n%s", want, view)
		}
	}
	if m = press(t, m, "esc"); m.dialog.kind != dialogNone {
		t.Error("esc should close the dialog")
	}
}

func highlighted(line string) bool { return strings.Contains(line, ";48;") }

func TestProjectsListAllProjectsFirstAndHighlightTheScope(t *testing.T) {
	m := boardModel(t, 160, 40)
	lines, _, _ := m.overviewLines(m.width)
	all := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "All projects") })
	app := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "▌app") })
	if all < 0 || app < 0 || all > app {
		t.Fatalf("want All projects listed above the projects:\n%s", strings.Join(lines, "\n"))
	}
	if !highlighted(lines[all]) || highlighted(lines[app]) {
		t.Errorf("want All projects highlighted, not app:\n%q\n%q", lines[all], lines[app])
	}
	m = press(t, m, "p")
	lines, _, _ = m.overviewLines(m.width)
	if highlighted(lines[all]) || !highlighted(lines[app]) {
		t.Errorf("want app highlighted, not All projects:\n%q\n%q", lines[all], lines[app])
	}
}

func TestOverviewScopeShowsOneProject(t *testing.T) {
	m := press(t, boardModel(t, 160, 40), "p")
	if m.overview.scope != "app" {
		t.Fatalf("scope = %q, want app", m.overview.scope)
	}
	view := screen(m)
	if !strings.Contains(view, "Pipeline · app") || !strings.Contains(view, "Needs you 2") || strings.Contains(view, "review in") {
		t.Errorf("scoped view:\n%s", view)
	}
	if strings.Contains(view, "nothing running") || strings.Contains(view, "Awaiting merge") {
		t.Errorf("scoped view should show only app's sections:\n%s", view)
	}
	if view := screen(press(t, m, "p")); !strings.Contains(view, "Awaiting merge (1)") || !strings.Contains(view, "BLOG-2 Waiting for review") {
		t.Errorf("blog's sections:\n%s", view)
	}
	if m = press(t, m, "p", "p"); m.overview.scope != "" {
		t.Errorf("scope after a full cycle = %q, want all", m.overview.scope)
	}
}

func TestSwitchingScopeRendersTheSnapshotWithoutLoading(t *testing.T) {
	m := boardModel(t, 160, 40)
	m.deps.RenderStatus = func(context.Context, time.Duration) (status.Overview, error) {
		t.Error("switching the scope loaded the Overview again")
		return status.Overview{}, nil
	}
	for _, scope := range []string{"app", "blog", ""} {
		next, cmd := m.Update(keyPress("p"))
		if m = next.(Model); m.overview.scope != scope || cmd != nil {
			t.Fatalf("scope = %q with a command: %v, want %q without one", m.overview.scope, cmd != nil, scope)
		}
	}
}

func TestOverviewScopeAcrossRefreshes(t *testing.T) {
	m := press(t, boardModel(t, 160, 40), "p", "p")
	before := screen(m)

	m = update(t, m, statusMsg{err: errors.New("aven exploded"), started: fixedNow})
	if m.overview.scope != "blog" || !strings.Contains(screen(m), "BLOG-2 Waiting for review") {
		t.Errorf("a failed refresh should keep the scoped frame, was:\n%s\nnow:\n%s", before, screen(m))
	}

	unreadable := testOverview()
	unreadable.Projects[1] = status.LoadedProject{Name: "blog", Err: errors.New("aven: locked")}
	m = update(t, m, statusMsg{overview: unreadable, started: fixedNow})
	if view := screen(m); m.overview.scope != "blog" || !strings.Contains(view, "✗ blog  aven: locked") {
		t.Errorf("a project that fails to load should stay in scope and show why:\n%s", view)
	}

	gone := testOverview()
	gone.Projects = gone.Projects[:1]
	m = update(t, m, statusMsg{overview: gone, started: fixedNow})
	if view := screen(m); m.overview.scope != "" || strings.Contains(view, "Pipeline · blog") || !strings.Contains(view, "coder  pid") {
		t.Errorf("a project that is gone should reset the scope to all projects:\n%s", view)
	}
}

func TestSelectedProjectRowKeepsItsBarColors(t *testing.T) {
	bar := "\x1b[34m████\x1b[0m"
	row := selectedRow(status.ProjectRow{Line: "  • ▌app  ~/src/app  " + bar + "  idle", Bar: bar}, 60)
	if !strings.Contains(row, bar) {
		t.Errorf("selected row lost the bar's colors: %q", row)
	}
	if got := lipgloss.Width(row); got != 60 {
		t.Errorf("selected row is %d cells wide, want 60", got)
	}
}
