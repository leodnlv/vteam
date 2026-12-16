package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/lipgloss/v2"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/palette"
)

func (m Model) renderHeader() []string {
	parts := []string{gradient(" vteam ▸ ", styleOnBrand, true, palette.Brand, palette.Accent)}
	for i, name := range tabNames {
		label := fmt.Sprintf(" %d %s ", i+1, name)
		if Tab(i) == m.tab {
			parts = append(parts, styleTabActive.Render(label))
		} else {
			parts = append(parts, styleTab.Render(label))
		}
	}
	left := " " + strings.Join(parts, " ")
	headerRule := gradient(strings.Repeat("━", max(0, m.width)), lipgloss.NewStyle(), false, palette.Brand, palette.Accent, palette.Cron)
	return []string{band(spread(left, m.projectLabel(), m.width), m.width), headerRule}
}

func (m Model) projectLabel() string {
	p := m.deps.Project
	source := " (dir)"
	if p.FromAven {
		source = " (aven)"
	}
	parts := []string{styleBold.Render(p.Name) + styleMuted.Render(source)}
	if p.Label != "" {
		parts = append(parts, styleMuted.Render("label "+p.Label))
	}
	if p.Branch != "" {
		parts = append(parts, styleBranch.Render("⎇")+" "+p.Branch)
	}
	return strings.Join(parts, styleMuted.Render(" · ")) + " "
}

// hints are the footer's key hints for what is on screen.
func (m Model) hints() []key.Binding {
	global := []key.Binding{relabel(keys.Tabs, "1-4", "tabs"), relabel(keys.Help, "?", "help"), relabel(keys.Quit, "q", "quit")}
	scrollKeys := relabel(keys.Down, "j/k", "scroll")
	if m.help {
		return []key.Binding{scrollKeys, relabel(keys.Cancel, "?/esc", "close help")}
	}
	if m.dialog.kind != dialogNone {
		switch m.dialog.kind {
		case dialogMenu:
			return []key.Binding{relabel(keys.Down, "j/k", "move"), relabel(keys.Confirm, "⏎", "choose"), relabel(keys.Cancel, "esc", "close")}
		case dialogConfirm:
			return []key.Binding{relabel(keys.Confirm, "⏎", "run"), keys.Cancel}
		case dialogRun:
			switch m.dialog.runView {
			case runPickTask:
				return []key.Binding{relabel(keys.Confirm, "⏎", "choose"), relabel(keys.TaskDown, "↑/↓", "move"), relabel(keys.Cancel, "esc", "back")}
			case runEditFocus:
				return []key.Binding{relabel(keys.Confirm, "⏎", "save"), keys.NewLine, relabel(keys.Cancel, "esc", "discard")}
			}
			run := []key.Binding{relabel(keys.Confirm, "⏎", "run")}
			if m.dialog.picker.enabled {
				run = append(run, keys.PickTask)
			}
			return append(run, keys.EditFocus, keys.Interactive, keys.Cancel)
		case dialogStop:
			return []key.Binding{relabel(keys.Confirm, "⏎", "stop"), relabel(keys.Down, "j/k", "choose"), keys.Cancel}
		case dialogCleanSessions:
			return []key.Binding{relabel(keys.Confirm, "⏎", "clean up"), relabel(keys.Down, "j/k", "choose"), keys.Cancel}
		case dialogStage:
			return []key.Binding{relabel(keys.Down, "j/k", "move"), relabel(keys.StageNext, "h/l", "stage"), relabel(keys.Cancel, "esc", "close")}
		default:
			return []key.Binding{keys.Confirm, keys.SaveDefault, keys.Cancel}
		}
	}
	if m.tab == TabAgents {
		focus := []key.Binding{relabel(keys.Down, "j/k", "select"), relabel(keys.Actions, "space", "actions"), relabel(keys.FocusLog, "tab/l/⏎", "open log")}
		if m.agents.focusLog {
			focus = []key.Binding{scrollKeys, relabel(keys.FocusSidebar, "tab/h", "agents"), relabel(keys.Bottom, "G", "follow")}
		}
		return append(append(focus, relabel(keys.PrevRun, "p/n", "prev/next run"), relabel(keys.Wrap, "w", "wrap")), global...)
	}
	scrolling := []key.Binding{scrollKeys, relabel(keys.GG, "gg/G", "top/bottom")}
	if m.tab == TabOverview && m.hasBoard() {
		scrolling = []key.Binding{relabel(keys.StageNext, "h/l", "stage"), relabel(keys.OpenStage, "⏎", "tasks"), relabel(keys.Scope, "p", "scope"), scrollKeys}
	}
	if m.tab == TabOverview {
		scrolling = append(scrolling, relabel(keys.Window, "t", "24h/7d"), relabel(keys.CleanSessions, "c", "clean sessions"))
	}
	return append(scrolling, global...)
}

