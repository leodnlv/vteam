// Package run is the orchestration flow of `vteam run <agent>`: pick work, run Claude, and apply its output.
package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/leodnlv/vteam/internal/claude"
	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/execx"
	"github.com/leodnlv/vteam/internal/git"
	"github.com/leodnlv/vteam/internal/identity"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/memory"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/notify"
	"github.com/leodnlv/vteam/internal/output"
	"github.com/leodnlv/vteam/internal/platform"
	"github.com/leodnlv/vteam/internal/prompt"
	"github.com/leodnlv/vteam/internal/retention"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/slugify"
	"github.com/leodnlv/vteam/internal/statedir"
	"github.com/leodnlv/vteam/internal/tasks"
	"github.com/leodnlv/vteam/internal/workmux"
)

// Worktrees is the git work the orchestrator does; *git.Git implements it.
type Worktrees interface {
	CreateWorktree(ctx context.Context, repoRoot, taskSlug, baseBranch, worktreeDir string) (git.Session, error)
	CheckoutWorktree(ctx context.Context, repoRoot, remoteBranch, worktreeDir string) (git.Session, error)
	RemoveWorktree(ctx context.Context, repoRoot, path string)
	MergeBaseBranch(ctx context.Context, worktree, baseBranch string) ([]string, error)
	Push(ctx context.Context, worktree, branch, expectedRemoteSHA string) error
	RemoteBranchSHA(ctx context.Context, worktree, branch string) (string, error)
	CommitSHA(ctx context.Context, dir string) (string, error)
	HasUncommittedChanges(ctx context.Context, dir string) bool
	CommitAll(ctx context.Context, dir, subject, body string) error
	CreateBranch(ctx context.Context, repoRoot, branch, remoteBranch string) (string, error)
	DeleteBranch(ctx context.Context, repoRoot, branch string) error
}

type Deps struct {
	Cwd string
	// State is the project state directory (statedir.Project.Dir): run states, locks, sessions, memory, worktrees.
	State    string
	Config   *config.Config
	Log      *log.Logger
	Tasks    tasks.Manager
	Claude   claude.Runner
	Git      Worktrees
	Platform platform.Platform
	Workmux  workmux.Client
	// Notifier is optional; nil means no notifications.
	Notifier notify.Notifier
	// Identity is who the agent acts as in git and on the platform; nil means the user.
	Identity Identity
	// Bin is the vteam executable an interactive session runs to submit.
	Bin string
	// InTmux means vteam runs inside tmux, so an interactive window opens in the user's session and gets focus.
	InTmux bool
	Now    func() time.Time
	PID    int
	Host   string
	// LockTimeout bounds the wait for the agent lock and the task claim lock.
	LockTimeout time.Duration
}

// Identity is an account other than the user's that the agent's git and platform commands run as.
type Identity interface {
	// Login names the account. It is called before any work, so it also reports a broken setup early.
	Login(ctx context.Context) (string, error)
}

// NewDeps wires the real dependencies. An agent with an identity gets git and the platform client running as it.
func NewDeps(cwd, state string, cfg *config.Config, logger *log.Logger, agent *config.Agent) (Deps, error) {
	var notifier notify.Notifier
	if cfg.NotificationsEnabled() {
		notifier = notify.New(execx.OS{})
	}
	var runner execx.Runner = execx.OS{}
	var id Identity
	if agent.Identity != "" {
		account, err := newAccount(cfg, agent, cwd)
		if err != nil {
			return Deps{}, err
		}
		runner, id = identity.Runner{Inner: runner, Account: account}, account
	}
	gitClient := git.New(logger)
	gitClient.Exec = runner
	return Deps{
		Cwd:         cwd,
		State:       state,
		Config:      cfg,
		Log:         logger,
		Tasks:       tasks.NewAven(cfg.Tasks),
		Claude:      claude.New(logger),
		Git:         gitClient,
		Platform:    platform.NewWith(cfg.Platform, runner, cwd),
		Workmux:     workmux.New(),
		Notifier:    notifier,
		Identity:    id,
		Bin:         executable(),
		InTmux:      os.Getenv("TMUX") != "",
		Now:         time.Now,
		PID:         os.Getpid(),
		Host:        tasks.Hostname(),
		LockTimeout: 30 * time.Second,
	}, nil
}

func newAccount(cfg *config.Config, agent *config.Agent, cwd string) (identity.Account, error) {
	id, ok := cfg.Identities[agent.Identity]
	if !ok {
		return nil, fmt.Errorf("agent %s: identity %q is not in vteam.config.json's identities", agent.Name, agent.Identity)
	}
	var account identity.Account
	var err error
	switch {
	case id.GitHub != nil && cfg.Platform == model.GitLab:
		return nil, fmt.Errorf("agent %s: identity %q is a GitHub App, but the platform is gitlab", agent.Name, agent.Identity)
	case id.GitLab != nil && cfg.Platform == model.GitHub:
		return nil, fmt.Errorf("agent %s: identity %q is a GitLab token, but the platform is github", agent.Name, agent.Identity)
	case id.GitHub != nil:
		account, err = identity.NewGitHubApp(*id.GitHub, cwd, execx.OS{})
	default:
		account, err = identity.NewGitLabToken(*id.GitLab, cwd, execx.OS{})
	}
	if err != nil {
		return nil, fmt.Errorf("agent %s: identity %q: %w", agent.Name, agent.Identity, err)
	}
	return account, nil
}

// ErrFailed means the run failed and the failure was already reported in the run output.
var ErrFailed = fmt.Errorf("agent run failed: %w", log.ErrReported)

// ErrStopKeepWorktree is the cancel cause of a run context that stops the run but keeps its worktree.
var ErrStopKeepWorktree = errors.New("stopped, keeping the worktree")

type Options struct {
	Focus string
	// Task is the ref of the task to claim instead of the next one by priority (input: task agents only).
	// It must be ready and routed to the agent; the retry limit does not apply.
	Task string
	// Interactive hands the prompt to an interactive Claude session in a workmux window instead of running claude -p.
	Interactive bool
	// LogPath is the run's log file, which submitting an interactive session appends to.
	LogPath string
}

