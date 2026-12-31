// Package status renders vteam status: running agents, the scheduler, next picks, and tasks that need attention.
package status

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/leodnlv/vteam/internal/ansi"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/schedule"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/statedir"
	"github.com/leodnlv/vteam/internal/tasks"
)

type Deps struct {
	Cwd     string
	Project statedir.Project
	Config  *config.Config
	Tasks   tasks.Manager
	Now     func() time.Time
	Host    string
	IsAlive func(pid int) bool
	// Orphans lists worktrees under worktreeDir (absolute) that no path in inUse refers to.
	Orphans func(ctx context.Context, repoRoot, worktreeDir string, inUse []string) ([]string, error)
	// Pipeline is the window of the pipeline sections (tasks created, activity)
	// added after the rest; zero leaves them out.
	Pipeline time.Duration
}

// taggedProject is a loaded project in a report. tag starts each of its rows when several projects are shown together,
// and is empty otherwise.
type taggedProject struct {
	LoadedProject
	tag string
}

// report renders the status sections over one or more projects, merging every project's rows into each section.
type report struct {
	projects []taggedProject
	// broken are the failure lines of projects that could not be loaded.
	broken []string
	now    time.Time
	limit  int
}

// Render loads one project and renders vteam status from it.
func Render(ctx context.Context, d Deps) ([]string, error) {
	now := d.Now()
	p := load(ctx, Project{Name: d.Project.Name, Deps: d}, now, d.Pipeline)
	if p.Err != nil {
		return nil, p.Err
	}
	o := Overview{Taken: now, Pipeline: d.Pipeline, SchedulerPID: schedule.ReadPID(d.Project.Root), Projects: []LoadedProject{p}}
	banner := log.FormatBanner("status", fmt.Sprintf("aven: %s · label: %s", d.Config.Tasks.Project, d.Config.Tasks.Label))
	return append([]string{banner}, o.Sections(p.Name)...), nil
}

// Project is one registered project for LoadOverview. Err is why its Deps could not be built (e.g. a broken config).
type Project struct {
	Name string
	Repo string
	Deps Deps
	Err  error
}

var projectColors = []func(string) string{ansi.Cron, ansi.Tool, ansi.Accent, ansi.Live, ansi.Info}

// ProjectPaint colors the tick and tag of the project at index i of Overview.Projects.
func ProjectPaint(i int) func(string) string { return projectColors[i%len(projectColors)] }

// Lines renders vteam status --all.
func (o Overview) Lines() []string {
	lines := []string{log.FormatBanner("status", fmt.Sprintf("%d projects", len(o.Projects)))}
	if len(o.Projects) == 0 {
		lines = append(lines, log.FormatSection("Projects"), log.FormatListItem(ansi.Muted("·"), ansi.Dim("no projects (run a vteam command in one to register it)")))
	} else {
		lines = append(lines, log.FormatSection(fmt.Sprintf("Projects (%d)", len(o.Projects))))
		for _, row := range o.ProjectRows() {
			lines = append(lines, row.Line)
		}
	}
	return append(lines, o.Sections("")...)
}

// ProjectRow is a project's line in the Projects section. Bar is the in-flight bar inside Line, "" when the project
// failed to load.
type ProjectRow struct{ Line, Bar string }

func (o Overview) nameWidth() int {
	width := 0
	for _, p := range o.Projects {
		width = max(width, len(p.Name))
	}
	return width
}

// ProjectRows renders one row per project, in the order of Projects.
func (o Overview) ProjectRows() []ProjectRow {
	width, repoWidth := o.nameWidth(), 0
	for _, p := range o.Projects {
		repoWidth = max(repoWidth, len([]rune(statedir.Short(p.Repo))))
	}
	rows := make([]ProjectRow, len(o.Projects))
	for i, p := range o.Projects {
		head := ProjectPaint(i)("▌") + ansi.Bold(log.PadEnd(p.Name, width)) + "  " + ansi.Muted(log.PadEnd(statedir.Short(p.Repo), repoWidth)) + "  "
		if p.Err != nil {
			rows[i] = ProjectRow{Line: log.FormatListItem(ansi.Fail("✗"), head+ansi.Fail("failed to load"))}
			continue
		}
		glyph, summary := p.summary()
		bar := p.projectBar()
		rows[i] = ProjectRow{Line: log.FormatListItem(glyph, head+bar+"  "+summary), Bar: bar}
	}
	return rows
}