// newHelp renders key bindings in the footer's colors. Its width stays unset because help.Model's own
// cut keeps adding items when the "…" lands exactly on the limit; the footer truncates instead.
func newHelp() help.Model {
	h := help.New()
	h.ShortSeparator = "  "
	h.Styles = help.Styles{
		Ellipsis:  styleMuted,
		ShortKey:  styleKey,
		ShortDesc: styleMuted,
		FullKey:   styleKey,
		FullDesc:  lipgloss.NewStyle(),
	}
	return h
}

func (m Model) statusText() string {
	if t := m.toastText(); t != "" {
		return t
	}
	if m.tab != TabOverview && !m.help {
		running := 0
		for _, a := range m.agents.list {
			if a.Running != nil {
				running++
			}
		}
		parts := []string{styleMuted.Render("○ idle")}
		if running > 0 {
			parts[0] = styleLive.Render(fmt.Sprintf("● %d running", running))
		}
		switch crons := m.enabledCrons(); {
		case crons > 0 && m.schedulerRunning():
			parts = append(parts, styleCron.Render(fmt.Sprintf("◷ %d on cron", crons)))
		case crons > 0:
			parts = append(parts, styleWarn.Render(fmt.Sprintf("◷ %d paused", crons)))
		}
		return strings.Join(parts, styleMuted.Render(" · "))
	}
	if m.overview.err != "" {
		return styleFail.Render("✗ " + m.overview.err)
	}
	if m.overview.updated.IsZero() {
		return ""
	}
	return styleMuted.Render("updated " + log.FormatWallClock(m.overview.updated))
}

func (m Model) renderFooter() []string {
	left, right := " "+newHelp().ShortHelpView(m.hints()), m.statusText()+" "
	if room := m.width - lipgloss.Width(right) - 2; lipgloss.Width(left) > room {
		left = xansi.Truncate(left, max(0, room), "…")
	}
	return []string{rule(m.width), band(spread(left, right, m.width), m.width)}
}

var helpGroups = []struct {
	title    string
	bindings []key.Binding
}{
	{"Global", []key.Binding{keys.Tabs, keys.Refresh, keys.Help, keys.Quit}},
	{"Scrolling", []key.Binding{
		relabel(keys.Down, "j k  ↓ ↑", "line down / up"),
		relabel(keys.HalfPageDown, "ctrl+d ctrl+u", "half page down / up"),
		relabel(keys.GG, "gg  G", "top / bottom"),
	}},
	{"Overview tab", []key.Binding{keys.StageNext, keys.StagePrev, keys.OpenStage, keys.Scope, keys.ScopeBack, keys.Window, keys.CleanSessions}},
	{"Agents tab", []key.Binding{
		relabel(keys.Down, "j k", "select agent (sidebar) or scroll log"),
		keys.SwitchPane, keys.FocusLog, keys.FocusSidebar,
		relabel(keys.PrevRun, "p  n", "previous (older) / next (newer) run"),
		keys.Actions, keys.Run, keys.StopRun, keys.Cron, keys.StopCron, keys.StartScheduler, keys.Follow, keys.Wrap,
	}},
}

// helpLines renders every group's bindings with bubbles/help, with the key column the same width in all groups.
func helpLines() []string {
	keyWidth := 0
	for _, g := range helpGroups {
		for _, b := range g.bindings {
			keyWidth = max(keyWidth, lipgloss.Width(b.Help().Key))
		}
	}
	h := newHelp()
	var lines []string
	for i, g := range helpGroups {
		if i > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, section(g.title, 50))
		padded := make([]key.Binding, len(g.bindings))
		for j, b := range g.bindings {
			padded[j] = relabel(b, log.PadEnd(b.Help().Key, keyWidth+1), b.Help().Desc)
		}
		for _, line := range strings.Split(h.FullHelpView([][]key.Binding{padded}), "\n") {
			lines = append(lines, "  "+line)
		}
	}
	return append(lines, "", styleMuted.Render("press ? or esc to close"))
}

// syncHelp sizes the help overlay's viewport to its content, capped so the box fits the body; j/k scroll the rest.
func (m Model) syncHelp() Model {
	lines := helpLines()
	width := 0
	for _, line := range lines {
		width = max(width, lipgloss.Width(line))
	}
	height := min(len(lines), max(1, m.bodyHeight()-styleHelpBox.GetVerticalFrameSize()))
	fill(&m.helpView, lines, width, height)
	return m
}

func (m Model) helpBox() string {
	return styleHelpBox.Render(m.helpView.View())
}