// executable is the running vteam binary, or "vteam" from PATH when it is a `go run` build that will be gone.
func executable() string {
	path, err := execx.Self()
	if err != nil || strings.HasPrefix(path, os.TempDir()) || strings.Contains(path, "go-build") {
		return "vteam"
	}
	return path
}

// TmuxSession is the tmux session interactive windows open in when vteam runs outside tmux.
func TmuxSession(cfg *config.Config) string {
	return "vteam-" + slugify.Slugify(cfg.Tasks.Project)
}

func RunID(agent string, now time.Time) string {
	return now.Format("20060102-150405") + "-" + agent
}

func LocksDir(cwd string) string { return runstate.LocksDir(cwd) }

type runner struct {
	Deps
	// ctx is the context of every external call; it stops being cancellable once Claude has answered.
	ctx context.Context
	// stopCtx is the context Run was given; it is cancelled when the run is asked to stop.
	stopCtx context.Context
	agent   *config.Agent
	focus   string
	logPath string
	// chosenTask is the ref given with --task, or "" to pick the next task by priority.
	chosenTask string

	interactive bool
	// handle is the workmux worktree of an interactive run, localBranch its branch.
	handle      string
	localBranch string
	// startSHA is HEAD when the session was handed off; later commits are the session's own.
	startSHA string
	// scratch is an interactive worktree for an agent without worktree: true; nothing is committed from it.
	scratch bool
	// handedOff means the session is open, so the task stays claimed and the worktree stays.
	handedOff bool
	// submitted is the session being submitted or finalized, nil in a headless run; it records progress for a retry.
	submitted      *session.Session
	sessionCommits bool

	// locked means the run got the agent lock; one that never did did no work and leaves no run state.
	locked     bool
	runID      string
	startedAt  string
	task       *model.Task
	settled    bool
	review     *model.PRReviewContext
	followUp   *model.PRFollowUpContext
	codeReview *model.CodeReviewContext
	// reviewDir holds a review's worktree, so removing the worktree leaves it empty to delete.
	reviewDir  string
	worktree   *git.Session
	extraNotes []string
	prURL      string
	memUpdate  string
	memFacts   []string
	state      model.RunState
	outcome    *model.RunOutcome
}

// Run runs agent once. It returns ErrFailed when the run failed; the failure is already in the output.
func Run(ctx context.Context, d Deps, agent *config.Agent, opts Options) error {
	r := &runner{Deps: d, ctx: ctx, stopCtx: ctx, agent: agent, focus: opts.Focus, chosenTask: opts.Task, interactive: opts.Interactive, logPath: opts.LogPath}
	r.runID = RunID(agent.Name, d.Now())
	r.startedAt = model.ISOTime(d.Now())
	r.state = model.RunState{RunID: r.runID, Agent: agent.Name, StartedAt: r.startedAt}
	if err := os.MkdirAll(LocksDir(d.State), 0o755); err != nil {
		return err
	}

	agentLock, err := r.execute()
	stopped := err != nil && ctx.Err() != nil
	switch {
	case stopped:
		r.stop()
	case err != nil:
		r.fail(err)
	}
	r.finish(stopped)
	agentLock.Release()
	if stopped {
		return log.ErrStopped
	}
	if r.outcome != nil && r.outcome.Status == "failed" {
		return ErrFailed
	}
	return nil
}

func (r *runner) writeState() {
	if err := runstate.Write(r.State, r.state); err != nil {
		r.Log.Warn("failed to write run state: " + err.Error())
	}
}

func (r *runner) taskRef() *model.TaskRef {
	if r.task == nil {
		return nil
	}
	return &model.TaskRef{Title: r.task.Title, Severity: r.task.Severity}
}

func (r *runner) reviewedPR() *model.ReviewablePR {
	switch {
	case r.review != nil:
		pr := r.review.PR
		return &pr
	case r.codeReview != nil:
		pr := r.codeReview.PR.ReviewablePR
		return &pr
	}
	return nil
}

func (r *runner) branch() string {
	if r.worktree == nil {
		return ""
	}
	return r.worktree.Branch
}

func (r *runner) stop() {
	r.endState(model.RunStopped, model.ISOTime(r.Now()), "stopped")
}

// endState fills in the task and worktree itself, because a run can end after claiming or creating them but before recording them.
func (r *runner) endState(status model.RunStatus, endedAt, reason string) {
	if !r.locked {
		return
	}
	r.state.Status, r.state.CompletedAt, r.state.Error = status, endedAt, reason
	if r.task != nil {
		r.state.TaskRef = r.task.Ref
	}
	if r.worktree != nil {
		r.state.WorktreePath, r.state.BranchName = r.worktree.Path, r.worktree.Branch
	}
	r.writeState()
}

func (r *runner) keepWorktree() bool {
	return errors.Is(context.Cause(r.stopCtx), ErrStopKeepWorktree)
}

func (r *runner) fail(err error) {
	failedAt := model.ISOTime(r.Now())
	r.endState(model.RunFailed, failedAt, err.Error())
	r.outcome = &model.RunOutcome{
		Agent: r.agent.Name, Status: "failed", StartedAt: r.startedAt, CompletedAt: failedAt, Error: err.Error(),
		Focus: r.focus, Task: r.taskRef(), Branch: r.branch(), ReviewedPR: r.reviewedPR(),
	}
}