// Sections renders the sections after Projects, over every project (scope "") or only the one named scope. Rows are
// tagged with their project either way when the snapshot has several.
func (o Overview) Sections(scope string) []string {
	if len(o.Projects) == 0 {
		return schedule.RenderScheduler(o.SchedulerPID, o.Jobs, schedule.Job.ID, o.Taken)
	}
	r := report{now: o.Taken, limit: allWaitingLimit}
	jobs, label := o.Jobs, schedule.Job.ID
	scoped := slices.IndexFunc(o.Projects, func(p LoadedProject) bool { return p.Name == scope })
	if scoped >= 0 {
		r.limit = waitingLimit
		jobs, label = o.Projects[scoped].Jobs, schedule.Job.ShortID
	}
	width := o.nameWidth()
	for i, p := range o.Projects {
		if scoped >= 0 && i != scoped {
			continue
		}
		tag := ""
		if len(o.Projects) > 1 {
			tag = ProjectPaint(i)(ansi.Bold(log.PadEnd(p.Name, width))) + "  "
		}
		if p.Err == nil {
			r.projects = append(r.projects, taggedProject{p, tag})
			continue
		}
		text := p.Err.Error()
		if tag == "" {
			text = p.Name + ": " + text
		}
		r.broken = append(r.broken, log.FormatListItem(ansi.Fail("✗"), tag+text))
	}
	if scoped >= 0 && o.Projects[scoped].NoConfig {
		return r.renderWaitingOnYou()
	}
	return r.render(schedule.RenderScheduler(o.SchedulerPID, jobs, label, o.Taken), o.Pipeline)
}

// summary is the project's row glyph and tally for the Projects section.
func (p LoadedProject) summary() (glyph, text string) {
	triage, review := 0, 0
	for _, t := range p.Tasks.All {
		switch stageOf(t) {
		case stageInbox:
			triage++
		case stagePROpen:
			review++
		}
	}
	crons := len(p.Jobs)
	var parts []string
	add := func(n int, paint func(string) string, label string) {
		if n > 0 {
			parts = append(parts, paint(fmt.Sprintf("%d %s", n, label)))
		}
	}
	add(len(p.Running), ansi.Live, "running")
	add(len(p.Problems), ansi.Fail, "problems")
	add(triage, ansi.Accent, "to triage")
	add(review, ansi.Cron, "PRs open")
	add(crons, ansi.Cron, "on cron")
	switch {
	case len(p.Running) > 0:
		glyph = ansi.Live("●")
	case len(p.Problems) > 0:
		glyph = ansi.Warn("!")
	default:
		glyph = ansi.Info("•")
	}
	if len(parts) == 0 {
		return glyph, ansi.Dim("idle")
	}
	return glyph, strings.Join(parts, ansi.Muted(" · "))
}

// render renders the sections, with scheduler placed after the running jobs and sessions.
func (r report) render(scheduler []string, pipeline time.Duration) []string {
	lines := r.renderRunning()
	lines = append(lines, r.renderSessions()...)
	lines = append(lines, scheduler...)
	lines = append(lines, r.renderUpNext()...)
	lines = append(lines, r.renderAwaitingMerge()...)
	lines = append(lines, r.renderWaitingOnYou()...)
	if pipeline > 0 {
		lines = append(lines, r.renderPipeline(pipeline)...)
	}
	return lines
}

func (r report) renderPipeline(window time.Duration) []string {
	var all pipelineData
	for _, p := range r.projects {
		all.tasks = append(all.tasks, p.Tasks.All...)
		all.runs = append(all.runs, p.Runs...)
		for _, s := range p.Sessions {
			all.sessions = append(all.sessions, s.Session)
		}
	}
	return renderPipeline(all, window, r.now)
}

func (r report) renderRunning() []string {
	lines := []string{log.FormatSection("Running")}
	width := 0
	for _, ps := range r.projects {
		for _, job := range ps.Running {
			width = max(width, len(job.Name))
		}
	}
	for _, ps := range r.projects {
		for _, job := range ps.Running {
			meta := ansi.Muted(fmt.Sprintf("pid %d · %s", job.Lock.PID, log.FormatAge(r.now.Sub(job.Lock.Time()))))
			task := ""
			if job.Task != nil {
				task = "  " + formatTask(*job.Task)
			} else if job.State != nil && job.State.FollowUp != nil {
				task = "  " + formatPR(*job.State.FollowUp)
			}
			lines = append(lines, log.FormatListItem(ansi.Live("●"), ps.tag+ansi.Bold(log.PadEnd(job.Name, width))+"  "+meta+task))
			if job.State != nil && job.State.WorktreePath != "" {
				lines = append(lines, log.FormatListDetail("worktree", statedir.Short(job.State.WorktreePath)))
			}
		}
	}
	if len(lines) == 1 {
		return append(lines, log.FormatListItem(ansi.Muted("·"), ansi.Dim("nothing running")))
	}
	return lines
}

