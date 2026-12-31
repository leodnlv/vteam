package tui

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/viewport"
	"charm.land/lipgloss/v2"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/log"
)

// sidebarWidth is the width inside the sidebar pane's border.
const sidebarWidth = 32

type agentsState struct {
	list     []Agent
	selected int
	focusLog bool
	// runIndex indexes the selected agent's Logs; -1 follows the newest run.
	runIndex int
	view     viewport.Model
	follow   bool
	wrap     bool
	log      logFile
}

func newAgentsState() agentsState {
	view := newScrollView()
	view.Style = lipgloss.NewStyle().PaddingLeft(1)
	return agentsState{runIndex: -1, follow: true, wrap: true, view: view}
}

func (s agentsState) current() (Agent, bool) {
	if s.selected < 0 || s.selected >= len(s.list) {
		return Agent{}, false
	}
	return s.list[s.selected], true
}

func (s agentsState) logPath() string {
	a, ok := s.current()
	if !ok || len(a.Logs) == 0 {
		return ""
	}
	if s.runIndex < 0 || s.runIndex >= len(a.Logs) {
		return a.Logs[len(a.Logs)-1]
	}
	return a.Logs[s.runIndex]
}

func (s agentsState) onLatestRun() bool {
	a, ok := s.current()
	return ok && (s.runIndex < 0 || s.runIndex >= len(a.Logs)-1)
}

// reload replaces the agent list, keeping the selection on the same agent name and log, and rereads the shown log.
func (s agentsState) reload(list []Agent) agentsState {
	name, path := "", s.logPath()
	if a, ok := s.current(); ok {
		name = a.Name
	}
	s.list = list
	s.selected = min(s.selected, max(0, len(list)-1))
	for i, a := range list {
		if a.Name == name {
			s.selected = i
			break
		}
	}
	if s.runIndex >= 0 {
		s.runIndex = s.indexOf(name, path)
	}
	s.log = readLog(s.logPath(), s.log)
	return s
}

// indexOf finds the log at path among the selected agent's Logs, or the next newer one when it was pruned. It is -1
// for the newest run and when the selected agent is no longer the named one.
func (s agentsState) indexOf(agent, path string) int {
	a, ok := s.current()
	if !ok || a.Name != agent {
		return -1
	}
	i, _ := slices.BinarySearch(a.Logs, path)
	if i >= len(a.Logs)-1 {
		return -1
	}
	return i
}

func (s agentsState) selectAgent(i int) agentsState {
	s.selected = max(0, min(i, len(s.list)-1))
	s.runIndex = -1
	s.follow = true
	s.log = readLog(s.logPath(), s.log)
	return s
}

func (s agentsState) stepRun(dir int) agentsState {
	a, ok := s.current()
	if !ok || len(a.Logs) == 0 {
		return s
	}
	idx := s.runIndex
	if idx < 0 {
		idx = len(a.Logs) - 1
	}
	idx = max(0, idx+dir)
	if idx >= len(a.Logs)-1 {
		idx = -1
	}
	s.runIndex = idx
	s.follow = true
	s.log = readLog(s.logPath(), s.log)
	return s
}

// logPaneWidth is the width inside the log pane's border.
func (m Model) logPaneWidth() int {
	return max(10, m.width-sidebarWidth-4)
}

func (m Model) logBodyHeight() int {
	return max(1, m.bodyHeight()-2-len(m.cronBanner()))
}

// cronBanner is the line above the log saying the selected agent runs on cron, or nothing when its cron is off.
func (m Model) cronBanner() []string {
	a, ok := m.agents.current()
	if !ok || a.Cron == "" {
		return nil
	}
	if !m.schedulerRunning() {
		return []string{styleWarn.Render("◷ cron "+a.Cron+" paused · scheduler not running") + styleMuted.Render(" (S to start it)")}
	}
	now := m.deps.Now()
	text := styleCron.Render("◷ on cron ") + styleCron.Bold(true).Render(a.Cron)
	if desc := describeCron(a.Cron); desc != "" {
		text += styleCron.Render(" · " + desc)
	}
	if !a.NextRun.IsZero() {
		text += styleCron.Render(" · next "+log.FormatTimeOfDay(a.NextRun.Local(), now.Local())) +
			styleMuted.Render(" (in "+log.FormatAge(a.NextRun.Sub(now))+")")
	}
	return []string{text}
}

func (m Model) logRows() []string {
	width := m.logPaneWidth() - 2
	var rows []string
	for _, raw := range m.agents.log.lines {
		styled := colorizeLog(raw)
		if s := logSection.FindStringSubmatch(raw); s != nil {
			styled = section(s[1], width)
		}
		if m.agents.wrap {
			rows = append(rows, wrapHanging(styled, width, hangingIndent(raw))...)
		} else {
			rows = append(rows, styled)
		}
	}
	return rows
}

