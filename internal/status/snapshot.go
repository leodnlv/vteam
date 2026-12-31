package status

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/memory"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/schedule"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/statedir"
	"github.com/leodnlv/vteam/internal/tasks"
	"golang.org/x/sync/errgroup"
)

// Overview is a snapshot of one or more projects. It holds data only: its methods render it without reading anything
// else, so they are safe to call on a UI thread.
type Overview struct {
	Taken time.Time
	// Pipeline is the window of the pipeline sections, which the run states and the board's done tasks were loaded for;
	// zero leaves the sections out.
	Pipeline     time.Duration
	SchedulerPID int
	// Jobs are the enabled crons of every registered project.
	Jobs     []schedule.Job
	Projects []LoadedProject
	Board    Board
}

// LoadedProject is everything the rows of one project are rendered from. With Err set, only Name, Repo, NoConfig, and
// Jobs are.
type LoadedProject struct {
	Name string
	Repo string
	Err  error
	// NoConfig means Err is about the project's config, so not even its crons are known.
	NoConfig   bool
	MaxRetries int
	Jobs       []schedule.Job
	Tasks      tasks.Index
	Ready      []model.Task
	Agents     []*config.Agent
	Running    []RunningJob
	Sessions   []Session
	// Runs are the run states that can be in the Overview's pipeline window.
	Runs     []model.RunState
	Problems []Problem
}

type RunningJob struct {
	runstate.LiveRun
	Task *model.Task
}

type Session struct {
	session.Session
	// Leftover is an abandoned session whose worktree is still there to clean up.
	Leftover bool
}

type ProblemKind int

const (
	// ProblemAgentConfig is an agent that fails to load (Message).
	ProblemAgentConfig ProblemKind = iota
	// ProblemFailingAgent is an agent whose last runs all failed (Agent, Run is the newest).
	ProblemFailingAgent
	// ProblemUnrouted and ProblemRetriesExhausted are todo tasks no agent will pick (Task).
	ProblemUnrouted
	ProblemRetriesExhausted
	// ProblemUnclaimed and ProblemDeadClaim are active tasks nobody works on (Task).
	ProblemUnclaimed
	ProblemDeadClaim
	// ProblemNoPR is a pushed task whose PR could not be created (Task).
	ProblemNoPR
	// ProblemWorktrees are worktrees no running agent uses (Paths).
	ProblemWorktrees
	// ProblemMemory is an agent with too many memory facts (Agent, Facts, and their file in Paths).
	ProblemMemory
)

// Problem is something broken in a project; its kind says which fields are set.
type Problem struct {
	Kind    ProblemKind
	Message string
	Agent   string
	Run     model.RunState
	Task    model.Task
	Paths   []string
	Facts   int
}

// LoadOverview loads every project once. A project that fails to load keeps its error in the snapshot.
func LoadOverview(ctx context.Context, root string, projects []Project, now time.Time, pipeline time.Duration) Overview {
	o := Overview{Taken: now, Pipeline: pipeline, SchedulerPID: schedule.ReadPID(root), Jobs: schedule.FindJobs(root)}
	o.Board.SchedulerRunning = o.SchedulerPID > 0
	o.Projects = make([]LoadedProject, len(projects))
	var wg sync.WaitGroup
	for i, p := range projects {
		wg.Go(func() { o.Projects[i] = load(ctx, p, now, pipeline) })
	}
	wg.Wait()
	for i, p := range o.Projects {
		if p.Err == nil {
			o.Board.Agents = append(o.Board.Agents, p.boardAgents(now)...)
			o.Board.Tasks = append(o.Board.Tasks, p.boardTasks(projects[i].Deps, now, pipeline)...)
		}
	}
	return o
}

func load(ctx context.Context, p Project, now time.Time, pipeline time.Duration) LoadedProject {
	d := p.Deps
	l := LoadedProject{Name: p.Name, Repo: p.Repo, Err: p.Err, NoConfig: p.Err != nil}
	if l.Repo == "" {
		l.Repo = d.Project.Repo
	}
	if l.Err != nil {
		return l
	}
	l.MaxRetries = d.Config.Tasks.MaxRetries
	l.Jobs = schedule.ProjectJobs(d.Project)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) { l.Tasks, err = d.Tasks.GetIndex(gctx); return })
	g.Go(func() (err error) { l.Ready, err = d.Tasks.ListReady(gctx); return })
	if l.Err = g.Wait(); l.Err != nil {
		return l
	}
	state := d.Project.Dir()
	agents, agentErrors := loadAgents(d.Cwd)
	l.Agents = agents
	l.Sessions = loadSessions(state)
	live := runstate.FindLive(state)
	l.Tasks = claimFollowedUp(l.Tasks, live, l.Sessions, d.Host)
	l.Running = findRunningJobs(d.Host, l.Tasks, live)
	if pipeline > 0 {
		l.Runs = runstate.ListSince(state, now.Add(-pipeline))
	}
	l.Problems = l.findProblems(ctx, d, agentErrors)
	return l
}

