package tui

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/status"
)

const (
	arrowWidth        = 2
	minStageWidth     = 14
	agentCellWidth    = 22
	stageDialogWidth  = 120
	stageDialogChrome = 8
	staleAfter        = 24 * time.Hour
	panePadX          = 2
	panePadY          = 1
)

// agentGroups place each role's agents above the stages they act on, spanning span stages from first.
var agentGroups = []struct {
	first, span int
	roles       []status.Role
}{
	{0, 1, []status.Role{status.RoleFinder, status.RoleOther}},
	{1, 2, []status.Role{status.RoleBuilder}},
	{3, 1, []status.Role{status.RoleAuthor, status.RoleReviewer, status.RoleFixer}},
	{4, 1, []status.Role{status.RoleEnsurer}},
}

const allProjects = "All projects"

// gates are the stages a human moves tasks into: triage to todo, and merging (or closing) a PR.
var gates = []status.Stage{status.StageTodo, status.StageClosed}

func (m Model) hasBoard() bool { return len(m.overview.board.Projects) > 0 }

// multiProject is true when rows need a project tick: every project is shown and there is more than one.
func (m Model) multiProject() bool {
	return m.overview.scope == "" && len(m.overview.board.Projects) > 1
}

func (m Model) projectPaint(name string) func(string) string {
	for _, p := range m.overview.board.Projects {
		if p.Name == name {
			return p.Paint
		}
	}
	return func(s string) string { return styleMuted.Render(s) }
}

func (m Model) tick(project string) string {
	if !m.multiProject() {
		return ""
	}
	return m.projectPaint(project)("▌")
}

func (m Model) inScope(project string) bool {
	return m.overview.scope == "" || m.overview.scope == project
}

// scopedSections are the sections after Projects, over every project or only the scoped one.
func (m Model) scopedSections() []string {
	for _, p := range m.overview.board.Projects {
		if m.overview.scope != "" && p.Name == m.overview.scope {
			return p.Sections
		}
	}
	return m.overview.sections
}

func (m Model) scopedAgents() []status.BoardAgent {
	var out []status.BoardAgent
	for _, a := range m.overview.board.Agents {
		if m.inScope(a.Project) {
			out = append(out, a)
		}
	}
	return out
}

func (m Model) stageTasks(s status.Stage) []status.BoardTask {
	var out []status.BoardTask
	for _, t := range m.overview.board.Tasks {
		if t.Stage == s && m.inScope(t.Project) {
			out = append(out, t)
		}
	}
	return out
}

// overviewLines are the Overview's rows at width cells, and the rows the pipeline spans (heading included).
// The page has a margin on both sides, a blank row under each heading, and two between sections.
func (m Model) overviewLines(width int) (lines []string, pipeTop, pipeEnd int) {
	if !m.hasBoard() {
		return page(m.overview.sections, width), 0, 0
	}
	inner := width - 2*pageMargin
	sections := stretchSections(m.scopedSections(), inner)
	lines = []string{""}
	for i, block := range [][]string{m.projectLines(inner), m.pipelineLines(inner), sections} {
		block = breathe(block)
		if len(block) == 0 {
			continue
		}
		if len(lines) > 1 {
			lines = append(lines, spacing(sectionGap)...)
		}
		if i == 1 {
			pipeTop = len(lines)
		}
		lines = append(lines, block...)
		if i == 1 {
			pipeEnd = len(lines)
		}
	}
	return withMargin(lines), pipeTop, pipeEnd
}

func (m Model) projectLines(width int) []string {
	projects := m.overview.board.Projects
	lines := []string{section(fmt.Sprintf("Projects (%d)", len(projects)), width)}
	all := log.FormatListItem(styleMuted.Render("◇"), styleBold.Render(allProjects))
	if m.overview.scope == "" {
		all = styleSelected.Render(fit(xansi.Strip(all), width))
	}
	lines = append(lines, all)
	for _, p := range projects {
		if p.Name == m.overview.scope {
			lines = append(lines, selectedRow(p, width))
		} else {
			lines = append(lines, p.Row)
		}
	}
	return lines
}