func (m Model) renderAgents() []string {
	height := m.bodyHeight()
	sidebar := m.renderSidebar(height)
	logPane := m.renderLogPane(height)
	lines := make([]string, height)
	for i := range lines {
		lines[i] = sidebar[i] + logPane[i]
	}
	return lines
}

func (m Model) renderSidebar(height int) []string {
	s := m.agents
	var lines []string
	for i, a := range s.list {
		glyph, age := styleMuted.Render("○"), styleMuted.Render(lastRunAge(a, m))
		switch {
		case a.Running != nil:
			glyph, age = styleLive.Render("●"), styleLive.Render(log.FormatAge(m.deps.Now().Sub(a.Running.Time())))
		case a.LoadError != "":
			glyph = styleFail.Render("✗")
		}
		if a.Cron != "" {
			clock := styleCron.Render("◷")
			if !m.schedulerRunning() {
				clock = styleWarn.Render("◷")
			}
			age = clock + " " + age
		}
		if n := len(a.Sessions); n > 0 {
			age = styleLive.Render(fmt.Sprintf("◆%d", n)) + " " + age
		}
		row := spread(" "+glyph+" "+log.Truncate(a.Name, sidebarWidth-12), age+" ", sidebarWidth)
		if i != s.selected {
			lines = append(lines, fit(row, sidebarWidth))
			continue
		}
		bar, fill := styleSelectBar, styleSelected
		if s.focusLog {
			bar, fill = styleSelectBarBlur, styleSelectedBlur
		}
		plain := fit(xansi.Strip(row), sidebarWidth)
		lines = append(lines, bar.Render("▌")+fill.Render(strings.TrimPrefix(plain, " ")))
	}

	if a, ok := s.current(); ok {
		lines = append(lines, "", " "+rule(sidebarWidth-2))
		for _, d := range m.agentDetails(a) {
			lines = append(lines, " "+d)
		}
	}
	count := styleMuted.Render(fmt.Sprintf(" %d ", len(s.list)))
	return pane(lines, sidebarWidth+2, height, !s.focusLog, tag("Agents", !s.focusLog), count)
}

func lastRunAge(a Agent, m Model) string {
	if len(a.Logs) == 0 {
		return "—"
	}
	started, ok := logStartedAt(a.Logs[len(a.Logs)-1])
	if !ok {
		return "—"
	}
	return log.FormatAge(m.deps.Now().Sub(started))
}

func (m Model) agentDetails(a Agent) []string {
	const labelWidth = 7
	valueWidth := sidebarWidth - 2 - labelWidth
	var lines []string
	field := func(label, value string) {
		for i, row := range strings.Split(xansi.Wrap(value, valueWidth, " /"), "\n") {
			if i > 0 {
				label = ""
			}
			lines = append(lines, styleMuted.Render(log.PadEnd(label, labelWidth))+row)
		}
	}
	if a.Running != nil {
		field("status", styleLive.Render("● running"))
		field("pid", strconv.Itoa(a.Running.PID))
	} else {
		field("status", styleMuted.Render("○ idle"))
	}
	switch {
	case a.Cron != "" && m.schedulerRunning():
		field("cron", styleCron.Render(a.Cron))
		if desc := describeCron(a.Cron); desc != "" {
			field("", styleMuted.Render(desc))
		}
		if !a.NextRun.IsZero() {
			field("next", styleCron.Render(log.FormatTimeOfDay(a.NextRun.Local(), m.deps.Now().Local())))
		}
	case a.Cron != "":
		field("cron", styleWarn.Render(a.Cron+" paused"))
		if desc := describeCron(a.Cron); desc != "" {
			field("", styleMuted.Render(desc))
		}
	case a.DefaultCron != "":
		field("cron", styleMuted.Render("off ("+a.DefaultCron+")"))
		if desc := describeCron(a.DefaultCron); desc != "" {
			field("", styleMuted.Render(desc))
		}
	case a.Runnable():
		field("cron", styleMuted.Render("off"))
	}
	for i, handle := range a.Sessions {
		label := ""
		if i == 0 {
			label = "open"
		}
		field(label, styleLive.Render("◆ ")+log.Truncate(handle, sidebarWidth-10))
	}
	if c := a.Config; c != nil {
		field("model", orDefault(c.Model, "default"))
		field("input", orDefault(c.Input, "—"))
		field("output", orDefault(c.Output, "generic"))
		field("flags", strings.Join([]string{
			flag(c.Worktree, "worktree"), flag(c.ReadOnly, "readOnly"), flag(c.AutoPR, "autoPR"),
			flag(c.ResolveThreads, "resolveThreads"), flag(c.Memory != nil, "memory"), flag(c.OnFinish != nil, "onFinish"),
		}, " "))
		if len(c.TaskFilter) > 0 {
			lines = append(lines, detailGroup("filter", taskFilterEntries(c.TaskFilter))...)
		}
		if c.ReviewFilter != nil {
			lines = append(lines, detailGroup("reviews", reviewFilterEntries(c.ReviewFilter))...)
		}
		if len(c.AllowedTools) > 0 {
			field("tools", strings.Join(c.AllowedTools, ", "))
		} else {
			field("tools", styleMuted.Render("default set"))
		}
		if len(c.DisallowedTools) > 0 {
			field("denied", strings.Join(c.DisallowedTools, ", "))
		}
	}
	if a.LoadError != "" {
		lines = append(lines, styleFail.Render(firstLine(a.LoadError)))
	}
	return lines
}

