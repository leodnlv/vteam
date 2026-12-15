package status

import (
	"slices"
	"strings"
	"time"

	"github.com/leodnlv/vteam/internal/ansi"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/ensuremerge"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/schedule"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/tasks"
)

// Stage is a column of the Overview's pipeline board.
type Stage int

const (
	// StageNeedsYou holds tasks waiting on a human: inbox tasks to triage, PRs to review, and stuck tasks.
	StageNeedsYou Stage = iota
	// StageQueued holds todo tasks an agent will pick.
	StageQueued
	// StageWorking holds active tasks a run or an interactive session works on.
	StageWorking
	// StageDone holds tasks closed within the Overview's window: merged, PR closed, rejected, or done without a PR.
	StageDone
)

var Stages = []Stage{StageNeedsYou, StageQueued, StageWorking, StageDone}

func (s Stage) String() string {
	return [...]string{"Needs you", "Queued", "Working", "Done"}[s]
}

// Need is why a task in StageNeedsYou waits on a human.
type Need int

const (
	NeedNone Need = iota
	NeedTriage
	NeedReview
	// NeedStuck is a todo task no agent will pick (max retries, no matching taskFilter) or an active task whose
	// claim is dead or missing.
	NeedStuck
)

// Role is how an agent's agent.json shape moves tasks through the pipeline.
type Role int

const (
	// RoleFinder (output: "task") files findings into the inbox.
	RoleFinder Role = iota
	// RoleBuilder (input: "task") picks todo tasks and works on them.
	RoleBuilder
	// RoleAuthor (autoPR without an input) opens PRs with a receipt task.
	RoleAuthor
	// RoleReviewer (input: "review") reviews open PRs.
	RoleReviewer
	// RoleFixer (input: "pr") pushes to PRs carrying its trigger label.
	RoleFixer
	// RoleEnsurer is the merge ensurer: it closes merged and closed PRs' tasks and reopens sent-back ones.
	RoleEnsurer
	// RoleOther produces a generic deliverable and moves no task.
	RoleOther
)

func (r Role) String() string {
	return [...]string{"finder", "builder", "author", "reviewer", "fixer", "ensurer", "other"}[r]
}

func roleOf(a *config.Agent) Role {
	switch {
	case a.Input == config.InputTask:
		return RoleBuilder
	case a.Input == config.InputReview:
		return RoleReviewer
	case a.Input == config.InputPR:
		return RoleFixer
	case a.Output == config.OutputTask:
		return RoleFinder
	case a.AutoPR:
		return RoleAuthor
	}
	return RoleOther
}

type AgentState int

const (
	AgentManual AgentState = iota
	AgentCron
	AgentInteractive
	AgentRunning
)

type BoardAgent struct {
	Project string
	Name    string
	Role    Role
	State   AgentState
	// Since is when the run or the oldest open session started; Next is the cron's next fire (zero without a cron).
	Since time.Time
	Next  time.Time
	// Target is the task the run or session works on, "" when it has none.
	Target string
}

type BoardTask struct {
	Project string
	model.Task
	Stage Stage
	Need  Need
	// Outcome is how a done task ended: merged, PR closed, rejected, or done (without a PR).
	Outcome string
	// Created is when the task was filed; PROpened when its PR was first noted (zero without one); Closed the last
	// recorded activity of a done task (its newest note, completed, or creation).
	Created  time.Time
	PROpened time.Time
	Closed   time.Time
	// ClaimedBy is the agent working on an active task; Interactive when it holds it in an interactive session.
	ClaimedBy   string
	Interactive bool
	// Dead is an active task whose claiming process on this machine is gone; Unclaimed one active without a claim.
	Dead      bool
	DeadPID   int
	Unclaimed bool
	// Ready is a todo task aven lists as ready (dependencies met); Routed one some agent's taskFilter matches.
	Ready      bool
	Routed     bool
	MaxRetries int
	// NextPickOf are the agents that would pick this task next.
	NextPickOf []string
}

func (t BoardTask) Exhausted() bool { return t.RetryCount >= t.MaxRetries }

// Pickable is a queued task an agent can pick now.
func (t BoardTask) Pickable() bool { return t.Stage == StageQueued && t.Ready }

type BoardProject struct {
	Name string
	// Row is the project's line in the Projects section.
	Row string
	// Bar is the in-flight bar inside Row, "" when the project failed to load.
	Bar string
	// Paint colors the project's tick and tag.
	Paint func(string) string
	// Sections are the sections after Projects (as in Overview.Sections, rows still tagged) for this project alone.
	Sections []string
}

// Board is the snapshot the Overview's Projects list and pipeline are drawn from: every registered project's
// agents and tasks as they are now.
type Board struct {
	Projects         []BoardProject
	Agents           []BoardAgent
	Tasks            []BoardTask
	SchedulerRunning bool
}

var outcomes = map[int]string{stageMerged: "merged", stagePRClosed: "PR closed", stageRejected: "rejected", stageDone: "done"}

// lastActivity is the newest recorded timestamp of a task: a note, completed, or its creation.
func lastActivity(t model.Task) time.Time {
	last, _ := parseTime(t.CreatedAt)
	if at, ok := parseTime(t.Metadata[model.MetaCompleted]); ok && at.After(last) {
		last = at
	}
	for _, n := range t.Notes {
		if at, ok := parseTime(n.CreatedAt); ok && at.After(last) {
			last = at
		}
	}
	return last
}

