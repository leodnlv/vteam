package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/schedule"
	"github.com/leodnlv/vteam/internal/status"
)

var fixedNow = time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)

func newTestModel(t *testing.T, render func(context.Context) ([]string, error)) Model {
	t.Helper()
	m := New(context.Background(), Deps{
		Project: Project{Name: "my-app", FromAven: true, Label: "vteam", Branch: "main"},
		RenderStatus: func(ctx context.Context, _ time.Duration) (status.Overview, error) {
			lines, err := render(ctx)
			return overviewOf(lines), err
		},
		ForgetTasks:  func() {},
		Agents:       func(time.Time) []Agent { return nil },
		LoadConfig:   func() (*config.Config, error) { return nil, errors.New("no config") },
		SchedulerPID: func() int { return 0 },
		Now:          func() time.Time { return fixedNow },
	})
	return update(t, m, tea.WindowSizeMsg{Width: 100, Height: 20})
}

// schedulerRows are the rows overviewOf shows above its lines: the section heading and the scheduler's state.
const schedulerRows = 2

// overviewOf is an Overview of no projects, which shows only the Scheduler section, with a cron named after each line
// but the first (the banner).
func overviewOf(lines []string) status.Overview {
	var o status.Overview
	for _, line := range lines[min(1, len(lines)):] {
		o.Jobs = append(o.Jobs, schedule.Job{Name: line})
	}
	return o
}

func overviewModel(t *testing.T, render func(context.Context) ([]string, error)) Model {
	t.Helper()
	return press(t, newTestModel(t, render), "2")
}

func update(t *testing.T, m Model, msg tea.Msg) Model {
	t.Helper()
	next, _ := m.Update(msg)
	return next.(Model)
}

// keyPress builds the key press whose String() is name, e.g. "j", "G", "ctrl+d", "space", "enter".
func keyPress(name string) tea.KeyPressMsg {
	named := map[string]rune{
		"enter": tea.KeyEnter, "esc": tea.KeyEscape, "tab": tea.KeyTab, "backspace": tea.KeyBackspace,
		"up": tea.KeyUp, "down": tea.KeyDown, "left": tea.KeyLeft, "right": tea.KeyRight,
		"home": tea.KeyHome, "end": tea.KeyEnd, "pgup": tea.KeyPgUp, "pgdown": tea.KeyPgDown,
	}
	switch {
	case name == "space":
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	case strings.HasPrefix(name, "ctrl+"):
		return tea.KeyPressMsg{Code: rune(name[len("ctrl+")]), Mod: tea.ModCtrl}
	}
	if code, ok := named[name]; ok {
		return tea.KeyPressMsg{Code: code}
	}
	r := []rune(name)[0]
	return tea.KeyPressMsg{Code: r, Text: name}
}

func press(t *testing.T, m Model, keys ...string) Model {
	t.Helper()
	for _, k := range keys {
		msg := keyPress(k)
		if got := msg.String(); got != k {
			t.Fatalf("keyPress(%q).String() = %q", k, got)
		}
		m = update(t, m, msg)
	}
	return m
}

func screen(m Model) string {
	return xansi.Strip(m.View().Content)
}