// selectedRow highlights a project row but keeps its bar's colors, which a highlight would wash out.
func selectedRow(p status.BoardProject, width int) string {
	highlight := func(s string) string { return styleSelected.Render(xansi.Strip(s)) }
	head, tail, ok := strings.Cut(p.Row, p.Bar)
	room := width - lipgloss.Width(head) - lipgloss.Width(p.Bar)
	if p.Bar == "" || !ok || room < 0 {
		return highlight(fit(p.Row, width))
	}
	tail = fit(tail, room)
	return highlight(head) + p.Bar + highlight(tail)
}

func (m Model) stageWidth(width int) int {
	n := len(status.Stages)
	return max(minStageWidth, (width-1-(n-1)*arrowWidth)/n)
}

func (m Model) pipelineLines(width int) []string {
	title := "Pipeline"
	if m.overview.scope != "" {
		title += " · " + m.overview.scope
	}
	lines := []string{section(title, width)}
	bw := m.stageWidth(width)
	if agents := m.agentRows(bw); len(agents) > 0 {
		lines = append(append(lines, agents...), "")
	}

	views := m.stageViews()
	inner := 0
	for _, v := range views {
		inner = max(inner, len(v.lines)+len(v.live))
	}
	height := inner + 2 + 2*panePadY
	panes := make([][]string, len(views))
	for i, v := range views {
		content := append(spacing(panePadY), v.lines...)
		for len(content) < panePadY+inner-len(v.live) {
			content = append(content, "")
		}
		content = append(content, v.live...)
		for j, line := range content {
			content[j] = spaces(panePadX) + line
		}
		focused := status.Stages[i] == m.overview.focus
		title := tag(fmt.Sprintf("%s %d", status.Stages[i], v.count), focused)
		panes[i] = pane(content, bw, height, focused, title, "")
	}
	for y := range height {
		var b strings.Builder
		b.WriteString(" ")
		for i, p := range panes {
			b.WriteString(p[y])
			if i == len(panes)-1 {
				break
			}
			switch {
			case y != height/2:
				b.WriteString(spaces(arrowWidth))
			case slices.Contains(gates, status.Stages[i+1]):
				b.WriteString(styleWarn.Render("─▶"))
			default:
				b.WriteString(styleRule.Render("─▶"))
			}
		}
		lines = append(lines, b.String())
	}
	return lines
}

// agentRows lists the agents above the stages they act on, dimming those that do not act on the focused stage.
func (m Model) agentRows(bw int) []string {
	agents := m.scopedAgents()
	blocks := make([][]string, len(agentGroups))
	widths := make([]int, len(agentGroups))
	rows := 0
	for g, group := range agentGroups {
		width := group.span*bw + (group.span-1)*arrowWidth
		widths[g] = width
		inner := width - 2
		cols := max(1, (inner+arrowWidth)/agentCellWidth)
		cell := (inner - arrowWidth*(cols-1)) / cols
		var members []status.BoardAgent
		for _, a := range agents {
			if slices.Contains(group.roles, a.Role) {
				members = append(members, a)
			}
		}
		for i := 0; i < len(members); i += cols {
			var cells []string
			for _, a := range members[i:min(i+cols, len(members))] {
				cells = append(cells, m.agentCell(a, cell))
			}
			blocks[g] = append(blocks[g], " "+fit(strings.Join(cells, spaces(arrowWidth)), inner)+" ")
		}
		rows = max(rows, len(blocks[g]))
	}
	lines := make([]string, rows)
	for y := range rows {
		parts := make([]string, len(blocks))
		for g, block := range blocks {
			parts[g] = spaces(widths[g])
			if y < len(block) {
				parts[g] = block[y]
			}
		}
		lines[y] = " " + strings.Join(parts, spaces(arrowWidth))
	}
	return lines
}