// execute does the run. It returns the agent lock so the caller can release it after cleanup.
func (r *runner) execute() (*lock.Lock, error) {
	r.Log.Section("Setup")
	agentLock, err := lock.Acquire(r.ctx, filepath.Join(LocksDir(r.State), r.agent.Name), r.agent.Name, r.LockTimeout)
	if err != nil {
		return nil, err
	}
	r.locked = true
	r.Log.Step("lock acquired")
	if err := r.logIdentity(); err != nil {
		return agentLock, err
	}

	if done, err := r.pickWork(); done || err != nil {
		if err == nil {
			r.recordRecovery()
		}
		return agentLock, err
	}

	r.state.Status = model.RunStarted
	if r.task != nil {
		r.state.TaskRef = r.task.Ref
	}
	r.writeState()

	if r.interactive {
		if err := r.prepareSession(); err != nil {
			return agentLock, err
		}
		return agentLock, r.handOff()
	}

	agentDir := r.Cwd
	if r.agent.Worktree {
		if err := r.prepareWorktree(); err != nil {
			return agentLock, err
		}
		agentDir = r.worktree.Path
	}

	out, err := r.runAgent(agentDir)
	if err != nil {
		return agentLock, err
	}
	// A stop from here on would cut a push off from its PR and task update, so the output is applied in full.
	r.ctx = context.WithoutCancel(r.stopCtx)
	return agentLock, r.applyOutput(out)
}

// recordRecovery ends a streak of failures when a run got as far as finding no work, which otherwise leaves no
// state, so an agent with an empty queue is not reported as failing forever.
func (r *runner) recordRecovery() {
	if len(runstate.Failing(r.State, []string{r.agent.Name}, 1)) == 0 {
		return
	}
	r.state.Status, r.state.CompletedAt = model.RunIdle, model.ISOTime(r.Now())
	r.writeState()
}

func (r *runner) logIdentity() error {
	if r.Identity == nil {
		return nil
	}
	login, err := r.Identity.Login(r.ctx)
	if err != nil {
		return fmt.Errorf("identity %q: %w", r.agent.Identity, err)
	}
	r.Log.Step("acting as " + login)
	return nil
}

// pickWork claims a task or finds a PR to work on. done is true when there is nothing to do.
func (r *runner) pickWork() (done bool, err error) {
	switch r.agent.Input {
	case config.InputTask:
		task, err := r.claimTask()
		if err != nil {
			return true, err
		}
		if task == nil {
			r.Log.Step("no eligible tasks, nothing to do")
			return true, nil
		}
		r.task = task
		picked := fmt.Sprintf("picked task %s: %s (%s)", task.Ref, task.Title, task.Severity)
		if r.chosenTask != "" {
			picked += ", chosen with --task"
		}
		r.Log.Step(picked)

		existing := task.Metadata[model.MetaPRURL]
		if !r.agent.Worktree || existing == "" {
			return false, nil
		}
		pr, err := r.Platform.PullRequest(r.ctx, existing)
		if err != nil {
			return true, err
		}
		if pr.State != model.PROpen {
			return true, r.parkTaskWithClosedPR(pr)
		}
		threads, err := r.Platform.OpenReviewThreads(r.ctx, pr.Number)
		if err != nil {
			return true, err
		}
		r.followUp = &model.PRFollowUpContext{PR: pr, Threads: threads}
		r.prURL = pr.URL
		r.Log.Step(fmt.Sprintf("following up on PR #%d (%d open review threads)", pr.Number, len(threads)))

	case config.InputPR:
		var labels []string
		if r.agent.PRTriggerLabel != "" {
			labels = []string{r.agent.PRTriggerLabel}
		}
		pr, err := r.Platform.FindReviewablePR(r.ctx, labels)
		if err != nil {
			return true, err
		}
		if pr == nil {
			r.Log.Step("no PRs need a review response, nothing to do")
			return true, nil
		}
		comments, err := r.Platform.ReviewComments(r.ctx, pr.Number)
		if err != nil {
			return true, err
		}
		slug, err := r.Platform.RepoSlug(r.ctx)
		if err != nil {
			return true, err
		}
		r.review = &model.PRReviewContext{PR: *pr, Comments: comments, RepoSlug: slug}
		suffix := ""
		if len(comments) > 0 {
			suffix = fmt.Sprintf(" (%d comments)", len(comments))
		}
		r.Log.Step(fmt.Sprintf("picked PR #%d: %s%s", pr.Number, pr.Title, suffix))

	case config.InputReview:
		cr, err := r.pickPRToReview()
		if err != nil || cr == nil {
			return true, err
		}
		r.codeReview = cr
	}
	return false, nil
}

func (r *runner) claimTask() (*model.Task, error) {
	claimLock, err := lock.Acquire(r.ctx, filepath.Join(LocksDir(r.State), "task-claim"), r.agent.Name, r.LockTimeout)
	if err != nil {
		return nil, err
	}
	defer claimLock.Release()
	ready, err := r.Tasks.ListReady(r.ctx)
	if err != nil {
		return nil, err
	}
	task, ok, err := r.chooseTask(ready)
	if err != nil || !ok {
		return nil, err
	}
	claim := tasks.ClaimMetadata(r.runID, r.PID, r.Host)
	if r.interactive {
		claim = tasks.SessionClaimMetadata(r.runID, r.Host)
	}
	u := tasks.Update{Status: model.StatusActive, Metadata: claim}
	if tasks.HasReviewLabel(task) {
		u.RemoveLabels = []string{tasks.ReviewLabel}
	}
	if err := r.Tasks.Update(r.ctx, task.Ref, u); err != nil {
		return nil, err
	}
	return &task, nil
}

func (r *runner) chooseTask(ready []model.Task) (model.Task, bool, error) {
	if r.chosenTask == "" {
		task, ok := tasks.PickNext(ready, r.agent.TaskFilter, r.Config.Tasks.MaxRetries)
		return task, ok, nil
	}
	i := slices.IndexFunc(ready, func(t model.Task) bool { return strings.EqualFold(t.Ref, r.chosenTask) })
	if i < 0 {
		return model.Task{}, false, fmt.Errorf("task %s is not ready: it must be a todo task labelled %q with no open dependencies, not claimed by another run", r.chosenTask, r.Config.Tasks.Label)
	}
	if !tasks.MatchesFilter(ready[i], r.agent.TaskFilter) {
		return model.Task{}, false, fmt.Errorf("task %s is not routed to %s: it does not match the agent's taskFilter", ready[i].Ref, r.agent.Name)
	}
	return ready[i], true, nil
}