func loadAgents(cwd string) (agents []*config.Agent, errors []string) {
	for _, name := range config.ListAgentNames(cwd) {
		agent, err := config.ResolveAgent(name, cwd)
		if err != nil {
			errors = append(errors, fmt.Sprintf("agent %q failed to load: %s", name, err))
			continue
		}
		agents = append(agents, agent)
	}
	return agents, errors
}

// claimFollowedUp shows the tasks in review whose pull request a run or an interactive session follows up on as claimed by
// it. aven does not know, because the claim is on the pull request.
func claimFollowedUp(idx tasks.Index, live []runstate.LiveRun, sessions []Session, host string) tasks.Index {
	claims := map[string]map[string]string{}
	for _, run := range live {
		if run.State != nil && run.State.FollowUp != nil && run.State.TaskRef != "" {
			claims[run.State.TaskRef] = tasks.ClaimMetadata(run.State.RunID, run.Lock.PID, host)
		}
	}
	for _, s := range sessions {
		if s.IsOpen() && s.PickedPR && s.Task != nil {
			claims[s.Task.Ref] = tasks.SessionClaimMetadata(s.RunID, host)
		}
	}
	if len(claims) == 0 {
		return idx
	}
	all := slices.Clone(idx.All)
	for i, t := range all {
		if claim := claims[t.Ref]; claim != nil && tasks.InReview(t) {
			all[i].Metadata = maps.Clone(t.Metadata)
			maps.Copy(all[i].Metadata, claim)
		}
	}
	return tasks.NewIndex(all)
}

func findRunningJobs(host string, idx tasks.Index, live []runstate.LiveRun) []RunningJob {
	var jobs []RunningJob
	for _, run := range live {
		job := RunningJob{LiveRun: run}
		for _, t := range idx.ByStatus[model.StatusActive] {
			if t.Metadata[model.MetaClaimedHost] == host && t.Metadata[model.MetaClaimedPID] == strconv.Itoa(run.Lock.PID) {
				job.Task = &t
				break
			}
		}
		jobs = append(jobs, job)
	}
	return jobs
}

func loadSessions(state string) []Session {
	var sessions []Session
	for _, s := range session.List(state) {
		loaded := Session{Session: s}
		if s.Status == session.Abandoned {
			_, err := os.Stat(s.WorktreePath)
			loaded.Leftover = err == nil
		}
		sessions = append(sessions, loaded)
	}
	return sessions
}

// findProblems lists what is broken in the project: agents that fail to load, tasks no agent will pick, stuck claims,
// pushed tasks without their PR, leftover worktrees, and memory that needs pruning.
func (p LoadedProject) findProblems(ctx context.Context, d Deps, agentErrors []string) []Problem {
	state := d.Project.Dir()
	var found []Problem
	for _, e := range agentErrors {
		found = append(found, Problem{Kind: ProblemAgentConfig, Message: e})
	}
	names := make([]string, len(p.Agents))
	for i, a := range p.Agents {
		names[i] = a.Name
	}
	failing := runstate.Failing(state, names, failedRunsThreshold)
	for _, name := range names {
		if last, ok := failing[name]; ok {
			found = append(found, Problem{Kind: ProblemFailingAgent, Agent: name, Run: last})
		}
	}
	var filters []config.TaskFilter
	for _, a := range p.Agents {
		if a.Input == config.InputTask {
			filters = append(filters, a.TaskFilter)
		}
	}
	for _, t := range p.Tasks.ByStatus[model.StatusTodo] {
		switch tasks.PickabilityOf(t, filters, p.MaxRetries) {
		case tasks.Unrouted:
			found = append(found, Problem{Kind: ProblemUnrouted, Task: t})
		case tasks.RetriesExhausted:
			found = append(found, Problem{Kind: ProblemRetriesExhausted, Task: t})
		}
	}
	for _, t := range p.Tasks.ByStatus[model.StatusActive] {
		switch tasks.HolderOf(t, d.Host, d.IsAlive) {
		case tasks.HolderNone:
			found = append(found, Problem{Kind: ProblemUnclaimed, Task: t})
		case tasks.HolderDeadProcess:
			found = append(found, Problem{Kind: ProblemDeadClaim, Task: t})
		}
	}
	for _, t := range p.Tasks.ByStatus[model.StatusBacklog] {
		if tasks.PRCreationFailed(t) {
			found = append(found, Problem{Kind: ProblemNoPR, Task: t})
		}
	}

	var inUse []string
	for _, s := range p.Sessions {
		if s.HoldsWorktree() {
			inUse = append(inUse, s.WorktreePath)
		}
	}
	for _, r := range p.Running {
		if r.State != nil && r.State.WorktreePath != "" {
			inUse = append(inUse, r.State.WorktreePath)
		}
	}
	if leftovers, err := d.Orphans(ctx, d.Cwd, statedir.WorktreesDir(state), inUse); err == nil && len(leftovers) > 0 {
		found = append(found, Problem{Kind: ProblemWorktrees, Paths: leftovers})
	}

	for _, a := range p.Agents {
		if a.Memory == nil {
			continue
		}
		if n := memory.CountFacts(state, a.Name); n > memory.FactsWarnLines {
			found = append(found, Problem{Kind: ProblemMemory, Agent: a.Name, Facts: n, Paths: []string{memory.FactsPath(state, a.Name)}})
		}
	}
	return found
}