type groupEntry struct {
	key    string
	values []string
}

const maxGroupKeyWidth = 12

// detailGroup renders a nested setting as a header row with its entries indented under it,
// one value per row, so nothing is joined inline and wrapped mid-separator.
func detailGroup(label string, entries []groupEntry) []string {
	keyWidth := 0
	for _, e := range entries {
		keyWidth = max(keyWidth, xansi.StringWidth(e.key))
	}
	keyWidth = min(keyWidth, maxGroupKeyWidth) + 1
	const branchWidth = 2
	valueWidth := sidebarWidth - 2 - branchWidth - keyWidth
	lines := []string{styleMuted.Render(label)}
	for i, e := range entries {
		branch, trunk := "├ ", "│ "
		if i == len(entries)-1 {
			branch, trunk = "└ ", "  "
		}
		key := styleMuted.Render(log.PadEnd(log.Truncate(e.key, keyWidth-1), keyWidth))
		blank := strings.Repeat(" ", keyWidth)
		first := true
		for _, value := range e.values {
			for _, row := range strings.Split(xansi.Wrap(value, valueWidth, "-/"), "\n") {
				if first {
					lines = append(lines, styleRule.Render(branch)+key+row)
					first = false
					continue
				}
				lines = append(lines, styleRule.Render(trunk)+blank+row)
			}
		}
	}
	return lines
}

func taskFilterEntries(filter config.TaskFilter) []groupEntry {
	entries := make([]groupEntry, 0, len(filter))
	for _, key := range slices.Sorted(maps.Keys(filter)) {
		values := make([]string, 0, len(filter[key]))
		for _, v := range filter[key] {
			if v == "" {
				v = styleMuted.Render("(unset)")
			}
			values = append(values, v)
		}
		entries = append(entries, groupEntry{key, values})
	}
	return entries
}

func reviewFilterEntries(f *config.ReviewFilter) []groupEntry {
	authors := f.Authors
	if len(authors) == 0 {
		authors = []string{styleMuted.Render("(anyone)")}
	}
	entries := []groupEntry{{"authors", authors}}
	if f.Drafts {
		entries = append(entries, groupEntry{"drafts", []string{styleOK.Render("yes")}})
	}
	if len(f.SkipLabels) > 0 {
		entries = append(entries, groupEntry{"skip", f.SkipLabels})
	}
	return entries
}

func (m Model) renderLogPane(height int) []string {
	width := m.logPaneWidth() + 2
	focused := m.agents.focusLog
	a, ok := m.agents.current()
	path := m.agents.logPath()
	if !ok || path == "" {
		title, empty := tag("Log", focused), "no agents found"
		if ok {
			title, empty = tag(a.Name, focused), "no logs yet for "+styleBold.Render(a.Name)
		}
		var lines []string
		for _, b := range m.cronBanner() {
			lines = append(lines, " "+b, "")
		}
		return pane(append(lines, " "+styleMuted.Render(empty)), width, height, focused, title, "")
	}

	var parts []string
	if started, ok := logStartedAt(path); ok {
		parts = append(parts, log.FormatTimeOfDay(started.Local(), m.deps.Now().Local()))
	}
	parts = append(parts, m.runCounter(a))
	if m.agents.follow {
		parts = append(parts, styleOK.Render("following"))
	} else {
		parts = append(parts, styleWarn.Render("paused"))
	}
	if a.Running != nil && m.agents.onLatestRun() {
		parts = append(parts, styleLiveChip.Render(" ● live "))
	}
	if m.agents.wrap {
		parts = append(parts, styleMuted.Render("wrap"))
	} else {
		parts = append(parts, styleMuted.Render("nowrap"))
	}
	info := " " + strings.Join(parts, styleMuted.Render(" · ")) + " "

	var lines []string
	for _, b := range m.cronBanner() {
		lines = append(lines, " "+b)
	}
	lines = append(lines, strings.Split(m.agents.view.View(), "\n")...)
	return pane(lines, width, height, focused, tag(a.Name, focused), info)
}