func (r *runner) claimKeys() []string {
	if r.interactive {
		return tasks.SessionClaimKeys
	}
	return tasks.ClaimKeys
}

func (r *runner) parkTaskWithClosedPR(pr model.PullRequestInfo) error {
	r.Log.Warn(fmt.Sprintf("PR %s is %s, moving task to backlog", pr.URL, pr.State))
	if err := r.Tasks.Update(r.ctx, r.task.Ref, tasks.Update{Status: model.StatusBacklog, RemoveMetadata: r.claimKeys()}); err != nil {
		return err
	}
	r.settled = true
	r.addNote(r.task.Ref, fmt.Sprintf("%s: skipped\n\nPR %s is %s, so there is no branch to push to. Remove the pr-url metadata and move the task to todo to start over on a new branch.", r.agent.Name, pr.URL, pr.State))
	return nil
}

func (r *runner) prepareWorktree() error {
	var session git.Session
	var err error
	dir := statedir.WorktreesDir(r.State)
	switch {
	case r.review != nil:
		r.Log.Step("checking out PR branch " + r.review.PR.Branch)
		r.markWorktreeInUse(dir, r.review.PR.Branch)
		session, err = r.Git.CheckoutWorktree(r.ctx, r.Cwd, r.review.PR.Branch, dir)
	case r.followUp != nil:
		r.Log.Step("checking out PR branch " + r.followUp.PR.Branch)
		r.markWorktreeInUse(dir, r.followUp.PR.Branch)
		session, err = r.Git.CheckoutWorktree(r.ctx, r.Cwd, r.followUp.PR.Branch, dir)
	case r.codeReview != nil:
		// A directory of its own, because a coder follow-up may have this branch checked out at the shared path.
		r.Log.Step("checking out PR branch " + r.codeReview.PR.Branch)
		r.reviewDir = filepath.Join(dir, "review-"+r.runID)
		r.markWorktreeInUse(r.reviewDir, r.codeReview.PR.Branch)
		session, err = r.Git.CheckoutWorktree(r.ctx, r.Cwd, r.codeReview.PR.Branch, r.reviewDir)
	default:
		slug := r.agent.Name + "-" + r.runID
		if r.task != nil {
			slug = r.task.Title + "-" + r.runID
		}
		r.markWorktreeInUse(dir, git.TaskBranch(slug))
		session, err = r.Git.CreateWorktree(r.ctx, r.Cwd, slug, r.Config.BaseBranch, dir)
	}
	if err != nil {
		removeEmptyParents(r.state.WorktreePath, r.reviewDir)
		r.state.WorktreePath = ""
		return err
	}
	r.worktree = &session
	if err := r.mergeBaseIfConflicting(); err != nil {
		return err
	}
	r.worktreeReady()
	return nil
}

// markWorktreeInUse records the worktree's path before it exists, so `vteam clean` leaves it alone while it is created.
func (r *runner) markWorktreeInUse(worktreeDir, branch string) {
	r.state.WorktreePath = git.WorktreePath(worktreeDir, branch)
	r.writeState()
}

func (r *runner) worktreeReady() {
	r.state.WorktreePath = r.worktree.Path
	r.state.BranchName = r.worktree.Branch
	r.writeState()
	r.Log.Step("worktree ready")
	r.Log.Field("path", statedir.Short(r.worktree.Path))
	r.Log.Field("branch", r.worktree.Branch)
}

func (r *runner) mergeBaseIfConflicting() error {
	session := *r.worktree
	if r.followUp != nil && r.followUp.PR.Mergeable == model.Conflicting {
		base := r.followUp.PR.BaseBranch
		r.Log.Warn(fmt.Sprintf("PR conflicts with %s, merging origin/%s", base, base))
		conflicted, err := r.Git.MergeBaseBranch(r.ctx, session.Path, base)
		if err != nil {
			return err
		}
		r.followUp.BaseMerge = &model.BaseBranchMerge{BaseBranch: base, ConflictedFiles: conflicted}
		if len(conflicted) > 0 {
			r.Log.Warn("conflicts in " + strings.Join(conflicted, ", "))
		} else {
			r.Log.OK("merged cleanly")
		}
	}
	return nil
}

func (r *runner) readMemory() (facts, log string) {
	if r.agent.Memory == nil {
		return "", ""
	}
	return memory.ReadFacts(r.State, r.agent.Name), memory.ReadLog(r.State, r.agent.Name)
}

func (r *runner) runAgent(dir string) (model.AgentOutput, error) {
	idx, err := r.Tasks.GetIndex(r.ctx)
	if err != nil {
		return model.AgentOutput{}, err
	}
	facts, recent := r.readMemory()
	parts, err := prompt.Build(prompt.Input{
		Agent: r.agent, Existing: idx.All, Task: r.task, Review: r.review, FollowUp: r.followUp, CodeReview: r.codeReview,
		Focus: r.focus, MemoryFacts: facts, MemoryLog: recent,
	})
	if err != nil {
		return model.AgentOutput{}, err
	}
	r.Log.Step("prompt built")

	title := "Agent: " + r.agent.Name
	if r.agent.Model != "" {
		title += " (" + r.agent.Model + ")"
	}
	r.Log.Section(title)
	r.state.Status = model.RunClaudeRunning
	r.writeState()

	res, err := r.Claude.Run(r.ctx, claude.Options{
		SystemPrompt: parts.SystemPrompt, UserPrompt: parts.UserPrompt, Dir: dir, Model: r.agent.Model,
		AllowedTools: r.agent.AllowedTools, DisallowedTools: r.agent.DisallowedTools, JSONSchema: parts.OutputSchema,
	})
	if err != nil {
		return model.AgentOutput{}, err
	}
	if res.ExitCode != 0 {
		return model.AgentOutput{}, exitError(res)
	}
	answer := res.StructuredOutput
	if answer == "" {
		answer = res.ResultText
	}
	if answer == "" {
		return model.AgentOutput{}, errors.New("claude produced no output")
	}

	r.state.Status = model.RunProcessing
	r.writeState()
	r.Log.Section("Result")
	out, err := output.Parse(answer)
	if err != nil {
		return out, err
	}
	r.memUpdate, r.memFacts = out.MemoryUpdate, out.MemoryFacts
	r.state.ClaudeOutput = &out
	r.state.CommitMessage = out.CommitMessage
	return out, nil
}