func (m Model) agentCell(a status.BoardAgent, width int) string {
	now := m.deps.Now()
	glyph, right, name := styleMuted.Render("·"), styleMuted.Render("manual"), lipgloss.NewStyle()
	switch a.State {
	case status.AgentRunning:
		glyph, right, name = styleLive.Render("●"), styleMuted.Render(log.FormatAge(now.Sub(a.Since))), styleBold
	case status.AgentInteractive:
		glyph, right, name = styleMarker.Render("◆"), styleMuted.Render(log.FormatAge(now.Sub(a.Since))), styleBold
	case status.AgentCron:
		glyph, right, name = styleCron.Render("◷"), styleMuted.Render(log.FormatAge(a.Next.Sub(now))), lipgloss.NewStyle()
		if !m.overview.board.SchedulerRunning {
			glyph, right = styleWarn.Render("◷"), styleWarn.Render("paused")
		}
	}
	left := glyph + " " + m.tick(a.Project)
	room := width - lipgloss.Width(left) - lipgloss.Width(right) - 1
	if room < 4 {
		right, room = "", width-lipgloss.Width(left)
	}
	cell := spread(left+name.Render(log.Truncate(a.Name, room)), right, width)
	if !a.Role.ActsOn(m.overview.focus) {
		return styleOff.Render(xansi.Strip(fit(cell, width)))
	}
	return fit(cell, width)
}

type stageView struct {
	count int
	lines []string
	live  []string
}

func countItem(glyph string, paint func(...string) string, n int, label string) string {
	return glyph + " " + paint(fmt.Sprint(n)) + " " + styleMuted.Render(label)
}

func plain(s ...string) string { return strings.Join(s, "") }

func quiet(text string) string { return styleMuted.Render("·") + " " + styleOff.Render(text) }

func (m Model) liveLine(project, name, what string) string {
	line := styleLive.Render("●") + " " + m.tick(project) + styleBold.Render(name)
	if what != "" {
		line += " " + styleMuted.Render(what)
	}
	return line
}

// nextFire describes when the soonest cron of the agents with role fires: "◷ <what> in 4m", or paused.
func (m Model) nextFire(agents []status.BoardAgent, role status.Role, what, paused string) string {
	var next time.Time
	for _, a := range agents {
		if a.Role == role && a.State == status.AgentCron && (next.IsZero() || a.Next.Before(next)) {
			next = a.Next
		}
	}
	switch {
	case next.IsZero():
		return ""
	case !m.overview.board.SchedulerRunning:
		return styleWarn.Render("◷ " + paused)
	}
	return styleCron.Render("◷") + " " + styleMuted.Render(what+" in ") + log.FormatAge(next.Sub(m.deps.Now()))
}