// runCounter shows which run is on screen; it stands out in yellow when that is not the newest one.
func (m Model) runCounter(a Agent) string {
	total := len(a.Logs)
	index := total
	if m.agents.runIndex >= 0 && m.agents.runIndex < total {
		index = m.agents.runIndex + 1
	}
	label := fmt.Sprintf("run %d/%d", index, total)
	if index < total {
		return styleWarn.Bold(true).Render(label)
	}
	return styleMuted.Render(label)
}

var (
	logGutter  = regexp.MustCompile(`^ (\d{1,2}:\d\d(?::\d\d)?)( │ |  )(\S)(.*)$`)
	logBar     = regexp.MustCompile(`^(\s+│)(.*)$`)
	logDetail  = regexp.MustCompile(`^(\s+)(\S+)(\s{2,})(.*)$`)
	logTool    = regexp.MustCompile(`^(\s)(\S+)(.*)$`)
	logSection = regexp.MustCompile(`^▍ (.*?)  (─{3,})$`)
)

var glyphStyles = map[string]lipgloss.Style{
	"•": styleInfo,
	"✓": styleOK,
	"✗": styleFail,
	"!": styleWarn,
	"⚙": styleTool,
	"❯": styleClaude,
}

// colorizeLog restores the colors that run logs lose when written to disk, keyed on each line's glyph.
// It also reads logs written before the timeline gutter (" 00:12  • ") and the ▍ sections ("━━ Setup ━━").
func colorizeLog(line string) string {
	switch {
	case strings.HasPrefix(line, "━━"):
		return styleSection.Render(line)
	case logSection.MatchString(line):
		s := logSection.FindStringSubmatch(line)
		return styleMarker.Render("▍") + " " + styleSection.Render(s[1]) + "  " + styleRule.Render(s[2])
	case strings.HasPrefix(line, "vteam ▸"):
		return styleBrand.Render("vteam ▸") + styleBold.Render(strings.TrimPrefix(line, "vteam ▸"))
	case strings.HasPrefix(line, "✓ "):
		return styleFinishedOK.Render(line)
	case strings.HasPrefix(line, "✗ "):
		return styleFinishedError.Render(line)
	}
	if g := logGutter.FindStringSubmatch(line); g != nil {
		clock, sep, glyph, rest := g[1], g[2], g[3], g[4]
		switch glyph {
		case "⚙":
			if t := logTool.FindStringSubmatch(rest); t != nil {
				rest = t[1] + styleToolName.Render(t[2]) + styleMuted.Render(t[3])
			}
		case "!":
			rest = styleWarn.Render(rest)
		case "✗":
			rest = styleFail.Render(rest)
		}
		paint, ok := glyphStyles[glyph]
		if !ok {
			paint = lipgloss.NewStyle()
		}
		return " " + styleMuted.Render(clock) + styleRule.Render(sep) + paint.Render(glyph) + rest
	}
	if b := logBar.FindStringSubmatch(line); b != nil {
		return styleRule.Render(b[1]) + colorizeDetail(b[2])
	}
	return colorizeDetail(line)
}

func colorizeDetail(line string) string {
	if strings.HasPrefix(strings.TrimLeft(line, " "), "✗") {
		return styleFail.Render(line)
	}
	if d := logDetail.FindStringSubmatch(line); d != nil {
		return d[1] + styleMuted.Render(d[2]) + d[3] + d[4]
	}
	return line
}

// hangingIndent lines continuation rows up under the text after a log line's clock and glyph.
func hangingIndent(raw string) int {
	if g := logGutter.FindStringSubmatch(raw); g != nil {
		return 1 + lipgloss.Width(g[1]) + lipgloss.Width(g[2]) + lipgloss.Width(g[3]) + 1
	}
	if strings.HasPrefix(raw, "━━") || logSection.MatchString(raw) {
		return -1
	}
	if b := logBar.FindStringSubmatch(raw); b != nil {
		return lipgloss.Width(b[1]) + len(b[2]) - len(strings.TrimLeft(b[2], " "))
	}
	return len(raw) - len(strings.TrimLeft(raw, " "))
}

// wrapHanging wraps a styled line to width, indenting continuation rows by indent. indent < 0 never wraps.
func wrapHanging(styled string, width, indent int) []string {
	if indent < 0 || lipgloss.Width(styled) <= width {
		return []string{styled}
	}
	if indent >= width/2 {
		indent = 0
	}
	rows := []string{xansi.Truncate(styled, width, "")}
	rest := xansi.TruncateLeft(styled, width, "")
	pad := strings.Repeat(" ", indent)
	for _, r := range strings.Split(xansi.Hardwrap(rest, width-indent, true), "\n") {
		rows = append(rows, pad+r)
	}
	return rows
}