func (ps projectStatus) boardAgents(name string, now time.Time) []BoardAgent {
	crons := map[string]string{}
	for _, j := range schedule.ProjectJobs(ps.d.Project) {
		crons[j.Name] = j.Cron
	}
	sessions := map[string][]session.Session{}
	for _, s := range session.ListOpen(ps.d.Project.Dir()) {
		sessions[s.Agent] = append(sessions[s.Agent], s)
	}
	agent := func(agentName string, role Role) BoardAgent {
		a := BoardAgent{Project: name, Name: agentName, Role: role}
		if expr, ok := crons[agentName]; ok {
			a.State, a.Next = AgentCron, schedule.NextRun(expr, now)
		}
		for _, s := range sessions[agentName] {
			started, _ := parseTime(s.StartedAt)
			if a.State != AgentInteractive || started.Before(a.Since) {
				a.State, a.Since = AgentInteractive, started
				if s.Task != nil {
					a.Target = s.Task.Ref
				}
			}
		}
		for _, job := range ps.running {
			if job.Name == agentName {
				a.State, a.Since, a.Target = AgentRunning, job.Lock.Time(), ""
				if job.task != nil {
					a.Target = job.task.Ref
				}
			}
		}
		return a
	}
	var agents []BoardAgent
	for _, a := range ps.loaded.agents {
		agents = append(agents, agent(a.Name, roleOf(a)))
	}
	return append(agents, agent(ensuremerge.Name, RoleEnsurer))
}

// boardTasks places the project's tasks on the board, leaving out backlog tasks and, with a non-zero window, tasks
// closed before it.
func (ps projectStatus) boardTasks(name string, now time.Time, window time.Duration) []BoardTask {
	d := ps.d
	maxRetries := d.Config.Tasks.MaxRetries
	ready := map[string]bool{}
	for _, t := range ps.ready {
		ready[t.Ref] = true
	}
	var taskAgents []*config.Agent
	nextPicks := map[string][]string{}
	for _, a := range ps.loaded.agents {
		if a.Input != config.InputTask {
			continue
		}
		taskAgents = append(taskAgents, a)
		if t, ok := tasks.PickNext(ps.ready, a.TaskFilter, maxRetries); ok {
			nextPicks[t.Ref] = append(nextPicks[t.Ref], a.Name)
		}
	}
	runners := map[string]string{}
	for _, job := range ps.running {
		if job.task != nil {
			runners[job.task.Ref] = job.Name
		}
	}
	sessionAgents := map[string]string{}
	for _, s := range session.ListOpen(d.Project.Dir()) {
		sessionAgents[s.RunID] = s.Agent
	}

	var out []BoardTask
	for _, t := range ps.idx.All {
		bt := BoardTask{Project: name, Task: t, MaxRetries: maxRetries}
		bt.Created, _ = parseTime(t.CreatedAt)
		switch stage := stageOf(t); stage {
		case stageBacklog:
			continue
		case stageInbox:
			bt.Stage, bt.Need = StageNeedsYou, NeedTriage
		case stagePROpen:
			bt.Stage, bt.Need = StageNeedsYou, NeedReview
			bt.PROpened, _ = firstPR(t)
		case stageTodo:
			bt.Stage = StageQueued
			bt.Ready = ready[t.Ref]
			bt.NextPickOf = nextPicks[t.Ref]
			for _, a := range taskAgents {
				if tasks.MatchesFilter(t, a.TaskFilter) {
					bt.Routed = true
					break
				}
			}
			if !bt.Routed || bt.Exhausted() {
				bt.Stage, bt.Need = StageNeedsYou, NeedStuck
			}
		case stageActive:
			bt.Stage = StageWorking
			pid := tasks.ClaimedPID(t)
			switch {
			case tasks.HeldBySession(t):
				bt.ClaimedBy, bt.Interactive = sessionAgents[t.Metadata[model.MetaClaimedSession]], true
			case runners[t.Ref] != "":
				bt.ClaimedBy = runners[t.Ref]
			case pid == 0:
				bt.Unclaimed = true
			case t.Metadata[model.MetaClaimedHost] == d.Host && !d.IsAlive(pid):
				bt.Dead, bt.DeadPID = true, pid
			}
			if bt.Dead || bt.Unclaimed {
				bt.Stage, bt.Need = StageNeedsYou, NeedStuck
			}
		default:
			bt.Stage, bt.Outcome, bt.Closed = StageDone, outcomes[stage], lastActivity(t)
			if window > 0 && bt.Closed.Before(now.Add(-window)) {
				continue
			}
		}
		out = append(out, bt)
	}
	return out
}

// barStages are the in-flight stages of a project's bar in the Projects section, painted as in Tasks created.
var barStages = []int{stageInbox, stageTodo, stageActive, stagePROpen}

const projectBarWidth = 24

// projectBar draws how the project's in-flight tasks split across inbox, todo, active, and PR open.
func (ps projectStatus) projectBar() string {
	counts := make([]int, len(stages))
	for _, t := range ps.idx.All {
		if s := stageOf(t); slices.Contains(barStages, s) {
			counts[s]++
		}
	}
	if sum(counts) == 0 {
		return ansi.Rule(strings.Repeat("░", projectBarWidth))
	}
	return stackedBar(counts, projectBarWidth)
}

// FormatTask renders a task as its bold ref, colored severity, and title, as every status row does.
func FormatTask(t model.Task) string { return formatTask(t) }

// Origin is the agent that found the task, or "by hand".
func Origin(t model.Task) string { return origin(t) }