func exitError(res claude.Result) error {
	err := fmt.Errorf("claude exited with code %d", res.ExitCode)
	if message := res.FailureMessage(); message != "" {
		err = fmt.Errorf("%w: %s", err, message)
	}
	return err
}

func (r *runner) commitsAgentChanges(out model.AgentOutput, unresolved []string) bool {
	return out.CommitMessage != nil &&
		(out.Status == model.OutputCompleted || out.Status == model.OutputPartial) &&
		len(unresolved) == 0 &&
		r.Git.HasUncommittedChanges(r.ctx, r.worktree.Path)
}

// committedInSession reports whether an interactive session committed on its own (the user, typically) since hand-off.
func (r *runner) committedInSession(out model.AgentOutput) bool {
	if r.startSHA == "" || (out.Status != model.OutputCompleted && out.Status != model.OutputPartial) {
		return false
	}
	head, err := r.Git.CommitSHA(r.ctx, r.worktree.Path)
	return err == nil && head != r.startSHA
}

func (r *runner) mergedBaseCleanly() bool {
	return r.followUp != nil && r.followUp.BaseMerge != nil && len(r.followUp.BaseMerge.ConflictedFiles) == 0
}

func (r *runner) reportOutput(out model.AgentOutput) {
	if out.Status == model.OutputCompleted || out.Status == model.OutputPartial {
		r.Log.OK("agent " + string(out.Status))
	} else {
		r.Log.Warn("agent " + string(out.Status))
	}
	r.Log.Field("summary", strings.TrimSpace(out.Summary))
	if out.BlockerReason != "" {
		r.Log.Field("blocker", strings.TrimSpace(out.BlockerReason))
	}
	if r.agent.Output == config.OutputTask && (out.Content == nil || len(out.Content.Findings()) == 0) {
		r.Log.Step("no findings, no task created")
	}
}

func (r *runner) applyOutput(out model.AgentOutput) error {
	r.reportOutput(out)
	if out.Content != nil {
		var lines []string
		findings := out.Content.Findings()
		earlier := r.createdEarlier(findings)
		for i, body := range findings {
			if earlier[i] >= 0 {
				if err := r.keepCreatedTask(earlier[i]); err != nil {
					return err
				}
				continue
			}
			ref, err := r.Tasks.Create(r.ctx, body, r.agent.Name, tasks.LabelsOnCreate(r.Config.Tasks, r.agent.Name))
			if ref != "" {
				r.recordCreatedTask(ref, body, err != nil)
			}
			if err != nil {
				r.notifyTasksCreated(lines)
				return err
			}
			r.state.TasksCreated = append(r.state.TasksCreated, ref)
			lines = append(lines, taskLine(ref, body.Title))
			r.Log.OK(fmt.Sprintf("created task %s: %s (%s)", ref, body.Title, body.Severity))
		}
		r.notifyTasksCreated(lines)
	}

	var unresolved []string
	if r.worktree != nil && r.followUp != nil && r.followUp.BaseMerge != nil {
		unresolved = git.FindUnresolvedConflicts(r.worktree.Path, r.followUp.BaseMerge.ConflictedFiles)
	}
	if len(unresolved) > 0 {
		r.extraNotes = append(r.extraNotes, fmt.Sprintf("Unresolved merge conflicts in: %s. Nothing was committed.", strings.Join(unresolved, ", ")))
	}
	var commitMessage *model.CommitMessage
	if r.worktree != nil && r.commitsAgentChanges(out, unresolved) {
		commitMessage = out.CommitMessage
	}

	r.sessionCommits = r.worktree != nil && len(unresolved) == 0 && r.committedInSession(out)
	switch {
	case r.codeReview != nil:
		if err := r.postReview(out); err != nil {
			return err
		}
	case r.worktree != nil && r.scratch && !r.agent.ReadOnly:
		r.Log.Step("agent without a worktree, nothing committed")
	case r.worktree != nil && r.agent.ReadOnly:
		r.Log.Step("read-only agent, nothing committed")
		if r.review != nil {
			r.removeTriggerLabel(r.review.PR.Number)
		}
	case r.worktree != nil && (commitMessage != nil || r.mergedBaseCleanly() || r.sessionCommits):
		if err := r.publish(out, commitMessage); err != nil {
			return err
		}
	case r.worktree != nil:
		if err := r.recordNoChanges(out, unresolved); err != nil {
			return err
		}
	}
	if r.task != nil && !r.settled && (!r.agent.Worktree || r.agent.ReadOnly) {
		if err := r.settleWithoutPR(out); err != nil {
			return err
		}
	}

	if r.task != nil {
		r.addNote(r.task.Ref, formatRunNote(r.agent.Name, out, r.prURL, r.extraNotes))
	}

	completedAt := model.ISOTime(r.Now())
	r.state.Status = model.RunCompleted
	r.state.CompletedAt = completedAt
	r.writeState()
	r.outcome = &model.RunOutcome{
		Agent: r.agent.Name, Status: "completed", AgentStatus: out.Status, StartedAt: r.startedAt, CompletedAt: completedAt,
		Focus: r.focus, Task: r.taskRef(), Branch: r.branch(), PRURL: r.prURL, ReviewedPR: r.reviewedPR(),
		TasksCreated: r.state.TasksCreated, CommitMessage: r.state.CommitMessage, Content: out.Content,
	}
	return nil
}

