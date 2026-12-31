// Package run is the orchestration flow of `vteam run <agent>`: pick work, run Claude, and apply its output.
package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/followup"
	"github.com/leodnlv/vteam/internal/git"
	"github.com/leodnlv/vteam/internal/lock"
	"github.com/leodnlv/vteam/internal/log"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/retention"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/session"
	"github.com/leodnlv/vteam/internal/slugify"
)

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

// TmuxSession is the tmux session interactive windows open in when vteam runs outside tmux.
func TmuxSession(cfg *config.Config) string {
	return "vteam-" + slugify.Slugify(cfg.Tasks.Project)
}

func RunID(agent string, now time.Time) string {
	return now.Format("20060102-150405") + "-" + agent
}

func LocksDir(cwd string) string { return runstate.LocksDir(cwd) }

// interactiveSession is what only an interactive run has; it is zero in a headless one.
type interactiveSession struct {
	// handle is the workmux worktree, localBranch its branch.
	handle      string
	localBranch string
	// startSHA is HEAD when the session was handed off; later commits are the session's own.
	startSHA string
	// scratch is a worktree for an agent without worktree: true; nothing is committed from it.
	scratch bool
	// handedOff means the session is open, so the task stays claimed and the worktree stays.
	handedOff bool
	// submitted is the session being submitted or finalized, nil before that; it records progress for a retry.
	submitted *session.Session
}

type runner struct {
	Deps
	// ctx is the context of every external call; it stops being cancellable once Claude has answered.
	ctx context.Context
	// stopCtx is the context Run was given; it is cancelled when the run is asked to stop.
	stopCtx context.Context
	agent   *config.Agent
	opts    Options
	interactiveSession

	// locked means the run got the agent lock; one that never did did no work and leaves no run state.
	locked    bool
	runID     string
	startedAt string
	work      work
	// task is the one the run claimed, nil for work without one; settled means the claim is gone again.
	task    *model.Task
	settled bool
	// prClaim is the claim on the pull request the run picked, until it settles or releases it.
	prClaim *followup.Claim
	// claudeFailed means the run failed because Claude did, e.g. over a usage limit, which is not the pull request's fault.
	claudeFailed bool
	// prDir holds the worktree of a follow-up or review, so removing the worktree leaves it empty to delete.
	prDir     string
	worktree  *git.Session
	pushedSHA string
	memUpdate string
	memFacts  []string
	state     model.RunState
	outcome   *model.RunOutcome
}

// Run runs agent once. It returns ErrFailed when the run failed; the failure is already in the output.
func Run(ctx context.Context, d Deps, agent *config.Agent, opts Options) error {
	r := &runner{Deps: d, ctx: ctx, stopCtx: ctx, agent: agent, opts: opts, work: taskless{}}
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

func (r *runner) branch() string {
	if r.worktree == nil {
		return ""
	}
	return r.worktree.Branch
}

func (r *runner) stop() {
	r.endState(model.RunStopped, model.ISOTime(r.Now()), "stopped")
}

// recordWork puts what the run works on in its state.
func (r *runner) recordWork() {
	if r.task != nil {
		r.state.TaskRef = r.task.Ref
	}
	if about := r.work.context(); about.followUp != nil {
		pr := about.followUp.PR.ReviewablePR
		r.state.FollowUp = &pr
	}
}

// endState fills in the task and worktree itself, because a run can end after claiming or creating them but before recording them.
func (r *runner) endState(status model.RunStatus, endedAt, reason string) {
	if !r.locked {
		return
	}
	r.state.Status, r.state.CompletedAt, r.state.Error = status, endedAt, reason
	r.recordWork()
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
	r.outcome = r.newOutcome("failed", failedAt)
	r.outcome.Error = err.Error()
}

func (r *runner) newOutcome(status, completedAt string) *model.RunOutcome {
	return &model.RunOutcome{
		Agent: r.agent.Name, Status: status, StartedAt: r.startedAt, CompletedAt: completedAt,
		Focus: r.opts.Focus, Task: r.taskRef(), Branch: r.branch(), ReviewedPR: r.work.context().reviewedPR,
	}
}

// execute does the run. It returns the agent lock so the caller can release it after cleanup.
func (r *runner) execute() (*lock.Lock, error) {
	r.Log.Section("Setup")
	agentLock, err := lock.AcquireForRun(r.ctx, filepath.Join(LocksDir(r.State), r.agent.Name), r.agent.Name, r.runID, r.LockTimeout)
	if err != nil {
		return nil, err
	}
	r.locked = true
	r.Log.Step("lock acquired")
	if err := r.logIdentity(); err != nil {
		return agentLock, err
	}

	picked, err := r.pickWork()
	if err != nil {
		return agentLock, err
	}
	if picked == nil {
		r.recordRecovery()
		return agentLock, nil
	}
	r.work = picked

	r.state.Status = model.RunStarted
	r.recordWork()
	r.writeState()

	if r.opts.Interactive {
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

// finish releases an unsettled task, runs the hooks, and removes the worktree, whatever happened before.
// It still cleans up after a stop; the hooks are skipped once a stop was asked for.
func (r *runner) finish(stopped bool) {
	r.ctx = context.WithoutCancel(r.stopCtx)
	if r.handedOff {
		r.prune()
		r.Log.HandedOff(r.agent.Name)
		return
	}
	if r.opts.Interactive {
		_ = os.RemoveAll(session.Dir(r.State, r.runID))
	}
	if r.holdsTask() {
		r.releaseTask()
		if stopped {
			r.addNote(r.task.Ref, r.agent.Name+": stopped\n\nThe run was stopped before it finished.")
		}
	}
	r.releasePR(!stopped && !r.opts.Interactive && !r.claudeFailed)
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
			r.state.WorktreeKept = true
			r.writeState()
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
			removeEmptyParents(r.worktree.Path, r.prDir)
			r.Log.Step("worktree removed")
			r.deleteLocalBranch()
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