func (m Model) stageViews() []stageView {
	now := m.deps.Now()
	agents := m.scopedAgents()
	views := make([]stageView, len(status.Stages))
	add := func(v *stageView, line string) {
		if line != "" {
			v.lines = append(v.lines, line)
		}
	}
	when := func(n int, line string) string {
		if n == 0 {
			return ""
		}
		return line
	}
	for i, s := range status.Stages {
		ts := m.stageTasks(s)
		v := &views[i]
		v.count = len(ts)
		switch s {
		case status.StageInbox:
			stale := countTasks(ts, func(t status.BoardTask) bool { return now.Sub(t.Created) > staleAfter })
			switch {
			case len(ts) == 0:
				add(v, quiet("nothing to triage"))
			case stale > 0:
				add(v, countItem(styleWarn.Render("!"), styleWarn.Render, stale, "older than 24h"))
			default:
				add(v, quiet("all fresh"))
			}
			for _, a := range agents {
				if a.State == status.AgentRunning && (a.Role == status.RoleFinder || a.Role == status.RoleOther) {
					v.live = append(v.live, m.liveLine(a.Project, a.Name, "scanning"))
				}
			}
		case status.StageTodo:
			pickable := countTasks(ts, status.BoardTask.Pickable)
			add(v, countItem(styleInfo.Render("•"), plain, pickable, "pickable now"))
			followUps := countTasks(ts, func(t status.BoardTask) bool { return t.Metadata[model.MetaPRURL] != "" })
			add(v, when(followUps, countItem(styleInfo.Render("•"), plain, followUps, "PR follow-ups")))
			retried := countTasks(ts, func(t status.BoardTask) bool { return t.RetryCount > 0 && !t.Exhausted() })
			add(v, when(retried, countItem(styleInfo.Render("•"), plain, retried, "retried before")))
			blocked := countTasks(ts, func(t status.BoardTask) bool { return !t.Ready })
			add(v, when(blocked, countItem(styleInfo.Render("•"), plain, blocked, "not ready yet")))
			exhausted := countTasks(ts, status.BoardTask.Exhausted)
			add(v, when(exhausted, countItem(styleFail.Render("✗"), styleFail.Render, exhausted, "at max retries")))
			unroutable := countTasks(ts, func(t status.BoardTask) bool { return !t.Routed })
			add(v, when(unroutable, countItem(styleFail.Render("✗"), styleFail.Render, unroutable, "unroutable")))
		case status.StageActive:
			add(v, countItem(styleLive.Render("●"), plain, countTasks(ts, func(t status.BoardTask) bool { return t.ClaimedBy != "" && !t.Interactive }), "headless"))
			add(v, countItem(styleMarker.Render("◆"), plain, countTasks(ts, func(t status.BoardTask) bool { return t.Interactive }), "interactive"))
			dead := countTasks(ts, func(t status.BoardTask) bool { return t.Dead })
			add(v, when(dead, countItem(styleFail.Render("✗"), styleFail.Render, dead, "pid dead")))
			unclaimed := countTasks(ts, func(t status.BoardTask) bool { return t.Unclaimed })
			add(v, when(unclaimed, countItem(styleWarn.Render("!"), styleWarn.Render, unclaimed, "unclaimed")))
			for _, t := range ts {
				switch {
				case t.Interactive:
					v.live = append(v.live, styleMarker.Render("◆")+" "+m.tick(t.Project)+styleBold.Render(orText(t.ClaimedBy, "session"))+" "+styleMuted.Render(t.Ref))
				case t.ClaimedBy != "":
					v.live = append(v.live, m.liveLine(t.Project, t.ClaimedBy, t.Ref))
				}
			}
		case status.StagePROpen:
			stale := countTasks(ts, func(t status.BoardTask) bool { return !t.PROpened.IsZero() && now.Sub(t.PROpened) > staleAfter })
			switch {
			case len(ts) == 0:
				add(v, quiet("no open PRs"))
			case stale > 0:
				add(v, countItem(styleWarn.Render("!"), styleWarn.Render, stale, "open over 24h"))
			default:
				add(v, quiet("all under 24h"))
			}
			add(v, m.nextFire(agents, status.RoleReviewer, "review", "reviews paused"))
			add(v, m.nextFire(agents, status.RoleEnsurer, "sweep", "sweeps paused"))
			for _, a := range agents {
				if a.State == status.AgentRunning && a.Role.ActsOn(status.StagePROpen) {
					v.live = append(v.live, m.liveLine(a.Project, a.Name, ""))
				}
			}
		case status.StageClosed:
			outcome := func(o string) int { return countTasks(ts, func(t status.BoardTask) bool { return t.Outcome == o }) }
			add(v, countItem(styleOK.Render("✓"), plain, outcome("merged"), "merged"))
			add(v, countItem(styleInfo.Render("•"), plain, outcome("PR closed"), "PR closed"))
			add(v, countItem(styleInfo.Render("•"), plain, outcome("rejected"), "rejected"))
			add(v, when(outcome("done"), countItem(styleInfo.Render("•"), plain, outcome("done"), "done without PR")))
		}
	}
	return views
}