// publish commits the agent's changes (or pushes a clean base merge), pushes, and settles PR and task.
func (r *runner) publish(out model.AgentOutput, commitMessage *model.CommitMessage) error {
	wt := r.worktree
	if commitMessage != nil {
		if err := r.Git.CommitAll(r.ctx, wt.Path, commitMessage.Subject, commitMessage.Body); err != nil {
			return err
		}
		r.Log.OK("committed " + commitMessage.Subject)
	} else if r.sessionCommits {
		r.Log.Step("pushing the commits made in the session")
	} else {
		r.Log.Step("no changes, pushing the merge of " + r.followUp.BaseMerge.BaseBranch)
	}
	sha, err := r.Git.CommitSHA(r.ctx, wt.Path)
	if err != nil {
		return err
	}
	r.state.CommitSHA = sha
	if err := r.push(sha); err != nil {
		return err
	}
	r.Log.OK("pushed " + wt.Branch)

	if r.review != nil {
		number := r.review.PR.Number
		if err := r.Platform.PostComment(r.ctx, number, fmt.Sprintf("Addressed review feedback in `%s`.", short(sha))); err != nil {
			r.Log.Warn("failed to post PR comment: " + err.Error())
		} else {
			r.Log.OK(fmt.Sprintf("commented on PR #%d", number))
		}
		r.removeTriggerLabel(number)
	}

	var prErr error
	switch {
	case r.followUp != nil:
		r.Log.OK("updated PR " + r.followUp.PR.URL)
		if len(out.ThreadReplies) > 0 {
			posted := r.postThreadReplies(out.ThreadReplies, sha)
			note := fmt.Sprintf("Replied to %d of %d review threads.", posted, len(out.ThreadReplies))
			r.extraNotes = append(r.extraNotes, note)
			r.Log.Step(note)
		}
	case r.agent.AutoPR:
		prErr = r.createPR(out)
	}

	if r.task != nil && prErr != nil {
		return r.parkTaskWithoutPR(prErr)
	}
	if r.task != nil {
		u := tasks.Update{
			Status:         model.StatusDone,
			Metadata:       map[string]string{model.MetaCompleted: model.ISOTime(r.Now()), model.MetaBranch: wt.Branch, model.MetaPRURL: r.prURL},
			RemoveMetadata: r.claimKeys(),
			AddLabels:      tasks.LabelsOnDone(r.Config.Tasks, r.agent.Name),
		}
		if r.prURL != "" {
			u.Status = model.StatusActive
			u.AddLabels = append(u.AddLabels, tasks.ReviewLabel)
		}
		if err := r.Tasks.Update(r.ctx, r.task.Ref, u); err != nil {
			return err
		}
		r.settled = true
		if r.prURL != "" {
			r.Log.OK(fmt.Sprintf("task %s in review", r.task.Ref))
		} else {
			r.Log.OK(fmt.Sprintf("task %s done", r.task.Ref))
		}
		r.notifyPublished(taskLine(r.task.Ref, r.task.Title))
	} else if r.prURL != "" {
		ref := r.recordPRTask(out)
		if ref != "" {
			r.state.TasksCreated = append(r.state.TasksCreated, ref)
		}
		r.notifyPublished(taskLine(ref, prTaskTitle(out)))
	}
	return nil
}

func (r *runner) notify(title, message string) {
	if r.Notifier == nil {
		return
	}
	if err := r.Notifier.Notify(r.ctx, title, message); err != nil {
		r.Log.Warn("failed to send notification: " + err.Error())
	}
}

func taskLine(ref, title string) string {
	return strings.TrimSpace(ref + " " + title)
}

func (r *runner) notifyTasksCreated(lines []string) {
	switch len(lines) {
	case 0:
	case 1:
		r.notify("vteam "+r.agent.Name+": new task", lines[0])
	default:
		r.notify(fmt.Sprintf("vteam %s: %d new tasks", r.agent.Name, len(lines)), strings.Join(lines, "\n"))
	}
}

// notifyPublished reports a pushed run: a new PR, a PR updated for its review, or a task done on a branch without a PR.
func (r *runner) notifyPublished(line string) {
	switch {
	case r.prURL != "" && r.followUp == nil:
		r.notify("vteam "+r.agent.Name+": PR created", line)
	case r.followUp != nil:
		r.notify("vteam "+r.agent.Name+": PR updated", line)
	case r.task != nil:
		r.notify("vteam "+r.agent.Name+": task done", line)
	}
}

var vteamPrefix = regexp.MustCompile(`(?i)^vteam:\s*`)

// createPR opens a PR for the pushed branch, or takes over the open one it already has (from an earlier submit of the
// same session, or a create call that failed halfway).
func (r *runner) createPR(out model.AgentOutput) error {
	body := fmt.Sprintf("Automated by vteam (%s).", r.agent.Name)
	if r.task != nil {
		body += "\n\nTask: " + r.task.Title
	}
	if out.CommitMessage != nil && out.CommitMessage.Body != "" {
		body = out.CommitMessage.Body
	}
	summary := ""
	if r.task != nil {
		summary = r.task.Title
	} else if out.CommitMessage != nil {
		summary = vteamPrefix.ReplaceAllString(out.CommitMessage.Subject, "")
	}
	title := "vteam: " + r.agent.Name
	if summary != "" {
		title += ": " + summary
	}
	url, err := r.Platform.CreatePR(r.ctx, platform.PRRequest{
		Branch: r.worktree.Branch, BaseBranch: r.Config.BaseBranch, Title: title, Body: body, Labels: r.agent.PRCreateLabels,
	})
	if err == nil && url == "" {
		err = errors.New("the platform returned no PR URL")
	}
	if err != nil {
		if existing := r.openPRForBranch(r.worktree.Branch); existing != "" {
			r.prURL = existing
			r.Log.OK("found the open PR " + existing)
			return nil
		}
		r.Log.Warn("PR creation failed: " + err.Error())
		r.Log.Warn("the branch was pushed, create the PR manually")
		return err
	}
	r.prURL = url
	r.Log.OK("created PR " + url)
	return nil
}