// renderSessions lists open interactive sessions, and abandoned ones whose worktree is still there to clean up.
func (r report) renderSessions() []string {
	var lines []string
	for _, ps := range r.projects {
		for _, s := range ps.Sessions {
			age := ""
			if started, err := time.Parse(time.RFC3339Nano, s.StartedAt); err == nil {
				age = " · " + log.FormatAge(r.now.Sub(started))
			}
			task := ""
			if s.Task != nil {
				task = "  " + formatTask(*s.Task)
			} else if s.FollowUp != nil {
				task = "  " + formatPR(s.FollowUp.PR.ReviewablePR)
			}
			switch s.Status {
			case session.Open, session.Submitting:
				lines = append(lines, log.FormatListItem(ansi.Live("◆"), ps.tag+ansi.Bold(s.Agent)+"  "+ansi.Muted(s.Handle+age)+task))
				lines = append(lines, log.FormatListDetail("worktree", statedir.Short(s.WorktreePath)))
			case session.Abandoned:
				if !s.Leftover {
					continue
				}
				lines = append(lines, log.FormatListItem(ansi.Warn("!"), ps.tag+ansi.Bold(s.Agent)+"  "+ansi.Muted(s.Handle+" · abandoned"+age)+task))
				lines = append(lines, log.FormatListDetail("worktree", statedir.Short(s.WorktreePath)+" "+ansi.Muted("(workmux remove "+s.Handle+")")))
			}
		}
	}
	if len(lines) == 0 {
		return nil
	}
	return append([]string{log.FormatSection("Interactive sessions")}, lines...)
}

func (r report) renderUpNext() []string {
	width := 0
	for _, ps := range r.projects {
		for _, a := range ps.Agents {
			if a.Input != "" {
				width = max(width, len(a.Name))
			}
		}
	}
	if width == 0 {
		return nil
	}
	lines := []string{log.FormatSection("Up next")}
	for _, ps := range r.projects {
		for _, a := range ps.Agents {
			if a.Input != "" {
				lines = append(lines, log.FormatListItem(ansi.Info("•"), ps.tag+ansi.Bold(log.PadEnd(a.Name, width))+"  "+describeNextPick(a, ps.Ready, ps.MaxRetries)))
			}
		}
	}
	return lines
}

func describeNextPick(a *config.Agent, ready []model.Task, maxRetries int) string {
	if a.Input == config.InputReview {
		if a.ReviewFilter != nil && len(a.ReviewFilter.Authors) > 0 {
			return "open PRs by " + strings.Join(a.ReviewFilter.Authors, ", ") + ", once per head commit"
		}
		return "any open PR, once per head commit"
	}
	prsFirst := ""
	if a.FollowsUpOnPRs() {
		prsFirst = ansi.Muted(" · PRs that need changes go first")
	}
	task, ok := tasks.PickNext(ready, a.TaskFilter, maxRetries)
	if !ok {
		return ansi.Dim("nothing ready") + prsFirst
	}
	followUp := ""
	if a.Worktree && task.Metadata[model.MetaPRURL] != "" {
		followUp = ansi.Muted(" (PR follow-up)")
	}
	return formatTask(task) + followUp + prsFirst
}