func countTasks(ts []status.BoardTask, keep func(status.BoardTask) bool) int {
	n := 0
	for _, t := range ts {
		if keep(t) {
			n++
		}
	}
	return n
}

// ensurePipelineVisible scrolls the Overview so the whole pipeline is on screen, or its top when it is taller.
func (m Model) ensurePipelineVisible() Model {
	top, end := m.overview.pipeTop, m.overview.pipeEnd
	vp := &m.overview.view
	switch {
	case top < vp.YOffset():
		vp.SetYOffset(top)
	case end > vp.YOffset()+vp.Height():
		vp.SetYOffset(min(top, end-vp.Height()))
	}
	return m
}

func (m Model) moveStage(step int) Model {
	n := len(status.Stages)
	m.overview.focus = status.Stage((int(m.overview.focus) + step + n) % n)
	return m.syncViewport().ensurePipelineVisible()
}

// cycleScope steps through all projects, then each project on its own.
func (m Model) cycleScope(step int) Model {
	scopes := []string{""}
	for _, p := range m.overview.board.Projects {
		scopes = append(scopes, p.Name)
	}
	i := max(0, slices.Index(scopes, m.overview.scope))
	m.overview.scope = scopes[(i+step+len(scopes))%len(scopes)]
	label := m.overview.scope
	if label == "" {
		label = "all projects"
	}
	return m.withToast("scope: " + label)
}

func (m Model) handleOverviewKey(msg tea.KeyPressMsg) (Model, bool) {
	if !m.hasBoard() {
		return m, false
	}
	switch {
	case key.Matches(msg, keys.StageNext):
		return m.moveStage(1), true
	case key.Matches(msg, keys.StagePrev):
		return m.moveStage(-1), true
	case key.Matches(msg, keys.OpenStage):
		m.dialog = dialog{kind: dialogStage}
		return m, true
	case key.Matches(msg, keys.Scope):
		return m.cycleScope(1), true
	case key.Matches(msg, keys.ScopeBack):
		return m.cycleScope(-1), true
	}
	return m, false
}

// stageEntry is one task in the stage dialog: a headline and a detail line, or a group heading.
type stageEntry struct {
	heading string
	lines   []string
}

func (m Model) stageEntries() []stageEntry {
	ts := m.stageTasks(m.overview.focus)
	slices.SortStableFunc(ts, func(a, b status.BoardTask) int {
		if m.overview.focus == status.StagePROpen {
			return a.PROpened.Compare(b.PROpened)
		}
		return cmp.Or(a.Severity.Priority()-b.Severity.Priority(), a.Created.Compare(b.Created))
	})
	if m.overview.focus != status.StageClosed {
		entries := make([]stageEntry, len(ts))
		for i, t := range ts {
			entries[i] = stageEntry{lines: m.taskEntry(t)}
		}
		return entries
	}
	var entries []stageEntry
	for _, group := range []struct{ outcome, title string }{{"merged", "Merged"}, {"PR closed", "PR closed"}, {"rejected", "Rejected"}, {"done", "Done without PR"}} {
		var items []stageEntry
		for _, t := range ts {
			if t.Outcome == group.outcome {
				items = append(items, stageEntry{lines: m.taskEntry(t)})
			}
		}
		if len(items) > 0 {
			entries = append(entries, stageEntry{heading: fmt.Sprintf("%s (%d)", group.title, len(items))})
			entries = append(entries, items...)
		}
	}
	return entries
}

func prNumber(url string) string {
	if url == "" {
		return ""
	}
	return "#" + path.Base(strings.TrimSuffix(url, "/"))
}

