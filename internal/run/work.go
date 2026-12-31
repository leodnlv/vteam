package run

import (
	"fmt"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/session"
)

// work is what a run works on. pickWork chooses it for a new run and restoreWork for a saved session; the rest of the
// run goes through its methods and never asks which one it has.
type work interface {
	checkout(agent string) checkout
	// prepare readies the fresh worktree before the prompt is built.
	prepare(r *runner) error
	context() workContext
	// check rejects an output the user's session can still correct, before anything of it is applied.
	check(out model.AgentOutput) error
	// apply turns the output into commits, a PR, or a review, and settles the run's task.
	apply(r *runner, out model.AgentOutput) (applied, error)
}

// checkout is the code a run works on: an existing PR branch, or else a new branch.
type checkout struct {
	prBranch string
	// dirPrefix starts the name of the directory that holds the worktree of a PR branch.
	dirPrefix string
	// newBranch is what a new branch is named after, together with the run ID.
	newBranch string
}

// workContext is what the prompt, the saved session, and the run's records say about the work.
type workContext struct {
	followUp *model.PRFollowUpContext
	// pickedPR means the run holds a claim on followUp's pull request, not on its task.
	pickedPR   bool
	codeReview *model.CodeReviewContext
	reviewedPR *model.ReviewablePR
	// logHeading is the work's part of the heading of a memory log entry.
	logHeading string
}

type applied struct {
	prURL string
	// notes are extra paragraphs for the task's run note.
	notes []string
}

type workDefaults struct{}

func (workDefaults) prepare(*runner) error         { return nil }
func (workDefaults) context() workContext          { return workContext{} }
func (workDefaults) check(model.AgentOutput) error { return nil }

// pickWork claims a PR to follow up on or a task, or finds a PR to review. It returns nil when there is nothing to do.
func (r *runner) pickWork() (work, error) {
	switch r.agent.Input {
	case config.InputTask:
		if r.agent.FollowsUpOnPRs() && r.opts.Task == "" {
			if picked, err := r.pickFollowUp(); picked != nil || err != nil {
				return picked, err
			}
		}
		return r.pickTask()
	case config.InputReview:
		cr, err := r.pickPRToReview()
		if err != nil || cr == nil {
			return nil, err
		}
		return codeReview{cr}, nil
	default:
		return taskless{}, nil
	}
}

func restoreWork(s session.Session) work {
	switch {
	case s.CodeReview != nil:
		return codeReview{s.CodeReview}
	case s.FollowUp != nil:
		return followUp{task: s.Task, pr: s.FollowUp, picked: s.PickedPR}
	case s.Task != nil:
		return newTask{task: s.Task}
	default:
		return taskless{}
	}
}

func (r *runner) pickTask() (work, error) {
	task, err := r.claimTask()
	if err != nil {
		return nil, err
	}
	if task == nil {
		r.Log.Step("no eligible tasks, nothing to do")
		return nil, nil
	}
	r.task = task
	picked := fmt.Sprintf("picked task %s: %s (%s)", task.Ref, task.Title, task.Severity)
	if r.opts.Task != "" {
		picked += ", chosen with --task"
	}
	r.Log.Step(picked)

	existing := task.Metadata[model.MetaPRURL]
	if !r.agent.Worktree || existing == "" {
		return newTask{task: task}, nil
	}
	pr, err := r.Platform(r.ctx).PullRequest(r.ctx, existing)
	if err != nil {
		return nil, err
	}
	if pr.State != model.PROpen {
		return nil, r.parkTaskWithClosedPR(pr)
	}
	r.consumeLabel(pr)
	about, err := r.loadFollowUp(pr)
	if err != nil {
		return nil, err
	}
	return followUp{task: task, pr: about}, nil
}
