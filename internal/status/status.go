// Package status renders vteam status: running agents, the scheduler, next picks, and tasks that need attention.
package status

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/leodnlv/vteam/internal/ansi"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/memory"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/schedule"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/statedir"
	"github.com/leodnlv/vteam/internal/tasks"
	"golang.org/x/sync/errgroup"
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

type runningJob struct {
	runstate.LiveRun
	task *model.Task
}

type loadedAgents struct {
	agents []*config.Agent
	errors []string
}

// projectStatus is everything one project's rows are rendered from. tag starts each of its rows when several
// projects are shown together, and is empty otherwise.
type projectStatus struct {
	d       Deps
	tag     string
	idx     tasks.Index
	ready   []model.Task
	loaded  loadedAgents
	running []runningJob
	// issues are the project's problems (see problems), found once and tagged when rendered.
	issues []issue
}

type issue struct{ glyph, text string }

func load(ctx context.Context, d Deps) (projectStatus, error) {
	ps := projectStatus{d: d}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) { ps.idx, err = d.Tasks.GetIndex(gctx); return })
	g.Go(func() (err error) { ps.ready, err = d.Tasks.ListReady(gctx); return })
	if err := g.Wait(); err != nil {
		return ps, err
	}
	ps.loaded = loadAgents(d.Cwd)
	ps.running = findRunningJobs(d, ps.idx)
	return ps, nil
}

// report renders the status sections over one or more projects, merging every project's rows into each section.
type report struct {
	projects []projectStatus
	// broken are the failure lines of projects that could not be loaded.
	broken []string
	now    time.Time
	limit  int
}

func Render(ctx context.Context, d Deps) ([]string, error) {
	banner := log.FormatBanner("status", fmt.Sprintf("aven: %s · label: %s", d.Config.Tasks.Project, d.Config.Tasks.Label))
	ps, err := load(ctx, d)
	if err != nil {
		return nil, err
	}
	ps.issues = ps.problems(ctx)
	r := report{projects: []projectStatus{ps}, now: d.Now(), limit: waitingLimit}
	body := r.render(schedule.RenderScheduler(d.Project.Root, &d.Project, r.now), d.Pipeline)
	return append([]string{banner}, body...), nil
}

// Project is one registered project for RenderAll. Err is why its Deps could not be built (e.g. a broken config).
type Project struct {
	Name string
	Repo string
	Deps Deps
	Err  error
}

var projectColors = []func(string) string{ansi.Cron, ansi.Tool, ansi.Accent, ansi.Live, ansi.Info}

// Overview is vteam status --all split for the TUI: the Projects section, every section after it, and the board
// the TUI draws its pipeline from (with each project's own sections, for when the TUI is scoped to it).
type Overview struct {
	Banner   string
	Projects []string
	Sections []string
	Board    Board
}

func (o Overview) Lines() []string {
	lines := append([]string{o.Banner}, o.Projects...)
	return append(lines, o.Sections...)
}

// RenderAll renders every project in one set of sections, each row tagged with its project (when there is more
// than one) and the waiting tasks merged oldest first. Projects that fail to load are listed under Waiting on you.
// A non-zero pipeline adds the pipeline sections over all projects together.
func RenderAll(ctx context.Context, root string, projects []Project, now time.Time, pipeline time.Duration) []string {
	return LoadOverview(ctx, root, projects, now, pipeline).Lines()
}