func (m Model) taskEntry(t status.BoardTask) []string {
	now := m.deps.Now()
	glyph := styleInfo.Render("•")
	label := "found by"
	parts := []string{status.Origin(t.Task)}
	if t.Metadata[model.MetaFoundBy] == "" {
		label, parts = "added", []string{"by hand"}
	}
	pr := prNumber(t.Metadata[model.MetaPRURL])
	switch t.Stage {
	case status.StageInbox:
		if now.Sub(t.Created) > staleAfter {
			glyph = styleWarn.Render("!")
		}
	case status.StageTodo:
		for _, a := range t.NextPickOf {
			parts = append(parts, styleInfo.Render("next pick of "+a))
		}
		if !t.Routed {
			glyph = styleFail.Render("✗")
			parts = append(parts, styleFail.Render("matches no agent's taskFilter"))
		}
		switch {
		case t.Exhausted():
			glyph = styleFail.Render("✗")
			parts = append(parts, styleFail.Render(fmt.Sprintf("max retries (%d/%d)", t.RetryCount, t.MaxRetries)))
		case t.RetryCount > 0:
			parts = append(parts, styleWarn.Render(fmt.Sprintf("retry %d/%d", t.RetryCount, t.MaxRetries)))
		}
		if !t.Ready {
			parts = append(parts, styleMuted.Render("not ready (dependencies or available_at)"))
		}
		if pr != "" {
			parts = append(parts, styleMuted.Render("PR follow-up ("+pr+")"))
		}
	case status.StageActive:
		switch {
		case t.Interactive:
			glyph = styleMarker.Render("◆")
			parts = append(parts, styleMarker.Render("◆ "+orText(t.ClaimedBy, "session")+" (interactive)"))
		case t.ClaimedBy != "":
			glyph = styleLive.Render("●")
			parts = append(parts, styleLive.Render("● "+t.ClaimedBy))
		case t.Dead:
			glyph = styleFail.Render("✗")
			parts = append(parts, styleFail.Render(fmt.Sprintf("pid %d dead", t.DeadPID))+" "+styleMuted.Render("(run 'vteam clean')"))
		case t.Unclaimed:
			glyph = styleWarn.Render("!")
			parts = append(parts, styleWarn.Render("active without a vteam claim"))
		}
	case status.StagePROpen:
		if !t.PROpened.IsZero() {
			if now.Sub(t.PROpened) > staleAfter {
				glyph = styleWarn.Render("!")
			}
			parts = append(parts, "PR open "+log.FormatAge(now.Sub(t.PROpened)))
		}
	case status.StageClosed:
		if t.Outcome == "merged" {
			glyph = styleOK.Render("✓")
		}
	}
	if pr != "" && t.Stage != status.StageTodo {
		parts = append(parts, styleMuted.Render(pr))
	}
	tag := ""
	if m.multiProject() {
		tag = m.projectPaint(t.Project)(log.PadEnd(t.Project, m.projectWidth())) + "  "
	}
	head := glyph + " " + tag + status.FormatTask(t.Task) + "  " + styleMuted.Render(log.FormatAge(now.Sub(t.Created)))
	detail := "    " + styleMuted.Render(label) + " " + strings.Join(parts, styleMuted.Render(" · "))
	return []string{head, detail}
}

func (m Model) projectWidth() int {
	w := 0
	for _, p := range m.overview.board.Projects {
		w = max(w, len([]rune(p.Name)))
	}
	return w
}

func (m Model) stageDialogBodyRows() int {
	return max(3, m.bodyHeight()-stageDialogChrome)
}

// stageDialogRows flattens entries into rows, each with the index of its selectable entry (-1 for headings),
// and returns the indexes of the selectable entries.
func stageDialogRows(entries []stageEntry) (rows []string, owner []int, selectable []int) {
	for i, e := range entries {
		if e.heading != "" {
			if len(rows) > 0 {
				rows, owner = append(rows, ""), append(owner, -1)
			}
			rows, owner = append(rows, styleMarker.Render("▍")+" "+styleBold.Render(e.heading)), append(owner, -1)
			continue
		}
		selectable = append(selectable, i)
		for _, line := range e.lines {
			rows, owner = append(rows, line), append(owner, i)
		}
	}
	return rows, owner, selectable
}