func (r report) renderAwaitingMerge() []string {
	var rows []string
	for _, ps := range r.projects {
		for _, t := range ps.Tasks.ByStatus[model.StatusActive] {
			if tasks.InReview(t) {
				rows = append(rows, log.FormatListItem(ansi.Info("•"), ps.tag+ansi.Bold(t.Ref)+" "+t.Title+"  "+ansi.Muted(t.Metadata[model.MetaPRURL])))
			}
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return append([]string{log.FormatSection(fmt.Sprintf("Awaiting merge (%d)", len(rows)))}, rows...)
}

// renderWaitingOnYou lists what needs a human: things that are broken first, then the oldest tasks to triage
// and PRs to review across every project.
func (r report) renderWaitingOnYou() []string {
	items := slices.Clone(r.broken)
	var waiting []waitingTask
	for _, ps := range r.projects {
		for _, problem := range ps.Problems {
			glyph, text := ps.renderProblem(problem, r.now)
			items = append(items, log.FormatListItem(glyph, ps.tag+text))
		}
		waiting = append(waiting, collectWaiting(ps.tag, ps.Tasks.All, r.now)...)
	}
	items = append(items, renderWaiting(waiting, r.limit)...)
	if len(items) == 0 {
		return nil
	}
	return append([]string{log.FormatSection("Waiting on you")}, items...)
}

func (p LoadedProject) renderProblem(problem Problem, now time.Time) (glyph, text string) {
	warning := func(text string) (string, string) { return ansi.Warn("!"), text }
	failure := func(text string) (string, string) { return ansi.Fail("✗"), text }
	t := problem.Task
	ref, agent := ansi.Bold(t.Ref), ansi.Bold(problem.Agent)
	switch problem.Kind {
	case ProblemFailingAgent:
		text := fmt.Sprintf("%s failed its last %d runs", agent, failedRunsThreshold)
		if started, ok := parseTime(problem.Run.StartedAt); ok {
			text += ansi.Muted(", latest " + log.FormatAge(now.Sub(started)) + " ago")
		}
		return failure(text + "\n" + ansi.Muted("error") + " " + log.OneLine(problem.Run.Error, maxErrorLength))
	case ProblemUnrouted:
		return failure(ref + " matches no agent's taskFilter and will never be picked")
	case ProblemRetriesExhausted:
		return failure(fmt.Sprintf("%s hit max retries (%d/%d) and will not be picked", ref, t.RetryCount, p.MaxRetries))
	case ProblemUnclaimed:
		return warning(ref + " is active without a vteam claim " + ansi.Muted("(reset it by hand if it is stuck)"))
	case ProblemDeadClaim:
		return failure(fmt.Sprintf("%s is active but its process (pid %d) is dead %s", ref, tasks.ClaimedPID(t), ansi.Muted("(run 'vteam clean')")))
	case ProblemNoPR:
		return failure(fmt.Sprintf("%s is pushed to %s but creating its PR failed\n%s", ref, t.Metadata[model.MetaBranch],
			ansi.Muted("(open the PR, then run 'aven edit "+t.Ref+" --status active --metadata pr-url=<url>')")))
	case ProblemWorktrees:
		lines := []string{fmt.Sprintf("%d worktree(s) with no running agent %s", len(problem.Paths), ansi.Muted("(run 'vteam clean')"))}
		for _, path := range problem.Paths {
			lines = append(lines, ansi.Muted(statedir.Short(path)))
		}
		return warning(strings.Join(lines, "\n"))
	case ProblemMemory:
		return warning(fmt.Sprintf("%s has %d memory facts %s", agent, problem.Facts, ansi.Muted("(prune "+statedir.Short(problem.Paths[0])+")")))
	default:
		return failure(problem.Message)
	}
}

const (
	waitingLimit    = 5
	allWaitingLimit = 10

	// failedRunsThreshold is how many runs in a row must fail before an agent is reported.
	failedRunsThreshold = 3
	maxErrorLength      = 240
)

type waitingTask struct {
	tag  string
	kind string
	age  time.Duration
	task model.Task
}

// collectWaiting finds the inbox tasks (to triage) and open PRs (to review) among all.
func collectWaiting(tag string, all []model.Task, now time.Time) []waitingTask {
	var waiting []waitingTask
	for _, t := range all {
		switch stageOf(t) {
		case stageInbox:
			if at, ok := parseTime(t.CreatedAt); ok {
				waiting = append(waiting, waitingTask{tag, "triage", now.Sub(at), t})
			}
		case stagePROpen:
			if at, ok := firstPR(t); ok {
				waiting = append(waiting, waitingTask{tag, "review", now.Sub(at), t})
			}
		}
	}
	return waiting
}

// renderWaiting lists the limit oldest waiting tasks, flagging those older than a day.
func renderWaiting(waiting []waitingTask, limit int) []string {
	slices.SortStableFunc(waiting, func(a, b waitingTask) int { return cmp.Compare(b.age, a.age) })
	var lines []string
	for _, w := range waiting[:min(len(waiting), limit)] {
		glyph := ansi.Info("•")
		if w.age > 24*time.Hour {
			glyph = ansi.Warn("!")
		}
		text := w.tag + log.PadEnd(w.kind, 8) + log.PadEnd(log.FormatAge(w.age), 9) + formatTask(w.task) + "  " + ansi.Muted(origin(w.task))
		lines = append(lines, log.FormatListItem(glyph, text))
	}
	if more := len(waiting) - limit; more > 0 {
		lines = append(lines, log.FormatListItem(ansi.Muted("·"), ansi.Dim(fmt.Sprintf("and %d more", more))))
	}
	return lines
}

var severityColor = map[model.Severity]func(string) string{
	model.SeverityCritical: func(s string) string { return ansi.Bold(ansi.Fail(s)) },
	model.SeverityHigh:     ansi.Fail,
	model.SeverityMedium:   ansi.Warn,
	model.SeverityLow:      ansi.Muted,
}

func formatPR(pr model.ReviewablePR) string {
	return ansi.Bold(fmt.Sprintf("PR #%d", pr.Number)) + " " + pr.Title
}

func formatTask(t model.Task) string {
	paint, ok := severityColor[t.Severity]
	if !ok {
		paint = ansi.Muted
	}
	return ansi.Bold(t.Ref) + " " + paint("["+string(t.Severity)+"]") + " " + t.Title
}
