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
	stageDialogWidth  = 120
	stageDialogChrome = 8
	staleAfter        = 24 * time.Hour
)

const allProjects = "All projects"

// gate is the stage a human moves tasks into: triage queues an inbox task.
const gate = status.StageQueued

func (m Model) hasBoard() bool { return len(m.overview.snapshot.Projects) > 0 }

// multiProject is true when rows need a project tick: every project is shown and there is more than one.
func (m Model) multiProject() bool {
	return m.overview.scope == "" && len(m.overview.snapshot.Projects) > 1
}

func (m Model) projectPaint(name string) func(string) string {
	for i, p := range m.overview.snapshot.Projects {
		if p.Name == name {
			return status.ProjectPaint(i)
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

// renderSnapshot renders the project rows and the sections of the current scope from the snapshot, for View to reuse
// until either changes.
func (m Model) renderSnapshot() Model {
	m.overview.rows = m.overview.snapshot.ProjectRows()
	m.overview.sections = splitLines(m.overview.snapshot.Sections(m.overview.scope))
	return m
}

func (m Model) scopedAgents() []status.BoardAgent {
	var out []status.BoardAgent
	for _, a := range m.overview.snapshot.Board.Agents {
		if m.inScope(a.Project) {
			out = append(out, a)
		}
	}
	return out
}

func (m Model) stageTasks(s status.Stage) []status.BoardTask {
	var out []status.BoardTask
	for _, t := range m.overview.snapshot.Board.Tasks {
		if t.Stage == s && m.inScope(t.Project) {
			out = append(out, t)
		}
	}
	return out
}

// overviewLines are the Overview's rows at width cells, and the rows the pipeline spans (heading included).
func (m Model) overviewLines(width int) (lines []string, pipeTop, pipeEnd int) {
	if !m.hasBoard() {
		return dropLeadingBlank(stretchSections(m.overview.sections, width)), 0, 0
	}
	lines = m.projectLines(width)
	lines = append(lines, "")
	pipeTop = len(lines)
	lines = append(lines, m.pipelineLines(width)...)
	pipeEnd = len(lines)
	return append(lines, stretchSections(m.overview.sections, width)...), pipeTop, pipeEnd
}

func (m Model) projectLines(width int) []string {
	projects := m.overview.snapshot.Projects
	lines := []string{section(fmt.Sprintf("Projects (%d)", len(projects)), width)}
	all := log.FormatListItem(styleMuted.Render("◇"), styleBold.Render(allProjects))
	if m.overview.scope == "" {
		all = styleSelected.Render(fit(xansi.Strip(all), width))
	}
	lines = append(lines, all)
	for i, row := range m.overview.rows {
		if projects[i].Name == m.overview.scope {
			lines = append(lines, selectedRow(row, width))
		} else {
			lines = append(lines, row.Line)
		}
	}
	return lines
}

// selectedRow highlights a project row but keeps its bar's colors, which a highlight would wash out.
func selectedRow(row status.ProjectRow, width int) string {
	highlight := func(s string) string { return styleSelected.Render(xansi.Strip(s)) }
	head, tail, ok := strings.Cut(row.Line, row.Bar)
	room := width - lipgloss.Width(head) - lipgloss.Width(row.Bar)
	if row.Bar == "" || !ok || room < 0 {
		return highlight(fit(row.Line, width))
	}
	tail = fit(tail, room)
	return highlight(head) + row.Bar + highlight(tail)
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

	views := m.stageViews()
	inner := 0
	for _, v := range views {
		inner = max(inner, len(v.lines)+len(v.live))
	}
	height := inner + 2
	panes := make([][]string, len(views))
	for i, v := range views {
		content := slices.Clone(v.lines)
		for len(content) < inner-len(v.live) {
			content = append(content, "")
		}
		content = append(content, v.live...)
		for j, line := range content {
			content[j] = " " + line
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
			case status.Stages[i+1] == gate:
				b.WriteString(styleWarn.Render("─▶"))
			default:
				b.WriteString(styleRule.Render("─▶"))
			}
		}
		lines = append(lines, b.String())
	}
	return lines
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
	case !m.overview.snapshot.Board.SchedulerRunning:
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
	stale := func(at time.Time) bool { return !at.IsZero() && now.Sub(at) > staleAfter }
	for i, s := range status.Stages {
		ts := m.stageTasks(s)
		v := &views[i]
		v.count = len(ts)
		switch s {
		case status.StageNeedsYou:
			waiting := func(need status.Need, at func(status.BoardTask) time.Time, label string) {
				of := slices.DeleteFunc(slices.Clone(ts), func(t status.BoardTask) bool { return t.Need != need })
				old := countTasks(of, func(t status.BoardTask) bool { return stale(at(t)) })
				switch {
				case len(of) == 0:
				case old > 0:
					add(v, countItem(styleWarn.Render("!"), plain, len(of), fmt.Sprintf("%s (%d over 24h)", label, old)))
				default:
					add(v, countItem(styleInfo.Render("•"), plain, len(of), label))
				}
			}
			waiting(status.NeedTriage, func(t status.BoardTask) time.Time { return t.Created }, "to triage")
			waiting(status.NeedReview, func(t status.BoardTask) time.Time { return t.PROpened }, "to review")
			stuck := countTasks(ts, func(t status.BoardTask) bool { return t.Need == status.NeedStuck })
			add(v, when(stuck, countItem(styleFail.Render("✗"), styleFail.Render, stuck, "stuck")))
			if len(ts) == 0 {
				add(v, quiet("nothing waiting on you"))
			}
			add(v, m.nextFire(agents, status.RoleReviewer, "review", "reviews paused"))
		case status.StageQueued:
			if len(ts) == 0 {
				add(v, quiet("queue empty"))
			} else {
				add(v, countItem(styleInfo.Render("•"), plain, countTasks(ts, status.BoardTask.Pickable), "pickable now"))
			}
			followUps := countTasks(ts, func(t status.BoardTask) bool { return t.Metadata[model.MetaPRURL] != "" })
			add(v, when(followUps, countItem(styleInfo.Render("•"), plain, followUps, "PR follow-ups")))
			retried := countTasks(ts, func(t status.BoardTask) bool { return t.RetryCount > 0 })
			add(v, when(retried, countItem(styleInfo.Render("•"), plain, retried, "retried before")))
			blocked := countTasks(ts, func(t status.BoardTask) bool { return !t.Ready })
			add(v, when(blocked, countItem(styleInfo.Render("•"), plain, blocked, "not ready yet")))
			add(v, m.nextFire(agents, status.RoleBuilder, "pick", "picks paused"))
		case status.StageWorking:
			headless := countTasks(ts, func(t status.BoardTask) bool { return !t.Interactive })
			add(v, when(headless, countItem(styleLive.Render("●"), plain, headless, "headless")))
			interactive := countTasks(ts, func(t status.BoardTask) bool { return t.Interactive })
			add(v, when(interactive, countItem(styleMarker.Render("◆"), plain, interactive, "interactive")))
			if len(ts) == 0 {
				add(v, quiet("nothing in progress"))
			}
			for _, t := range ts {
				switch {
				case t.Interactive:
					v.live = append(v.live, styleMarker.Render("◆")+" "+m.tick(t.Project)+styleBold.Render(orText(t.ClaimedBy, "session"))+" "+styleMuted.Render(t.Ref))
				case t.ClaimedBy != "":
					v.live = append(v.live, m.liveLine(t.Project, t.ClaimedBy, t.Ref))
				}
			}
		case status.StageDone:
			outcome := func(o string) int { return countTasks(ts, func(t status.BoardTask) bool { return t.Outcome == o }) }
			add(v, quiet("last "+status.WindowLabel(m.overview.window)))
			add(v, when(outcome("merged"), countItem(styleOK.Render("✓"), plain, outcome("merged"), "merged")))
			add(v, when(outcome("done"), countItem(styleOK.Render("✓"), plain, outcome("done"), "done without PR")))
			add(v, when(outcome("PR closed"), countItem(styleInfo.Render("•"), plain, outcome("PR closed"), "PR closed")))
			add(v, when(outcome("rejected"), countItem(styleInfo.Render("•"), plain, outcome("rejected"), "rejected")))
			add(v, m.nextFire(agents, status.RoleEnsurer, "sweep", "sweeps paused"))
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
	for _, p := range m.overview.snapshot.Projects {
		scopes = append(scopes, p.Name)
	}
	i := max(0, slices.Index(scopes, m.overview.scope))
	m.overview.scope = scopes[(i+step+len(scopes))%len(scopes)]
	label := m.overview.scope
	if label == "" {
		label = "all projects"
	}
	return m.renderSnapshot().withToast("scope: " + label)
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
		switch {
		case a.Need == status.NeedReview && b.Need == status.NeedReview:
			return a.PROpened.Compare(b.PROpened)
		case a.Stage == status.StageDone:
			return b.Closed.Compare(a.Closed)
		}
		return cmp.Or(a.Severity.Priority()-b.Severity.Priority(), a.Created.Compare(b.Created))
	})
	type group struct {
		title string
		keep  func(status.BoardTask) bool
	}
	var groups []group
	switch m.overview.focus {
	case status.StageNeedsYou:
		for _, g := range []struct {
			need  status.Need
			title string
		}{{status.NeedTriage, "To triage"}, {status.NeedReview, "To review"}, {status.NeedStuck, "Stuck"}} {
			groups = append(groups, group{g.title, func(t status.BoardTask) bool { return t.Need == g.need }})
		}
	case status.StageDone:
		for _, g := range []struct{ outcome, title string }{{"merged", "Merged"}, {"done", "Done without PR"}, {"PR closed", "PR closed"}, {"rejected", "Rejected"}} {
			groups = append(groups, group{g.title, func(t status.BoardTask) bool { return t.Outcome == g.outcome }})
		}
	default:
		entries := make([]stageEntry, len(ts))
		for i, t := range ts {
			entries[i] = stageEntry{lines: m.taskEntry(t)}
		}
		return entries
	}
	var entries []stageEntry
	for _, g := range groups {
		var items []stageEntry
		for _, t := range ts {
			if g.keep(t) {
				items = append(items, stageEntry{lines: m.taskEntry(t)})
			}
		}
		if len(items) > 0 {
			entries = append(entries, stageEntry{heading: fmt.Sprintf("%s (%d)", g.title, len(items))})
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
	queued := t.Status == model.StatusTodo
	switch {
	case t.Need == status.NeedTriage:
		if now.Sub(t.Created) > staleAfter {
			glyph = styleWarn.Render("!")
		}
	case t.Need == status.NeedReview:
		if !t.PROpened.IsZero() {
			if now.Sub(t.PROpened) > staleAfter {
				glyph = styleWarn.Render("!")
			}
			parts = append(parts, "PR open "+log.FormatAge(now.Sub(t.PROpened)))
		}
	case queued:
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
	case t.Stage == status.StageDone:
		if t.Outcome == "merged" || t.Outcome == "done" {
			glyph = styleOK.Render("✓")
		}
		parts = append(parts, styleMuted.Render(t.Outcome+" "+log.FormatAge(now.Sub(t.Closed))+" ago"))
	}
	if pr != "" && !queued {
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
	for _, p := range m.overview.snapshot.Projects {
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