func statusLines(n int) []string {
	lines := []string{"vteam ▸ status   banner"}
	for i := range n {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	return lines
}

func TestHeaderShowsTabsAndProject(t *testing.T) {
	m := newTestModel(t, nil)
	first := strings.Split(screen(m), "\n")[0]
	for _, want := range []string{"vteam ▸", "1 Agents", "2 Overview", "3 Info", "my-app (aven)", "label vteam", "⎇ main"} {
		if !strings.Contains(first, want) {
			t.Errorf("header %q is missing %q", first, want)
		}
	}
}

func TestViewFillsTheTerminalExactly(t *testing.T) {
	m := newTestModel(t, nil)
	m = update(t, m, statusMsg{overview: overviewOf(statusLines(50)), started: fixedNow})
	lines := strings.Split(screen(m), "\n")
	if len(lines) != 20 {
		t.Fatalf("got %d lines, want 20", len(lines))
	}
	for i, l := range lines {
		if w := xansi.StringWidth(l); w > 100 {
			t.Errorf("line %d is %d cells wide", i, w)
		}
	}
}

func TestOverviewDropsBannerAndShowsStatus(t *testing.T) {
	m := overviewModel(t, nil)
	m = update(t, m, statusMsg{overview: status.Overview{Projects: []status.LoadedProject{{Name: "app"}}}, started: fixedNow})
	out := screen(m)
	if strings.Contains(out, "vteam ▸ status") {
		t.Error("status banner should be dropped; the header replaces it")
	}
	if !strings.Contains(out, "▍ Running") || !strings.Contains(out, "updated 10:00:00") {
		t.Errorf("overview is missing status content:\n%s", out)
	}
}

func TestRefreshErrorKeepsLastFrame(t *testing.T) {
	m := overviewModel(t, nil)
	m = update(t, m, statusMsg{overview: overviewOf(statusLines(3)), started: fixedNow})
	m = update(t, m, statusMsg{err: errors.New("aven exploded\nstack"), started: fixedNow})
	out := screen(m)
	if !strings.Contains(out, "line 2") || !strings.Contains(out, "✗ aven exploded") || strings.Contains(out, "stack") {
		t.Errorf("want last frame plus first error line:\n%s", out)
	}
}

func TestTabSwitching(t *testing.T) {
	m := newTestModel(t, nil)
	if m.tab != TabAgents {
		t.Fatalf("start tab = %v, want Agents", m.tab)
	}
	cases := []struct {
		key  string
		want Tab
	}{{"2", TabOverview}, {"3", TabInfo}, {"tab", TabInfo}, {"shift+tab", TabInfo}, {"4", TabAbout}, {"1", TabAgents}}
	for _, c := range cases {
		m = press(t, m, c.key)
		if m.tab != c.want {
			t.Fatalf("after %q tab = %v, want %v", c.key, m.tab, c.want)
		}
	}
}

func TestTabTogglesAgentsFocus(t *testing.T) {
	m := newTestModel(t, nil)
	for i, want := range []bool{true, false, true} {
		key := "tab"
		if i == 1 {
			key = "shift+tab"
		}
		m = press(t, m, key)
		if m.tab != TabAgents || m.agents.focusLog != want {
			t.Fatalf("after %q: tab = %v, focusLog = %v, want focusLog %v", key, m.tab, m.agents.focusLog, want)
		}
	}
}

func TestOverviewScrollingClampsAndSupportsVimKeys(t *testing.T) {
	m := overviewModel(t, nil)
	m = update(t, m, statusMsg{overview: overviewOf(statusLines(50 - schedulerRows)), started: fixedNow})
	maxOffset := 50 - m.bodyHeight()

	m = press(t, m, "j", "j")
	if m.overview.view.YOffset() != 2 {
		t.Fatalf("j j offset = %d", m.overview.view.YOffset())
	}
	m = press(t, m, "G")
	if m.overview.view.YOffset() != maxOffset {
		t.Fatalf("G offset = %d, want %d", m.overview.view.YOffset(), maxOffset)
	}
	m = press(t, m, "k")
	if m.overview.view.YOffset() != maxOffset-1 {
		t.Fatalf("k after G offset = %d, want %d", m.overview.view.YOffset(), maxOffset-1)
	}
	m = press(t, m, "g", "g")
	if m.overview.view.YOffset() != 0 {
		t.Fatalf("gg offset = %d", m.overview.view.YOffset())
	}
	m = press(t, m, "ctrl+d")
	if m.overview.view.YOffset() != m.bodyHeight()/2 {
		t.Fatalf("ctrl+d offset = %d", m.overview.view.YOffset())
	}
}

func TestHelpOverlayTogglesAndSwallowsKeys(t *testing.T) {
	m := newTestModel(t, nil)
	m = press(t, m, "?")
	if !m.help || !strings.Contains(screen(m), "toggle this help") {
		t.Fatal("? should open help")
	}
	m = press(t, m, "2")
	if m.tab != TabAgents {
		t.Fatal("keys behind the help overlay should be ignored")
	}
	m = press(t, m, "esc")
	if m.help {
		t.Fatal("esc should close help")
	}
}

func TestHelpOverlayScrollsWhenTallerThanTheBody(t *testing.T) {
	m := press(t, newTestModel(t, nil), "?")
	if out := screen(m); !strings.Contains(out, "▍ Global") || strings.Contains(out, "press ? or esc to close") {
		t.Fatalf("a 20-row terminal should show the top of the help and cut the rest:\n%s", out)
	}
	m = press(t, m, "G")
	if out := screen(m); !strings.Contains(out, "press ? or esc to close") || strings.Contains(out, "▍ Global") {
		t.Fatalf("G should scroll the help to its end:\n%s", out)
	}
	m = press(t, m, "g", "g", "j")
	if m.helpView.YOffset() != 1 || !m.help {
		t.Fatalf("gg j offset = %d, help open = %v", m.helpView.YOffset(), m.help)
	}
	m = press(t, m, "?", "?")
	if m.helpView.YOffset() != 0 {
		t.Fatal("reopening help should start at the top")
	}
}

func TestQuitKeys(t *testing.T) {
	for _, key := range []string{"q", "ctrl+c"} {
		_, cmd := newTestModel(t, nil).Update(keyPress(key))
		if cmd == nil {
			t.Fatalf("%q returned no command", key)
		}
		if _, ok := cmd().(tea.QuitMsg); !ok {
			t.Errorf("%q did not quit", key)
		}
	}
}

func wheel(t *testing.T, m Model, button tea.MouseButton, times int) Model {
	t.Helper()
	for range times {
		m = update(t, m, tea.MouseWheelMsg{Button: button})
	}
	return m
}

func TestViewEnablesMouseWheel(t *testing.T) {
	if mode := newTestModel(t, nil).View().MouseMode; mode != tea.MouseModeCellMotion {
		t.Fatalf("MouseMode = %v, want cell motion", mode)
	}
}

func TestMouseWheelScrollsTheActiveTab(t *testing.T) {
	m := overviewModel(t, nil)
	m = update(t, m, statusMsg{overview: overviewOf(statusLines(50)), started: fixedNow})
	m = wheel(t, m, tea.MouseWheelDown, 2)
	if m.overview.view.YOffset() != 6 {
		t.Fatalf("two wheel notches down offset = %d, want 6", m.overview.view.YOffset())
	}
	m = wheel(t, m, tea.MouseWheelUp, 1)
	if m.overview.view.YOffset() != 3 {
		t.Fatalf("wheel up offset = %d, want 3", m.overview.view.YOffset())
	}
}

func TestMouseWheelScrollsTheHelpOverlayNotTheTab(t *testing.T) {
	m := overviewModel(t, nil)
	m = update(t, m, statusMsg{overview: overviewOf(statusLines(50)), started: fixedNow})
	m = wheel(t, press(t, m, "?"), tea.MouseWheelDown, 1)
	if m.helpView.YOffset() != 3 || m.overview.view.YOffset() != 0 {
		t.Fatalf("help offset = %d, overview offset = %d", m.helpView.YOffset(), m.overview.view.YOffset())
	}
}

func TestOverviewWindowKeyCyclesThePipelineWindow(t *testing.T) {
	var windows []time.Duration
	m := newTestModel(t, nil)
	m.deps.RenderStatus = func(_ context.Context, w time.Duration) (status.Overview, error) {
		windows = append(windows, w)
		return overviewOf([]string{"banner", fmt.Sprintf("window %s", w)}), nil
	}
	m = press(t, m, "2")

	if m.overview.window != 7*24*time.Hour {
		t.Fatalf("default window = %v, want 7 days", m.overview.window)
	}
	for _, want := range []time.Duration{24 * time.Hour, 7 * 24 * time.Hour} {
		next, cmd := m.Update(keyPress("t"))
		m = next.(Model)
		m = update(t, m, cmd())
		if got := windows[len(windows)-1]; got != want {
			t.Fatalf("window = %v, want %v", got, want)
		}
		if view := screen(m); !strings.Contains(view, fmt.Sprintf("window %s", want)) {
			t.Errorf("view does not show the %v render:\n%s", want, view)
		}
	}
	if !strings.Contains(screen(m), "t 24h/7d") {
		t.Errorf("footer should hint the window key:\n%s", screen(m))
	}
}

func TestOverviewRefreshForgetsCachedTasks(t *testing.T) {
	var calls []string
	m := newTestModel(t, func(context.Context) ([]string, error) {
		calls = append(calls, "render")
		return statusLines(3), nil
	})
	m.deps.ForgetTasks = func() { calls = append(calls, "forget") }
	m = press(t, m, "2")
	for _, tt := range []struct {
		name string
		msg  tea.Msg
		want string
	}{
		{"ctrl+r", keyPress("ctrl+r"), "forget render"},
		{"cleaned sessions", sessionsCleanedMsg{}, "forget render"},
		{"window switch", keyPress("t"), "render"},
		{"periodic refresh", nil, "render"},
	} {
		if tt.msg == nil {
			tt.msg = statusTickMsg{gen: m.overview.gen}
		}
		calls = nil
		next, cmd := m.Update(tt.msg)
		m = update(t, next.(Model), cmd())
		if got := strings.Join(calls, " "); got != tt.want {
			t.Errorf("%s: calls = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestOverviewDropsResultsOfARetiredRefreshLoop(t *testing.T) {
	m := overviewModel(t, func(context.Context) ([]string, error) { return statusLines(3), nil })
	stale := m.fetchStatus().(statusMsg)
	m, _ = m.restartStatus()

	next, cmd := m.Update(statusMsg{gen: stale.gen, overview: overviewOf([]string{"banner", "stale"}), started: fixedNow})
	if cmd != nil || strings.Contains(screen(next.(Model)), "stale") {
		t.Error("a result from before the restart should be dropped without scheduling another tick")
	}
	if _, cmd := m.Update(statusTickMsg{gen: stale.gen}); cmd != nil {
		t.Error("a tick from the retired loop should not fetch")
	}
}