// LoadOverview loads every project once and renders vteam status --all from it, keeping the board for the TUI.
func LoadOverview(ctx context.Context, root string, projects []Project, now time.Time, pipeline time.Duration) Overview {
	o := Overview{
		Banner: log.FormatBanner("status", fmt.Sprintf("%d projects", len(projects))),
		Board:  Board{SchedulerRunning: schedule.ReadPID(root) > 0},
	}
	scheduler := schedule.RenderScheduler(root, nil, now)
	if len(projects) == 0 {
		o.Projects = []string{log.FormatSection("Projects"), log.FormatListItem(ansi.Muted("·"), ansi.Dim("no projects (run a vteam command in one to register it)"))}
		o.Sections = scheduler
		return o
	}

	loaded := make([]projectStatus, len(projects))
	errs := make([]error, len(projects))
	var wg sync.WaitGroup
	for i, p := range projects {
		if errs[i] = p.Err; p.Err == nil {
			wg.Go(func() { loaded[i], errs[i] = load(ctx, p.Deps) })
		}
	}
	wg.Wait()

	width, repoWidth := 0, 0
	for _, p := range projects {
		width = max(width, len(p.Name))
		repoWidth = max(repoWidth, len([]rune(statedir.Short(repoOf(p)))))
	}
	r := report{now: now, limit: allWaitingLimit}
	o.Projects = []string{log.FormatSection(fmt.Sprintf("Projects (%d)", len(projects)))}
	for i, p := range projects {
		paint := projectColors[i%len(projectColors)]
		tag := ""
		if len(projects) > 1 {
			tag = paint(ansi.Bold(log.PadEnd(p.Name, width))) + "  "
		}
		head := paint("▌") + ansi.Bold(log.PadEnd(p.Name, width)) + "  " + ansi.Muted(log.PadEnd(statedir.Short(repoOf(p)), repoWidth)) + "  "
		var row, bar string
		own := report{now: now, limit: waitingLimit}
		if errs[i] != nil {
			row = log.FormatListItem(ansi.Fail("✗"), head+ansi.Fail("failed to load"))
			text := errs[i].Error()
			if tag == "" {
				text = p.Name + ": " + text
			}
			own.broken = []string{log.FormatListItem(ansi.Fail("✗"), tag+text)}
			r.broken = append(r.broken, own.broken...)
		} else {
			ps := loaded[i]
			ps.tag = tag
			ps.issues = ps.problems(ctx)
			glyph, summary := ps.summary()
			bar = ps.projectBar()
			row = log.FormatListItem(glyph, head+bar+"  "+summary)
			r.projects = append(r.projects, ps)
			o.Board.Agents = append(o.Board.Agents, ps.boardAgents(p.Name, now)...)
			o.Board.Tasks = append(o.Board.Tasks, ps.boardTasks(p.Name, now, pipeline)...)
			own.projects = []projectStatus{ps}
		}
		var sections []string
		if p.Err == nil {
			sections = own.render(schedule.RenderScheduler(root, &p.Deps.Project, now), pipeline)
		} else {
			sections = own.renderWaitingOnYou()
		}
		o.Projects = append(o.Projects, row)
		o.Board.Projects = append(o.Board.Projects, BoardProject{Name: p.Name, Row: row, Bar: bar, Paint: paint, Sections: sections})
	}
	o.Sections = r.render(scheduler, pipeline)
	return o
}

func repoOf(p Project) string {
	if p.Repo != "" {
		return p.Repo
	}
	return p.Deps.Project.Repo
}