func (m Model) handleStageDialogKey(msg tea.KeyPressMsg) Model {
	_, _, selectable := stageDialogRows(m.stageEntries())
	switch {
	case key.Matches(msg, keys.Cancel, keys.Quit):
		m.dialog = dialog{}
		return m
	case key.Matches(msg, keys.Down, keys.TaskDown):
		m.dialog.cursor = min(m.dialog.cursor+1, max(0, len(selectable)-1))
	case key.Matches(msg, keys.Up, keys.TaskUp):
		m.dialog.cursor = max(0, m.dialog.cursor-1)
	case key.Matches(msg, keys.StageNext, keys.StagePrev):
		step := 1
		if key.Matches(msg, keys.StagePrev) {
			step = -1
		}
		m = m.moveStage(step)
		m.dialog = dialog{kind: dialogStage}
		return m
	default:
		return m
	}
	return m.scrollStageDialog()
}

// scrollStageDialog moves the dialog's first row just enough to show the whole selected entry.
func (m Model) scrollStageDialog() Model {
	rows, owner, selectable := stageDialogRows(m.stageEntries())
	if len(selectable) == 0 {
		m.dialog.top = 0
		return m
	}
	m.dialog.cursor = min(m.dialog.cursor, len(selectable)-1)
	sel := selectable[m.dialog.cursor]
	first, last := slices.Index(owner, sel), slices.Index(owner, sel)
	for last+1 < len(owner) && owner[last+1] == sel {
		last++
	}
	if first > 0 && owner[first-1] == -1 && rows[first-1] != "" {
		first--
	}
	body := m.stageDialogBodyRows()
	switch {
	case first < m.dialog.top:
		m.dialog.top = first
	case last >= m.dialog.top+body:
		m.dialog.top = last - body + 1
	}
	return m
}

func (m Model) stageDialogBox() string {
	width := max(40, min(stageDialogWidth, m.width-8))
	inner := width - styleBox.GetHorizontalFrameSize()
	stage := m.overview.focus
	entries := m.stageEntries()
	rows, owner, selectable := stageDialogRows(entries)
	sel := -1
	if len(selectable) > 0 {
		sel = selectable[min(m.dialog.cursor, len(selectable)-1)]
	}
	body := m.stageDialogBodyRows()
	top := min(m.dialog.top, max(0, len(rows)-body))
	shown := rows[top:min(len(rows), top+body)]

	sub := fmt.Sprintf("%d tasks", len(selectable))
	if m.overview.scope != "" {
		sub += " · " + m.overview.scope
	}
	more := ""
	if top > 0 {
		more = fmt.Sprintf("↑ %d  ", top)
	}
	if below := len(rows) - top - len(shown); below > 0 {
		more += fmt.Sprintf("↓ %d more", below)
	}
	lines := []string{spread(styleBoxHead.Render(stage.String())+"  "+styleMuted.Render(sub), styleMuted.Render(more), inner), ""}
	if len(shown) == 0 {
		lines = append(lines, quiet("nothing here"))
	}
	for i, row := range shown {
		if owner[top+i] == sel {
			row = styleSelected.Render(fit(xansi.Strip(row), inner))
		}
		lines = append(lines, fit(row, inner))
	}
	hints := styleKey.Render("j/k") + styleMuted.Render(" move   ") + styleKey.Render("h/l") + styleMuted.Render(" stage   ") +
		styleKey.Render("esc") + styleMuted.Render(" close")
	lines = append(lines, "", hints)
	return styleBox.Width(width).Render(strings.Join(lines, "\n"))
}