func (r *runner) openPRForBranch(branch string) string {
	prs, err := r.Platform.OpenPRs(r.ctx)
	if err != nil {
		r.Log.Warn("failed to look for an open PR: " + err.Error())
		return ""
	}
	for _, pr := range prs {
		if pr.Branch == branch && !pr.Fork {
			return pr.URL
		}
	}
	return ""
}

// parkTaskWithoutPR moves the task to backlog, not todo, because a retry would redo the pushed work on a new branch.
func (r *runner) parkTaskWithoutPR(prErr error) error {
	branch := r.worktree.Branch
	remove := slices.Clone(r.claimKeys())
	if r.task.Metadata[model.MetaCompleted] != "" {
		remove = append(remove, model.MetaCompleted)
	}
	if err := r.Tasks.Update(r.ctx, r.task.Ref, tasks.Update{
		Status:         model.StatusBacklog,
		Metadata:       map[string]string{model.MetaBranch: branch},
		RemoveMetadata: remove,
	}); err != nil {
		return err
	}
	r.settled = true
	r.Log.Warn(fmt.Sprintf("task %s moved to backlog", r.task.Ref))
	reason := prErr.Error()
	var cmdErr *execx.Error
	if errors.As(prErr, &cmdErr) {
		reason = cmdErr.Output()
	}
	r.extraNotes = append(r.extraNotes, tasks.PRFailedParagraph(branch, reason),
		"Open the PR by hand, then set the pr-url metadata to its URL and the status to active, so the merge ensurer tracks it. Moving the task to todo without a pr-url starts over on a new branch.")
	return nil
}

func (r *runner) recordNoChanges(out model.AgentOutput, unresolved []string) error {
	r.Log.Warn(fmt.Sprintf("%s produced no changes (%s)", r.agent.Name, out.Status))
	if out.Status == model.OutputBlocked || out.Status == model.OutputFailed {
		reason := out.BlockerReason
		if reason == "" {
			reason = out.Summary
		}
		r.Log.Field("reason", reason)
	}
	if len(unresolved) > 0 {
		r.Log.Field("conflicts", strings.Join(unresolved, ", "))
	}
	if r.task == nil {
		return nil
	}
	retries := r.task.RetryCount + 1
	err := r.Tasks.Update(r.ctx, r.task.Ref, tasks.Update{
		Status:         model.StatusTodo,
		Metadata:       map[string]string{model.MetaRetryCount: fmt.Sprint(retries)},
		RemoveMetadata: r.claimKeys(),
	})
	if err != nil {
		return err
	}
	r.settled = true
	r.Log.Field("retries", fmt.Sprintf("%d/%d", retries, r.Config.Tasks.MaxRetries))
	return nil
}