// summary is the project's row glyph and tally for the Projects section.
func (ps projectStatus) summary() (glyph, text string) {
	triage, review := 0, 0
	for _, t := range ps.idx.All {
		switch stageOf(t) {
		case stageInbox:
			triage++
		case stagePROpen:
			review++
		}
	}
	crons := len(schedule.ProjectJobs(ps.d.Project))
	var parts []string
	add := func(n int, paint func(string) string, label string) {
		if n > 0 {
			parts = append(parts, paint(fmt.Sprintf("%d %s", n, label)))
		}
	}
	add(len(ps.running), ansi.Live, "running")
	add(len(ps.issues), ansi.Fail, "problems")
	add(triage, ansi.Accent, "to triage")
	add(review, ansi.Cron, "PRs open")
	add(crons, ansi.Cron, "on cron")
	switch {
	case len(ps.running) > 0:
		glyph = ansi.Live("●")
	case len(ps.issues) > 0:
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
	for _, ps := range r.projects {
		all.tasks = append(all.tasks, ps.idx.All...)
		all.runs = append(all.runs, runstate.ListSince(ps.d.Project.Dir(), r.now.Add(-window))...)
		all.sessions = append(all.sessions, session.List(ps.d.Project.Dir())...)
	}
	return renderPipeline(all, window, r.now)
}

func loadAgents(cwd string) loadedAgents {
	var l loadedAgents
	for _, name := range config.ListAgentNames(cwd) {
		agent, err := config.ResolveAgent(name, cwd)
		if err != nil {
			l.errors = append(l.errors, fmt.Sprintf("agent %q failed to load: %s", name, err))
			continue
		}
		l.agents = append(l.agents, agent)
	}
	return l
}

func findRunningJobs(d Deps, idx tasks.Index) []runningJob {
	var jobs []runningJob
	for _, run := range runstate.FindLive(d.Project.Dir()) {
		job := runningJob{LiveRun: run}
		for _, t := range idx.ByStatus[model.StatusActive] {
			if t.Metadata[model.MetaClaimedHost] == d.Host && t.Metadata[model.MetaClaimedPID] == strconv.Itoa(run.Lock.PID) {
				job.task = &t
				break
			}
		}
		jobs = append(jobs, job)
	}
	return jobs
}

func (r report) renderRunning() []string {
	lines := []string{log.FormatSection("Running")}
	width := 0
	for _, ps := range r.projects {
		for _, job := range ps.running {
			width = max(width, len(job.Name))
		}
	}
	for _, ps := range r.projects {
		for _, job := range ps.running {
			meta := ansi.Muted(fmt.Sprintf("pid %d · %s", job.Lock.PID, log.FormatAge(r.now.Sub(job.Lock.Time()))))
			task := ""
			if job.task != nil {
				task = "  " + formatTask(*job.task)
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
		for _, s := range session.List(ps.d.Project.Dir()) {
			age := ""
			if started, err := time.Parse(time.RFC3339Nano, s.StartedAt); err == nil {
				age = " · " + log.FormatAge(r.now.Sub(started))
			}
			task := ""
			if s.Task != nil {
				task = "  " + formatTask(*s.Task)
			}
			switch s.Status {
			case session.Open, session.Submitting:
				lines = append(lines, log.FormatListItem(ansi.Live("◆"), ps.tag+ansi.Bold(s.Agent)+"  "+ansi.Muted(s.Handle+age)+task))
				lines = append(lines, log.FormatListDetail("worktree", statedir.Short(s.WorktreePath)))
			case session.Abandoned:
				if _, err := os.Stat(s.WorktreePath); err != nil {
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
		for _, a := range ps.loaded.agents {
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
		for _, a := range ps.loaded.agents {
			if a.Input != "" {
				lines = append(lines, log.FormatListItem(ansi.Info("•"), ps.tag+ansi.Bold(log.PadEnd(a.Name, width))+"  "+describeNextPick(a, ps.ready, ps.d.Config)))
			}
		}
	}
	return lines
}

func describeNextPick(a *config.Agent, ready []model.Task, cfg *config.Config) string {
	if a.Input == config.InputPR {
		if a.PRTriggerLabel != "" {
			return fmt.Sprintf("open PRs labelled %q", a.PRTriggerLabel)
		}
		return "any open PR with review feedback"
	}
	if a.Input == config.InputReview {
		if a.ReviewFilter != nil && len(a.ReviewFilter.Authors) > 0 {
			return "open PRs by " + strings.Join(a.ReviewFilter.Authors, ", ") + ", once per head commit"
		}
		return "any open PR, once per head commit"
	}
	task, ok := tasks.PickNext(ready, a.TaskFilter, cfg.Tasks.MaxRetries)
	if !ok {
		return ansi.Dim("nothing ready")
	}
	followUp := ""
	if a.Worktree && task.Metadata[model.MetaPRURL] != "" {
		followUp = ansi.Muted(" (PR follow-up)")
	}
	return formatTask(task) + followUp
}

func (r report) renderAwaitingMerge() []string {
	var rows []string
	for _, ps := range r.projects {
		for _, t := range ps.idx.ByStatus[model.StatusActive] {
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
		for _, is := range ps.issues {
			items = append(items, log.FormatListItem(is.glyph, ps.tag+is.text))
		}
		waiting = append(waiting, collectWaiting(ps.tag, ps.idx.All, r.now)...)
	}
	items = append(items, renderWaiting(waiting, r.limit)...)
	if len(items) == 0 {
		return nil
	}
	return append([]string{log.FormatSection("Waiting on you")}, items...)
}

// problems lists what is broken in the project: agents that fail to load, tasks no agent will pick, stuck claims,
// pushed tasks without their PR, leftover worktrees, and memory that needs pruning.
func (ps projectStatus) problems(ctx context.Context) []issue {
	d := ps.d
	var items []issue
	warning := func(text string) { items = append(items, issue{ansi.Warn("!"), text}) }
	failure := func(text string) { items = append(items, issue{ansi.Fail("✗"), text}) }

	for _, e := range ps.loaded.errors {
		failure(e)
	}
	names := make([]string, len(ps.loaded.agents))
	for i, a := range ps.loaded.agents {
		names[i] = a.Name
	}
	failing := runstate.Failing(d.Project.Dir(), names, failedRunsThreshold)
	for _, name := range names {
		last, ok := failing[name]
		if !ok {
			continue
		}
		text := fmt.Sprintf("%s failed its last %d runs", ansi.Bold(name), failedRunsThreshold)
		if started, ok := parseTime(last.StartedAt); ok {
			text += ansi.Muted(", latest " + log.FormatAge(d.Now().Sub(started)) + " ago")
		}
		failure(text + "\n" + ansi.Muted("error") + " " + log.OneLine(last.Error, maxErrorLength))
	}
	var taskAgents []*config.Agent
	for _, a := range ps.loaded.agents {
		if a.Input == config.InputTask {
			taskAgents = append(taskAgents, a)
		}
	}
	for _, t := range ps.idx.ByStatus[model.StatusTodo] {
		ref := ansi.Bold(t.Ref)
		routed := false
		for _, a := range taskAgents {
			if tasks.MatchesFilter(t, a.TaskFilter) {
				routed = true
				break
			}
		}
		switch {
		case !routed:
			failure(ref + " matches no agent's taskFilter and will never be picked")
		case t.RetryCount >= d.Config.Tasks.MaxRetries:
			failure(fmt.Sprintf("%s hit max retries (%d/%d) and will not be picked", ref, t.RetryCount, d.Config.Tasks.MaxRetries))
		}
	}

	for _, t := range ps.idx.ByStatus[model.StatusActive] {
		ref := ansi.Bold(t.Ref)
		pid := tasks.ClaimedPID(t)
		switch {
		case tasks.HeldBySession(t), tasks.InReview(t):
		case pid == 0:
			warning(ref + " is active without a vteam claim " + ansi.Muted("(reset it by hand if it is stuck)"))
		case t.Metadata[model.MetaClaimedHost] == d.Host && !d.IsAlive(pid):
			failure(fmt.Sprintf("%s is active but its process (pid %d) is dead %s", ref, pid, ansi.Muted("(run 'vteam clean')")))
		}
	}

	for _, t := range ps.idx.ByStatus[model.StatusBacklog] {
		if tasks.PRCreationFailed(t) {
			failure(fmt.Sprintf("%s is pushed to %s but creating its PR failed\n%s", ansi.Bold(t.Ref), t.Metadata[model.MetaBranch],
				ansi.Muted("(open the PR, then run 'aven edit "+t.Ref+" --status active --metadata pr-url=<url>')")))
		}
	}

	inUse := session.WorktreePaths(d.Project.Dir())
	for _, r := range ps.running {
		if r.State != nil && r.State.WorktreePath != "" {
			inUse = append(inUse, r.State.WorktreePath)
		}
	}
	var leftovers []string
	for _, dir := range statedir.WorktreeDirs(d.Project.Dir(), d.Cwd) {
		if found, err := d.Orphans(ctx, d.Cwd, dir, inUse); err == nil {
			leftovers = append(leftovers, found...)
		}
	}
	if len(leftovers) > 0 {
		lines := []string{fmt.Sprintf("%d worktree(s) with no running agent %s", len(leftovers), ansi.Muted("(run 'vteam clean')"))}
		for _, p := range leftovers {
			lines = append(lines, ansi.Muted(statedir.Short(p)))
		}
		warning(strings.Join(lines, "\n"))
	}

	for _, a := range ps.loaded.agents {
		if a.Memory == nil {
			continue
		}
		if n := memory.CountFacts(d.Project.Dir(), a.Name); n > memory.FactsWarnLines {
			path := statedir.Short(memory.FactsPath(d.Project.Dir(), a.Name))
			warning(fmt.Sprintf("%s has %d memory facts %s", ansi.Bold(a.Name), n, ansi.Muted("(prune "+path+")")))
		}
	}
	return items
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

func formatTask(t model.Task) string {
	paint, ok := severityColor[t.Severity]
	if !ok {
		paint = ansi.Muted
	}
	return ansi.Bold(t.Ref) + " " + paint("["+string(t.Severity)+"]") + " " + t.Title
}
