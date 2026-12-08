package tui

import (
	"charm.land/lipgloss/v2"
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/status"
)

func boardTask(project, ref, title string, stage status.Stage, age time.Duration) status.BoardTask {
	return status.BoardTask{
		Project: project, Stage: stage, Created: fixedNow.Add(-age), MaxRetries: 3, Ready: true, Routed: true,
		Task: model.Task{Ref: ref, Title: title, Severity: model.SeverityMedium, Metadata: map[string]string{"found-by": "improver"}},
	}
}

func testBoard() status.Board {
	stuck := boardTask("app", "APP-4", "Tried too often", status.StageTodo, time.Hour)
	stuck.RetryCount = 3
	active := boardTask("app", "APP-5", "Being fixed", status.StageActive, time.Hour)
	active.ClaimedBy = "coder"
	review := boardTask("blog", "BLOG-2", "Waiting for review", status.StagePROpen, 50*time.Hour)
	review.PROpened = fixedNow.Add(-30 * time.Hour)
	review.Metadata["pr-url"] = "https://github.com/o/blog/pull/12"
	merged := boardTask("app", "APP-9", "Shipped", status.StageClosed, 90*time.Hour)
	merged.Outcome = "merged"
	paint := func(s string) string { return s }
	return status.Board{
		SchedulerRunning: true,
		Projects: []status.BoardProject{
			{Name: "app", Row: "  ● ▌app   ~/src/app   1 running", Paint: paint, Sections: []string{"\n▍ Awaiting merge (0)  ───"}},
			{Name: "blog", Row: "  • ▌blog  ~/src/blog  idle", Paint: paint, Sections: []string{"\n▍ Awaiting merge (1)  ───\n  • BLOG-2 Waiting for review"}},
		},
		Agents: []status.BoardAgent{
			{Project: "app", Name: "improver", Role: status.RoleFinder, State: status.AgentCron, Next: fixedNow.Add(8 * time.Minute)},
			{Project: "app", Name: "coder", Role: status.RoleBuilder, State: status.AgentRunning, Since: fixedNow.Add(-4 * time.Minute), Target: "APP-5"},
			{Project: "blog", Name: "reviewer", Role: status.RoleReviewer, State: status.AgentCron, Next: fixedNow.Add(14 * time.Minute)},
			{Project: "blog", Name: "merge-ensurer", Role: status.RoleEnsurer},
		},
		Tasks: []status.BoardTask{
			boardTask("app", "APP-1", "Fresh finding", status.StageInbox, time.Hour),
			boardTask("blog", "BLOG-1", "Old finding", status.StageInbox, 30*time.Hour),
			boardTask("app", "APP-3", "Ready to go", status.StageTodo, 2*time.Hour),
			stuck, active, review, merged,
		},
	}
}

func boardModel(t *testing.T, width, height int) Model {
	t.Helper()
	m := newTestModel(t, func(context.Context) ([]string, error) { return nil, nil })
	m = update(t, m, tea.WindowSizeMsg{Width: width, Height: height})
	m = update(t, m, statusMsg{overview: status.Overview{
		Banner:   "banner",
		Sections: []string{"\n▍ Running  ───", "  · nothing running"},
		Board:    testBoard(),
	}, started: fixedNow})
	return press(t, m, "2")
}

func TestOverviewDrawsProjectsAndThePipeline(t *testing.T) {
	m := boardModel(t, 160, 40)
	view := screen(m)
	if os.Getenv("VTEAM_SHOW_OVERVIEW") != "" {
		t.Log("\n" + view)
	}
	for _, want := range []string{
		"Projects (2)", "▌app   ~/src/app", "Pipeline",
		"Inbox 2", "Todo 2", "Active 1", "PR open 1", "Closed 1",
		"! 1 older than 24h", "• 1 pickable now", "✗ 1 at max retries", "● 1 headless", "● ▌coder APP-5",
		"◷ review in 14m", "✓ 1 merged", "▌improver", "Running", "h/l stage",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q in:\n%s", want, view)
		}
	}
}

func TestOverviewStageDialogListsTheFocusedStage(t *testing.T) {
	m := press(t, boardModel(t, 160, 40), "l", "enter")
	view := screen(m)
	for _, want := range []string{"Todo  2 tasks", "APP-3 [medium] Ready to go", "max retries (3/3)"} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q in:\n%s", want, view)
		}
	}
	if strings.Contains(view, "Fresh finding") {
		t.Errorf("the Todo dialog lists an inbox task:\n%s", view)
	}
	m = press(t, m, "l")
	if view := screen(m); !strings.Contains(view, "Active  1 tasks") || !strings.Contains(view, "● coder") {
		t.Errorf("l in the dialog should switch to Active:\n%s", view)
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
	if !strings.Contains(view, "Pipeline · app") || !strings.Contains(view, "Inbox 1") || strings.Contains(view, "reviewer") {
		t.Errorf("scoped view:\n%s", view)
	}
	if strings.Contains(view, "nothing running") || !strings.Contains(view, "Awaiting merge (0)") {
		t.Errorf("scoped view should show only app's sections:\n%s", view)
	}
	if view := screen(press(t, m, "p")); !strings.Contains(view, "Awaiting merge (1)") || !strings.Contains(view, "BLOG-2 Waiting for review") {
		t.Errorf("blog's sections:\n%s", view)
	}
	if m = press(t, m, "p", "p"); m.overview.scope != "" {
		t.Errorf("scope after a full cycle = %q, want all", m.overview.scope)
	}
}

func TestSelectedProjectRowKeepsItsBarColors(t *testing.T) {
	bar := "\x1b[34m████\x1b[0m"
	p := status.BoardProject{Name: "app", Row: "  • ▌app  ~/src/app  " + bar + "  idle", Bar: bar}
	row := selectedRow(p, 60)
	if !strings.Contains(row, bar) {
		t.Errorf("selected row lost the bar's colors: %q", row)
	}
	if got := lipgloss.Width(row); got != 60 {
		t.Errorf("selected row is %d cells wide, want 60", got)
	}
}