// settleWithoutPR settles the task of an agent that never pushes: done when it completed, otherwise back to todo
// with one more retry, so a task the agent keeps failing on stops being picked.
func (r *runner) settleWithoutPR(out model.AgentOutput) error {
	if out.Status == model.OutputCompleted {
		err := r.Tasks.Update(r.ctx, r.task.Ref, tasks.Update{
			Status:         model.StatusDone,
			Metadata:       map[string]string{model.MetaCompleted: model.ISOTime(r.Now())},
			RemoveMetadata: r.claimKeys(),
			AddLabels:      tasks.LabelsOnDone(r.Config.Tasks, r.agent.Name),
		})
		if err != nil {
			return err
		}
		r.settled = true
		r.Log.OK(fmt.Sprintf("task %s done", r.task.Ref))
		return nil
	}
	retries := r.task.RetryCount + 1
	err := r.Tasks.Update(r.ctx, r.task.Ref, tasks.Update{
		Status:         model.StatusTodo,
		Metadata:       map[string]string{model.MetaRetryCount: fmt.Sprint(retries)},
		RemoveMetadata: r.claimKeys(),
	})
	if err != nil {
		return err
	}
	r.settled = true
	r.Log.Warn(fmt.Sprintf("task %s back to todo (agent %s)", r.task.Ref, out.Status))
	r.Log.Field("retries", fmt.Sprintf("%d/%d", retries, r.Config.Tasks.MaxRetries))
	return nil
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func (r *runner) removeTriggerLabel(number int) {
	label := r.agent.PRTriggerLabel
	if label == "" {
		return
	}
	if err := r.Platform.RemoveLabel(r.ctx, number, label); err != nil {
		r.Log.Warn(fmt.Sprintf("failed to remove label %q from PR #%d: %s", label, number, err))
		return
	}
	r.Log.OK(fmt.Sprintf("removed label %q from PR #%d", label, number))
}

func (r *runner) postThreadReplies(replies []model.ThreadReply, sha string) int {
	threads := map[string]model.ReviewThread{}
	for i, t := range r.followUp.Threads {
		threads[prompt.ThreadRef(i)] = t
	}
	posted := 0
	number := r.followUp.PR.Number
	for _, reply := range replies {
		thread, ok := threads[reply.Thread]
		if !ok {
			r.Log.Warn("skipping reply to unknown review thread " + reply.Thread)
			continue
		}
		body := fmt.Sprintf("🤖 **vteam %s:** %s\n\nFixed in %s.", r.agent.Name, reply.Body, short(sha))
		if err := r.Platform.ReplyToThread(r.ctx, number, thread.ID, body); err != nil {
			r.Log.Warn(fmt.Sprintf("failed to reply to review thread %s: %s", reply.Thread, err))
			continue
		}
		posted++
		if r.agent.ResolveThreads {
			if err := r.Platform.ResolveThread(r.ctx, number, thread.ID); err != nil {
				r.Log.Warn(fmt.Sprintf("failed to resolve review thread %s: %s", reply.Thread, err))
			}
		}
	}
	return posted
}

func prTaskTitle(out model.AgentOutput) string {
	if out.CommitMessage != nil {
		if subject := vteamPrefix.ReplaceAllString(out.CommitMessage.Subject, ""); subject != "" {
			return subject
		}
	}
	return out.Summary
}

// recordPRTask creates a task in review for a PR opened without one, because the merge ensurer only tracks PRs through tasks.
func (r *runner) recordPRTask(out model.AgentOutput) string {
	title, description := prTaskTitle(out), out.Summary
	if out.CommitMessage != nil {
		if out.CommitMessage.Body != "" {
			description = out.CommitMessage.Body
		}
	}
	files := out.FilesChanged
	if files == nil {
		files = []string{}
	}
	ref, err := r.Tasks.Create(r.ctx, model.TaskContentBody{Title: title, Severity: model.SeverityLow, Description: description, Files: files},
		r.agent.Name, tasks.LabelsOnCreate(r.Config.Tasks, r.agent.Name))
	if err == nil {
		err = r.Tasks.Update(r.ctx, ref, tasks.Update{
			Status:    model.StatusActive,
			Metadata:  map[string]string{model.MetaCompleted: model.ISOTime(r.Now()), model.MetaBranch: r.worktree.Branch, model.MetaPRURL: r.prURL},
			AddLabels: append(tasks.LabelsOnDone(r.Config.Tasks, r.agent.Name), tasks.ReviewLabel),
		})
	}
	if err != nil {
		r.Log.Warn(fmt.Sprintf("failed to record a task for %s, the merge ensurer will not track it: %s", r.prURL, err))
		return ""
	}
	r.Log.OK(fmt.Sprintf("recorded task %s for %s", ref, r.prURL))
	r.addNote(ref, formatRunNote(r.agent.Name, out, r.prURL, nil))
	return ref
}

func formatRunNote(agent string, out model.AgentOutput, prURL string, extra []string) string {
	parts := []string{tasks.NoteHeadline(agent, string(out.Status)), out.Summary}
	if out.BlockerReason != "" {
		parts = append(parts, "Blocker: "+out.BlockerReason)
	}
	parts = append(parts, extra...)
	if prURL != "" {
		parts = append(parts, tasks.PRParagraph(prURL))
	}
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n\n")
}

func (r *runner) addNote(ref, text string) {
	if err := r.Tasks.AddNote(r.ctx, ref, text); err != nil {
		r.Log.Warn(fmt.Sprintf("failed to add note to task %s: %s", ref, err))
	}
}

// finish releases an unsettled task, runs the hooks, and removes the worktree, whatever happened before.
// It still cleans up after a stop; the hooks are skipped once a stop was asked for.
func (r *runner) releaseTask() {
	if r.task == nil || r.settled {
		return
	}
	if err := r.Tasks.Update(r.ctx, r.task.Ref, tasks.Update{Status: model.StatusTodo, RemoveMetadata: r.claimKeys()}); err != nil {
		r.Log.Warn(fmt.Sprintf("failed to return task %s to todo: %s", r.task.Ref, err))
	}
	r.settled = true
}

func (r *runner) finish(stopped bool) {
	r.ctx = context.WithoutCancel(r.stopCtx)
	if r.handedOff {
		r.prune()
		r.Log.HandedOff(r.agent.Name)
		return
	}
	if r.interactive {
		_ = os.RemoveAll(session.Dir(r.State, r.runID))
	}
	if r.task != nil && !r.settled {
		r.releaseTask()
		if stopped {
			r.addNote(r.task.Ref, r.agent.Name+": stopped\n\nThe run was stopped before it finished.")
		}
	}
	if r.outcome != nil && r.stopCtx.Err() == nil {
		r.runOnFinishHook()
		r.recordMemory()
	}
	if r.worktree != nil {
		r.Log.Section("Cleanup")
		switch {
		case r.keepWorktree() && r.handle != "":
			r.Log.Step("worktree kept, remove it with `workmux remove " + r.handle + "`")
			r.Log.Field("path", r.worktree.Path)
		case r.keepWorktree():
			r.Log.Step("worktree kept, `vteam clean` removes it")
			r.Log.Field("path", r.worktree.Path)
		case r.handle != "":
			if err := r.Workmux.Remove(r.ctx, r.Cwd, r.handle); err != nil {
				r.Log.Warn("failed to remove the worktree: " + err.Error())
			} else {
				r.Log.Step("worktree removed")
			}
		default:
			r.Git.RemoveWorktree(r.ctx, r.Cwd, r.worktree.Path)
			removeEmptyParents(r.worktree.Path, r.reviewDir)
			r.Log.Step("worktree removed")
		}
	}
	r.prune()
	if stopped {
		r.Log.Stopped(r.agent.Name)
		return
	}
	if r.outcome != nil {
		failure := ""
		if r.outcome.Status == "failed" {
			failure = r.outcome.Error
		}
		r.Log.Finished(r.agent.Name, failure)
	}
}

func (r *runner) prune() {
	if r.locked {
		retention.PruneAndLog(r.State, r.agent.Name, r.Now(), r.Log)
	}
}

func sectionTitle(name, model string) string {
	if model != "" {
		return name + " (" + model + ")"
	}
	return name
}

// runOnFinishHook reports whether the hook is over: false only when a stop cut it off. A failed hook is over too.
func (r *runner) runOnFinishHook() bool {
	hook := r.agent.OnFinish
	if hook == nil {
		return true
	}
	r.Log.Section(sectionTitle("On-finish hook", hook.Model))
	parts, err := prompt.OnFinish(hook, *r.outcome)
	if err == nil {
		var res claude.Result
		res, err = r.Claude.Run(r.stopCtx, claude.Options{SystemPrompt: parts.SystemPrompt, UserPrompt: parts.UserPrompt, Dir: r.Cwd,
			Model: hook.Model, AllowedTools: hook.AllowedTools, DisallowedTools: hook.DisallowedTools})
		// A claude killed by a stop is a non-zero exit code, not an error.
		if err == nil && res.ExitCode != 0 {
			err = exitError(res)
		}
	}
	if err != nil {
		r.Log.Warn("on-finish hook failed: " + err.Error())
	}
	return err == nil || r.stopCtx.Err() == nil
}
